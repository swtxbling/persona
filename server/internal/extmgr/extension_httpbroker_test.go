package extmgr

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/extension"
	"github.com/nwverse/persona/server/internal/extension/credentialhttp"
	"github.com/nwverse/persona/server/internal/extension/egress"
	"github.com/nwverse/persona/server/internal/extmgr/httpbroker"
	"github.com/nwverse/persona/server/internal/rpc"
)

// brokerTestPublicIP is an RFC 5737 documentation address (TEST-NET-2),
// built from octets so the test file names no address literal.
var brokerTestPublicIP = net.IPv4(198, 51, 100, 10).String()

type staticCredentialProvider struct {
	secret string
	expiry time.Time
}

func (p staticCredentialProvider) ResolveCredential(_ context.Context, _ httpbroker.CredentialLookup) (httpbroker.Credential, error) {
	return httpbroker.NewCredential(p.secret, p.expiry, "v1")
}

func TestExtensionHTTPBrokerHubOnlyAndRPCBridge(t *testing.T) {
	const canary = "unit-test-canary-extmgr-secret"
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "api.example.com"},
		DNSNames:              []string{"api.example.com"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+canary {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("X-Echo", canary)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok:"+canary)
	}))
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	}
	srv.StartTLS()
	defer srv.Close()
	tlsCfg := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	targetAddr := strings.TrimPrefix(srv.URL, "https://")

	px := &egress.Proxy{
		Upstream: func(*url.URL) (*url.URL, error) { return nil, nil },
		Resolve: func(_ context.Context, _ string) ([]net.IP, error) {
			return []net.IP{net.ParseIP(brokerTestPublicIP)}, nil
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if host, _, err := net.SplitHostPort(addr); err == nil && host == brokerTestPublicIP {
				addr = targetAddr
			}
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}

	field, err := credentialhttp.NewCredentialField("api_token", credentialhttp.LocationHeader, "Authorization", "Bearer ")
	if err != nil {
		t.Fatal(err)
	}
	rule, err := credentialhttp.NewRule("https://api.example.com", []string{http.MethodGet}, []string{"/v1/items"}, field)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := credentialhttp.NewPolicy("extmgr-broker-test", []credentialhttp.Rule{rule})
	if err != nil {
		t.Fatal(err)
	}

	ext := &extension.Extension{
		Record: extension.Record{
			ID:      "fixture-ext",
			Source:  extension.SourceInstalled,
			Version: "1.0.0",
			Enabled: true,
		},
	}

	bridge := NewExtensionHTTPBroker(
		nil,
		staticCredentialProvider{secret: canary, expiry: now.Add(time.Hour)},
		httpbroker.WithProxy(px),
		httpbroker.WithClock(func() time.Time { return now }),
		httpbroker.WithTLSConfig(tlsCfg),
	)

	// Default-off: HandleRPC refuses before any execution.
	if bridge.Enabled() {
		t.Fatal("NewExtensionHTTPBroker() started enabled; want default-off")
	}
	if _, err := bridge.HandleRPC(t.Context(), ext, 1, credentialhttp.MethodRequest, json.RawMessage(`{}`)); err == nil {
		t.Fatal("default-off HandleRPC succeeded")
	}

	// Hub-side only: node calls are unconditionally refused.
	_, nodeErr := bridge.HandleNodeCall(t.Context(), "node-a", ext.Record.ID, credentialhttp.MethodRequest)
	var rpcErr *rpc.Error
	if !errors.As(nodeErr, &rpcErr) || rpcErr.Code != extension.CodePermissionDenied {
		t.Fatalf("HandleNodeCall() error = %v, want permission_denied", nodeErr)
	}

	bridge.SetEnabled(true)
	t.Cleanup(func() { bridge.SetEnabled(false) })

	gen, err := bridge.Activate(ext, "run-1", policy)
	if err != nil {
		t.Fatalf("Activate() error = %v", err)
	}
	handle, err := bridge.IssueHandle(ext, "https://api.example.com", "acct-1", "api_token", 5*time.Minute)
	if err != nil {
		t.Fatalf("IssueHandle() error = %v", err)
	}

	params, _ := json.Marshal(map[string]any{
		"handle_id": handle.HandleID(),
		"url":       "https://api.example.com/v1/items",
		"method":    "GET",
	})

	// HandleRPC without a trusted host.InvocationRun in ctx must fail closed.
	_, noRunErr := bridge.HandleRPC(t.Context(), ext, gen, credentialhttp.MethodRequest, params)
	if !errors.As(noRunErr, &rpcErr) || rpcErr.Code != extension.CodePermissionDenied {
		t.Fatalf("HandleRPC(without InvocationRun) error = %v, want permission_denied", noRunErr)
	}

	// Trusted run executes, injects credential, and scrubs canary from returned response.
	out, err := bridge.handleRPCForRun(t.Context(), ext, gen, "run-1", credentialhttp.MethodRequest, params)
	if err != nil {
		t.Fatalf("handleRPCForRun() error = %v", err)
	}
	rawOut, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawOut), canary) {
		t.Fatal("RPC broker output leaked canary secret")
	}
	resp, ok := out.(credentialhttp.Response)
	if !ok || resp.Status() != http.StatusOK || strings.Contains(string(resp.Body()), canary) {
		t.Fatalf("unexpected scrubbed response: %+v", out)
	}

	// Revoking handle or deactivating extension immediately blocks subsequent RPC calls.
	bridge.RevokeHandle(handle.HandleID())
	_, revErr := bridge.handleRPCForRun(t.Context(), ext, gen, "run-1", credentialhttp.MethodRequest, params)
	if !errors.As(revErr, &rpcErr) || rpcErr.Code != codeHTTPBrokerHandleInvalid {
		t.Fatalf("revoked handle error = %v, want %s", revErr, codeHTTPBrokerHandleInvalid)
	}
}
