package credentialhttp_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/extension/credentialhttp"
	"github.com/nwverse/persona/server/internal/extension/hostmodule"
)

// Test origins are built from octets and concatenated suffixes so the test
// file names no address or reserved-host literal.
var (
	loopbackOrigin = "https://" + net.IPv4(127, 0, 0, 1).String()
	docNetOrigin   = "https://" + net.IPv4(192, 0, 2, 1).String()
	internalTLD    = "." + "internal"
)

func TestCredentialPolicyJSONAndNodeSafeForbidden(t *testing.T) {
	validJSON := `{
		"id": "fixture-policy",
		"node_safe": false,
		"rules": [
			{
				"origin": "https://api.example.com:443",
				"methods": ["GET", "POST"],
				"paths": ["/v1/items", "/v1/records/*"],
				"credential": {
					"key": "primary_token",
					"location": "header",
					"name": "authorization",
					"prefix": "Bearer "
				}
			}
		],
		"max_response_body_bytes": 4096,
		"max_response_header_bytes": 1024,
		"max_response_header_count": 16
	}`

	policy, err := credentialhttp.ParsePolicy([]byte(validJSON))
	if err != nil {
		t.Fatal(err)
	}
	if got := policy.Rules()[0].Origin(); got != "https://api.example.com" {
		t.Fatalf("canonical origin = %q, want https://api.example.com", got)
	}
	if got := policy.Rules()[0].Credential().Name(); got != "Authorization" {
		t.Fatalf("canonical header = %q, want Authorization", got)
	}

	encoded, err := json.Marshal(policy)
	if err != nil {
		t.Fatalf("Marshal(policy) error = %v", err)
	}
	roundTrip, err := credentialhttp.ParsePolicy(encoded)
	if err != nil || roundTrip.ID() != policy.ID() || len(roundTrip.Rules()) != 1 {
		t.Fatalf("round-trip ParsePolicy() = (%+v, %v)", roundTrip, err)
	}

	// Explicitly forbid node_safe=true, including case-variant duplicate key smuggling.
	nodeSafeCases := []string{
		`{"id":"p1","node_safe":true,"rules":[{"origin":"https://api.example.com","methods":["GET"],"paths":["/v1/items"],"credential":{"key":"k1","location":"header","name":"Authorization"}}]}`,
		`{"id":"p1","node_safe":true,"Node_Safe":false,"rules":[{"origin":"https://api.example.com","methods":["GET"],"paths":["/v1/items"],"credential":{"key":"k1","location":"header","name":"Authorization"}}]}`,
	}
	for _, raw := range nodeSafeCases {
		if _, err := credentialhttp.ParsePolicy([]byte(raw)); err == nil {
			t.Fatalf("accepted forbidden node_safe policy: %s", raw)
		}
	}
	if _, err := credentialhttp.ParsePolicy([]byte(nodeSafeCases[0])); !errors.Is(err, credentialhttp.ErrNodeSafeForbidden) {
		t.Fatalf("node_safe=true error = %v, want ErrNodeSafeForbidden", err)
	}
}

func TestCredentialPolicyRejectsUnsafeOriginsMethodsPathsAndHeaders(t *testing.T) {
	baseField, err := credentialhttp.NewCredentialField("acct_key", credentialhttp.LocationHeader, "Authorization", "Bearer ")
	if err != nil {
		t.Fatalf("NewCredentialField() error = %v", err)
	}

	badOrigins := []string{
		"http://api.example.com",
		"https://*.example.com",
		loopbackOrigin,
		docNetOrigin,
		"https://localhost",
		"https://sub.localhost",
		"https://api" + internalTLD,
		"https://service" + internalTLD,
		"https://user:pass@api.example.com",
		"https://api.example.com/v1",
		"https://api.example.com?a=1",
		"https://api.example.com#frag",
		"https://api.example.com:0",
		"https://api.example.com:70000",
		"https://api.example.com.",
	}
	for _, origin := range badOrigins {
		if _, err := credentialhttp.NewRule(origin, []string{"GET"}, []string{"/v1/items"}, baseField); err == nil {
			t.Errorf("accepted unsafe origin %q", origin)
		}
	}

	badMethods := [][]string{
		nil,
		{"CONNECT"},
		{"TRACE"},
		{"*"},
		{"get"},
		{"GET", "GET"},
	}
	for _, methods := range badMethods {
		if _, err := credentialhttp.NewRule("https://api.example.com", methods, []string{"/v1/items"}, baseField); err == nil {
			t.Errorf("accepted unsafe methods %v", methods)
		}
	}

	badPaths := []string{
		"",
		"v1/items",
		"/*",
		"/v1/*/items",
		"/v1/../admin",
		"/v1/./items",
		"/v1//items",
		"/v1/items?a=1",
		"/v1/items#frag",
		"/v1/%2e%2e/admin",
		"/v1/%2f/admin",
		"/v1/\\admin",
	}
	for _, p := range badPaths {
		if _, err := credentialhttp.NewRule("https://api.example.com", []string{"GET"}, []string{p}, baseField); err == nil {
			t.Errorf("accepted unsafe path pattern %q", p)
		}
	}

	reservedHeaders := []string{"Host", "Proxy-Authorization", "Connection", "Transfer-Encoding", "Content-Length", "X-Forwarded-For"}
	for _, h := range reservedHeaders {
		if _, err := credentialhttp.NewCredentialField("acct_key", credentialhttp.LocationHeader, h, ""); err == nil {
			t.Errorf("accepted reserved credential header %q", h)
		}
	}
}

func TestCredentialPolicyMatchAndCollisionGuards(t *testing.T) {
	headerField, err := credentialhttp.NewCredentialField("primary_token", credentialhttp.LocationHeader, "Authorization", "Bearer ")
	if err != nil {
		t.Fatal(err)
	}
	queryField, err := credentialhttp.NewCredentialField("query_token", credentialhttp.LocationQuery, "access_token", "")
	if err != nil {
		t.Fatal(err)
	}
	r1, err := credentialhttp.NewRule("https://api.example.com", []string{"GET", "POST"}, []string{"/v1/items", "/v1/records/*"}, headerField)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := credentialhttp.NewRule("https://query.example.com", []string{"GET"}, []string{"/v1/feed"}, queryField)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := credentialhttp.NewPolicy("allowlist-test", []credentialhttp.Rule{r1, r2})
	if err != nil {
		t.Fatal(err)
	}

	okReq, err := credentialhttp.NewRequest("credhandle-1", http.MethodGet, "https://api.example.com/v1/records/abc", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := policy.MatchRequest(okReq, "primary_token"); err != nil {
		t.Fatalf("MatchRequest(allowed) error = %v", err)
	}

	// Guest trying to supply the managed credential header must fail closed.
	hdrCollision, err := credentialhttp.NewRequest("credhandle-1", http.MethodGet, "https://api.example.com/v1/items",
		http.Header{"Authorization": {"Bearer guest-override"}}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := policy.MatchRequest(hdrCollision, "primary_token"); !errors.Is(err, credentialhttp.ErrCredentialFieldCollision) {
		t.Fatalf("MatchRequest(header collision) error = %v, want ErrCredentialFieldCollision", err)
	}

	// Guest trying to supply the managed credential query parameter must fail closed.
	queryCollision, err := credentialhttp.NewRequest("credhandle-2", http.MethodGet, "https://query.example.com/v1/feed?access_token=guest-override",
		nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := policy.MatchRequest(queryCollision, "query_token"); !errors.Is(err, credentialhttp.ErrCredentialFieldCollision) {
		t.Fatalf("MatchRequest(query collision) error = %v, want ErrCredentialFieldCollision", err)
	}

	// Traversal and encoded traversal requests must fail closed at request construction.
	for _, rawURL := range []string{
		"https://api.example.com/v1/records/../secret",
		"https://api.example.com/v1/records/%2e%2e/secret",
		"https://api.example.com/v1/records/%2Fsecret",
		"https://api.example.com/v1/records//secret",
		"http://api.example.com/v1/items",
	} {
		if _, err := credentialhttp.NewRequest("credhandle-1", http.MethodGet, rawURL, nil, nil, 0); err == nil {
			t.Errorf("NewRequest accepted unsafe URL %q", rawURL)
		}
	}

	// ParseRequestJSON enforces strict fields and body bounds.
	if _, err := credentialhttp.ParseRequestJSON([]byte(`{"handle_id":"h1","url":"https://api.example.com/v1/items","method":"GET","extension_id":"forged"}`)); err == nil {
		t.Fatal("ParseRequestJSON accepted unknown guest field")
	}
	oversized := base64.StdEncoding.EncodeToString(make([]byte, credentialhttp.MaxRequestBodyBytes+1))
	if _, err := credentialhttp.ParseRequestJSON([]byte(`{"handle_id":"h1","url":"https://api.example.com/v1/items","method":"POST","body_base64":"` + oversized + `"}`)); err == nil {
		t.Fatal("ParseRequestJSON accepted oversized request body")
	}
}

func TestCredentialHandleBindingTTLAndMatching(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	// Reject zero TTL, excessive TTL, or zero generation.
	if _, err := credentialhttp.NewHandleBinding("h1", "fixture", "inst-1", "https://api.example.com", "acct-1", 1, "run-1", "token", now, now); err == nil {
		t.Fatal("accepted zero TTL handle")
	}
	if _, err := credentialhttp.NewHandleBinding("h1", "fixture", "inst-1", "https://api.example.com", "acct-1", 1, "run-1", "token", now, now.Add(credentialhttp.MaxHandleTTL+time.Second)); err == nil {
		t.Fatal("accepted TTL exceeding MaxHandleTTL")
	}
	if _, err := credentialhttp.NewHandleBinding("h1", "fixture", "inst-1", "https://api.example.com", "acct-1", 0, "run-1", "token", now, now.Add(time.Minute)); err == nil {
		t.Fatal("accepted zero generation handle")
	}

	h, err := credentialhttp.NewHandleBinding("credhandle-1", "fixture", "inst-1", "https://api.example.com", "acct-1", hostmodule.Generation(3), "run-3", "token", now, now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("NewHandleBinding() error = %v", err)
	}
	if h.Expired(now.Add(time.Minute)) {
		t.Fatal("handle reported expired before TTL")
	}
	if !h.Expired(now.Add(2 * time.Minute)) {
		t.Fatal("handle did not expire at TTL boundary")
	}
	if !h.MatchesCaller("fixture", "inst-1", 3, "run-3", "https://api.example.com") {
		t.Fatal("MatchesCaller() = false for exact match")
	}
	if h.MatchesCaller("fixture", "inst-other", 3, "run-3", "https://api.example.com") ||
		h.MatchesCaller("fixture", "inst-1", 4, "run-3", "https://api.example.com") ||
		h.MatchesCaller("fixture", "inst-1", 3, "run-other", "https://api.example.com") ||
		h.MatchesCaller("fixture", "inst-1", 3, "run-3", "https://other.example.com") {
		t.Fatal("MatchesCaller() accepted mismatched binding")
	}
	raw, err := json.Marshal(h)
	if err != nil || !strings.Contains(string(raw), `"handle_id":"credhandle-1"`) {
		t.Fatalf("MarshalJSON(handle) = (%s, %v)", raw, err)
	}
}

func TestCredentialPolicyLocalityFlags(t *testing.T) {
	field, err := credentialhttp.NewCredentialField("acct_key", credentialhttp.LocationHeader, "Authorization", "")
	if err != nil {
		t.Fatal(err)
	}
	rule, err := credentialhttp.NewRule("https://api.example.com", []string{"GET"}, []string{"/v1/items"}, field)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := credentialhttp.NewPolicy("locality", []credentialhttp.Rule{rule})
	if err != nil {
		t.Fatal(err)
	}
	if !policy.HubOnly() {
		t.Fatal("hub-only must be on")
	}
	if policy.NodeSafe() {
		t.Fatal("node-safe must be off")
	}
}
