package httpbroker_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/extension"
	"github.com/nwverse/persona/server/internal/extension/credentialhttp"
	"github.com/nwverse/persona/server/internal/extension/egress"
	contract "github.com/nwverse/persona/server/internal/extension/hostmodule"
	guard "github.com/nwverse/persona/server/internal/extmgr/hostmodule"
	"github.com/nwverse/persona/server/internal/extmgr/httpbroker"
)

const (
	canarySecret      = "unit-test-canary-secret-value"
	canarySecretNext  = "unit-test-canary-refreshed-value"
	canaryQuerySecret = "unit-test-canary-query-secret-value"
)

// testPublicIP is an RFC 5737 documentation address (TEST-NET-2): a public,
// non-routable numeric target for pinned-dialing tests, built from octets so
// the test file names no address literal.
var testPublicIP = net.IPv4(198, 51, 100, 10).String()

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type logCapture struct {
	mu    sync.Mutex
	lines []string
}

func (l *logCapture) Logf(format string, args ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
	l.mu.Unlock()
}

func (l *logCapture) Joined() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

type auditCapture struct {
	mu     sync.Mutex
	events []contract.Event
}

func (a *auditCapture) RecordHostModuleCall(_ context.Context, ev contract.Event) error {
	a.mu.Lock()
	a.events = append(a.events, ev)
	a.mu.Unlock()
	return nil
}

func (a *auditCapture) Serialized() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	raw, _ := json.Marshal(a.events)
	return string(raw)
}

type funcProvider func(ctx context.Context, lookup httpbroker.CredentialLookup) (httpbroker.Credential, error)

func (f funcProvider) ResolveCredential(ctx context.Context, lookup httpbroker.CredentialLookup) (httpbroker.Credential, error) {
	return f(ctx, lookup)
}

func assertNoSecretLeak(t *testing.T, label, text string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s == "" {
			continue
		}
		variants := []string{
			s,
			url.QueryEscape(s),
			url.PathEscape(s),
			base64.StdEncoding.EncodeToString([]byte(s)),
			base64.RawStdEncoding.EncodeToString([]byte(s)),
			base64.URLEncoding.EncodeToString([]byte(s)),
			base64.RawURLEncoding.EncodeToString([]byte(s)),
		}
		for _, v := range variants {
			if strings.Contains(text, v) {
				t.Fatalf("%s leaked canary secret variant", label)
			}
		}
	}
}

func newTLSServerForHost(t *testing.T, handler http.Handler, dnsName string) (*httptest.Server, *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: dnsName},
		DNSNames:              []string{dnsName},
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
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
}

// newPinnedTLSServer creates an HTTPS test server for api.example.com mapped
// behind a documentation IP so egress.Proxy.DialPinned
// exercises real X.509 hostname verification and pinned DNS checks.
func newPinnedTLSServer(t *testing.T, handler http.Handler) (*httptest.Server, *tls.Config, *egress.Proxy, *atomic.Int64) {
	t.Helper()
	srv, tlsCfg := newTLSServerForHost(t, handler, "api.example.com")

	targetAddr := strings.TrimPrefix(srv.URL, "https://")
	var dialCount atomic.Int64
	px := &egress.Proxy{
		Upstream: func(*url.URL) (*url.URL, error) { return nil, nil },
		Resolve: func(_ context.Context, host string) ([]net.IP, error) {
			return []net.IP{net.ParseIP(testPublicIP)}, nil
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialCount.Add(1)
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if host == testPublicIP {
				addr = targetAddr
			}
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}
	return srv, tlsCfg, px, &dialCount
}

func standardPolicy(t *testing.T) credentialhttp.Policy {
	t.Helper()
	field, err := credentialhttp.NewCredentialField("primary_token", credentialhttp.LocationHeader, "Authorization", "Bearer ")
	if err != nil {
		t.Fatal(err)
	}
	rule, err := credentialhttp.NewRule("https://api.example.com", []string{http.MethodGet, http.MethodPost}, []string{"/v1/items", "/v1/records/*"}, field)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := credentialhttp.NewPolicy("fixture-http", []credentialhttp.Rule{rule})
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

func makeInvocation(ext contract.ExtensionID, id string, gen contract.Generation) contract.Context {
	return contract.Context{
		Extension:  ext,
		Invocation: contract.InvocationID(id),
		Method:     credentialhttp.MethodRequest,
		Generation: gen,
		Permission: credentialhttp.PermissionUse,
	}
}

func TestCredentialNeverReachesGuestLogsOrErrors(t *testing.T) {
	clock := newTestClock()
	logs := &logCapture{}
	audit := &auditCapture{}

	var sawAuthHeader atomic.Value
	var sawQueryToken atomic.Value

	_, tlsCfg, px, _ := newPinnedTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/echo":
			sawAuthHeader.Store(r.Header.Get("Authorization"))
			// Hostile/misconfigured upstream reflects raw, URL-escaped, and base64 secret in headers and body.
			w.Header().Set("Authorization", "Bearer "+canarySecret)
			w.Header().Set("Set-Cookie", "session="+canarySecret)
			w.Header().Set("X-Debug-Raw", "echo="+canarySecret)
			w.Header().Set("X-Debug-Escaped", url.QueryEscape(canarySecret))
			w.Header().Set("X-Debug-B64", base64.StdEncoding.EncodeToString([]byte(canarySecret)))
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "raw="+canarySecret+" esc="+url.QueryEscape(canarySecret)+" b64="+base64.StdEncoding.EncodeToString([]byte(canarySecret)))
		case "/v1/upstream-error":
			w.Header().Set("X-Error-Detail", canarySecret)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "upstream error echoing "+canarySecret)
		case "/v1/query-drop":
			sawQueryToken.Store(r.URL.Query().Get("api_token"))
			// Abruptly sever the connection so RoundTrip returns a *url.Error embedding the query string.
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	headerField, err := credentialhttp.NewCredentialField("primary_token", credentialhttp.LocationHeader, "Authorization", "Bearer ")
	if err != nil {
		t.Fatal(err)
	}
	queryField, err := credentialhttp.NewCredentialField("query_token", credentialhttp.LocationQuery, "api_token", "")
	if err != nil {
		t.Fatal(err)
	}
	rHeader, err := credentialhttp.NewRule("https://api.example.com", []string{http.MethodGet}, []string{"/v1/echo", "/v1/upstream-error"}, headerField)
	if err != nil {
		t.Fatal(err)
	}
	rQuery, err := credentialhttp.NewRule("https://api.example.com", []string{http.MethodGet}, []string{"/v1/query-drop"}, queryField)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := credentialhttp.NewPolicy("canary-policy", []credentialhttp.Rule{rHeader, rQuery})
	if err != nil {
		t.Fatal(err)
	}

	var failRefresh atomic.Bool
	provider := funcProvider(func(_ context.Context, lookup httpbroker.CredentialLookup) (httpbroker.Credential, error) {
		if lookup.CredentialKey() == "query_token" {
			return httpbroker.NewCredential(canaryQuerySecret, clock.Now().Add(time.Hour), "q1")
		}
		if failRefresh.Load() {
			// Provider error deliberately embeds canary secret to prove errors and logs scrub/drop it.
			return httpbroker.Credential{}, errors.New("provider failed while refreshing " + canarySecret)
		}
		return httpbroker.NewCredential(canarySecret, clock.Now().Add(30*time.Second), "v1")
	})

	broker := httpbroker.NewBroker(
		provider,
		httpbroker.WithProxy(px),
		httpbroker.WithAudit(audit),
		httpbroker.WithClock(clock.Now),
		httpbroker.WithTLSConfig(tlsCfg),
		httpbroker.WithLogger(logs.Logf),
	)
	broker.SetEnabled(true)
	t.Cleanup(func() { broker.SetEnabled(false) })

	gen, err := broker.ActivateExtension("fixture", "inst-canary", "run-1", policy)
	if err != nil {
		t.Fatalf("ActivateExtension() error = %v", err)
	}
	hHeader, err := broker.IssueHandle("fixture", "inst-canary", "https://api.example.com", "acct-1", "primary_token", 5*time.Minute)
	if err != nil {
		t.Fatalf("IssueHandle(header) error = %v", err)
	}
	hQuery, err := broker.IssueHandle("fixture", "inst-canary", "https://api.example.com", "acct-1", "query_token", 5*time.Minute)
	if err != nil {
		t.Fatalf("IssueHandle(query) error = %v", err)
	}

	// Verify Credential formatting redacts the secret.
	credSample, err := httpbroker.NewCredential(canarySecret, clock.Now().Add(time.Minute), "v1")
	if err != nil {
		t.Fatal(err)
	}
	assertNoSecretLeak(t, "Credential fmt", fmt.Sprintf("%v %+v %#v", credSample, credSample, credSample), canarySecret)
	assertNoSecretLeak(t, "HandleBinding fmt", fmt.Sprintf("%v %+v", hHeader, hHeader), canarySecret)

	// 1) Upstream receives real canary secret, echoes it everywhere -> guest response must have zero leaks.
	reqEcho, err := credentialhttp.NewRequest(hHeader.HandleID(), http.MethodGet, "https://api.example.com/v1/echo", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	respEcho, err := broker.Execute(t.Context(), makeInvocation("fixture", "call-echo", gen), "inst-canary", "run-1", reqEcho)
	if err != nil {
		t.Fatalf("Execute(echo) error = %v", err)
	}
	if got, _ := sawAuthHeader.Load().(string); got != "Bearer "+canarySecret {
		t.Fatalf("upstream did not receive managed credential header")
	}
	if respEcho.Headers().Get("Authorization") != "" || respEcho.Headers().Get("Set-Cookie") != "" {
		t.Fatalf("sensitive upstream headers were not stripped: %+v", respEcho.Headers())
	}
	respEchoJSON, _ := json.Marshal(respEcho)
	assertNoSecretLeak(t, "echo JSON response", string(respEchoJSON), canarySecret)
	assertNoSecretLeak(t, "echo body", string(respEcho.Body()), canarySecret)
	assertNoSecretLeak(t, "echo headers", fmt.Sprintf("%+v", respEcho.Headers()), canarySecret)

	// 2) Upstream 500 error echoing canary -> guest response must have zero leaks.
	reqErr, err := credentialhttp.NewRequest(hHeader.HandleID(), http.MethodGet, "https://api.example.com/v1/upstream-error", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	respErr, err := broker.Execute(t.Context(), makeInvocation("fixture", "call-err", gen), "inst-canary", "run-1", reqErr)
	if err != nil {
		t.Fatalf("Execute(500) error = %v", err)
	}
	if respErr.Status() != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", respErr.Status())
	}
	assertNoSecretLeak(t, "500 body", string(respErr.Body()), canarySecret)
	assertNoSecretLeak(t, "500 headers", fmt.Sprintf("%+v", respErr.Headers()), canarySecret)

	// 3) Transport failure with query-injected credential -> returned error & logs must not leak query secret.
	reqDrop, err := credentialhttp.NewRequest(hQuery.HandleID(), http.MethodGet, "https://api.example.com/v1/query-drop", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, dropErr := broker.Execute(t.Context(), makeInvocation("fixture", "call-drop", gen), "inst-canary", "run-1", reqDrop)
	if !errors.Is(dropErr, httpbroker.ErrUpstreamFailed) {
		t.Fatalf("Execute(drop) error = %v, want ErrUpstreamFailed", dropErr)
	}
	if got, _ := sawQueryToken.Load().(string); got != canaryQuerySecret {
		t.Fatalf("upstream did not receive query-injected managed credential")
	}
	assertNoSecretLeak(t, "transport error", dropErr.Error(), canaryQuerySecret)

	// 4) Refresh failure returning an error containing the canary secret -> error & logs must not leak.
	clock.Advance(45 * time.Second)
	failRefresh.Store(true)
	_, refreshErr := broker.Execute(t.Context(), makeInvocation("fixture", "call-refresh-err", gen), "inst-canary", "run-1", reqEcho)
	if !errors.Is(refreshErr, httpbroker.ErrCredentialRefreshFailed) {
		t.Fatalf("Execute(refresh failure) error = %v, want ErrCredentialRefreshFailed", refreshErr)
	}
	assertNoSecretLeak(t, "refresh error", refreshErr.Error(), canarySecret)

	// Full reverse-check across ALL captured logs and audit events.
	assertNoSecretLeak(t, "host logs", logs.Joined(), canarySecret, canaryQuerySecret)
	assertNoSecretLeak(t, "audit events", audit.Serialized(), canarySecret, canaryQuerySecret)
}

func TestOriginMethodPathAllowlist(t *testing.T) {
	clock := newTestClock()
	var upstreamHits atomic.Int64
	_, tlsCfg, px, _ := newPinnedTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+canarySecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))

	policy := standardPolicy(t)
	provider := funcProvider(func(_ context.Context, _ httpbroker.CredentialLookup) (httpbroker.Credential, error) {
		return httpbroker.NewCredential(canarySecret, clock.Now().Add(time.Hour), "v1")
	})

	broker := httpbroker.NewBroker(
		provider,
		httpbroker.WithProxy(px),
		httpbroker.WithClock(clock.Now),
		httpbroker.WithTLSConfig(tlsCfg),
	)
	broker.SetEnabled(true)
	t.Cleanup(func() { broker.SetEnabled(false) })

	gen, err := broker.ActivateExtension("fixture", "inst-allow", "run-1", policy)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := broker.IssueHandle("fixture", "inst-allow", "https://api.example.com", "acct-1", "primary_token", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	// Verify hub-only & NodeSafe prohibition in extension points registry.
	hm, ok := extension.HostModule(credentialhttp.HostModuleName)
	if !ok || !hm.HubOnly() || hm.NodeSafe() || hm.DefaultEnabled() {
		t.Fatalf("HostModule(%s) = (%+v, %v), want hub-only, nodeSafe=false, defaultEnabled=false", credentialhttp.HostModuleName, hm, ok)
	}
	if err := extension.ValidateHostModuleLocality(credentialhttp.HostModuleName, true); !errors.Is(err, credentialhttp.ErrNodeSafeForbidden) {
		t.Fatalf("ValidateHostModuleLocality(onNode=true) = %v, want ErrNodeSafeForbidden", err)
	}

	// Allowed requests succeed.
	for i, tc := range []struct {
		method string
		url    string
	}{
		{http.MethodGet, "https://api.example.com/v1/items"},
		{http.MethodPost, "https://api.example.com/v1/records/item-42"},
	} {
		req, err := credentialhttp.NewRequest(handle.HandleID(), tc.method, tc.url, nil, nil, 0)
		if err != nil {
			t.Fatalf("case %d NewRequest() error = %v", i, err)
		}
		resp, err := broker.Execute(t.Context(), makeInvocation("fixture", fmt.Sprintf("ok-%d", i), gen), "inst-allow", "run-1", req)
		if err != nil || resp.Status() != http.StatusOK {
			t.Fatalf("case %d Execute() = (%d, %v), want 200", i, resp.Status(), err)
		}
	}
	if upstreamHits.Load() != 2 {
		t.Fatalf("upstreamHits = %d, want 2", upstreamHits.Load())
	}

	// Denied origin, port, method, path, and credential header collision must NEVER hit upstream.
	deniedCases := []struct {
		name    string
		method  string
		url     string
		headers http.Header
		wantErr error
	}{
		{"wrong origin", http.MethodGet, "https://other.example.com/v1/items", nil, httpbroker.ErrHandleInvalid},
		{"wrong port", http.MethodGet, "https://api.example.com:8443/v1/items", nil, httpbroker.ErrHandleInvalid},
		{"disallowed method DELETE", http.MethodDelete, "https://api.example.com/v1/items", nil, credentialhttp.ErrMethodNotAllowed},
		{"disallowed method PUT", http.MethodPut, "https://api.example.com/v1/records/item-42", nil, credentialhttp.ErrMethodNotAllowed},
		{"disallowed path", http.MethodGet, "https://api.example.com/v1/admin", nil, credentialhttp.ErrPathNotAllowed},
		{"prefix without slash", http.MethodGet, "https://api.example.com/v1/records", nil, credentialhttp.ErrPathNotAllowed},
		{"sibling prefix", http.MethodGet, "https://api.example.com/v1/records-other/1", nil, credentialhttp.ErrPathNotAllowed},
		{"managed header collision", http.MethodGet, "https://api.example.com/v1/items", http.Header{"Authorization": {"Bearer forged"}}, credentialhttp.ErrCredentialFieldCollision},
	}
	for i, tc := range deniedCases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := credentialhttp.NewRequest(handle.HandleID(), tc.method, tc.url, tc.headers, nil, 0)
			if err != nil {
				t.Fatalf("NewRequest() error = %v", err)
			}
			_, err = broker.Execute(t.Context(), makeInvocation("fixture", fmt.Sprintf("deny-%d", i), gen), "inst-allow", "run-1", req)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Execute() error = %v, want %v", err, tc.wantErr)
			}
		})
	}
	if upstreamHits.Load() != 2 {
		t.Fatalf("denied requests reached upstream: hits=%d, want 2", upstreamHits.Load())
	}

	// Issuing a handle for an origin or credential key outside policy must fail closed.
	if _, err := broker.IssueHandle("fixture", "inst-allow", "https://other.example.com", "acct-1", "primary_token", time.Minute); !errors.Is(err, httpbroker.ErrPolicyDenied) {
		t.Fatalf("IssueHandle(unapproved origin) error = %v, want ErrPolicyDenied", err)
	}
	if _, err := broker.IssueHandle("fixture", "inst-allow", "https://api.example.com", "acct-1", "undeclared_key", time.Minute); !errors.Is(err, httpbroker.ErrPolicyDenied) {
		t.Fatalf("IssueHandle(unapproved key) error = %v, want ErrPolicyDenied", err)
	}
}

func TestRedirectAndDNSRebindRefused(t *testing.T) {
	clock := newTestClock()
	var redirectTargetHits atomic.Int64
	redirectTarget := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectTargetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer redirectTarget.Close()

	var originHits atomic.Int64
	originSrv, originTLS := newTLSServerForHost(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		switch r.URL.Path {
		case "/v1/items":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok")
		case "/v1/records/redirect-cross":
			http.Redirect(w, r, "https://evil.example.net/steal", http.StatusFound)
		case "/v1/records/redirect-307":
			http.Redirect(w, r, "https://api.example.com/v1/items", http.StatusTemporaryRedirect)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}), "api.example.com")
	originAddr := strings.TrimPrefix(originSrv.URL, "https://")

	var mu sync.Mutex
	dnsAnswers := []net.IP{net.ParseIP(testPublicIP)}
	var resolveCalls atomic.Int64
	var dialedAddrs []string

	px := &egress.Proxy{
		Upstream: func(*url.URL) (*url.URL, error) { return nil, nil },
		Resolve: func(_ context.Context, host string) ([]net.IP, error) {
			resolveCalls.Add(1)
			mu.Lock()
			defer mu.Unlock()
			out := make([]net.IP, len(dnsAnswers))
			copy(out, dnsAnswers)
			return out, nil
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			dialedAddrs = append(dialedAddrs, addr)
			mu.Unlock()
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if host == testPublicIP {
				addr = originAddr
			}
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}

	provider := funcProvider(func(_ context.Context, _ httpbroker.CredentialLookup) (httpbroker.Credential, error) {
		return httpbroker.NewCredential(canarySecret, clock.Now().Add(time.Hour), "v1")
	})

	broker := httpbroker.NewBroker(
		provider,
		httpbroker.WithProxy(px),
		httpbroker.WithClock(clock.Now),
		httpbroker.WithTLSConfig(originTLS),
	)
	broker.SetEnabled(true)
	t.Cleanup(func() { broker.SetEnabled(false) })

	gen, err := broker.ActivateExtension("fixture", "inst-net", "run-1", standardPolicy(t))
	if err != nil {
		t.Fatal(err)
	}
	handle, err := broker.IssueHandle("fixture", "inst-net", "https://api.example.com", "acct-1", "primary_token", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	// 1) Cross-origin 302 and same-origin 307 redirects are refused without following.
	for i, path := range []string{"/v1/records/redirect-cross", "/v1/records/redirect-307"} {
		req, err := credentialhttp.NewRequest(handle.HandleID(), http.MethodGet, "https://api.example.com"+path, nil, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, err = broker.Execute(t.Context(), makeInvocation("fixture", fmt.Sprintf("redir-%d", i), gen), "inst-net", "run-1", req)
		if !errors.Is(err, httpbroker.ErrRedirectRefused) {
			t.Fatalf("redirect %s error = %v, want ErrRedirectRefused", path, err)
		}
	}
	if redirectTargetHits.Load() != 0 {
		t.Fatalf("redirect target received %d hits, want 0", redirectTargetHits.Load())
	}

	// 2) Initial valid resolution dials the pinned numeric IP (resolved once per request).
	reqOK, err := credentialhttp.NewRequest(handle.HandleID(), http.MethodGet, "https://api.example.com/v1/items", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	beforeResolve := resolveCalls.Load()
	resp, err := broker.Execute(t.Context(), makeInvocation("fixture", "ok-pinned", gen), "inst-net", "run-1", reqOK)
	if err != nil || resp.Status() != http.StatusOK {
		t.Fatalf("Execute(pinned) = (%d, %v), want 200", resp.Status(), err)
	}
	if resolveCalls.Load()-beforeResolve != 1 {
		t.Fatalf("DNS resolved %d times for one request, want 1", resolveCalls.Load()-beforeResolve)
	}
	mu.Lock()
	lastDial := dialedAddrs[len(dialedAddrs)-1]
	mu.Unlock()
	if lastDial != testPublicIP+":443" {
		t.Fatalf("dialed %q, want the pinned numeric IP", lastDial)
	}

	// 3) Sequential DNS rebind (and mixed answers) must refuse BEFORE dialing and sending credentials.
	rebindSets := []struct {
		name string
		ips  []net.IP
	}{
		{"rebind to loopback v4", []net.IP{net.IPv4(127, 0, 0, 1)}},
		{"rebind to loopback v6", []net.IP{net.IPv6loopback}},
		{"rebind to link-local metadata", []net.IP{net.IPv4(169, 254, 169, 254)}},
		{"rebind to cloud metadata", []net.IP{net.IPv4(100, 100, 100, 200)}},
		{"rebind to private RFC1918 class A", []net.IP{net.IPv4(10, 0, 0, 1)}},
		{"rebind to private RFC1918 class C", []net.IP{net.IPv4(192, 168, 1, 1)}},
		{"mixed public and loopback", []net.IP{net.ParseIP(testPublicIP), net.IPv4(127, 0, 0, 1)}},
		{"mixed public and private", []net.IP{net.ParseIP(testPublicIP), net.IPv4(172, 16, 0, 1)}},
	}
	for i, tc := range rebindSets {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			dnsAnswers = tc.ips
			dialsBefore := len(dialedAddrs)
			mu.Unlock()
			hitsBefore := originHits.Load()

			_, err := broker.Execute(t.Context(), makeInvocation("fixture", fmt.Sprintf("rebind-%d", i), gen), "inst-net", "run-1", reqOK)
			if !errors.Is(err, httpbroker.ErrAddressRefused) {
				t.Fatalf("Execute(%s) error = %v, want ErrAddressRefused", tc.name, err)
			}
			mu.Lock()
			dialsAfter := len(dialedAddrs)
			mu.Unlock()
			if dialsAfter != dialsBefore || originHits.Load() != hitsBefore {
				t.Fatalf("DNS rebind case %q dialed or hit upstream (dials %d->%d, hits %d->%d)",
					tc.name, dialsBefore, dialsAfter, hitsBefore, originHits.Load())
			}
		})
	}

	// 4) Upstream CONNECT proxy receives the checked numeric IP, never the hostname.
	t.Run("upstream CONNECT proxy pins numeric IP", func(t *testing.T) {
		var connectLine atomic.Value
		upstreamProxy, err := url.Parse("http://proxy.example.com:8080")
		if err != nil {
			t.Fatal(err)
		}
		connectPx := &egress.Proxy{
			Upstream: func(*url.URL) (*url.URL, error) { return upstreamProxy, nil },
			Resolve: func(_ context.Context, _ string) ([]net.IP, error) {
				return []net.IP{net.ParseIP(testPublicIP)}, nil
			},
			Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				near, far := net.Pipe()
				go func() {
					defer far.Close()
					br := bufio.NewReader(far)
					line, err := br.ReadString('\n')
					if err == nil {
						connectLine.Store(strings.TrimSpace(line))
					}
					for {
						hdr, err := br.ReadString('\n')
						if err != nil || hdr == "\r\n" {
							break
						}
					}
					_, _ = io.WriteString(far, "HTTP/1.1 200 Connection established\r\n\r\n")
					var d net.Dialer
					up, err := d.DialContext(t.Context(), "tcp", originAddr)
					if err != nil {
						return
					}
					defer up.Close()
					done := make(chan struct{}, 2)
					go func() { _, _ = io.Copy(up, br); done <- struct{}{} }()
					go func() { _, _ = io.Copy(far, up); done <- struct{}{} }()
					<-done
				}()
				return near, nil
			},
		}
		connectBroker := httpbroker.NewBroker(
			provider,
			httpbroker.WithProxy(connectPx),
			httpbroker.WithClock(clock.Now),
			httpbroker.WithTLSConfig(originTLS),
		)
		connectBroker.SetEnabled(true)
		defer connectBroker.SetEnabled(false)
		cGen, err := connectBroker.ActivateExtension("fixture", "inst-connect", "run-1", standardPolicy(t))
		if err != nil {
			t.Fatal(err)
		}
		cHandle, err := connectBroker.IssueHandle("fixture", "inst-connect", "https://api.example.com", "acct-1", "primary_token", 5*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		cReq, err := credentialhttp.NewRequest(cHandle.HandleID(), http.MethodGet, "https://api.example.com/v1/items", nil, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		cResp, err := connectBroker.Execute(t.Context(), makeInvocation("fixture", "connect-pinned", cGen), "inst-connect", "run-1", cReq)
		if err != nil || cResp.Status() != http.StatusOK {
			t.Fatalf("Execute(upstream CONNECT) = (%d, %v), want 200", cResp.Status(), err)
		}
		if got, _ := connectLine.Load().(string); got != "CONNECT "+testPublicIP+":443 HTTP/1.1" {
			t.Fatalf("upstream CONNECT line = %q, want the numeric pinned IP", got)
		}
	})
}

func TestResponseSizeAndHeaderBounds(t *testing.T) {
	clock := newTestClock()
	_, tlsCfg, px, _ := newPinnedTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/records/exact-body":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("a"), 1024))
		case "/v1/records/over-body":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("b"), 1025))
		case "/v1/records/many-headers":
			for i := 0; i < 12; i++ {
				w.Header().Add(fmt.Sprintf("X-Item-%d", i), "v")
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok")
		case "/v1/records/big-header":
			w.Header().Set("X-Large", strings.Repeat("z", 600))
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	policy, err := standardPolicy(t).WithResponseBounds(1024, 512, 8)
	if err != nil {
		t.Fatal(err)
	}
	provider := funcProvider(func(_ context.Context, _ httpbroker.CredentialLookup) (httpbroker.Credential, error) {
		return httpbroker.NewCredential(canarySecret, clock.Now().Add(time.Hour), "v1")
	})

	broker := httpbroker.NewBroker(
		provider,
		httpbroker.WithProxy(px),
		httpbroker.WithClock(clock.Now),
		httpbroker.WithTLSConfig(tlsCfg),
	)
	broker.SetEnabled(true)
	t.Cleanup(func() { broker.SetEnabled(false) })

	gen, err := broker.ActivateExtension("fixture", "inst-bounds", "run-1", policy)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := broker.IssueHandle("fixture", "inst-bounds", "https://api.example.com", "acct-1", "primary_token", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	// Exact body limit succeeds.
	reqExact, err := credentialhttp.NewRequest(handle.HandleID(), http.MethodGet, "https://api.example.com/v1/records/exact-body", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := broker.Execute(t.Context(), makeInvocation("fixture", "exact-body", gen), "inst-bounds", "run-1", reqExact)
	if err != nil || len(resp.Body()) != 1024 {
		t.Fatalf("Execute(exact-body) = (%d bytes, %v), want 1024 bytes", len(resp.Body()), err)
	}

	// Body exceeding limit fails closed.
	reqOver, err := credentialhttp.NewRequest(handle.HandleID(), http.MethodGet, "https://api.example.com/v1/records/over-body", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := broker.Execute(t.Context(), makeInvocation("fixture", "over-body", gen), "inst-bounds", "run-1", reqOver); !errors.Is(err, httpbroker.ErrResponseBodyTooLarge) {
		t.Fatalf("Execute(over-body) error = %v, want ErrResponseBodyTooLarge", err)
	}

	// Header count exceeding limit fails closed.
	reqManyHdr, err := credentialhttp.NewRequest(handle.HandleID(), http.MethodGet, "https://api.example.com/v1/records/many-headers", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := broker.Execute(t.Context(), makeInvocation("fixture", "many-headers", gen), "inst-bounds", "run-1", reqManyHdr); !errors.Is(err, httpbroker.ErrResponseHeadersTooLarge) {
		t.Fatalf("Execute(many-headers) error = %v, want ErrResponseHeadersTooLarge", err)
	}

	// Header byte size exceeding limit fails closed.
	reqBigHdr, err := credentialhttp.NewRequest(handle.HandleID(), http.MethodGet, "https://api.example.com/v1/records/big-header", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := broker.Execute(t.Context(), makeInvocation("fixture", "big-header", gen), "inst-bounds", "run-1", reqBigHdr); !errors.Is(err, httpbroker.ErrResponseHeadersTooLarge) {
		t.Fatalf("Execute(big-header) error = %v, want ErrResponseHeadersTooLarge", err)
	}
}

func TestRefreshFailureDoesNotUseExpiredSecret(t *testing.T) {
	clock := newTestClock()
	var seenAuthMu sync.Mutex
	var seenAuth []string

	_, tlsCfg, px, dialCount := newPinnedTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuthMu.Lock()
		seenAuth = append(seenAuth, r.Header.Get("Authorization"))
		seenAuthMu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))

	var mode atomic.Int32 // 0=initial v1, 1=refresh error, 2=returns still-expired, 3=returns fresh v2
	var refreshCalls atomic.Int64
	initialExpiry := clock.Now().Add(30 * time.Second)

	provider := funcProvider(func(_ context.Context, lookup httpbroker.CredentialLookup) (httpbroker.Credential, error) {
		if lookup.Refresh() {
			refreshCalls.Add(1)
		}
		switch mode.Load() {
		case 0:
			return httpbroker.NewCredential(canarySecret, initialExpiry, "v1")
		case 1:
			return httpbroker.Credential{}, errors.New("upstream auth server unavailable")
		case 2:
			return httpbroker.NewCredential(canarySecret, initialExpiry, "v1-stale")
		default:
			return httpbroker.NewCredential(canarySecretNext, clock.Now().Add(2*time.Minute), "v2")
		}
	})

	broker := httpbroker.NewBroker(
		provider,
		httpbroker.WithProxy(px),
		httpbroker.WithClock(clock.Now),
		httpbroker.WithTLSConfig(tlsCfg),
	)
	broker.SetEnabled(true)
	t.Cleanup(func() { broker.SetEnabled(false) })

	gen, err := broker.ActivateExtension("fixture", "inst-refresh", "run-1", standardPolicy(t))
	if err != nil {
		t.Fatal(err)
	}
	handle, err := broker.IssueHandle("fixture", "inst-refresh", "https://api.example.com", "acct-1", "primary_token", 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	req, err := credentialhttp.NewRequest(handle.HandleID(), http.MethodGet, "https://api.example.com/v1/items", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	// T+10s: initial valid secret succeeds.
	clock.Advance(10 * time.Second)
	if _, err := broker.Execute(t.Context(), makeInvocation("fixture", "req-1", gen), "inst-refresh", "run-1", req); err != nil {
		t.Fatalf("Execute(initial) error = %v", err)
	}
	if dialCount.Load() != 1 {
		t.Fatalf("dialCount = %d, want 1", dialCount.Load())
	}

	// T+31s: initial secret is now expired; refresh returns an error -> MUST NOT dial or send expired secret.
	clock.Advance(21 * time.Second)
	mode.Store(1)
	if _, err := broker.Execute(t.Context(), makeInvocation("fixture", "req-2", gen), "inst-refresh", "run-1", req); !errors.Is(err, httpbroker.ErrCredentialRefreshFailed) {
		t.Fatalf("Execute(refresh error) error = %v, want ErrCredentialRefreshFailed", err)
	}
	if dialCount.Load() != 1 {
		t.Fatalf("dialCount after refresh error = %d, want 1 (expired secret must not be sent)", dialCount.Load())
	}
	if refreshCalls.Load() < 1 {
		t.Fatalf("refreshCalls = %d, want >= 1", refreshCalls.Load())
	}

	// Refresh returns a still-expired credential -> MUST fail closed and not dial.
	mode.Store(2)
	if _, err := broker.Execute(t.Context(), makeInvocation("fixture", "req-3", gen), "inst-refresh", "run-1", req); !errors.Is(err, httpbroker.ErrCredentialRefreshFailed) {
		t.Fatalf("Execute(stale refresh) error = %v, want ErrCredentialRefreshFailed", err)
	}
	if dialCount.Load() != 1 {
		t.Fatalf("dialCount after stale refresh = %d, want 1", dialCount.Load())
	}

	// Provider recovers with fresh secret v2 -> succeeds and upstream sees only v2.
	mode.Store(3)
	if _, err := broker.Execute(t.Context(), makeInvocation("fixture", "req-4", gen), "inst-refresh", "run-1", req); err != nil {
		t.Fatalf("Execute(recovered refresh) error = %v", err)
	}
	seenAuthMu.Lock()
	got := append([]string(nil), seenAuth...)
	seenAuthMu.Unlock()
	if len(got) != 2 || got[0] != "Bearer "+canarySecret || got[1] != "Bearer "+canarySecretNext {
		t.Fatalf("upstream saw unexpected credential sequence (count=%d)", len(got))
	}
}

func TestRevocationAndGenerationReplacementInvalidateHandle(t *testing.T) {
	clock := newTestClock()
	slowStarted := make(chan struct{})
	slowRelease := make(chan struct{})
	defer close(slowRelease)

	var hits atomic.Int64
	_, tlsCfg, px, _ := newPinnedTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/v1/records/slow" {
			close(slowStarted)
			select {
			case <-r.Context().Done():
				return
			case <-slowRelease:
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))

	provider := funcProvider(func(_ context.Context, _ httpbroker.CredentialLookup) (httpbroker.Credential, error) {
		return httpbroker.NewCredential(canarySecret, clock.Now().Add(time.Hour), "v1")
	})

	broker := httpbroker.NewBroker(
		provider,
		httpbroker.WithProxy(px),
		httpbroker.WithClock(clock.Now),
		httpbroker.WithTLSConfig(tlsCfg),
	)
	broker.SetEnabled(true)
	t.Cleanup(func() { broker.SetEnabled(false) })

	policy := standardPolicy(t)
	gen1, err := broker.ActivateExtension("fixture", "inst-1", "run-1", policy)
	if err != nil {
		t.Fatal(err)
	}
	h1, err := broker.IssueHandle("fixture", "inst-1", "https://api.example.com", "acct-1", "primary_token", 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	reqOK, err := credentialhttp.NewRequest(h1.HandleID(), http.MethodGet, "https://api.example.com/v1/items", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	// 1) In-flight call is canceled immediately on explicit handle revocation.
	reqSlow, err := credentialhttp.NewRequest(h1.HandleID(), http.MethodGet, "https://api.example.com/v1/records/slow", nil, nil, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	inflightErr := make(chan error, 1)
	go func() {
		_, err := broker.Execute(context.Background(), makeInvocation("fixture", "inflight-revoke", gen1), "inst-1", "run-1", reqSlow)
		inflightErr <- err
	}()
	select {
	case <-slowStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-flight request start")
	}
	broker.RevokeHandle(h1.HandleID())
	select {
	case err := <-inflightErr:
		if !errors.Is(err, httpbroker.ErrHandleRevoked) && !errors.Is(err, context.Canceled) {
			t.Fatalf("in-flight revoked error = %v, want ErrHandleRevoked or Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight request did not terminate after RevokeHandle")
	}

	// Subsequent use of revoked handle fails immediately without hitting upstream.
	hitsBefore := hits.Load()
	if _, err := broker.Execute(t.Context(), makeInvocation("fixture", "after-revoke", gen1), "inst-1", "run-1", reqOK); !errors.Is(err, httpbroker.ErrHandleInvalid) {
		t.Fatalf("Execute(revoked handle) error = %v, want ErrHandleInvalid", err)
	}
	if hits.Load() != hitsBefore {
		t.Fatal("revoked handle reached upstream")
	}

	// 2) Generation replacement (restart / disable+re-enable) invalidates handles from previous generation.
	hGen1, err := broker.IssueHandle("fixture", "inst-1", "https://api.example.com", "acct-1", "primary_token", 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	reqGen1, err := credentialhttp.NewRequest(hGen1.HandleID(), http.MethodGet, "https://api.example.com/v1/items", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := broker.Execute(t.Context(), makeInvocation("fixture", "gen1-ok", gen1), "inst-1", "run-1", reqGen1); err != nil {
		t.Fatalf("Execute(gen1) error = %v", err)
	}

	gen2, err := broker.ActivateExtension("fixture", "inst-1", "run-2", policy)
	if err != nil || gen2 <= gen1 {
		t.Fatalf("ActivateExtension(gen2) = (%d, %v), want generation > %d", gen2, err, gen1)
	}
	hitsBefore = hits.Load()
	// Presenting old generation context fails with guard.ErrStaleGeneration.
	if _, err := broker.Execute(t.Context(), makeInvocation("fixture", "stale-ctx", gen1), "inst-1", "run-1", reqGen1); !errors.Is(err, guard.ErrStaleGeneration) {
		t.Fatalf("Execute(old generation ctx) error = %v, want guard.ErrStaleGeneration", err)
	}
	// Presenting old handle with new generation context also fails closed.
	if _, err := broker.Execute(t.Context(), makeInvocation("fixture", "old-handle-new-gen", gen2), "inst-1", "run-2", reqGen1); !errors.Is(err, httpbroker.ErrHandleInvalid) {
		t.Fatalf("Execute(old handle with gen2) error = %v, want ErrHandleInvalid", err)
	}
	if hits.Load() != hitsBefore {
		t.Fatal("stale generation handle reached upstream")
	}

	// 3) New handle in gen2 works, enforces installation/run binding, account revocation, and TTL expiry.
	hGen2, err := broker.IssueHandle("fixture", "inst-1", "https://api.example.com", "acct-1", "primary_token", 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	reqGen2, err := credentialhttp.NewRequest(hGen2.HandleID(), http.MethodGet, "https://api.example.com/v1/items", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := broker.Execute(t.Context(), makeInvocation("fixture", "wrong-inst", gen2), "inst-other", "run-2", reqGen2); !errors.Is(err, httpbroker.ErrHandleInvalid) {
		t.Fatalf("Execute(wrong installation) error = %v, want ErrHandleInvalid", err)
	}
	if _, err := broker.Execute(t.Context(), makeInvocation("fixture", "wrong-run", gen2), "inst-1", "run-1", reqGen2); !errors.Is(err, httpbroker.ErrStaleGeneration) {
		t.Fatalf("Execute(wrong process run) error = %v, want ErrStaleGeneration", err)
	}
	if _, err := broker.Execute(t.Context(), makeInvocation("fixture", "gen2-ok", gen2), "inst-1", "run-2", reqGen2); err != nil {
		t.Fatalf("Execute(gen2) error = %v", err)
	}

	// TTL expiry invalidates handle deterministically without sleep.
	clock.Advance(2 * time.Minute)
	if _, err := broker.Execute(t.Context(), makeInvocation("fixture", "expired-handle", gen2), "inst-1", "run-2", reqGen2); !errors.Is(err, httpbroker.ErrHandleExpired) {
		t.Fatalf("Execute(expired handle) error = %v, want ErrHandleExpired", err)
	}

	// Account revocation invalidates active handles for that account.
	hAcct, err := broker.IssueHandle("fixture", "inst-1", "https://api.example.com", "acct-2", "primary_token", 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	reqAcct, err := credentialhttp.NewRequest(hAcct.HandleID(), http.MethodGet, "https://api.example.com/v1/items", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	broker.RevokeAccount("inst-1", "acct-2")
	if _, err := broker.Execute(t.Context(), makeInvocation("fixture", "revoked-acct", gen2), "inst-1", "run-2", reqAcct); !errors.Is(err, httpbroker.ErrHandleInvalid) {
		t.Fatalf("Execute(revoked account) error = %v, want ErrHandleInvalid", err)
	}
}

func TestOrdinaryEgressUnchanged(t *testing.T) {
	clock := newTestClock()

	// Plain HTTP upstream for ordinary proxy egress checks.
	var plainMu sync.Mutex
	var plainAuthHeaders []string
	var plainQueries []string
	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainMu.Lock()
		plainAuthHeaders = append(plainAuthHeaders, r.Header.Get("Authorization"))
		plainQueries = append(plainQueries, r.URL.RawQuery)
		plainMu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ordinary-egress-ok")
	}))
	defer plainSrv.Close()
	plainAddr := strings.TrimPrefix(plainSrv.URL, "http://")

	// HTTPS upstream for explicit broker call checks on the exact same host/path.
	var tlsAuth atomic.Value
	tlsSrv, tlsCfg := newTLSServerForHost(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tlsAuth.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "brokered-ok")
	}), "api.example.com")
	tlsAddr := strings.TrimPrefix(tlsSrv.URL, "https://")

	px := &egress.Proxy{
		Upstream: func(*url.URL) (*url.URL, error) { return nil, nil },
		Resolve: func(_ context.Context, _ string) ([]net.IP, error) {
			return []net.IP{net.ParseIP(testPublicIP)}, nil
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if host == testPublicIP {
				if port == "443" {
					addr = tlsAddr
				} else {
					addr = plainAddr
				}
			}
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}
	if err := px.Start(); err != nil {
		t.Fatal(err)
	}
	defer px.Close()

	proxyURL := px.Register("fixture", egress.Rule{Hosts: []string{"api.example.com"}})
	parsedProxy, err := url.Parse(proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	ordinaryClient := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(parsedProxy),
		},
	}
	defer ordinaryClient.CloseIdleConnections()

	provider := funcProvider(func(_ context.Context, _ httpbroker.CredentialLookup) (httpbroker.Credential, error) {
		return httpbroker.NewCredential(canarySecret, clock.Now().Add(time.Hour), "v1")
	})

	// 1) Default-off broker refuses activation and execution while ordinary egress works unchanged.
	broker := httpbroker.NewBroker(
		provider,
		httpbroker.WithProxy(px),
		httpbroker.WithClock(clock.Now),
		httpbroker.WithTLSConfig(tlsCfg),
	)
	if broker.Enabled() {
		t.Fatal("NewBroker() started enabled; want default-off")
	}
	if _, err := broker.ActivateExtension("fixture", "inst-egress", "run-1", standardPolicy(t)); !errors.Is(err, httpbroker.ErrDisabled) {
		t.Fatalf("default-off ActivateExtension() error = %v, want ErrDisabled", err)
	}

	resp, err := ordinaryClient.Get("http://api.example.com/v1/items")
	if err != nil {
		t.Fatalf("ordinary egress Get(allowed) error = %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ordinary-egress-ok" {
		t.Fatalf("ordinary egress response = (%d, %q), want (200, ordinary-egress-ok)", resp.StatusCode, body)
	}

	// Ordinary egress still denies undeclared hosts.
	deniedResp, err := ordinaryClient.Get("http://blocked.example.com/v1/items")
	if err != nil {
		t.Fatalf("ordinary egress Get(blocked) error = %v", err)
	}
	deniedResp.Body.Close()
	if deniedResp.StatusCode != http.StatusForbidden {
		t.Fatalf("ordinary egress blocked host status = %d, want 403", deniedResp.StatusCode)
	}

	// 2) Even when broker is enabled with an active policy & handle for the same extension and host,
	// ordinary egress receives ZERO transparent credential injection.
	broker.SetEnabled(true)
	t.Cleanup(func() { broker.SetEnabled(false) })
	gen, err := broker.ActivateExtension("fixture", "inst-egress", "run-1", standardPolicy(t))
	if err != nil {
		t.Fatal(err)
	}
	handle, err := broker.IssueHandle("fixture", "inst-egress", "https://api.example.com", "acct-1", "primary_token", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	resp2, err := ordinaryClient.Get("http://api.example.com/v1/items")
	if err != nil {
		t.Fatalf("ordinary egress Get(with active broker) error = %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("ordinary egress status = %d, want 200", resp2.StatusCode)
	}
	plainMu.Lock()
	for i, auth := range plainAuthHeaders {
		if auth != "" || strings.Contains(plainQueries[i], canarySecret) {
			t.Fatalf("ordinary egress request %d received transparent credential injection", i)
		}
	}
	plainMu.Unlock()

	// 3) Explicit broker request injects the managed credential cleanly.
	req, err := credentialhttp.NewRequest(handle.HandleID(), http.MethodGet, "https://api.example.com/v1/items", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	brokerResp, err := broker.Execute(t.Context(), makeInvocation("fixture", "broker-ok", gen), "inst-egress", "run-1", req)
	if err != nil || brokerResp.Status() != http.StatusOK || string(brokerResp.Body()) != "brokered-ok" {
		t.Fatalf("broker Execute() = (%d, %q, %v), want (200, brokered-ok, nil)", brokerResp.Status(), brokerResp.Body(), err)
	}
	if got, _ := tlsAuth.Load().(string); got != "Bearer "+canarySecret {
		t.Fatalf("brokered request did not inject expected credential")
	}
}

func TestBrokerConcurrentExecuteRevokeAndGenerationReplace(t *testing.T) {
	clock := newTestClock()
	_, tlsCfg, px, _ := newPinnedTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	provider := funcProvider(func(_ context.Context, _ httpbroker.CredentialLookup) (httpbroker.Credential, error) {
		return httpbroker.NewCredential(canarySecret, clock.Now().Add(time.Hour), "v1")
	})
	broker := httpbroker.NewBroker(
		provider,
		httpbroker.WithProxy(px),
		httpbroker.WithClock(clock.Now),
		httpbroker.WithTLSConfig(tlsCfg),
	)
	broker.SetEnabled(true)
	t.Cleanup(func() { broker.SetEnabled(false) })

	policy := standardPolicy(t)
	gen, err := broker.ActivateExtension("fixture", "inst-race", "run-0", policy)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := broker.IssueHandle("fixture", "inst-race", "https://api.example.com", "acct-1", "primary_token", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	req, err := credentialhttp.NewRequest(handle.HandleID(), http.MethodGet, "https://api.example.com/v1/items", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	errs := make(chan error, 32)
	var wg sync.WaitGroup
	initGen := gen
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(idx int, g contract.Generation) {
			defer wg.Done()
			<-start
			_, err := broker.Execute(context.Background(), makeInvocation("fixture", fmt.Sprintf("conc-%d", idx), g), "inst-race", "run-0", req)
			errs <- err
		}(i, initGen)
	}
	close(start)
	for i := 1; i <= 8; i++ {
		broker.RevokeHandle(handle.HandleID())
		broker.DisableExtension("fixture")
		nextGen, actErr := broker.ActivateExtension("fixture", "inst-race", fmt.Sprintf("run-%d", i), policy)
		if actErr != nil {
			t.Fatalf("ActivateExtension(%d) error = %v", i, actErr)
		}
		gen = nextGen
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err == nil ||
			errors.Is(err, httpbroker.ErrDisabled) ||
			errors.Is(err, httpbroker.ErrHandleInvalid) ||
			errors.Is(err, httpbroker.ErrHandleRevoked) ||
			errors.Is(err, httpbroker.ErrStaleGeneration) ||
			errors.Is(err, guard.ErrDisabled) ||
			errors.Is(err, guard.ErrRevoked) ||
			errors.Is(err, guard.ErrStaleGeneration) ||
			errors.Is(err, context.Canceled) {
			continue
		}
		t.Errorf("unexpected concurrent broker error: %v", err)
	}
	finalHandle, err := broker.IssueHandle("fixture", "inst-race", "https://api.example.com", "acct-1", "primary_token", 5*time.Minute)
	if err != nil {
		t.Fatalf("final IssueHandle() error = %v", err)
	}
	finalReq, err := credentialhttp.NewRequest(finalHandle.HandleID(), http.MethodGet, "https://api.example.com/v1/items", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := broker.Execute(t.Context(), makeInvocation("fixture", "final-ok", gen), "inst-race", "run-8", finalReq); err != nil {
		t.Fatalf("final Execute() error = %v", err)
	}
}
