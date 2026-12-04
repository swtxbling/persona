package node

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestOrdinaryLiteralDollarBodyBindingRejectsMismatch(t *testing.T) {
	tests := []struct {
		name      string
		command   string
		confirmed string
		different string
		setupFile func(t *testing.T, cwd string) string
	}{
		{
			name:      "single-quoted JSON with dollar price",
			command:   `ex POST /conversations/F1/messages '{"text":"price $100"}'`,
			confirmed: `{"text":"price $100"}`,
			different: `{"text":"completely different body"}`,
		},
		{
			name:      "single-quoted JSON with variable-like tokens",
			command:   `ex POST /conversations/F1/messages '{"text":"literal $MSG ${OTHER} $(not_run)"}'`,
			confirmed: `{"text":"literal $MSG ${OTHER} $(not_run)"}`,
			different: `{"text":"swapped payload"}`,
		},
		{
			name:      "double-quoted JSON with escaped dollar",
			command:   `ex POST /conversations/F1/messages "{\"text\":\"price \$100 and \$MSG\"}"`,
			confirmed: `{"text":"price $100 and $MSG"}`,
			different: `{"text":"swapped payload"}`,
		},
		{
			name:      "double-quoted JSON with escaped backslash then escaped dollar",
			command:   `ex POST /conversations/F1/messages "{\"text\":\"a\\\\\$100\"}"`,
			confirmed: `{"text":"a\\$100"}`,
			different: `{"text":"swapped payload"}`,
		},
		{
			name:      "shellQuote output with single quote, backslash, and literal dollar",
			command:   `ex POST /conversations/F1/messages ` + shellQuote(`{"text":"it's $100 \\ ok"}`),
			confirmed: `{"text":"it's $100 \\ ok"}`,
			different: `{"text":"swapped payload"}`,
		},
		{
			name:      "double-quoted JSON with trailing literal dollar",
			command:   `ex POST /conversations/F1/messages "{\"text\":\"100$\"}"`,
			confirmed: `{"text":"100$"}`,
			different: `{"text":"swapped payload"}`,
		},
		{
			name:      "double-quoted JSON with dollar before space",
			command:   `ex POST /conversations/F1/messages "{\"text\":\"cost $ \"}"`,
			confirmed: `{"text":"cost $ "}`,
			different: `{"text":"swapped payload"}`,
		},
		{
			name:      "separate --data-raw single-quoted literal dollar",
			command:   `ex POST /conversations/F1/messages --data-raw '{"text":"price $100"}'`,
			confirmed: `{"text":"price $100"}`,
			different: `{"text":"swapped payload"}`,
		},
		{
			name:      "inline --data-raw= single-quoted literal dollar",
			command:   `ex POST /conversations/F1/messages --data-raw='{"text":"price $100"}'`,
			confirmed: `{"text":"price $100"}`,
			different: `{"text":"swapped payload"}`,
		},
		{
			name:      "wrapped command with timeout and single-quoted literal dollar",
			command:   `timeout 20 ex POST /conversations/F1/messages '{"text":"price $100"}'`,
			confirmed: `{"text":"price $100"}`,
			different: `{"text":"swapped payload"}`,
		},
		{
			name:      "leading allowed env assignment with single-quoted literal dollar",
			command:   `EXAMPLE_ACCOUNT=2 ex POST /conversations/F1/messages '{"text":"price $100"}'`,
			confirmed: `{"text":"price $100"}`,
			different: `{"text":"swapped payload"}`,
		},
		{
			name:      "pipeline into jq with single-quoted literal dollar",
			command:   `ex POST /conversations/F1/messages '{"text":"price $100"}' | jq .`,
			confirmed: `{"text":"price $100"}`,
			different: `{"text":"swapped payload"}`,
		},
		{
			name:      "redirect containing variable does not mark literal body dynamic",
			command:   `ex POST /conversations/F1/messages '{"text":"price $100"}' > /tmp/$OUT`,
			confirmed: `{"text":"price $100"}`,
			different: `{"text":"swapped payload"}`,
		},
		{
			name:      "bash script wrapper with single-quoted literal dollar",
			command:   `bash .claude/skills/example/scripts/ex.sh POST /conversations/F1/messages '{"text":"price $100"}'`,
			confirmed: `{"text":"price $100"}`,
			different: `{"text":"swapped payload"}`,
		},
		{
			name:      "file body containing literal dollar JSON",
			confirmed: `{"text":"price $100"}`,
			different: `{"text":"swapped payload"}`,
			setupFile: func(t *testing.T, cwd string) string {
				t.Helper()
				p := filepath.Join(cwd, "body.json")
				if err := os.WriteFile(p, []byte(`{"text":"price $100"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				return `ex POST /conversations/F1/messages @` + p
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newSpaceRig(t)
			cwd := t.TempDir()
			base := r.processIn(cwd, "s1")
			cmd := tc.command
			if tc.setupFile != nil {
				cmd = tc.setupFile(t, cwd)
			}
			if d := r.check(cwd, "s1", cmd); d != "allow" {
				t.Fatalf("larkCheck(%q) = %q, want allow", cmd, d)
			}
			p := r.n.gates()
			p.mu.Lock()
			grantCount := len(p.grants)
			bound := grantCount == 1 && p.grants[0].bodyBound
			p.mu.Unlock()
			if grantCount != 1 || !bound {
				t.Fatalf("grants=%d bodyBound=%v, want 1 bound grant", grantCount, bound)
			}

			url := base + "/api/v1/conversations/F1/messages"
			if code, resp := send(t, http.MethodPost, url, tc.different); code != http.StatusForbidden {
				t.Fatalf("different body for literal dollar grant = %d %s, want 403", code, resp)
			}
			if got := r.api.requests(); len(got) != 0 {
				t.Fatalf("mismatched body reached upstream: %+v", got)
			}
			if code, resp := send(t, http.MethodPost, url, tc.confirmed); code != http.StatusOK {
				t.Fatalf("confirmed literal dollar body = %d %s, want 200", code, resp)
			}
			if code, resp := send(t, http.MethodPost, url, tc.confirmed); code != http.StatusForbidden {
				t.Fatalf("replayed literal dollar body = %d %s, want 403", code, resp)
			}
			got := r.api.requests()
			if len(got) != 1 || got[0].Body != tc.confirmed {
				t.Fatalf("upstream requests = %+v, want exact confirmed body once", got)
			}
		})
	}
}

func TestOrdinaryDirectLiteralDollarGrantFailsClosed(t *testing.T) {
	api := newFakeAPI(t)
	n, _ := gateNode(t, api.URL)
	p := n.gates()
	base, release, err := p.open("ex", "s1")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	const confirmed = `{"text":"price $100"}`
	p.grant("ex", "s1", larkCall{Method: http.MethodPost, Path: "/conversations/F1/messages", Body: confirmed}, proto.LarkLetThrough{Kind: proto.LarkThroughCard})

	p.mu.Lock()
	bound := len(p.grants) == 1 && p.grants[0].bodyBound
	p.mu.Unlock()
	if !bound {
		t.Fatal("direct literal dollar grant had bodyBound=false, want true")
	}
	url := base + "/api/v1/conversations/F1/messages"
	if code, resp := send(t, http.MethodPost, url, `{"text":"other"}`); code != http.StatusForbidden {
		t.Fatalf("mismatched body = %d %s, want 403", code, resp)
	}
	if code, resp := send(t, http.MethodPost, url, confirmed); code != http.StatusOK {
		t.Fatalf("confirmed body = %d %s, want 200", code, resp)
	}
}

func TestOrdinaryRealShellExpansionBodyStaysUnbound(t *testing.T) {
	tests := []struct {
		name     string
		command  string
		expanded string
	}{
		{
			name:     "double-quoted scalar variable",
			command:  `ex POST /conversations/F2/messages "{\"text\":\"$MSG\"}"`,
			expanded: `{"text":"what the shell expanded"}`,
		},
		{
			name:     "double-quoted scalar variable after assignment",
			command:  `MSG=hello; ex POST /conversations/F2/messages "{\"text\":\"$MSG\"}"`,
			expanded: `{"text":"hello"}`,
		},
		{
			name:     "double-quoted escaped backslash followed by real variable expansion",
			command:  `ex POST /conversations/F2/messages "{\"text\":\"\\\\$MSG\"}"`,
			expanded: `{"text":"\\expanded"}`,
		},
		{
			name:     "double-quoted braced scalar variable",
			command:  `ex POST /conversations/F2/messages "{\"text\":\"${MSG}\"}"`,
			expanded: `{"text":"braced value"}`,
		},
		{
			name:     "double-quoted positional parameter $100",
			command:  `ex POST /conversations/F2/messages "{\"text\":\"price $100\"}"`,
			expanded: `{"text":"price 00"}`,
		},
		{
			name:     "mixed single and double quoted variable expansion",
			command:  `ex POST /conversations/F2/messages '{"text":"'"$MSG"'"}'`,
			expanded: `{"text":"spliced expansion"}`,
		},
		{
			name:     "bash script wrapper with double-quoted variable",
			command:  `bash .claude/skills/example/scripts/ex.sh POST /conversations/F2/messages "{\"text\":\"$MSG\"}"`,
			expanded: `{"text":"script wrapper expansion"}`,
		},
		{
			name:     "separate --data-raw with double-quoted variable",
			command:  `ex POST /conversations/F2/messages --data-raw "{\"text\":\"$MSG\"}"`,
			expanded: `{"text":"from flag"}`,
		},
		{
			name:     "inline --data-raw= with double-quoted variable",
			command:  `ex POST /conversations/F2/messages --data-raw="{\"text\":\"$MSG\"}"`,
			expanded: `{"text":"from inline flag"}`,
		},
		{
			name:     "wrapped command with timeout and double-quoted variable",
			command:  `timeout 20 ex POST /conversations/F2/messages "{\"text\":\"$MSG\"}"`,
			expanded: `{"text":"wrapped expansion"}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newSpaceRig(t)
			cwd := t.TempDir()
			base := r.processIn(cwd, "s1")
			if d := r.check(cwd, "s1", tc.command); d != "allow" {
				t.Fatalf("larkCheck(%q) = %q, want allow", tc.command, d)
			}
			p := r.n.gates()
			p.mu.Lock()
			grantCount := len(p.grants)
			bound := grantCount == 1 && p.grants[0].bodyBound
			p.mu.Unlock()
			if grantCount != 1 || bound {
				t.Fatalf("grants=%d bodyBound=%v, want 1 unbound grant for real shell expansion", grantCount, bound)
			}

			url := base + "/api/v1/conversations/F2/messages"
			if code, resp := send(t, http.MethodPost, url, tc.expanded); code != http.StatusOK {
				t.Fatalf("shell-expanded body = %d %s, want 200", code, resp)
			}
			if code, resp := send(t, http.MethodPost, url, tc.expanded); code != http.StatusForbidden {
				t.Fatalf("replayed shell-expanded body = %d %s, want 403", code, resp)
			}
			got := r.api.requests()
			if len(got) != 1 || got[0].Body != tc.expanded {
				t.Fatalf("upstream requests = %+v, want expanded body once", got)
			}
		})
	}
}

func TestOrdinaryLargeIntegerAndJSONEquivalenceBodyBinding(t *testing.T) {
	tests := []struct {
		name      string
		confirmed string
		sent      string
		match     bool
	}{
		{
			name:      "distinct integers above 2^53 rejected (9007199254740992 vs 9007199254740993)",
			confirmed: `{"id":9007199254740992}`,
			sent:      `{"id":9007199254740993}`,
			match:     false,
		},
		{
			name:      "exact integer above 2^53 accepted",
			confirmed: `{"id":9007199254740992}`,
			sent:      `{"id":9007199254740992}`,
			match:     true,
		},
		{
			name:      "negative large integers above -2^53 rejected",
			confirmed: `{"id":-9007199254740992}`,
			sent:      `{"id":-9007199254740993}`,
			match:     false,
		},
		{
			name:      "int64 max adjacent integers rejected",
			confirmed: `{"id":9223372036854775807}`,
			sent:      `{"id":9223372036854775806}`,
			match:     false,
		},
		{
			name:      "beyond uint64 adjacent integers rejected",
			confirmed: `{"id":123456789012345678901234567890}`,
			sent:      `{"id":123456789012345678901234567891}`,
			match:     false,
		},
		{
			name:      "1 matches 1.0",
			confirmed: `{"n":1}`,
			sent:      `{"n":1.0}`,
			match:     true,
		},
		{
			name:      "100 matches 1e2",
			confirmed: `{"n":100}`,
			sent:      `{"n":1e2}`,
			match:     true,
		},
		{
			name:      "0 matches -0.0",
			confirmed: `{"n":0}`,
			sent:      `{"n":-0.0}`,
			match:     true,
		},
		{
			name:      "0.5 matches 5e-1",
			confirmed: `{"n":0.5}`,
			sent:      `{"n":5e-1}`,
			match:     true,
		},
		{
			name:      "large integer matches exact scientific form",
			confirmed: `{"id":9007199254740992}`,
			sent:      `{"id":9.007199254740992e15}`,
			match:     true,
		},
		{
			name:      "large integer rejects off-by-one scientific form",
			confirmed: `{"id":9007199254740992}`,
			sent:      `{"id":9.007199254740993e15}`,
			match:     false,
		},
		{
			name:      "nested objects and arrays distinguish large integers",
			confirmed: `{"meta":{"targets":[{"id":9007199254740992},{"id":1}]},"flags":[true,null]}`,
			sent:      `{"meta":{"targets":[{"id":9007199254740993},{"id":1}]},"flags":[true,null]}`,
			match:     false,
		},
		{
			name:      "nested objects and arrays normalize key order, whitespace, and numeric form",
			confirmed: `{"meta":{"a":1,"targets":[{"id":9007199254740992},{"id":1}]},"flags":[true,null]}`,
			sent:      `{ "flags" : [ true , null ] , "meta" : { "targets" : [ { "id" : 9007199254740992.0 } , { "id" : 1.0 } ] , "a" : 1e0 } }`,
			match:     true,
		},
		{
			name:      "array element order remains significant",
			confirmed: `{"ids":[9007199254740992,1]}`,
			sent:      `{"ids":[1,9007199254740992]}`,
			match:     false,
		},
		{
			name:      "number does not match string",
			confirmed: `{"n":1}`,
			sent:      `{"n":"1"}`,
			match:     false,
		},
		{
			name:      "null field does not match different null key",
			confirmed: `{"a":null}`,
			sent:      `{"b":null}`,
			match:     false,
		},
		{
			name:      "null field does not match empty object",
			confirmed: `{"a":null}`,
			sent:      `{}`,
			match:     false,
		},
		{
			name:      "float64-overflowing numbers stay distinct",
			confirmed: `{"n":1e309}`,
			sent:      `{"n":1e310}`,
			match:     false,
		},
		{
			name:      "huge exponent rejects different exponent safely",
			confirmed: `{"n":1e999999999}`,
			sent:      `{"n":1e999999998}`,
			match:     false,
		},
		{
			name:      "huge exponent matches mathematically equivalent form safely",
			confirmed: `{"n":1e999999999}`,
			sent:      `{"n":10e999999998}`,
			match:     true,
		},
		{
			name:      "trailing closing delimiter rejected",
			confirmed: `{"id":9007199254740992}`,
			sent:      `{"id":9007199254740992}}`,
			match:     false,
		},
		{
			name:      "trailing second JSON object rejected",
			confirmed: `{"id":9007199254740992}`,
			sent:      `{"id":9007199254740992} {"extra":1}`,
			match:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newSpaceRig(t)
			cwd := t.TempDir()
			base := r.processIn(cwd, "s1")
			cmd := `ex POST /conversations/F1/messages '` + tc.confirmed + `'`
			if d := r.check(cwd, "s1", cmd); d != "allow" {
				t.Fatalf("larkCheck = %q, want allow", d)
			}
			url := base + "/api/v1/conversations/F1/messages"
			code, resp := send(t, http.MethodPost, url, tc.sent)
			if tc.match {
				if code != http.StatusOK {
					t.Fatalf("equivalent body = %d %s, want 200", code, resp)
				}
				if replay, _ := send(t, http.MethodPost, url, tc.confirmed); replay != http.StatusForbidden {
					t.Fatalf("replayed body = %d, want 403", replay)
				}
				if got := r.api.requests(); len(got) != 1 || got[0].Body != tc.sent {
					t.Fatalf("upstream requests = %+v, want sent body once", got)
				}
				return
			}
			if code != http.StatusForbidden {
				t.Fatalf("mismatched body = %d %s, want 403", code, resp)
			}
			if got := r.api.requests(); len(got) != 0 {
				t.Fatalf("mismatched body reached upstream: %+v", got)
			}
			// Grant must survive rejected attempts and still work once for the confirmed body.
			if code, resp = send(t, http.MethodPost, url, tc.confirmed); code != http.StatusOK {
				t.Fatalf("confirmed body after mismatch = %d %s, want 200", code, resp)
			}
			if got := r.api.requests(); len(got) != 1 || got[0].Body != tc.confirmed {
				t.Fatalf("upstream requests = %+v, want confirmed body once", got)
			}
		})
	}
}

func TestOrdinaryBodyBindingConcurrentRace(t *testing.T) {
	r := newSpaceRig(t)
	cwd := t.TempDir()
	base := r.processIn(cwd, "s1")

	const confirmedDollar = `{"text":"price $100","id":9007199254740992}`
	if d := r.check(cwd, "s1", `ex POST /conversations/F1/messages '`+confirmedDollar+`'`); d != "allow" {
		t.Fatalf("larkCheck = %q, want allow", d)
	}

	url := base + "/api/v1/conversations/F1/messages"
	bodies := []string{
		`{"text":"swapped","id":9007199254740992}`,
		`{"text":"price $100","id":9007199254740993}`,
		`{"text":"price $200","id":9007199254740992}`,
		confirmedDollar,
		confirmedDollar,
		confirmedDollar,
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	var okCount atomic.Int32
	var badAllowed atomic.Int32
	for i, body := range bodies {
		wg.Add(1)
		go func(idx int, payload string) {
			defer wg.Done()
			<-start
			code, _ := send(t, http.MethodPost, url, payload)
			if code == http.StatusOK {
				okCount.Add(1)
				if payload != confirmedDollar {
					badAllowed.Add(1)
				}
			} else if code != http.StatusForbidden {
				t.Errorf("worker %d got unexpected HTTP %d", idx, code)
			}
		}(i, body)
	}
	close(start)
	wg.Wait()

	if badAllowed.Load() != 0 {
		t.Fatalf("%d mismatched concurrent requests were accepted", badAllowed.Load())
	}
	if okCount.Load() != 1 {
		t.Fatalf("accepted %d concurrent requests, want exactly 1", okCount.Load())
	}
	got := r.api.requests()
	if len(got) != 1 || got[0].Body != confirmedDollar {
		t.Fatalf("upstream requests = %+v, want exact confirmed body once", got)
	}
}

func TestCanonicalJSONNumberEdges(t *testing.T) {
	equalPairs := [][2]string{
		{"0", "-0"},
		{"0", "0.0"},
		{"-0.0", "0e999999999999999999999"},
		{"1", "1.0"},
		{"1", "1e0"},
		{"1", "0.1e1"},
		{"1", "10e-1"},
		{"100", "1e2"},
		{"100", "10.0e1"},
		{"-1.50", "-15e-1"},
		{"9007199254740992", "9007199254740992.0"},
		{"9007199254740992", "9.007199254740992e15"},
		{"1e99999999999999999999", "10e99999999999999999998"},
	}
	for _, pair := range equalPairs {
		if !gateJSONNumberEqual(json.Number(pair[0]), json.Number(pair[1])) {
			t.Errorf("gateJSONNumberEqual(%q, %q) = false, want true", pair[0], pair[1])
		}
	}
	distinctPairs := [][2]string{
		{"9007199254740992", "9007199254740993"},
		{"-9007199254740992", "-9007199254740993"},
		{"1", "-1"},
		{"1.5", "15"},
		{"1.5", "0.15"},
		{"1e309", "1e310"},
		{"1e99999999999999999999", "1e99999999999999999998"},
	}
	for _, pair := range distinctPairs {
		if gateJSONNumberEqual(json.Number(pair[0]), json.Number(pair[1])) {
			t.Errorf("gateJSONNumberEqual(%q, %q) = true, want false", pair[0], pair[1])
		}
	}
	for _, bad := range []string{"", "-", "01", "1.", ".1", "1e", "1e+", "1.2.3", "1e2e3", "+1", "NaN"} {
		if got, ok := canonicalJSONNumber(bad); ok {
			t.Errorf("canonicalJSONNumber(%q) = (%q, true), want false", bad, got)
		}
	}
	// Verify valid direct call through fmt doesn't trigger unused-import issues.
	if got, ok := canonicalJSONNumber(fmt.Sprintf("%d", int64(9007199254740993))); !ok || got != "9007199254740993e15" {
		t.Fatalf("canonicalJSONNumber(9007199254740993) = (%q, %v)", got, ok)
	}
}

func TestGateCallArgExpansionsMetadata(t *testing.T) {
	tests := []struct {
		name    string
		cmd     string
		callN   int
		gateN   int
		wantDyn []bool
	}{
		{
			name:    "single-quoted dollar is static",
			cmd:     `ex POST /notes/N1 '{"text":"$100"}'`,
			callN:   4,
			gateN:   3,
			wantDyn: []bool{false, false, false},
		},
		{
			name:    "double-quoted variable is dynamic",
			cmd:     `ex POST /notes/N1 "{\"text\":\"$MSG\"}"`,
			callN:   4,
			gateN:   3,
			wantDyn: []bool{false, false, true},
		},
		{
			name:    "double-quoted arithmetic is dynamic",
			cmd:     `ex POST /notes/N1 "{\"n\":$((1+2))}"`,
			callN:   4,
			gateN:   3,
			wantDyn: []bool{false, false, true},
		},
		{
			name:    "unaligned arg count fails closed to nil",
			cmd:     `ex POST /notes/N1 "{\"text\":\"$MSG\"}"`,
			callN:   99,
			gateN:   3,
			wantDyn: nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := gateCallArgExpansions(tc.cmd, tc.callN, tc.gateN)
			if len(got) != len(tc.wantDyn) {
				t.Fatalf("gateCallArgExpansions = %v, want %v", got, tc.wantDyn)
			}
			for i := range got {
				if got[i] != tc.wantDyn[i] {
					t.Fatalf("gateCallArgExpansions[%d] = %v, want %v (full: %v)", i, got[i], tc.wantDyn[i], got)
				}
			}
		})
	}
}

func TestGateProxyOversizedExponentRejected(t *testing.T) {
	maxExp := strings.Repeat("9", gateJSONExpDigitsMax)
	maxExpMinus1 := strings.Repeat("9", gateJSONExpDigitsMax-1) + "8"
	overExp := strings.Repeat("9", gateJSONExpDigitsMax+1)
	overExpMinus1 := strings.Repeat("9", gateJSONExpDigitsMax) + "8"
	hugeExp := strings.Repeat("9", 100_000)

	// Exactly gateJSONExpDigitsMax significant exponent digits stay canonicalizable.
	if got, ok := canonicalJSONNumber("1e" + maxExp); !ok || got != "1e"+maxExp {
		t.Fatalf("canonicalJSONNumber(1e<%d digits>) = (%q, %v), want ok", gateJSONExpDigitsMax, got, ok)
	}
	if !gateJSONNumberEqual(json.Number("1e"+maxExp), json.Number("10e"+maxExpMinus1)) {
		t.Fatalf("expected 1e<%d digits> == 10e<%d digits - 1>", gateJSONExpDigitsMax, gateJSONExpDigitsMax)
	}
	if gateJSONNumberEqual(json.Number("1e"+maxExp), json.Number("1e"+maxExpMinus1)) {
		t.Fatalf("expected 1e<%d digits> != 1e<%d digits - 1>", gateJSONExpDigitsMax, gateJSONExpDigitsMax)
	}
	if !gateJSONNumberEqual(json.Number("1e-"+maxExp), json.Number("0.1e-"+maxExpMinus1)) {
		t.Fatalf("expected 1e-<%d digits> == 0.1e-<%d digits - 1>", gateJSONExpDigitsMax, gateJSONExpDigitsMax)
	}
	if !gateJSONNumberEqual(json.Number("1e"+strings.Repeat("0", 128)+maxExp), json.Number("1e"+maxExp)) {
		t.Fatalf("leading zeros before %d exponent digits should still canonicalize", gateJSONExpDigitsMax)
	}

	// Zero mantissa short-circuits before exponent parsing regardless of exponent length.
	if got, ok := canonicalJSONNumber("0e" + hugeExp); !ok || got != "0" {
		t.Fatalf("canonicalJSONNumber(0e<100k digits>) = (%q, %v), want (\"0\", true)", got, ok)
	}

	// Exceeding gateJSONExpDigitsMax significant exponent digits fails closed.
	for _, num := range []string{
		"1e" + overExp,
		"1e+" + overExp,
		"1e-" + overExp,
		"1e" + strings.Repeat("0", 128) + overExp,
		"1e" + hugeExp,
		"1e-" + hugeExp,
	} {
		if got, ok := canonicalJSONNumber(num); ok {
			t.Errorf("canonicalJSONNumber(%d-char number) = (%q, true), want false", len(num), got)
		}
	}
	if gateJSONNumberEqual(json.Number("1e"+overExp), json.Number("10e"+overExpMinus1)) {
		t.Fatal("oversized exponent canonicalization should fail closed, not compare equal")
	}
	if gateJSONNumberEqual(json.Number("1"), json.Number("1e"+hugeExp)) {
		t.Fatal("normal number should not equal oversized exponent")
	}

	// End-to-end gateProxy check: oversized exponent sent against a normal bound grant is rejected (403)
	// without consuming the grant.
	t.Run("proxy rejects oversized exponent against normal grant", func(t *testing.T) {
		r := newSpaceRig(t)
		cwd := t.TempDir()
		base := r.processIn(cwd, "s1")
		const confirmed = `{"n":1}`
		if d := r.check(cwd, "s1", `ex POST /conversations/F1/messages '`+confirmed+`'`); d != "allow" {
			t.Fatalf("larkCheck = %q, want allow", d)
		}
		url := base + "/api/v1/conversations/F1/messages"
		for _, payload := range []string{
			`{"n":1e` + overExp + `}`,
			`{"n":1e` + hugeExp + `}`,
		} {
			if code, resp := send(t, http.MethodPost, url, payload); code != http.StatusForbidden {
				t.Fatalf("oversized exponent payload (%d bytes) = %d %s, want 403", len(payload), code, resp)
			}
		}
		if got := r.api.requests(); len(got) != 0 {
			t.Fatalf("oversized exponent reached upstream: %+v", got)
		}
		if code, resp := send(t, http.MethodPost, url, confirmed); code != http.StatusOK {
			t.Fatalf("confirmed body after oversized exponent rejections = %d %s, want 200", code, resp)
		}
	})

	// End-to-end gateProxy check: a confirmed body containing an oversized exponent remains strictly bound
	// (fail-closed) and rejects rewritten or distinct payloads while still accepting the exact literal.
	t.Run("proxy keeps oversized exponent grant bound fail-closed", func(t *testing.T) {
		r := newSpaceRig(t)
		cwd := t.TempDir()
		base := r.processIn(cwd, "s1")
		confirmed := `{"n":1e` + overExp + `}`
		if d := r.check(cwd, "s1", `ex POST /conversations/F1/messages '`+confirmed+`'`); d != "allow" {
			t.Fatalf("larkCheck = %q, want allow", d)
		}
		p := r.n.gates()
		p.mu.Lock()
		bound := len(p.grants) == 1 && p.grants[0].bodyBound
		p.mu.Unlock()
		if !bound {
			t.Fatal("oversized exponent grant had bodyBound=false, want true")
		}
		url := base + "/api/v1/conversations/F1/messages"
		for _, payload := range []string{
			`{"n":10e` + overExpMinus1 + `}`,
			`{"n":2}`,
		} {
			if code, resp := send(t, http.MethodPost, url, payload); code != http.StatusForbidden {
				t.Fatalf("mismatched/rewritten oversized exponent payload = %d %s, want 403", code, resp)
			}
		}
		if code, resp := send(t, http.MethodPost, url, confirmed); code != http.StatusOK {
			t.Fatalf("exact confirmed literal oversized exponent = %d %s, want 200", code, resp)
		}
	})
}
