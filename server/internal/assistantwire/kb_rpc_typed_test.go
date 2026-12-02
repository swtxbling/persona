package assistantwire_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

// Compile-time locks for this typing slice: the ten RPC fields carry the named string-backed types, and the fields
// the slice must not touch keep their original types. A field reverting to a bare string stops compiling here.
var (
	_ assistantwire.KBEntityKind   = (assistantwire.KBListParams{}).Kind
	_ assistantwire.KBEntityKind   = (assistantwire.KBGetParams{}).Kind
	_ assistantwire.KBEntityKind   = (assistantwire.KBUpdateParams{}).Kind
	_ assistantwire.KBProjectKind  = (assistantwire.KBUpdateParams{}).ProjectKind
	_ assistantwire.KBUpdateStatus = (assistantwire.KBUpdateParams{}).Status
	_ assistantwire.KBMyRole       = (assistantwire.KBUpdateParams{}).MyRole
	_ assistantwire.KBEntityID     = (assistantwire.KBDayParams{}).ID
	_ assistantwire.KBEntityID     = (assistantwire.KBGetParams{}).ID
	_ assistantwire.KBEntityID     = (assistantwire.KBUpdateParams{}).ID
	_ assistantwire.KBEntityID     = (assistantwire.KBUpdateResult{}).ID

	// Valid is part of every named type of this slice, on a value receiver.
	_ func(assistantwire.KBEntityKind) bool   = assistantwire.KBEntityKind.Valid
	_ func(assistantwire.KBProjectKind) bool  = assistantwire.KBProjectKind.Valid
	_ func(assistantwire.KBUpdateStatus) bool = assistantwire.KBUpdateStatus.Valid
	_ func(assistantwire.KBMyRole) bool       = assistantwire.KBMyRole.Valid
	_ func(assistantwire.KBEntityID) bool     = assistantwire.KBEntityID.Valid

	// Untouched by this slice: the two tri-state *bool fields and the two raw-JSON fields.
	_ *bool                      = (assistantwire.KBSearchParams{}).Messages
	_ *bool                      = (assistantwire.KBUpdateParams{}).Lock
	_ json.RawMessage            = (assistantwire.KBExtensionUpdate{}).Params
	_ map[string]json.RawMessage = (assistantwire.KBUpdateResult{}).Before
)

func TestKBProjectKindClosedSet(t *testing.T) {
	for _, kind := range []string{"short", "long"} {
		if !assistantwire.KBProjectKind(kind).Valid() {
			t.Errorf("%q must be a valid project kind", kind)
		}
	}
	for _, kind := range []string{"", "SHORT", "Long", "sprint", "future-kind", " long"} {
		if assistantwire.KBProjectKind(kind).Valid() {
			t.Errorf("%q must remain an unknown project kind", kind)
		}
	}
	if got := assistantwire.KBProjectKind("long").String(); got != "long" {
		t.Fatalf("String() = %q, want the raw wire value", got)
	}
}

func TestKBUpdateStatusClosedSet(t *testing.T) {
	// Projects: active, paused, done, ignored; people: active, ignored, self.
	for _, status := range []string{"active", "paused", "done", "ignored", "self"} {
		if !assistantwire.KBUpdateStatus(status).Valid() {
			t.Errorf("%q must be a valid update status", status)
		}
	}
	for _, status := range []string{"", "ACTIVE", "archived", "done ", "selfish", "future-status"} {
		if assistantwire.KBUpdateStatus(status).Valid() {
			t.Errorf("%q must remain an unknown update status", status)
		}
	}
	if got := assistantwire.KBUpdateStatus("paused").String(); got != "paused" {
		t.Fatalf("String() = %q, want the raw wire value", got)
	}
}

func TestKBMyRoleAndEntityIDValidity(t *testing.T) {
	// The role is free text, not a closed set: any text, including non-ASCII, is a value; only empty is not.
	for _, role := range []string{"maintainer", "负责人", "any words at all"} {
		if !assistantwire.KBMyRole(role).Valid() {
			t.Errorf("%q is free text and must be a present role", role)
		}
	}
	if assistantwire.KBMyRole("").Valid() {
		t.Error("the empty role keeps the current one; it is not a value")
	}
	if got := assistantwire.KBMyRole("maintainer").String(); got != "maintainer" {
		t.Fatalf("String() = %q, want the raw wire value", got)
	}
	if assistantwire.KBEntityID("").Valid() {
		t.Error("the empty id names no entity")
	}
	if !assistantwire.KBEntityID("entity-1").Valid() {
		t.Error("a non-empty id is a value")
	}
}

// Exact bytes, in both directions, with the typed fields present: no renamed key, no duplicate key from the embedded
// update, no lost omitempty.
func TestKBUpdateTypedFieldsExactJSONBytes(t *testing.T) {
	for _, raw := range []string{
		`{"kind":"projects","id":"p1","project_kind":"long","status":"paused","my_role":"owner"}`,
		`{"kind":"people","id":"person-1","status":"self","my_role":"friend"}`,
		`{"kind":"projects","id":"p1","project_kind":"short"}`,
		`{"kind":"projects","id":"p1","summary":"Updated"}`,
		`{"kind":"projects","id":"p1","summary":"Updated","evidence":[{"chat":"c1","day":"2026-01-02","n":1}],"unlock":["pinned"]}`,
	} {
		checkJSONRoundTrip[assistantwire.KBUpdateParams](t, raw)
	}
	checkJSONRoundTrip[assistantwire.KBUpdateResult](t, `{"id":"p1","before":{"summary":null},"ignored":[{"field":"events","reason":"unsupported"}]}`)
	checkJSONRoundTrip[assistantwire.KBDayParams](t, `{"id":"chat-1","day":"2026-01-02"}`)
	checkJSONRoundTrip[assistantwire.KBListParams](t, `{"kind":"projects","limit":1}`)
}

// A newer peer's kind, project kind or status survives decoding and re-encoding untouched; Valid reports false
// instead of the decoder rejecting the value.
func TestKBUpdateUnknownEnumsPassThrough(t *testing.T) {
	const raw = `{"kind":"projects","id":"p1","project_kind":"sprint","status":"archived","my_role":"any words"}`
	checkJSONRoundTrip[assistantwire.KBUpdateParams](t, raw)
	var p assistantwire.KBUpdateParams
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatalf("unknown enum values must decode without error: %v", err)
	}
	if p.ProjectKind.Valid() || p.Status.Valid() {
		t.Fatalf("unknown values must not be Valid: %+v", p)
	}
	if p.ProjectKind != "sprint" || p.Status != "archived" || p.MyRole != "any words" {
		t.Fatalf("unknown values did not survive as raw strings: %+v", p)
	}
	// The embedded engine update carries the same values, so no consumer sees an empty string instead.
	if p.Update.Kind != "sprint" || p.Update.Status != "archived" || p.Update.MyRole != "any words" {
		t.Fatalf("the embedded update lost the wire values: %+v", p.Update)
	}
}

// The engine reads the embedded kbwire.Update; it must mirror the named fields after every decode, and a payload
// without those fields must not invent values.
func TestKBUpdateEmbeddedUpdateMirrorsNamedFields(t *testing.T) {
	const raw = `{"kind":"projects","id":"p1","project_kind":"long","status":"done","my_role":"maintainer"}`
	var p assistantwire.KBUpdateParams
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	if p.ProjectKind != "long" || p.Status != "done" || p.MyRole != "maintainer" {
		t.Fatalf("named fields: %+v", p)
	}
	if p.Update.Kind != "long" || p.Update.Status != "done" || p.Update.MyRole != "maintainer" {
		t.Fatalf("embedded update: %+v", p.Update)
	}
	var absent assistantwire.KBUpdateParams
	if err := json.Unmarshal([]byte(`{"kind":"projects","id":"p1","summary":"s"}`), &absent); err != nil {
		t.Fatal(err)
	}
	if absent.ProjectKind != "" || absent.Status != "" || absent.MyRole != "" ||
		absent.Update.Kind != "" || absent.Update.Status != "" || absent.Update.MyRole != "" {
		t.Fatalf("absent fields must stay absent: %+v", absent)
	}
}

// kbDecodeParams is strict on purpose: a misspelled field must not silently succeed now that the params decode
// through a custom unmarshaler.
func TestKBUpdateUnknownFieldStillRejected(t *testing.T) {
	for _, raw := range []string{
		`{"kind":"projects","id":"p1","one_line":"fake"}`,
		`{"kind":"projects","id":"p1","project_kindx":"long"}`,
		`{"kind":"projects","id":"p1","myrole":"owner"}`,
	} {
		var p assistantwire.KBUpdateParams
		if err := json.Unmarshal([]byte(raw), &p); err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("%s: unknown field accepted or wrong error: %v", raw, err)
		}
	}
}

func TestKBUpdateUnmarshalRejectsTrailingTokens(t *testing.T) {
	const base = `{"kind":"projects","id":"p1"}`
	for _, raw := range []string{
		base + `{}`,
		base + ` 123`,
		base + ` null`,
	} {
		var p assistantwire.KBUpdateParams
		if err := p.UnmarshalJSON([]byte(raw)); err == nil {
			t.Errorf("%s: trailing token accepted", raw)
		}
	}
}

func TestKBUpdateUnmarshalPreservesReusedReceiverFields(t *testing.T) {
	p := assistantwire.KBUpdateParams{
		Kind:        "projects",
		ID:          "old-id",
		ProjectKind: "long",
		Status:      "done",
		MyRole:      "owner",
	}
	p.Update.Kind = "long"
	p.Update.Status = "done"
	p.Update.MyRole = "owner"
	p.Update.Name = "Old name"
	p.Update.Tags = []string{"kept-tag"}

	if err := json.Unmarshal([]byte(`{"id":"new-id","summary":"New summary"}`), &p); err != nil {
		t.Fatal(err)
	}
	if p.ID != "new-id" || p.Update.Summary != "New summary" {
		t.Fatalf("payload fields were not applied: %+v", p)
	}
	if p.Kind != "projects" || p.ProjectKind != "long" || p.Status != "done" || p.MyRole != "owner" {
		t.Fatalf("omitted outer fields were cleared: %+v", p)
	}
	if p.Update.Kind != "long" || p.Update.Status != "done" || p.Update.MyRole != "owner" {
		t.Fatalf("omitted embedded fields lost their mirrored values: %+v", p.Update)
	}
	if p.Update.Name != "Old name" || len(p.Update.Tags) != 1 || p.Update.Tags[0] != "kept-tag" {
		t.Fatalf("omitted embedded update fields were cleared: %+v", p.Update)
	}
}

func TestKBUpdateUnmarshalPreservesEmbeddedOnlyReusedFields(t *testing.T) {
	var p assistantwire.KBUpdateParams
	p.Update.Kind = "long"
	p.Update.Status = "done"
	p.Update.MyRole = "owner"

	if err := json.Unmarshal([]byte(`{"kind":"projects","id":"p1","summary":"New summary"}`), &p); err != nil {
		t.Fatal(err)
	}
	if p.Update.Kind != "long" || p.Update.Status != "done" || p.Update.MyRole != "owner" {
		t.Fatalf("omitted embedded-only fields were cleared: %+v", p.Update)
	}
}

func TestKBUpdateUnmarshalMirrorsPresentEmptyValues(t *testing.T) {
	var p assistantwire.KBUpdateParams
	p.ProjectKind = "long"
	p.Status = "done"
	p.MyRole = "owner"
	p.Update.Kind = "long"
	p.Update.Status = "done"
	p.Update.MyRole = "owner"

	if err := json.Unmarshal([]byte(`{"kind":"projects","id":"p1","project_kind":"","status":"","my_role":""}`), &p); err != nil {
		t.Fatal(err)
	}
	if p.ProjectKind != "" || p.Status != "" || p.MyRole != "" {
		t.Fatalf("present empty outer fields were not applied: %+v", p)
	}
	if p.Update.Kind != "" || p.Update.Status != "" || p.Update.MyRole != "" {
		t.Fatalf("present empty outer fields were not mirrored: %+v", p.Update)
	}
}

func TestKBUpdateMarshalBackfillsOuterFieldsFromEmbeddedUpdate(t *testing.T) {
	p := assistantwire.KBUpdateParams{Kind: "projects", ID: "p1"}
	p.Update.Kind = "long"
	p.Update.Status = "done"
	p.Update.MyRole = "owner"

	got, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"kind":"projects","id":"p1","project_kind":"long","status":"done","my_role":"owner"}`
	if string(got) != want {
		t.Fatalf("MarshalJSON() = %s, want %s", got, want)
	}

	p.ProjectKind = "short"
	p.Status = "paused"
	p.MyRole = "lead"
	got, err = json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	const wantOuterFirst = `{"kind":"projects","id":"p1","project_kind":"short","status":"paused","my_role":"lead"}`
	if string(got) != wantOuterFirst {
		t.Fatalf("outer fields must take precedence: got %s, want %s", got, wantOuterFirst)
	}
}
