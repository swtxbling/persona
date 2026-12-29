package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/dispatch-policy/policy"
	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/exttest"
	"github.com/nwverse/persona/sdk/go/wire"
)

func callEnvelopeRaw(raw string) (policy.Response, error) {
	out, err := decideTool{}.call(context.Background(), json.RawMessage(raw))
	if err != nil {
		return policy.Response{}, err
	}
	result, ok := out.(wire.MCPToolCallResult)
	if !ok {
		return policy.Response{}, fmt.Errorf("result type %T", out)
	}
	var resp policy.Response
	if err := json.Unmarshal([]byte(result.Text), &resp); err != nil {
		return policy.Response{}, fmt.Errorf("decode %q: %w", result.Text, err)
	}
	return resp, nil
}

func mustCallEnvelope(t *testing.T, raw string) policy.Response {
	t.Helper()
	resp, err := callEnvelopeRaw(raw)
	if err != nil {
		t.Fatalf("envelope call returned error: %v", err)
	}
	return resp
}

func nestedJSONArrays(depth int) string {
	return strings.Repeat("[", depth) + strings.Repeat("]", depth)
}

// TestProtocolByteSizeBoundaries pins the inclusive request and envelope size
// limits: a payload at the exact limit is processed, one byte over fails
// closed to a bad-request keep.
func TestProtocolByteSizeBoundaries(t *testing.T) {
	t.Run("args at exact limit routes", func(t *testing.T) {
		prefix := `{"schema_version":1,"action_key":"ak-args-limit","revision":"r-args","policy_version":"p-args","phase":"initial","task_type":"architecture","signal":"none","allowed_routes":["neon_xhigh"],"pad":"`
		suffix := `"}`
		padLen := maxRequestBytes - len(prefix) - len(suffix)
		if padLen <= 0 {
			t.Fatalf("args prefix too long: %d", len(prefix)+len(suffix))
		}
		args := prefix + strings.Repeat("a", padLen) + suffix
		if len(args) != maxRequestBytes {
			t.Fatalf("args length = %d, want %d", len(args), maxRequestBytes)
		}
		env := `{"contribution":"` + ToolName + `","args":` + args + `}`
		if len(env) > maxEnvelopeBytes {
			t.Fatalf("envelope length %d exceeds cap %d", len(env), maxEnvelopeBytes)
		}
		resp := mustCallEnvelope(t, env)
		if resp.Action != policy.ActionRoute || resp.Route != policy.RouteNeonXHigh || resp.ActionKey != "ak-args-limit" {
			t.Fatalf("args at limit = %+v, want route neon_xhigh", resp)
		}

		over := prefix + strings.Repeat("a", padLen+1) + suffix
		if len(over) != maxRequestBytes+1 {
			t.Fatalf("over args length = %d, want %d", len(over), maxRequestBytes+1)
		}
		respOver := mustCallEnvelope(t, `{"contribution":"`+ToolName+`","args":`+over+`}`)
		if respOver.Action != policy.ActionKeep || respOver.Route != "" || respOver.Reason != policy.ReasonBadRequestFallback {
			t.Fatalf("args over limit = %+v, want bad_request keep", respOver)
		}
	})

	t.Run("outer envelope at exact limit routes", func(t *testing.T) {
		inner := `{"schema_version":1,"action_key":"ak-env-limit","revision":"r-env","policy_version":"p-env","phase":"initial","task_type":"architecture","signal":"none","allowed_routes":["neon_xhigh"]}`
		prefix := `{"contribution":"` + ToolName + `","args":` + inner + `,"pad":"`
		suffix := `"}`
		padLen := maxEnvelopeBytes - len(prefix) - len(suffix)
		if padLen <= 0 {
			t.Fatalf("envelope prefix too long: %d", len(prefix)+len(suffix))
		}
		env := prefix + strings.Repeat("a", padLen) + suffix
		if len(env) != maxEnvelopeBytes {
			t.Fatalf("envelope length = %d, want %d", len(env), maxEnvelopeBytes)
		}
		resp := mustCallEnvelope(t, env)
		if resp.Action != policy.ActionRoute || resp.Route != policy.RouteNeonXHigh || resp.ActionKey != "ak-env-limit" {
			t.Fatalf("envelope at limit = %+v, want route neon_xhigh", resp)
		}

		over := prefix + strings.Repeat("a", padLen+1) + suffix
		if len(over) != maxEnvelopeBytes+1 {
			t.Fatalf("over envelope length = %d, want %d", len(over), maxEnvelopeBytes+1)
		}
		respOver := mustCallEnvelope(t, over)
		if respOver.Action != policy.ActionKeep || respOver.Route != "" || respOver.Reason != policy.ReasonBadRequestFallback {
			t.Fatalf("envelope over limit = %+v, want bad_request keep", respOver)
		}
	})
}

// TestJSONNestingDepthBoundaries pins the inclusive nesting limit on unknown
// fields in both the decision arguments and the outer envelope.
func TestJSONNestingDepthBoundaries(t *testing.T) {
	fields := `"schema_version":1,"action_key":"ak-depth","revision":"r-depth","policy_version":"p-depth","phase":"initial","task_type":"architecture","signal":"none","allowed_routes":["neon_xhigh"]`
	args64 := `{` + fields + `,"deep":` + nestedJSONArrays(maxJSONDepth) + `}`
	args65 := `{` + fields + `,"deep":` + nestedJSONArrays(maxJSONDepth+1) + `}`

	resp := mustCallEnvelope(t, `{"contribution":"`+ToolName+`","args":`+args64+`}`)
	if resp.Action != policy.ActionRoute || resp.Route != policy.RouteNeonXHigh || resp.ActionKey != "ak-depth" {
		t.Fatalf("args depth %d = %+v, want route neon_xhigh", maxJSONDepth, resp)
	}
	respOver := mustCallEnvelope(t, `{"contribution":"`+ToolName+`","args":`+args65+`}`)
	if respOver.Action != policy.ActionKeep || respOver.Reason != policy.ReasonBadRequestFallback {
		t.Fatalf("args depth %d = %+v, want bad_request keep", maxJSONDepth+1, respOver)
	}

	outer64 := `{"contribution":"` + ToolName + `","args":{` + fields + `},"deep":` + nestedJSONArrays(maxJSONDepth) + `}`
	respOuter := mustCallEnvelope(t, outer64)
	if respOuter.Action != policy.ActionRoute || respOuter.Route != policy.RouteNeonXHigh || respOuter.ActionKey != "ak-depth" {
		t.Fatalf("outer depth %d = %+v, want route neon_xhigh", maxJSONDepth, respOuter)
	}
	outer65 := `{"contribution":"` + ToolName + `","args":{` + fields + `},"deep":` + nestedJSONArrays(maxJSONDepth+1) + `}`
	respOuterOver := mustCallEnvelope(t, outer65)
	if respOuterOver.Action != policy.ActionKeep || respOuterOver.Reason != policy.ReasonBadRequestFallback {
		t.Fatalf("outer depth %d = %+v, want bad_request keep", maxJSONDepth+1, respOuterOver)
	}
}

// TestEnvelopeShapeAndFieldTypeBoundaries covers malformed outer shapes,
// non-object args, envelope metadata typing, and the missing-args path.
func TestEnvelopeShapeAndFieldTypeBoundaries(t *testing.T) {
	malformedOuter := []string{
		`[]`,
		`"text"`,
		`1`,
		`true`,
		`null`,
		``,
		`   `,
		`{"contribution":"` + ToolName + `","args":{}} trailing`,
		`{"contribution":"` + ToolName + `","args":{`,
		`{"contribution":"` + ToolName + `","args":`,
	}
	for i, raw := range malformedOuter {
		t.Run(fmt.Sprintf("malformed_outer_%d", i), func(t *testing.T) {
			resp := mustCallEnvelope(t, raw)
			if resp.Action != policy.ActionKeep || resp.Route != "" || resp.Reason != policy.ReasonBadRequestFallback {
				t.Fatalf("raw=%q: got %+v, want bad_request keep", raw, resp)
			}
		})
	}

	for _, argsValue := range []string{`[]`, `"text"`, `1`, `true`, `null`} {
		t.Run("non_object_args_"+argsValue, func(t *testing.T) {
			raw := `{"contribution":"` + ToolName + `","args":` + argsValue + `}`
			resp := mustCallEnvelope(t, raw)
			if resp.Action != policy.ActionKeep || resp.Route != "" || resp.Reason != policy.ReasonBadRequestFallback {
				t.Fatalf("args=%s: got %+v, want bad_request keep", argsValue, resp)
			}
		})
	}

	validFields := `"schema_version":1,"action_key":"ak-env","revision":"r-env","policy_version":"p-env","phase":"initial","task_type":"architecture","signal":"none","allowed_routes":["neon_xhigh"]`
	for _, tc := range []struct {
		name string
		meta string
		want policy.Response
	}{
		{
			name: "categories null",
			meta: `"categories":null,`,
			want: policy.Response{SchemaVersion: 1, ActionKey: "ak-env", Revision: "r-env", PolicyVersion: "p-env", Action: policy.ActionRoute, Route: policy.RouteNeonXHigh, Reason: policy.ReasonComplexArchitecture},
		},
		{
			name: "categories strings",
			meta: `"categories":["health"],`,
			want: policy.Response{SchemaVersion: 1, ActionKey: "ak-env", Revision: "r-env", PolicyVersion: "p-env", Action: policy.ActionRoute, Route: policy.RouteNeonXHigh, Reason: policy.ReasonComplexArchitecture},
		},
		{
			name: "review ticket string",
			meta: `"review_ticket":"ticket-1",`,
			want: policy.Response{SchemaVersion: 1, ActionKey: "ak-env", Revision: "r-env", PolicyVersion: "p-env", Action: policy.ActionRoute, Route: policy.RouteNeonXHigh, Reason: policy.ReasonComplexArchitecture},
		},
		{
			name: "categories wrong type",
			meta: `"categories":"health",`,
			want: policy.Response{SchemaVersion: 1, Action: policy.ActionKeep, Reason: policy.ReasonBadRequestFallback},
		},
		{
			name: "categories numeric item",
			meta: `"categories":[1],`,
			want: policy.Response{SchemaVersion: 1, Action: policy.ActionKeep, Reason: policy.ReasonBadRequestFallback},
		},
		{
			name: "categories null item",
			meta: `"categories":["health",null],`,
			want: policy.Response{SchemaVersion: 1, Action: policy.ActionKeep, Reason: policy.ReasonBadRequestFallback},
		},
		{
			name: "review ticket null",
			meta: `"review_ticket":null,`,
			want: policy.Response{SchemaVersion: 1, Action: policy.ActionKeep, Reason: policy.ReasonBadRequestFallback},
		},
		{
			name: "review ticket number",
			meta: `"review_ticket":7,`,
			want: policy.Response{SchemaVersion: 1, Action: policy.ActionKeep, Reason: policy.ReasonBadRequestFallback},
		},
		{
			name: "conversation id null",
			meta: `"conversation_id":null,`,
			want: policy.Response{SchemaVersion: 1, Action: policy.ActionKeep, Reason: policy.ReasonBadRequestFallback},
		},
		{
			name: "origin device id null",
			meta: `"origin_device_id":null,`,
			want: policy.Response{SchemaVersion: 1, Action: policy.ActionKeep, Reason: policy.ReasonBadRequestFallback},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"contribution":"` + ToolName + `",` + tc.meta + `"args":{` + validFields + `}}`
			if got := mustCallEnvelope(t, raw); got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}

	t.Run("missing args keeps unsupported schema", func(t *testing.T) {
		resp := mustCallEnvelope(t, `{"contribution":"`+ToolName+`"}`)
		if resp.Action != policy.ActionKeep || resp.Route != "" || resp.Reason != policy.ReasonUnsupportedSchema {
			t.Fatalf("missing args = %+v, want unsupported_schema keep", resp)
		}
	})
	t.Run("empty args object keeps unsupported schema", func(t *testing.T) {
		resp := mustCallEnvelope(t, `{"contribution":"`+ToolName+`","args":{}}`)
		if resp.Action != policy.ActionKeep || resp.Route != "" || resp.Reason != policy.ReasonUnsupportedSchema {
			t.Fatalf("empty args = %+v, want unsupported_schema keep", resp)
		}
	})
	t.Run("missing or empty contribution is no_contribution", func(t *testing.T) {
		for _, raw := range []string{`{"args":{}}`, `{"contribution":"","args":{}}`} {
			_, err := callEnvelopeRaw(raw)
			var coded *ext.Error
			if !asExtError(err, &coded) || coded.Code != wire.ErrorCodeNoContribution {
				t.Fatalf("raw=%s: want no_contribution coded error, got %v", raw, err)
			}
		}
	})
	t.Run("non-string contribution falls back to keep", func(t *testing.T) {
		resp := mustCallEnvelope(t, `{"contribution":123,"args":{}}`)
		if resp.Action != policy.ActionKeep || resp.Reason != policy.ReasonBadRequestFallback {
			t.Fatalf("numeric contribution = %+v, want bad_request keep", resp)
		}
	})
}

// TestEchoRecoveryBoundaries checks that ambiguous, null, non-string, nested,
// and unreachable correlation fields are never echoed while unambiguous
// top-level string fields still are.
func TestEchoRecoveryBoundaries(t *testing.T) {
	cases := []struct {
		name        string
		rawArgs     string
		wantAction  string
		wantReason  string
		wantKey     string
		wantRev     string
		wantPolicyV string
	}{
		{
			name:        "null action key cleared while others echo",
			rawArgs:     `{"action_key":null,"revision":"rev-null","policy_version":"pv-null","schema_version":"bad"}`,
			wantAction:  policy.ActionKeep,
			wantReason:  policy.ReasonBadRequestFallback,
			wantRev:     "rev-null",
			wantPolicyV: "pv-null",
		},
		{
			name:        "object action key cleared while others echo",
			rawArgs:     `{"action_key":{"spoof":"x"},"revision":"rev-obj","policy_version":"pv-obj","schema_version":"bad"}`,
			wantAction:  policy.ActionKeep,
			wantReason:  policy.ReasonBadRequestFallback,
			wantRev:     "rev-obj",
			wantPolicyV: "pv-obj",
		},
		{
			name:        "numeric revision cleared while others echo",
			rawArgs:     `{"action_key":"ak-num-rev","revision":7,"policy_version":"pv-num","schema_version":"bad"}`,
			wantAction:  policy.ActionKeep,
			wantReason:  policy.ReasonBadRequestFallback,
			wantKey:     "ak-num-rev",
			wantPolicyV: "pv-num",
		},
		{
			name:        "duplicate revision clears only revision",
			rawArgs:     `{"action_key":"ak-dup-rev","revision":"r1","revision":"r2","policy_version":"pv-dup","schema_version":"bad"}`,
			wantAction:  policy.ActionKeep,
			wantReason:  policy.ReasonBadRequestFallback,
			wantKey:     "ak-dup-rev",
			wantPolicyV: "pv-dup",
		},
		{
			name:       "nested echo keys ignored",
			rawArgs:    `{"action_key":"ak-top","meta":{"action_key":"spoof","revision":"spoof"},"revision":"rev-top","schema_version":"bad"}`,
			wantAction: policy.ActionKeep,
			wantReason: policy.ReasonBadRequestFallback,
			wantKey:    "ak-top",
			wantRev:    "rev-top",
		},
		{
			name:       "escaped duplicate action key cleared",
			rawArgs:    `{"action_key":"ak-esc","action_\u006bey":"ak-other","revision":"r-esc","schema_version":"bad"}`,
			wantAction: policy.ActionKeep,
			wantReason: policy.ReasonBadRequestFallback,
			wantRev:    "r-esc",
		},
		{
			name:       "null policy version cleared while others echo",
			rawArgs:    `{"action_key":"ak-pv-null","revision":"rev-pv-null","policy_version":null,"schema_version":"bad"}`,
			wantAction: policy.ActionKeep,
			wantReason: policy.ReasonBadRequestFallback,
			wantKey:    "ak-pv-null",
			wantRev:    "rev-pv-null",
		},
		{
			name:       "over-deep unknown field before echo clears all echo",
			rawArgs:    `{"action_key":"ak-deep","deep":` + nestedJSONArrays(maxJSONDepth+1) + `,"revision":"rev-deep","schema_version":"bad"}`,
			wantAction: policy.ActionKeep,
			wantReason: policy.ReasonBadRequestFallback,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := callRawArgs(t, tc.rawArgs)
			if resp.Action != tc.wantAction || resp.Reason != tc.wantReason || resp.Route != "" {
				t.Fatalf("got %+v, want action=%s reason=%s", resp, tc.wantAction, tc.wantReason)
			}
			if resp.ActionKey != tc.wantKey || resp.Revision != tc.wantRev || resp.PolicyVersion != tc.wantPolicyV {
				t.Fatalf("echo = key:%q rev:%q pv:%q, want key:%q rev:%q pv:%q",
					resp.ActionKey, resp.Revision, resp.PolicyVersion, tc.wantKey, tc.wantRev, tc.wantPolicyV)
			}
		})
	}

	t.Run("trailing data in raw args clears all echo", func(t *testing.T) {
		echo := extractEcho(wire.MCPToolArguments(`{"action_key":"ak-trail","revision":"rev-trail","policy_version":"pv-trail"} extra`))
		if echo.ActionKey != "" || echo.Revision != "" || echo.PolicyVersion != "" {
			t.Fatalf("trailing data echo = %+v, want all empty", echo)
		}
	})
}

// TestCallCancelledContextKeepsEcho verifies the tool layer maps a cancelled
// context to a keep fallback while preserving correlation fields.
func TestCallCancelledContextKeepsEcho(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	raw := `{"contribution":"` + ToolName + `","args":{"schema_version":1,"action_key":"ak-cancel","revision":"rev-cancel","policy_version":"pv-cancel","phase":"initial","task_type":"architecture","signal":"none","allowed_routes":["neon_xhigh"]}}`
	out, err := decideTool{}.call(ctx, json.RawMessage(raw))
	if err != nil {
		t.Fatalf("cancelled context returned error: %v", err)
	}
	resp := decodeText(t, out)
	if resp.Action != policy.ActionKeep || resp.Route != "" || resp.Reason != policy.ReasonCancelledFallback {
		t.Fatalf("cancelled context = %+v, want cancelled fallback keep", resp)
	}
	if resp.ActionKey != "ak-cancel" || resp.Revision != "rev-cancel" || resp.PolicyVersion != "pv-cancel" {
		t.Fatalf("cancelled context lost echo: %+v", resp)
	}
}

// TestConcurrentEnvelopeDecisionDeterminism runs valid, malformed, ambiguous,
// and boundary envelopes from many goroutines and checks each result matches
// the sequential baseline under the race detector.
func TestConcurrentEnvelopeDecisionDeterminism(t *testing.T) {
	validFields := `"schema_version":1,"action_key":"ak-conc","revision":"r-conc","policy_version":"p-conc"`
	rawInputs := []string{
		`{"contribution":"` + ToolName + `","args":{` + validFields + `,"phase":"initial","task_type":"architecture","signal":"none","allowed_routes":["neon_xhigh"]}}`,
		`{"contribution":"` + ToolName + `","args":{` + validFields + `,"phase":"initial","task_type":"review","signal":"none","allowed_routes":["neon_medium","astra"]}}`,
		`{"contribution":"` + ToolName + `","args":{` + validFields + `,"phase":"execution","task_type":"development","signal":"quality","current_route":"seed","allowed_routes":["seed","astra"],"quality_failures":1,"trigger_id":"e","failure_id":"f"}}`,
		`{"contribution":"` + ToolName + `","args":{` + validFields + `,"phase":"execution","task_type":"development","signal":"quality","current_route":"seed","allowed_routes":["seed","astra"],"quality_failures":2,"trigger_id":"e","failure_id":"f"}}`,
		`{"contribution":"` + ToolName + `","args":{` + validFields + `,"phase":"execution","task_type":"review","signal":"quality","current_route":"neon_medium","allowed_routes":["neon_medium","sol_max"],"quality_failures":2,"trigger_id":"e","failure_id":"f"}}`,
		`{"contribution":"` + ToolName + `","args":{` + validFields + `,"phase":"execution","task_type":"diagnose","signal":"stalled","current_route":"seed","allowed_routes":["seed","neon_high"],"stall_confirmed":true,"trigger_id":"e","failure_id":"f"}}`,
		`{"contribution":"` + ToolName + `","args":{` + validFields + `,"phase":"initial","task_type":"architecture","signal":"none","locked":true,"allowed_routes":["neon_xhigh"]}}`,
		`{"contribution":"` + ToolName + `","args":{}}`,
		`{"contribution":"` + ToolName + `","args":{` + validFields + `,"phase":"initial","task_type":"architecture","signal":"none","locked":true,"locked":false,"allowed_routes":["neon_xhigh"]}}`,
		`{"contribution":"` + ToolName + `","args":{` + validFields + `,"phase":"initial","task_type":"architecture","signal":"none","LOCKED":false,"allowed_routes":["neon_xhigh"]}}`,
		`{"contribution":"` + ToolName + `","args":{` + validFields + `,"phase":"initial","task_type":"architecture","signal":"none","allowed_routes":["neon_xhigh"],"deep":` + nestedJSONArrays(maxJSONDepth) + `}}`,
		`{"contribution":"` + ToolName + `","args":{` + validFields + `,"phase":"initial","task_type":"architecture","signal":"none","allowed_routes":["neon_xhigh"],"deep":` + nestedJSONArrays(maxJSONDepth+1) + `}}`,
		`{"contribution":"` + ToolName + `","args":[]}`,
		`{"contribution":"` + ToolName + `","args":{"action_key":null,"revision":"rev-null","policy_version":"pv-null","schema_version":"bad"}}`,
		`{"contribution":"` + ToolName + `"}`,
		`{bad`,
	}

	expected := make([]policy.Response, len(rawInputs))
	coverage := map[string]int{}
	for i, raw := range rawInputs {
		resp := mustCallEnvelope(t, raw)
		expected[i] = resp
		coverage[resp.Action]++
		if resp.ActionKey != "" || resp.Revision != "" || resp.PolicyVersion != "" {
			coverage["echoed"]++
		}
	}
	for _, key := range []string{policy.ActionKeep, policy.ActionRoute, policy.ActionRetry, policy.ActionHandoff, "echoed"} {
		if coverage[key] == 0 {
			t.Fatalf("anti-vacuity failure: concurrent corpus never produced %q", key)
		}
	}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				idx := (id + i) % len(rawInputs)
				got, err := callEnvelopeRaw(rawInputs[idx])
				if err != nil {
					t.Errorf("goroutine %d input %d: unexpected error: %v", id, idx, err)
					return
				}
				if got != expected[idx] {
					t.Errorf("goroutine %d input %d: got %+v want %+v", id, idx, got, expected[idx])
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

// TestEchoDepthBypassBlockedOnCorrelationFields verifies that over-deep JSON
// nested inside correlation fields (or their case-folded variants) cannot
// bypass maxJSONDepth or leak sibling correlation fields during fallback echo.
func TestEchoDepthBypassBlockedOnCorrelationFields(t *testing.T) {
	deep65 := nestedJSONArrays(maxJSONDepth + 1)
	deep64WithElem := strings.Repeat("[", maxJSONDepth) + "1" + strings.Repeat("]", maxJSONDepth)
	deep5000 := nestedJSONArrays(5000)

	cases := []struct {
		name    string
		rawArgs string
	}{
		{"action_key depth 65", `{"action_key":` + deep65 + `,"revision":"rev-leak","policy_version":"pv-leak","schema_version":"bad"}`},
		{"revision depth 65", `{"action_key":"ak-leak","revision":` + deep65 + `,"policy_version":"pv-leak","schema_version":"bad"}`},
		{"policy_version depth 65", `{"action_key":"ak-leak","revision":"rev-leak","policy_version":` + deep65 + `,"schema_version":"bad"}`},
		{"folded ACTION_KEY depth 65", `{"ACTION_KEY":` + deep65 + `,"revision":"rev-leak","schema_version":"bad"}`},
		{"action_key depth 64 with element at 65", `{"action_key":` + deep64WithElem + `,"revision":"rev-leak","schema_version":"bad"}`},
		{"revision depth 64 with element at 65", `{"action_key":"ak-leak","revision":` + deep64WithElem + `,"schema_version":"bad"}`},
		{"action_key depth 5000", `{"action_key":` + deep5000 + `,"revision":"rev-leak","schema_version":"bad"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := callRawArgs(t, tc.rawArgs)
			if resp.Action != policy.ActionKeep || resp.Route != "" || resp.Reason != policy.ReasonBadRequestFallback {
				t.Fatalf("got %+v, want bad_request keep", resp)
			}
			if resp.ActionKey != "" || resp.Revision != "" || resp.PolicyVersion != "" {
				t.Fatalf("over-deep correlation field leaked sibling echo: %+v", resp)
			}
			echo := extractEcho(wire.MCPToolArguments(tc.rawArgs))
			if echo.ActionKey != "" || echo.Revision != "" || echo.PolicyVersion != "" {
				t.Fatalf("extractEcho leaked echo on over-deep field: %+v", echo)
			}
		})
	}
}

// TestKnownFieldDeepNestingRejectedBeforeDecode verifies that extreme nesting
// inside known outer envelope or request fields fails closed quickly without
// bypassing the depth bound.
func TestKnownFieldDeepNestingRejectedBeforeDecode(t *testing.T) {
	deep := nestedJSONArrays(5000)
	envelopes := []struct {
		name string
		raw  string
	}{
		{"outer contribution", `{"contribution":` + deep + `,"args":{}}`},
		{"outer review_ticket", `{"contribution":"` + ToolName + `","review_ticket":` + deep + `,"args":{}}`},
		{"outer categories", `{"contribution":"` + ToolName + `","categories":` + deep + `,"args":{}}`},
		{"outer args", `{"contribution":"` + ToolName + `","args":` + deep + `}`},
		{"inner schema_version", `{"contribution":"` + ToolName + `","args":{"schema_version":` + deep + `}}`},
		{"inner allowed_routes", `{"contribution":"` + ToolName + `","args":{"schema_version":1,"allowed_routes":` + deep + `}}`},
	}
	for _, tc := range envelopes {
		t.Run(tc.name, func(t *testing.T) {
			resp := mustCallEnvelope(t, tc.raw)
			if resp.Action != policy.ActionKeep || resp.Route != "" || resp.Reason != policy.ReasonBadRequestFallback {
				t.Fatalf("%s: got %+v, want bad_request keep", tc.name, resp)
			}
			if resp.ActionKey != "" || resp.Revision != "" || resp.PolicyVersion != "" {
				t.Fatalf("%s: unexpected echo %+v", tc.name, resp)
			}
		})
	}
}

// TestInvalidUTF8AndLoneSurrogatesFailClosed verifies that raw invalid UTF-8
// bytes and unpaired UTF-16 surrogate escapes fail closed instead of being
// silently rewritten to U+FFFD, while valid surrogate pairs and escaped
// backslashes remain accepted.
func TestInvalidUTF8AndLoneSurrogatesFailClosed(t *testing.T) {
	validBase := `"schema_version":1,"phase":"initial","task_type":"architecture","signal":"none","allowed_routes":["neon_xhigh"]`

	badCases := []struct {
		name string
		raw  string
	}{
		{"lone high surrogate in action_key", `{"contribution":"` + ToolName + `","args":{"action_key":"ak-\ud800","revision":"r1",` + validBase + `}}`},
		{"lone low surrogate in action_key", `{"contribution":"` + ToolName + `","args":{"action_key":"ak-\udc00","revision":"r1",` + validBase + `}}`},
		{"reversed surrogate pair", `{"contribution":"` + ToolName + `","args":{"action_key":"ak-\ude00\ud83d","revision":"r1",` + validBase + `}}`},
		{"high surrogate followed by ascii escape", `{"contribution":"` + ToolName + `","args":{"action_key":"ak-\ud83d\u0041","revision":"r1",` + validBase + `}}`},
		{"high surrogate followed by high surrogate", `{"contribution":"` + ToolName + `","args":{"action_key":"ak-\ud83d\ud83d","revision":"r1",` + validBase + `}}`},
		{"high surrogate at end of string", `{"contribution":"` + ToolName + `","args":{"action_key":"ak-\ud83d","revision":"r1",` + validBase + `}}`},
		{"lone surrogate in unknown field", `{"contribution":"` + ToolName + `","args":{"action_key":"ak-ok","revision":"r1","extra":"\udfff",` + validBase + `}}`},
		{"raw invalid utf8 in args", `{"contribution":"` + ToolName + `","args":{"action_key":"ak-` + string([]byte{0xff}) + `","revision":"r1",` + validBase + `}}`},
		{"raw invalid utf8 in outer envelope", `{"contribution":"` + ToolName + `","extra":"` + string([]byte{0x80, 0xff}) + `","args":{` + validBase + `}}`},
		{"truncated unicode escape", `{"contribution":"` + ToolName + `","args":{"action_key":"ak-\ud8",` + validBase + `}}`},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			resp := mustCallEnvelope(t, tc.raw)
			if resp.Action != policy.ActionKeep || resp.Route != "" || resp.Reason != policy.ReasonBadRequestFallback {
				t.Fatalf("%s: got %+v, want bad_request keep", tc.name, resp)
			}
			if resp.ActionKey != "" || resp.Revision != "" || resp.PolicyVersion != "" {
				t.Fatalf("%s: must not echo corrupted Unicode: %+v", tc.name, resp)
			}
		})
	}

	t.Run("valid surrogate pair routes and echoes verbatim", func(t *testing.T) {
		raw := `{"contribution":"` + ToolName + `","args":{"action_key":"ak-\uD83D\uDE00","revision":"rev-\ud800\udc00","policy_version":"pv-\uDBFF\uDFFF",` + validBase + `}}`
		resp := mustCallEnvelope(t, raw)
		if resp.Action != policy.ActionRoute || resp.Route != policy.RouteNeonXHigh {
			t.Fatalf("valid surrogate pair failed: %+v", resp)
		}
		if resp.ActionKey != "ak-\U0001F600" || resp.Revision != "rev-\U00010000" || resp.PolicyVersion != "pv-\U0010FFFF" {
			t.Fatalf("surrogate pair echo mismatch: %+v", resp)
		}
	})

	t.Run("escaped backslash before literal ud800 is not a surrogate", func(t *testing.T) {
		raw := `{"contribution":"` + ToolName + `","args":{"action_key":"ak-\\ud800","revision":"r1","policy_version":"v1",` + validBase + `}}`
		resp := mustCallEnvelope(t, raw)
		if resp.Action != policy.ActionRoute || resp.Route != policy.RouteNeonXHigh || resp.ActionKey != `ak-\ud800` {
			t.Fatalf("escaped backslash literal failed: %+v", resp)
		}
	})
}

// TestServeConcurrentProtocolInvariants drives the real ext.Serve process
// protocol through exttest.Serve(t, program()) with concurrent mcp_tools.call
// requests covering routing, handoff, fail-closed fallbacks, deep nesting,
// lone surrogates, and unknown contributions, then verifies clean EOF exit.
func TestServeConcurrentProtocolInvariants(t *testing.T) {
	run := exttest.Serve(t, program())

	type rpcFrame struct {
		ID     string          `json:"id,omitempty"`
		Method string          `json:"method,omitempty"`
		Params json.RawMessage `json:"params,omitempty"`
		Result json.RawMessage `json:"result,omitempty"`
		Error  *ext.Error      `json:"error,omitempty"`
	}

	var (
		wmu     sync.Mutex
		pmu     sync.Mutex
		pending = map[string]chan rpcFrame{}
	)
	send := func(id, method string, params json.RawMessage) rpcFrame {
		ch := make(chan rpcFrame, 1)
		pmu.Lock()
		pending[id] = ch
		pmu.Unlock()

		b, err := json.Marshal(rpcFrame{ID: id, Method: method, Params: params})
		if err != nil {
			t.Fatalf("marshal %s: %v", id, err)
		}
		b = append(b, '\n')
		wmu.Lock()
		_, err = run.ToProgram.Write(b)
		wmu.Unlock()
		if err != nil {
			t.Fatalf("write %s: %v", id, err)
		}
		select {
		case f := <-ch:
			return f
		case <-time.After(10 * time.Second):
			t.Fatalf("timeout waiting for rpc response %s", id)
			return rpcFrame{}
		}
	}

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		sc := bufio.NewScanner(run.FromProgram)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var f rpcFrame
			if err := json.Unmarshal(sc.Bytes(), &f); err != nil {
				continue
			}
			pmu.Lock()
			ch := pending[f.ID]
			delete(pending, f.ID)
			pmu.Unlock()
			if ch != nil {
				ch <- f
			}
		}
	}()

	initResp := send("init-1", wire.MethodInitialize, json.RawMessage(`{"protocol":1}`))
	if initResp.Error != nil {
		t.Fatalf("initialize error: %+v", initResp.Error)
	}

	type rpcCase struct {
		name      string
		params    string
		wantErr   string
		wantResp  policy.Response
		checkResp bool
	}
	cases := []rpcCase{
		{
			name:      "route_architecture",
			params:    `{"contribution":"` + ToolName + `","args":{"schema_version":1,"action_key":"s1","revision":"r1","policy_version":"v1","phase":"initial","task_type":"architecture","signal":"none","allowed_routes":["neon_xhigh","astra"]}}`,
			wantResp:  policy.Response{SchemaVersion: 1, ActionKey: "s1", Revision: "r1", PolicyVersion: "v1", Action: policy.ActionRoute, Route: policy.RouteNeonXHigh, Reason: policy.ReasonComplexArchitecture},
			checkResp: true,
		},
		{
			name:      "handoff_development",
			params:    `{"contribution":"` + ToolName + `","args":{"schema_version":1,"action_key":"s2","revision":"r2","policy_version":"v1","phase":"execution","task_type":"development","signal":"quality","current_route":"seed","allowed_routes":["seed","astra"],"quality_failures":2,"trigger_id":"e1","failure_id":"f1"}}`,
			wantResp:  policy.Response{SchemaVersion: 1, ActionKey: "s2", Revision: "r2", PolicyVersion: "v1", Action: policy.ActionHandoff, Route: policy.RouteAstra, Reason: policy.ReasonQualityEscalateSecond},
			checkResp: true,
		},
		{
			name:      "invalid_current_route_retry_fails_closed",
			params:    `{"contribution":"` + ToolName + `","args":{"schema_version":1,"action_key":"s3","revision":"r3","policy_version":"v1","phase":"execution","task_type":"development","signal":"quality","current_route":"bogus_route","allowed_routes":["seed","astra"],"quality_failures":1,"trigger_id":"e1","failure_id":"f1"}}`,
			wantResp:  policy.Response{SchemaVersion: 1, ActionKey: "s3", Revision: "r3", PolicyVersion: "v1", Action: policy.ActionKeep, Reason: policy.ReasonInvalidRouteAlias},
			checkResp: true,
		},
		{
			name:      "invisible_identity_fails_closed",
			params:    `{"contribution":"` + ToolName + `","args":{"schema_version":1,"action_key":"s4","revision":"r4","policy_version":"v1","phase":"execution","task_type":"development","signal":"quality","current_route":"seed","allowed_routes":["seed","astra"],"quality_failures":1,"trigger_id":"\u200b","failure_id":"f1"}}`,
			wantResp:  policy.Response{SchemaVersion: 1, ActionKey: "s4", Revision: "r4", PolicyVersion: "v1", Action: policy.ActionKeep, Reason: policy.ReasonExecutionIdentityMissing},
			checkResp: true,
		},
		{
			name:      "over_deep_echo_field_fails_closed",
			params:    `{"contribution":"` + ToolName + `","args":{"action_key":` + nestedJSONArrays(maxJSONDepth+1) + `,"revision":"r5","schema_version":"bad"}}`,
			wantResp:  policy.Response{SchemaVersion: 1, Action: policy.ActionKeep, Reason: policy.ReasonBadRequestFallback},
			checkResp: true,
		},
		{
			name:      "lone_surrogate_fails_closed",
			params:    `{"contribution":"` + ToolName + `","args":{"action_key":"ak-\ud800","revision":"r6","schema_version":1,"phase":"initial","task_type":"architecture","signal":"none","allowed_routes":["neon_xhigh"]}}`,
			wantResp:  policy.Response{SchemaVersion: 1, Action: policy.ActionKeep, Reason: policy.ReasonBadRequestFallback},
			checkResp: true,
		},
		{
			name:    "unknown_contribution",
			params:  `{"contribution":"dispatchpolicy_other","args":{}}`,
			wantErr: wire.ErrorCodeNoContribution,
		},
	}

	var wg sync.WaitGroup
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				tc := cases[(worker+i)%len(cases)]
				id := fmt.Sprintf("call-%d-%d", worker, i)
				frame := send(id, ext.MCPToolsNamespace+".call", json.RawMessage(tc.params))
				if tc.wantErr != "" {
					if frame.Error == nil || frame.Error.Code != tc.wantErr {
						t.Errorf("%s: got err=%+v, want code %s", tc.name, frame.Error, tc.wantErr)
						return
					}
					continue
				}
				if frame.Error != nil {
					t.Errorf("%s: unexpected rpc error %+v", tc.name, frame.Error)
					return
				}
				var res wire.MCPToolCallResult
				if err := json.Unmarshal(frame.Result, &res); err != nil {
					t.Errorf("%s: unmarshal result: %v", tc.name, err)
					return
				}
				if strings.ContainsAny(res.Text, "\r\n") {
					t.Errorf("%s: response text not single-line JSON: %q", tc.name, res.Text)
					return
				}
				var got policy.Response
				if err := json.Unmarshal([]byte(res.Text), &got); err != nil {
					t.Errorf("%s: unmarshal decision: %v", tc.name, err)
					return
				}
				if tc.checkResp && got != tc.wantResp {
					t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.wantResp)
					return
				}
			}
		}(g)
	}
	wg.Wait()

	if err := run.ToProgram.Close(); err != nil {
		t.Fatalf("close stdin: %v", err)
	}
	select {
	case err := <-run.Exited:
		if err != nil {
			t.Fatalf("program exited with error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for program exit after EOF")
	}
	<-readerDone
}

// TestToolProtocolBoundaryPropertyAcross20Seeds runs a 20-seed deterministic
// property suite over the tool decoder and echo recovery boundaries, covering
// valid envelopes, duplicate/folded keys, over-deep correlation/unknown fields,
// lone surrogates, invalid UTF-8, and valid surrogate pairs with anti-vacuity
// coverage counters.
func TestToolProtocolBoundaryPropertyAcross20Seeds(t *testing.T) {
	coverage := map[string]int{}
	const numSeeds = 20
	const casesPerSeed = 60

	for seed := int64(1); seed <= numSeeds; seed++ {
		rng := rand.New(rand.NewSource(20261229*1000 + seed))
		for i := 0; i < casesPerSeed; i++ {
			ak := fmt.Sprintf("ak-%d-%d", seed, i)
			rev := fmt.Sprintf("rev-%d-%d", seed, i)
			pv := "v1"

			switch rng.Intn(8) {
			case 0:
				// Valid architecture initial route.
				raw := fmt.Sprintf(`{"contribution":%q,"args":{"schema_version":1,"action_key":%q,"revision":%q,"policy_version":%q,"phase":"initial","task_type":"architecture","signal":"none","allowed_routes":["neon_xhigh","astra"]}}`, ToolName, ak, rev, pv)
				got := mustCallEnvelope(t, raw)
				if got.Action != policy.ActionRoute || got.Route != policy.RouteNeonXHigh || got.ActionKey != ak || got.Revision != rev || got.PolicyVersion != pv {
					t.Fatalf("seed=%d i=%d valid route failed: %+v", seed, i, got)
				}
				coverage["valid_route"]++

			case 1:
				// Valid surrogate pair in correlation echo.
				raw := fmt.Sprintf(`{"contribution":%q,"args":{"schema_version":1,"action_key":"%s-\uD83D\uDE00","revision":%q,"policy_version":%q,"phase":"initial","task_type":"review","signal":"none","allowed_routes":["neon_medium"]}}`, ToolName, ak, rev, pv)
				got := mustCallEnvelope(t, raw)
				if got.Action != policy.ActionRoute || got.Route != policy.RouteNeonMedium || got.ActionKey != ak+"-\U0001F600" {
					t.Fatalf("seed=%d i=%d valid surrogate failed: %+v", seed, i, got)
				}
				coverage["valid_surrogate"]++

			case 2:
				// Lone surrogate in args must fail closed with zero echo.
				badEsc := `\ud800`
				if rng.Intn(2) == 0 {
					badEsc = `\udc00`
				}
				raw := fmt.Sprintf(`{"contribution":%q,"args":{"schema_version":1,"action_key":"%s-%s","revision":%q,"policy_version":%q,"phase":"initial","task_type":"architecture","signal":"none","allowed_routes":["neon_xhigh"]}}`, ToolName, ak, badEsc, rev, pv)
				got := mustCallEnvelope(t, raw)
				if got.Action != policy.ActionKeep || got.Reason != policy.ReasonBadRequestFallback || got.ActionKey != "" || got.Revision != "" || got.PolicyVersion != "" {
					t.Fatalf("seed=%d i=%d lone surrogate leaked or routed: %+v", seed, i, got)
				}
				coverage["lone_surrogate_rejected"]++

			case 3:
				// Raw invalid UTF-8 byte must fail closed with zero echo.
				raw := fmt.Sprintf(`{"contribution":%q,"args":{"schema_version":1,"action_key":%q,"revision":%q,"extra":"%s","phase":"initial","task_type":"architecture","signal":"none","allowed_routes":["neon_xhigh"]}}`, ToolName, ak, rev, string([]byte{0xff}))
				got := mustCallEnvelope(t, raw)
				if got.Action != policy.ActionKeep || got.Reason != policy.ReasonBadRequestFallback || got.ActionKey != "" || got.Revision != "" {
					t.Fatalf("seed=%d i=%d invalid utf8 leaked or routed: %+v", seed, i, got)
				}
				coverage["invalid_utf8_rejected"]++

			case 4:
				// Over-deep correlation field must fail closed with zero echo.
				depth := maxJSONDepth + 1 + rng.Intn(8)
				raw := fmt.Sprintf(`{"contribution":%q,"args":{"action_key":%s,"revision":%q,"policy_version":%q,"schema_version":"bad"}}`, ToolName, nestedJSONArrays(depth), rev, pv)
				got := mustCallEnvelope(t, raw)
				if got.Action != policy.ActionKeep || got.Reason != policy.ReasonBadRequestFallback || got.ActionKey != "" || got.Revision != "" || got.PolicyVersion != "" {
					t.Fatalf("seed=%d i=%d over-deep echo field leaked: %+v", seed, i, got)
				}
				coverage["over_deep_echo_rejected"]++

			case 5:
				// Case-folded schema field fails closed while preserving unambiguous echo.
				raw := fmt.Sprintf(`{"contribution":%q,"args":{"schema_version":1,"action_key":%q,"revision":%q,"policy_version":%q,"phase":"initial","task_type":"architecture","signal":"none","LOCKED":false,"allowed_routes":["neon_xhigh"]}}`, ToolName, ak, rev, pv)
				got := mustCallEnvelope(t, raw)
				if got.Action != policy.ActionKeep || got.Reason != policy.ReasonBadRequestFallback || got.ActionKey != ak || got.Revision != rev || got.PolicyVersion != pv {
					t.Fatalf("seed=%d i=%d folded key failed: %+v", seed, i, got)
				}
				coverage["folded_key_rejected_with_echo"]++

			case 6:
				// Duplicate echo key clears only that key while preserving sibling echo.
				raw := fmt.Sprintf(`{"contribution":%q,"args":{"action_key":%q,"action_key":"dup","revision":%q,"policy_version":%q,"schema_version":"bad"}}`, ToolName, ak, rev, pv)
				got := mustCallEnvelope(t, raw)
				if got.Action != policy.ActionKeep || got.Reason != policy.ReasonBadRequestFallback || got.ActionKey != "" || got.Revision != rev || got.PolicyVersion != pv {
					t.Fatalf("seed=%d i=%d duplicate echo key failed: %+v", seed, i, got)
				}
				coverage["dup_echo_cleared"]++

			default:
				// Depth exactly at maxJSONDepth on unknown field still routes.
				raw := fmt.Sprintf(`{"contribution":%q,"args":{"schema_version":1,"action_key":%q,"revision":%q,"policy_version":%q,"phase":"initial","task_type":"development","signal":"none","allowed_routes":["seed"],"meta":%s}}`, ToolName, ak, rev, pv, nestedJSONArrays(maxJSONDepth))
				got := mustCallEnvelope(t, raw)
				if got.Action != policy.ActionRoute || got.Route != policy.RouteSeed || got.ActionKey != ak {
					t.Fatalf("seed=%d i=%d boundary depth route failed: %+v", seed, i, got)
				}
				coverage["boundary_depth_route"]++
			}
		}
	}

	for _, key := range []string{
		"valid_route",
		"valid_surrogate",
		"lone_surrogate_rejected",
		"invalid_utf8_rejected",
		"over_deep_echo_rejected",
		"folded_key_rejected_with_echo",
		"dup_echo_cleared",
		"boundary_depth_route",
	} {
		if coverage[key] == 0 {
			t.Fatalf("anti-vacuity failure: 20-seed protocol test never observed %q", key)
		}
	}
}
