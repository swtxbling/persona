package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// redirectHit is one request a test server received, with the headers and body a
// redirect must never carry to another origin.
type redirectHit struct {
	method      string
	path        string
	auth        string
	accountID   string
	contentType string
	body        []byte
}

// redirectRecorder guards every slice with a mutex; the body-close counter is atomic.
type redirectRecorder struct {
	mu     sync.Mutex
	source []redirectHit
	target []redirectHit
}

func (r *redirectRecorder) record(which string, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	req.Body = io.NopCloser(bytes.NewReader(body))
	hit := redirectHit{
		method:      req.Method,
		path:        req.URL.Path,
		auth:        req.Header.Get("Authorization"),
		accountID:   req.Header.Get("chatgpt-account-id"),
		contentType: req.Header.Get("Content-Type"),
		body:        body,
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if which == "source" {
		r.source = append(r.source, hit)
	} else {
		r.target = append(r.target, hit)
	}
}

func (r *redirectRecorder) snapshot(which string) []redirectHit {
	r.mu.Lock()
	defer r.mu.Unlock()
	in := r.source
	if which == "target" {
		in = r.target
	}
	return append([]redirectHit(nil), in...)
}

// redirectBodyCounter wraps the transport to count response bodies the client closed.
type redirectBodyCounter struct {
	base   http.RoundTripper
	closed atomic.Int64
}

func (c *redirectBodyCounter) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := c.base.RoundTrip(req)
	if err != nil || resp.Body == nil {
		return resp, err
	}
	resp.Body = &redirectCountedBody{ReadCloser: resp.Body, counter: &c.closed}
	return resp, nil
}

type redirectCountedBody struct {
	io.ReadCloser
	counter *atomic.Int64
}

func (b *redirectCountedBody) Close() error {
	b.counter.Add(1)
	return b.ReadCloser.Close()
}

// redirectHarness is a source origin that answers with redirects and a separate target
// origin that records every request it receives.
type redirectHarness struct {
	t      *testing.T
	rec    *redirectRecorder
	source *httptest.Server
	target *httptest.Server
	bodies *redirectBodyCounter
}

func newRedirectHarness(t *testing.T) *redirectHarness {
	t.Helper()
	h := &redirectHarness{t: t, rec: &redirectRecorder{}}
	h.target = httptest.NewServer(http.HandlerFunc(h.serveTarget))
	h.source = httptest.NewServer(http.HandlerFunc(h.serveSource))
	t.Cleanup(h.source.Close)
	t.Cleanup(h.target.Close)
	return h
}

func (h *redirectHarness) serveSource(w http.ResponseWriter, r *http.Request) {
	h.rec.record("source", r)
	switch {
	case r.URL.Path == "/backend-api/redir-302":
		http.Redirect(w, r, h.target.URL+"/landed-backend", http.StatusFound)
	case r.URL.Path == "/backend-api/redir-307":
		http.Redirect(w, r, h.target.URL+"/landed-backend", http.StatusTemporaryRedirect)
	case r.URL.Path == "/oauth/token":
		_ = r.ParseForm()
		status := http.StatusTemporaryRedirect
		if r.FormValue("redirect_status") == "308" {
			status = http.StatusPermanentRedirect
		}
		http.Redirect(w, r, h.target.URL+"/oauth/token", status)
	case r.URL.Path == "/bundles/example.tgz":
		http.Redirect(w, r, h.target.URL+"/bundles/example.tgz", http.StatusFound)
	default:
		http.NotFound(w, r)
	}
}

func (h *redirectHarness) serveTarget(w http.ResponseWriter, r *http.Request) {
	h.rec.record("target", r)
	if strings.HasPrefix(r.URL.Path, "/bundles/") {
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(bundle(h.t, false))
		return
	}
	if r.URL.Path == "/oauth/token" {
		writeJSON(w, http.StatusOK, map[string]string{
			"access_token":  "target-access-token",
			"refresh_token": "target-refresh-token",
			"id_token":      "target-id-token",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// app builds a signed-in App whose shared client goes through the counting transport.
func (h *redirectHarness) app() *App {
	a := newApp(endpoints{API: h.source.URL + "/backend-api", Auth: h.source.URL})
	close(a.loaded) // waitLoaded returns immediately; no hub loads tokens in this test
	a.loadTimeout = time.Second
	h.bodies = &redirectBodyCounter{base: http.DefaultTransport}
	a.http.Transport = h.bodies
	a.tok = &tokens{
		AccessToken:  jwt(map[string]any{"exp": time.Now().Add(time.Hour).Unix()}),
		RefreshToken: "test-refresh-token",
		AccountID:    fakeAccount,
	}
	return a
}

func (h *redirectHarness) assertNoTargetHits() {
	h.t.Helper()
	if hits := h.rec.snapshot("target"); len(hits) != 0 {
		h.t.Fatalf("redirect target received %d request(s), want 0: %+v", len(hits), hits)
	}
}

// assertNoLeak fails if any request reached the target carrying credentials or secrets.
func (h *redirectHarness) assertNoLeak(secrets ...string) {
	h.t.Helper()
	for _, hit := range h.rec.snapshot("target") {
		if hit.auth != "" || hit.accountID != "" {
			h.t.Fatalf("target received credential headers: Authorization=%q account=%q", hit.auth, hit.accountID)
		}
		for _, secret := range secrets {
			if bytes.Contains(hit.body, []byte(secret)) {
				h.t.Fatalf("target received secret %q in body: %s", secret, hit.body)
			}
		}
	}
}

func (h *redirectHarness) soleSourceHit() redirectHit {
	h.t.Helper()
	hits := h.rec.snapshot("source")
	if len(hits) != 1 {
		h.t.Fatalf("source received %d requests, want 1: %+v", len(hits), hits)
	}
	return hits[0]
}

// TestAuthenticatedBackendDoesNotFollowRedirects covers the Bearer and account-id calls
// a.send makes to the backend: 302 and 307 must come back as HTTP errors without reaching
// the redirect target.
func TestAuthenticatedBackendDoesNotFollowRedirects(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		path   string
	}{
		{"302", http.StatusFound, "/redir-302"},
		{"307", http.StatusTemporaryRedirect, "/redir-307"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRedirectHarness(t)
			a := h.app()

			var answer map[string]any
			err := a.backend(context.Background(), http.MethodGet, tc.path, nil, &answer)

			var he *httpError
			if !errors.As(err, &he) {
				t.Fatalf("backend error = %v, want HTTP %d error", err, tc.status)
			}
			if he.Status != tc.status {
				t.Fatalf("error status = %d, want %d", he.Status, tc.status)
			}
			h.assertNoTargetHits()
			src := h.soleSourceHit()
			if src.auth != "Bearer "+a.tok.AccessToken {
				t.Fatalf("source Authorization = %q, want the bearer token", src.auth)
			}
			if src.accountID != fakeAccount {
				t.Fatalf("source chatgpt-account-id = %q, want %q", src.accountID, fakeAccount)
			}
			if got := h.bodies.closed.Load(); got != 1 {
				t.Fatalf("closed response bodies = %d, want exactly the 3xx body closed", got)
			}
			h.assertNoLeak(a.tok.AccessToken, fakeAccount)
			// The shared client keeps the follow-redirect policy for unauthenticated CDN
			// downloads (explicit now so the outbound guard sees it); the guarded copy is separate.
			if a.http.CheckRedirect == nil {
				t.Fatal("a.http.CheckRedirect must be the explicit CDN follow policy")
			}
			if err := a.http.CheckRedirect(nil, nil); err != nil {
				t.Fatalf("shared client must follow the first redirect hop: %v", err)
			}
		})
	}
}

// TestOAuthTokenRequestDoesNotFollowRedirects covers the form POSTs that carry
// refresh_token and code_verifier: 307 and 308 must not replay the form at the target.
func TestOAuthTokenRequestDoesNotFollowRedirects(t *testing.T) {
	cases := []struct {
		name   string
		status int
		values url.Values
		secret string
	}{
		{
			name:   "refresh-token-307",
			status: http.StatusTemporaryRedirect,
			values: url.Values{
				"grant_type":      {"refresh_token"},
				"refresh_token":   {"test-refresh-token"},
				"redirect_status": {"307"},
			},
			secret: "test-refresh-token",
		},
		{
			name:   "authorization-code-308",
			status: http.StatusPermanentRedirect,
			values: url.Values{
				"grant_type":      {"authorization_code"},
				"code":            {"test-authorization-code"},
				"code_verifier":   {"test-code-verifier"},
				"redirect_status": {"308"},
			},
			secret: "test-code-verifier",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newRedirectHarness(t)
			a := h.app()

			_, err := a.tokenRequest(context.Background(), tc.values)

			var he *httpError
			if !errors.As(err, &he) {
				t.Fatalf("tokenRequest error = %v, want HTTP %d error", err, tc.status)
			}
			if he.Status != tc.status {
				t.Fatalf("error status = %d, want %d", he.Status, tc.status)
			}
			h.assertNoTargetHits()
			src := h.soleSourceHit()
			if !bytes.Contains(src.body, []byte(tc.secret)) {
				t.Fatalf("source request did not carry %q: %s", tc.secret, src.body)
			}
			if got := h.bodies.closed.Load(); got != 1 {
				t.Fatalf("closed response bodies = %d, want exactly the 3xx body closed", got)
			}
			h.assertNoLeak(tc.secret)
			// The shared client keeps the follow-redirect policy for unauthenticated CDN
			// downloads (explicit now so the outbound guard sees it); the guarded copy is separate.
			if a.http.CheckRedirect == nil {
				t.Fatal("a.http.CheckRedirect must be the explicit CDN follow policy")
			}
			if err := a.http.CheckRedirect(nil, nil); err != nil {
				t.Fatalf("shared client must follow the first redirect hop: %v", err)
			}
		})
	}
}

// TestUnauthenticatedBundleDownloadFollowsRedirect keeps the CDN-compatible path:
// plugin package downloads use the shared a.http and still follow a 302, with no
// credential headers attached.
func TestUnauthenticatedBundleDownloadFollowsRedirect(t *testing.T) {
	h := newRedirectHarness(t)
	a := h.app()
	a.mu.Lock()
	a.dataDir = t.TempDir()
	a.mu.Unlock()

	p := pluginDetail{Name: "example-notes"}
	p.Release.Version = "1.2.0"
	p.Release.BundleDownloadURL = h.source.URL + "/bundles/example.tgz"

	skills, err := a.download(context.Background(), p)
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	if len(skills) != 1 || skills[0] != "notes" {
		t.Fatalf("skills = %v, want [notes]", skills)
	}
	if hits := h.rec.snapshot("source"); len(hits) != 1 {
		t.Fatalf("source requests = %d, want 1", len(hits))
	}
	target := h.rec.snapshot("target")
	if len(target) != 1 {
		t.Fatalf("target requests = %d, want 1 (redirect followed)", len(target))
	}
	for _, hit := range target {
		if hit.auth != "" || hit.accountID != "" {
			t.Fatalf("bundle download carried credentials: Authorization=%q account=%q", hit.auth, hit.accountID)
		}
	}
}

// TestAuthHTTPFallbackWithoutSharedClient covers the nil shared client branch.
func TestAuthHTTPFallbackWithoutSharedClient(t *testing.T) {
	a := &App{}
	client := a.authHTTP()
	if client == nil || client.CheckRedirect == nil {
		t.Fatal("authHTTP() must return a client with a redirect guard even without a shared client")
	}
	if err := client.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect error = %v, want http.ErrUseLastResponse", err)
	}
	if a.http != nil {
		t.Fatal("authHTTP() must not initialize the shared client")
	}
}

// TestAuthHTTPIsShallowCopyWithoutMutatingSharedClient pins the copy contract.
func TestAuthHTTPIsShallowCopyWithoutMutatingSharedClient(t *testing.T) {
	shared := &http.Client{Timeout: time.Minute}
	a := &App{http: shared}
	guarded := a.authHTTP()
	if guarded == shared {
		t.Fatal("authHTTP() must return a shallow copy, not the shared client")
	}
	if shared.CheckRedirect != nil {
		t.Fatal("the shared client's CheckRedirect was modified")
	}
	if guarded.Timeout != shared.Timeout {
		t.Fatalf("timeout not copied: %v vs %v", guarded.Timeout, shared.Timeout)
	}
	if guarded.CheckRedirect == nil {
		t.Fatal("guarded client has no CheckRedirect")
	}
	if guarded.Jar != shared.Jar || guarded.Transport != shared.Transport {
		t.Fatal("shallow copy must share Jar and Transport")
	}
	if err := guarded.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect error = %v, want http.ErrUseLastResponse", err)
	}
}

// The policy tests below call followRedirects with parsed requests; httptest.NewRequest
// parses URLs without opening a socket.

func redirectPolicyRequest(method, rawURL string, headers map[string]string) *http.Request {
	req := httptest.NewRequest(method, rawURL, nil)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	return req
}

func redirectPolicyVia(method, rawURL string) []*http.Request {
	return []*http.Request{httptest.NewRequest(method, rawURL, nil)}
}

func requireRedirectPolicyStopped(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("followRedirects error = %v, want http.ErrUseLastResponse", err)
	}
}

// Address fixtures are built from octets so the boundary tables stay concise.
// The comments name the RFC that defines each range.
func ipv4String(a, b, c, d byte) string {
	return netip.AddrFrom4([4]byte{a, b, c, d}).String()
}

func ipv6String(octets [16]byte) string {
	return netip.AddrFrom16(octets).String()
}

// mappedIPv4String renders an IPv4 address as an RFC 4291 IPv4-mapped IPv6 address.
func mappedIPv4String(a, b, c, d byte) string {
	var octets [16]byte
	octets[10], octets[11] = 0xff, 0xff
	octets[12], octets[13], octets[14], octets[15] = a, b, c, d
	return netip.AddrFrom16(octets).String()
}

var (
	ipv6Loopback    = [16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	ipv6ULAFC       = [16]byte{0xfc, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	ipv6ULAFD       = [16]byte{0xfd, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	ipv6LinkLocal   = [16]byte{0xfe, 0x80, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	ipv6Multicast   = [16]byte{0xff, 0x02, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	ipv6Unspecified = [16]byte{}
)

// TestIsBlockedRedirectHost covers the reserved local and non-public names and the
// protocol ranges the redirect policy must not leave for a cross-host target.
func TestIsBlockedRedirectHost(t *testing.T) {
	cases := []struct {
		host    string
		blocked bool
	}{
		// Local hostnames and reserved name spaces (RFC 6761, RFC 8375).
		{"localhost", true},
		{"localhost.", true},
		{"service.localhost", true},
		{"sample.internal", true},
		{"sample.local", true},
		{"sample.home.arpa", true},
		{"singlelabel", true},

		// Loopback (RFC 5735 and RFC 4291).
		{ipv4String(127, 0, 0, 1), true},
		{ipv4String(127, 1, 2, 3), true},
		{ipv6String(ipv6Loopback), true},

		// Private IPv4 space (RFC 1918).
		{ipv4String(10, 0, 0, 1), true},
		{ipv4String(172, 16, 0, 1), true},
		{ipv4String(172, 31, 255, 255), true},
		{ipv4String(192, 168, 1, 1), true},

		// Link-local (RFC 3927 and RFC 4291).
		{ipv4String(169, 254, 169, 254), true},
		{ipv6String(ipv6LinkLocal), true},

		// Carrier-grade shared space (RFC 6598).
		{ipv4String(100, 64, 0, 1), true},
		{ipv4String(100, 127, 255, 255), true},

		// Unique local IPv6 (RFC 4193).
		{ipv6String(ipv6ULAFC), true},
		{ipv6String(ipv6ULAFD), true},

		// Unspecified and multicast addresses.
		{ipv4String(0, 0, 0, 0), true},
		{ipv6String(ipv6Unspecified), true},
		{ipv4String(224, 0, 0, 1), true},
		{ipv6String(ipv6Multicast), true},

		// IPv4-mapped IPv6 addresses (RFC 4291).
		{mappedIPv4String(127, 0, 0, 1), true},
		{mappedIPv4String(10, 0, 0, 1), true},

		// Ordinary public names and documentation ranges stay allowed.
		{"example.com", false},
		{"cdn.example.com", false},
		{"files.example.net", false},
		{"203.0.113.9", false},                 // RFC 5737 documentation range
		{"2001:db8::1", false},                 // RFC 3849 documentation range
		{ipv4String(172, 32, 0, 1), false},     // just outside the RFC 1918 range
		{ipv4String(100, 63, 255, 255), false}, // just outside the RFC 6598 range
	}
	for _, tc := range cases {
		if got := isBlockedRedirectHost(tc.host); got != tc.blocked {
			t.Errorf("isBlockedRedirectHost(%q) = %v, want %v", tc.host, got, tc.blocked)
		}
	}
}

// TestFollowRedirectsBlocksUnsafeCrossHost checks a few representative targets end to
// end; the full range matrix lives in TestIsBlockedRedirectHost.
func TestFollowRedirectsBlocksUnsafeCrossHost(t *testing.T) {
	first := redirectPolicyVia(http.MethodGet, "https://cdn.example.com/package.tgz")
	targets := []string{
		"http://" + ipv4String(10, 0, 0, 1) + "/package.tgz",
		"http://" + ipv4String(127, 0, 0, 1) + "/package.tgz",
		"http://" + ipv4String(169, 254, 169, 254) + "/package.tgz",
		"http://sample.internal/package.tgz",
	}
	for _, raw := range targets {
		t.Run(raw, func(t *testing.T) {
			requireRedirectPolicyStopped(t, followRedirects(redirectPolicyRequest(http.MethodGet, raw, nil), first))
		})
	}
}

// TestFollowRedirectsSameHostLocalAllowed pins the loopback test-server shape: the host
// matches the first hop even when the port changes, so a same-host redirect is followed.
func TestFollowRedirectsSameHostLocalAllowed(t *testing.T) {
	cases := []struct {
		name   string
		first  string
		target string
	}{
		{
			"ipv4 loopback port change",
			"http://" + ipv4String(127, 0, 0, 1) + ":1111/package.tgz",
			"http://" + ipv4String(127, 0, 0, 1) + ":2222/package.tgz",
		},
		{
			"reserved name same host",
			"http://sample.internal:8080/package.tgz",
			"http://sample.internal:9090/package.tgz",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			via := redirectPolicyVia(http.MethodGet, tc.first)
			next := redirectPolicyRequest(http.MethodGet, tc.target, map[string]string{
				"Authorization":       "Bearer secret",
				"Cookie":              "session=abc",
				"Proxy-Authorization": "Basic cHJveHk6cHJveHk=",
			})
			if err := followRedirects(next, via); err != nil {
				t.Fatalf("same-host redirect rejected: %v", err)
			}
			// The port changes, so the origin changes and credentials are dropped.
			for _, name := range []string{"Authorization", "Cookie", "Proxy-Authorization"} {
				if got := next.Header.Get(name); got != "" {
					t.Fatalf("%s survived a different-port redirect: %q", name, got)
				}
			}
		})
	}
}

// TestFollowRedirectsAllowsPublicTargets keeps ordinary public and documentation hosts.
func TestFollowRedirectsAllowsPublicTargets(t *testing.T) {
	first := redirectPolicyVia(http.MethodGet, "https://cdn.example.com/package.tgz")
	for _, raw := range []string{
		"https://files.example.net/package.tgz",
		"https://203.0.113.9/package.tgz",
		"https://[2001:db8::1]/package.tgz",
	} {
		if err := followRedirects(redirectPolicyRequest(http.MethodGet, raw, nil), first); err != nil {
			t.Errorf("public target %s rejected: %v", raw, err)
		}
	}
}

func TestFollowRedirectsStopsAfterTenHops(t *testing.T) {
	target := "https://cdn.example.com/package.tgz"
	next := redirectPolicyRequest(http.MethodGet, target, nil)

	nine := make([]*http.Request, 9)
	for i := range nine {
		nine[i] = httptest.NewRequest(http.MethodGet, target, nil)
	}
	if err := followRedirects(next, nine); err != nil {
		t.Fatalf("nine prior hops were rejected: %v", err)
	}

	ten := append(nine, httptest.NewRequest(http.MethodGet, target, nil))
	err := followRedirects(next, ten)
	if err == nil || !strings.Contains(err.Error(), "10 redirects") {
		t.Fatalf("ten hops error = %v, want the redirect ceiling error", err)
	}
}

func TestFollowRedirectsRejectsUnsupportedSchemeAndUserinfo(t *testing.T) {
	first := redirectPolicyVia(http.MethodGet, "https://cdn.example.com/package.tgz")
	for _, raw := range []string{
		"ftp://cdn.example.com/package.tgz",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"gopher://cdn.example.com/_file",
		"https://user:secret@cdn.example.com/package.tgz",
	} {
		t.Run(raw, func(t *testing.T) {
			requireRedirectPolicyStopped(t, followRedirects(redirectPolicyRequest(http.MethodGet, raw, nil), first))
		})
	}
}

func TestFollowRedirectsBlocksHTTPSDowngrade(t *testing.T) {
	cases := []struct {
		name   string
		via    []*http.Request
		target string
		stop   bool
	}{
		{
			name:   "https to http",
			via:    redirectPolicyVia(http.MethodGet, "https://cdn.example.com/package.tgz"),
			target: "http://cdn.example.com/package.tgz",
			stop:   true,
		},
		{
			name:   "uppercase https to http",
			via:    redirectPolicyVia(http.MethodGet, "HTTPS://cdn.example.com/package.tgz"),
			target: "http://cdn.example.com/package.tgz",
			stop:   true,
		},
		{
			name:   "http to https upgrade allowed",
			via:    redirectPolicyVia(http.MethodGet, "http://cdn.example.com/package.tgz"),
			target: "https://cdn.example.com/package.tgz",
		},
		{
			name:   "https to https allowed",
			via:    redirectPolicyVia(http.MethodGet, "https://cdn.example.com/package.tgz"),
			target: "https://cdn.example.com/package.tgz",
		},
		{
			name: "http to https to http blocked",
			via: []*http.Request{
				httptest.NewRequest(http.MethodGet, "http://cdn.example.com/package.tgz", nil),
				httptest.NewRequest(http.MethodGet, "https://cdn.example.com/package.tgz", nil),
			},
			target: "http://cdn.example.com/package.tgz",
			stop:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := followRedirects(redirectPolicyRequest(http.MethodGet, tc.target, nil), tc.via)
			if tc.stop {
				requireRedirectPolicyStopped(t, err)
				return
			}
			if err != nil {
				t.Fatalf("redirect rejected: %v", err)
			}
		})
	}
}

func TestFollowRedirectsRejectsNonReadMethods(t *testing.T) {
	target := "https://cdn.example.com/package.tgz"
	for _, initial := range []string{
		http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
	} {
		for _, nextMethod := range []string{http.MethodGet, initial} {
			name := initial + "-to-" + nextMethod
			t.Run(name, func(t *testing.T) {
				via := redirectPolicyVia(initial, target)
				requireRedirectPolicyStopped(t,
					followRedirects(redirectPolicyRequest(nextMethod, target, nil), via))
			})
		}
	}

	// A 307/308 preserves a write method even when the initial request was GET.
	requireRedirectPolicyStopped(t,
		followRedirects(
			redirectPolicyRequest(http.MethodPost, target, nil),
			redirectPolicyVia(http.MethodGet, target)))

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			via := redirectPolicyVia(method, target)
			next := redirectPolicyRequest(method, "https://cdn.example.com/other.tgz", nil)
			if err := followRedirects(next, via); err != nil {
				t.Fatalf("%s redirect was rejected: %v", method, err)
			}
		})
	}
}

func TestFollowRedirectsStripsSensitiveHeadersAcrossOrigin(t *testing.T) {
	headers := map[string]string{
		"Authorization":       "Bearer secret",
		"Cookie":              "session=abc",
		"Proxy-Authorization": "Basic cHJveHk6cHJveHk=",
	}
	cases := []struct {
		name         string
		first        string
		target       string
		wantStripped bool
	}{
		{"different host", "https://cdn.example.com/a.tgz", "https://files.example.net/a.tgz", true},
		{"sibling subdomain", "https://example.com/a.tgz", "https://cdn.example.com/a.tgz", true},
		{"different scheme", "http://cdn.example.com/a.tgz", "https://cdn.example.com/a.tgz", true},
		{"different port", "https://cdn.example.com/a.tgz", "https://cdn.example.com:8443/a.tgz", true},
		{"same origin path", "https://cdn.example.com/a.tgz", "https://cdn.example.com/b.tgz", false},
		{"default https port", "https://cdn.example.com/a.tgz", "https://cdn.example.com:443/b.tgz", false},
		{"default http port", "http://cdn.example.com/a.tgz", "http://cdn.example.com:80/b.tgz", false},
		{"trailing dot host", "https://cdn.example.com/a.tgz", "https://cdn.example.com./b.tgz", false},
		{"uppercase host", "https://cdn.example.com/a.tgz", "https://CDN.EXAMPLE.COM/b.tgz", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			via := redirectPolicyVia(http.MethodGet, tc.first)
			next := redirectPolicyRequest(http.MethodGet, tc.target, headers)
			if err := followRedirects(next, via); err != nil {
				t.Fatalf("redirect rejected: %v", err)
			}
			for name, want := range headers {
				got := next.Header.Get(name)
				switch {
				case tc.wantStripped && got != "":
					t.Fatalf("%s survived cross-origin redirect: %q", name, got)
				case !tc.wantStripped && got != want:
					t.Fatalf("%s changed on same-origin redirect: got %q want %q", name, got, want)
				}
			}
		})
	}
}

// TestFollowRedirectsStripsHeadersOnReturnToFirstOrigin covers A -> B -> A: the target
// matches the first origin but differs from the immediately previous hop.
func TestFollowRedirectsStripsHeadersOnReturnToFirstOrigin(t *testing.T) {
	firstURL := "https://cdn.example.com/a.tgz"
	otherURL := "https://files.example.net/b.tgz"
	first := httptest.NewRequest(http.MethodGet, firstURL, nil)
	other := httptest.NewRequest(http.MethodGet, otherURL, nil)

	other.Header.Set("Authorization", "Bearer secret")
	other.Header.Set("Cookie", "session=abc")
	if err := followRedirects(other, []*http.Request{first}); err != nil {
		t.Fatal(err)
	}

	back := redirectPolicyRequest(http.MethodGet, firstURL, map[string]string{
		"Authorization":       "Bearer secret",
		"Cookie":              "session=abc",
		"Proxy-Authorization": "Basic cHJveHk6cHJveHk=",
	})
	if err := followRedirects(back, []*http.Request{first, other}); err != nil {
		t.Fatalf("A -> B -> A redirect rejected: %v", err)
	}
	for _, name := range []string{"Authorization", "Cookie", "Proxy-Authorization"} {
		if got := back.Header.Get(name); got != "" {
			t.Fatalf("%s survived an A -> B -> A redirect: %q", name, got)
		}
	}
}

func TestCanonicalRedirectHost(t *testing.T) {
	cases := map[string]string{
		"cdn.example.com":                    "cdn.example.com",
		"CDN.EXAMPLE.COM.":                   "cdn.example.com",
		"  cdn.example.com..  ":              "cdn.example.com",
		"[cdn.example.com]":                  "cdn.example.com",
		ipv4String(127, 0, 0, 1):             ipv4String(127, 0, 0, 1),
		"[" + ipv6String(ipv6Loopback) + "]": ipv6String(ipv6Loopback),
		"localhost.":                         "localhost",
	}
	for input, want := range cases {
		if got := canonicalRedirectHost(input); got != want {
			t.Fatalf("canonicalRedirectHost(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestFollowRedirectsFailsClosedOnMalformedChain(t *testing.T) {
	valid := httptest.NewRequest(http.MethodGet, "https://cdn.example.com/package.tgz", nil)
	tests := []struct {
		name string
		req  *http.Request
		via  []*http.Request
	}{
		{"empty via", valid, nil},
		{"nil first request", valid, []*http.Request{nil}},
		{"nil first url", valid, []*http.Request{{Method: http.MethodGet}}},
		{"nil previous url", valid, []*http.Request{valid, {Method: http.MethodGet}}},
		{"nil request url", &http.Request{Method: http.MethodGet}, []*http.Request{valid}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			requireRedirectPolicyStopped(t, followRedirects(tc.req, tc.via))
		})
	}
}

// TestAuthHTTPRefusesRedirectForRealRequest pins the credential client's no-redirect
// policy for a non-nil request, complementing the shallow-copy and fallback tests.
func TestAuthHTTPRefusesRedirectForRealRequest(t *testing.T) {
	client := (&App{}).authHTTP()
	req := httptest.NewRequest(http.MethodGet, "https://chatgpt.com/backend-api/me", nil)
	if err := client.CheckRedirect(req, []*http.Request{req}); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("authHTTP CheckRedirect = %v, want http.ErrUseLastResponse", err)
	}
}
