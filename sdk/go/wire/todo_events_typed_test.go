package wire

import (
	"encoding/json"
	"reflect"
	"testing"
)

// The ten fields that todos.schema.json used to carry as bare strings now carry named IDs and closed enum types.
// These tests lock that typing and pin the wire bytes to exactly what the bare strings wrote: the extension protocol
// does not change, only the Go and TypeScript names on either side of the same JSON.

// legacyTodoEventThread is TodoEventThread as the wire held it before its chat and thread ids had types of their own.
type legacyTodoEventThread struct {
	Channel  string `json:"channel"`
	ChatID   string `json:"chat_id"`
	ThreadID string `json:"thread_id"`
	Title    string `json:"title"`
}

// legacyTodoEventResponsible is TodoEventResponsible with the pre-typing string fields.
type legacyTodoEventResponsible struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	MachineID string `json:"machine_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// legacyTodoChangedEvent is TodoChangedEvent as published extensions were written against it.
type legacyTodoChangedEvent struct {
	ID          string                      `json:"id"`
	Title       string                      `json:"title"`
	Thread      *legacyTodoEventThread      `json:"thread,omitempty"`
	Done        bool                        `json:"done,omitempty"`
	Supervisor  string                      `json:"supervisor,omitempty"`
	Kind        string                      `json:"kind,omitempty"`
	Responsible *legacyTodoEventResponsible `json:"responsible,omitempty"`
	ExternalRun *TodoEventExternalRun       `json:"external_run,omitempty"`
	What        string                      `json:"what"`
}

// legacyTodoEventDecision is TodoEventDecision with the pre-typing string fields.
type legacyTodoEventDecision struct {
	ID           string `json:"id"`
	Question     string `json:"question"`
	Choice       string `json:"choice"`
	Reason       string `json:"reason,omitempty"`
	Source       string `json:"source"`
	SupersedesID string `json:"supersedes_id,omitempty"`
}

// legacyTodoDecisionEvent is TodoDecisionEvent as published extensions were written against it.
type legacyTodoDecisionEvent struct {
	ID       string                  `json:"id"`
	Title    string                  `json:"title"`
	Thread   *legacyTodoEventThread  `json:"thread,omitempty"`
	Decision legacyTodoEventDecision `json:"decision"`
}

// TestTodoEventFieldTypes is a compile-time and reflection lock on the ten formerly bare fields. A return to string
// (or a different named type) fails here instead of silently reopening the ratchet.
func TestTodoEventFieldTypes(t *testing.T) {
	// The composite literals alone fail to compile if a field stops holding its named type.
	_ = TodoChangedEvent{ID: TodoID(""), Kind: TodoChangedEventKind("")}
	_ = TodoDecisionEvent{ID: TodoID("")}
	_ = TodoEventDecision{ID: TodoEventDecisionID(""), SupersedesID: TodoEventDecisionID("")}
	_ = TodoEventResponsible{
		Kind: TodoEventResponsibleKind(""), MachineID: MachineID(""), SessionID: SessionID(""),
	}
	_ = TodoEventThread{ChatID: TodoEventChatID(""), ThreadID: TodoEventThreadID("")}

	cases := []struct {
		parent reflect.Type
		field  string
		want   reflect.Type
	}{
		{reflect.TypeOf(TodoChangedEvent{}), "ID", reflect.TypeFor[TodoID]()},
		{reflect.TypeOf(TodoChangedEvent{}), "Kind", reflect.TypeFor[TodoChangedEventKind]()},
		{reflect.TypeOf(TodoDecisionEvent{}), "ID", reflect.TypeFor[TodoID]()},
		{reflect.TypeOf(TodoEventDecision{}), "ID", reflect.TypeFor[TodoEventDecisionID]()},
		{reflect.TypeOf(TodoEventDecision{}), "SupersedesID", reflect.TypeFor[TodoEventDecisionID]()},
		{reflect.TypeOf(TodoEventResponsible{}), "Kind", reflect.TypeFor[TodoEventResponsibleKind]()},
		{reflect.TypeOf(TodoEventResponsible{}), "MachineID", reflect.TypeFor[MachineID]()},
		{reflect.TypeOf(TodoEventResponsible{}), "SessionID", reflect.TypeFor[SessionID]()},
		{reflect.TypeOf(TodoEventThread{}), "ChatID", reflect.TypeFor[TodoEventChatID]()},
		{reflect.TypeOf(TodoEventThread{}), "ThreadID", reflect.TypeFor[TodoEventThreadID]()},
	}
	for _, c := range cases {
		got, ok := c.parent.FieldByName(c.field)
		if !ok {
			t.Fatalf("%s has no field %s", c.parent.Name(), c.field)
		}
		if got.Type != c.want {
			t.Errorf("%s.%s is %s, want %s", c.parent.Name(), c.field, got.Type, c.want)
		}
	}
}

// TestTodoEventIDsString locks the wire-string accessor every generated ID carries.
func TestTodoEventIDsString(t *testing.T) {
	for in, v := range map[string]fmtStringer{
		"todo_1": TodoID("todo_1"),
		"m-1":    MachineID("m-1"),
		"s-1":    SessionID("s-1"),
		"oc_1":   TodoEventChatID("oc_1"),
		"omt_1":  TodoEventThreadID("omt_1"),
		"dec_1":  TodoEventDecisionID("dec_1"),
	} {
		if got := v.String(); got != in {
			t.Errorf("%T.String() = %q, want %q", v, got, in)
		}
	}
}

// fmtStringer is the String accessor the generated ID types share.
type fmtStringer interface{ String() string }

// TestTodoChangedEventKindClosed locks the closed set, its order, and the counterexamples Valid must reject. The
// empty value is omitted on the wire (the field is omitempty), so it is not a member of the closed set.
func TestTodoChangedEventKindClosed(t *testing.T) {
	want := []TodoChangedEventKind{TodoChangedEventKindConcern}
	if !reflect.DeepEqual(TodoChangedEventKinds, want) {
		t.Fatalf("TodoChangedEventKinds = %v, want %v", TodoChangedEventKinds, want)
	}
	if !TodoChangedEventKindConcern.Valid() {
		t.Error("concern must be Valid")
	}
	for _, raw := range []TodoChangedEventKind{"", "task", "unknown", "CONCERN", "concern "} {
		if raw.Valid() {
			t.Errorf("%q must not be Valid", string(raw))
		}
	}
}

// TestTodoEventResponsibleKindClosed does the same for the responsible-party enum.
func TestTodoEventResponsibleKindClosed(t *testing.T) {
	want := []TodoEventResponsibleKind{TodoEventResponsibleKindSession, TodoEventResponsibleKindPerson}
	if !reflect.DeepEqual(TodoEventResponsibleKinds, want) {
		t.Fatalf("TodoEventResponsibleKinds = %v, want %v", TodoEventResponsibleKinds, want)
	}
	if !TodoEventResponsibleKindSession.Valid() || !TodoEventResponsibleKindPerson.Valid() {
		t.Error("session and person must be Valid")
	}
	for _, raw := range []TodoEventResponsibleKind{"", "robot", "Session", "PERSON", "person "} {
		if raw.Valid() {
			t.Errorf("%q must not be Valid", string(raw))
		}
	}
}

// TestTodoEventsExactJSONBytes pins the exact bytes of fully populated events: named types must marshal exactly what
// the bare strings did, field order and omitempty rules included, and a round trip keeps those bytes.
func TestTodoEventsExactJSONBytes(t *testing.T) {
	changed := TodoChangedEvent{
		ID:    TodoID("todo_1"),
		Title: "Ship",
		Thread: &TodoEventThread{
			Channel: "feishu", ChatID: TodoEventChatID("oc_1"),
			ThreadID: TodoEventThreadID("omt_1"), Title: "Release",
		},
		Done:       true,
		Supervisor: "main",
		Kind:       TodoChangedEventKindConcern,
		Responsible: &TodoEventResponsible{
			Kind: TodoEventResponsibleKindSession, Name: "nightly",
			MachineID: MachineID("m_1"), SessionID: SessionID("s_1"),
		},
		What: "updated",
	}
	wantChanged := `{"id":"todo_1","title":"Ship","thread":{"channel":"feishu","chat_id":"oc_1","thread_id":"omt_1","title":"Release"},"done":true,"supervisor":"main","kind":"concern","responsible":{"kind":"session","name":"nightly","machine_id":"m_1","session_id":"s_1"},"what":"updated"}`
	assertGoldenRoundTrip(t, "TodoChangedEvent", changed, wantChanged)

	decision := TodoDecisionEvent{
		ID:    TodoID("todo_1"),
		Title: "Ship",
		Thread: &TodoEventThread{
			Channel: "feishu", ChatID: TodoEventChatID("oc_1"),
			ThreadID: TodoEventThreadID("omt_1"), Title: "Release",
		},
		Decision: TodoEventDecision{
			ID: TodoEventDecisionID("dec_1"), Question: "Which branch", Choice: "main",
			Reason: "small", Source: "thread", SupersedesID: TodoEventDecisionID("dec_0"),
		},
	}
	wantDecision := `{"id":"todo_1","title":"Ship","thread":{"channel":"feishu","chat_id":"oc_1","thread_id":"omt_1","title":"Release"},"decision":{"id":"dec_1","question":"Which branch","choice":"main","reason":"small","source":"thread","supersedes_id":"dec_0"}}`
	assertGoldenRoundTrip(t, "TodoDecisionEvent", decision, wantDecision)
}

// TestTodoEventsSparseAndZeroBytes pins the minimal shapes, including the zero value: required scalar fields stay
// present empty, optional ones stay out, exactly as the bare strings behaved.
func TestTodoEventsSparseAndZeroBytes(t *testing.T) {
	cases := []struct {
		name string
		v    any
		want string
	}{
		{"zero changed", TodoChangedEvent{}, `{"id":"","title":"","what":""}`},
		{"sparse changed", TodoChangedEvent{ID: TodoID("todo_1"), Title: "x", What: "created"},
			`{"id":"todo_1","title":"x","what":"created"}`},
		{"zero decision event", TodoDecisionEvent{},
			`{"id":"","title":"","decision":{"id":"","question":"","choice":"","source":""}}`},
		{"sparse decision", TodoDecisionEvent{
			ID:    TodoID("todo_1"),
			Title: "x",
			Decision: TodoEventDecision{
				ID: TodoEventDecisionID("dec_1"), Question: "q", Choice: "c", Source: "manual",
			},
		}, `{"id":"todo_1","title":"x","decision":{"id":"dec_1","question":"q","choice":"c","source":"manual"}}`},
		{"responsible without hints", TodoEventResponsible{Kind: TodoEventResponsibleKindPerson, Name: "Sam"},
			`{"kind":"person","name":"Sam"}`},
		{"thread", TodoEventThread{Channel: "feishu", ChatID: TodoEventChatID("oc_1"), ThreadID: TodoEventThreadID("omt_1"), Title: "t"},
			`{"channel":"feishu","chat_id":"oc_1","thread_id":"omt_1","title":"t"}`},
	}
	for _, c := range cases {
		out, err := json.Marshal(c.v)
		if err != nil {
			t.Fatalf("%s: marshal: %v", c.name, err)
		}
		if string(out) != c.want {
			t.Errorf("%s: wrote %s, want %s", c.name, out, c.want)
		}
	}
}

// TestTypedAndLegacyEventsWriteTheSameBytes is the byte-compatibility proof: over populated, sparse and edge-shaped
// payloads, the typed events and the pre-typing legacy mirrors decode and encode the same JSON bytes.
func TestTypedAndLegacyEventsWriteTheSameBytes(t *testing.T) {
	payloads := []string{
		`{"id":"todo_1","title":"Ship","thread":{"channel":"feishu","chat_id":"oc_1","thread_id":"omt_1","title":"Release"},"done":true,"supervisor":"main","kind":"concern","responsible":{"kind":"session","name":"nightly","machine_id":"m_1","session_id":"s_1"},"what":"updated"}`,
		`{"id":"todo_1","title":"x","what":"created"}`,
		`{"id":"","title":"","what":""}`,
		`{"id":"todo_1","title":"x","what":"updated","kind":"future_kind"}`,
		`{"id":null,"title":"x","what":"updated","kind":null}`,
		`{"id":"todo_1","title":"x","what":"updated","thread":null,"responsible":{"kind":"robot","name":"R2","machine_id":null,"session_id":null}}`,
	}
	for _, in := range payloads {
		var typed TodoChangedEvent
		if err := json.Unmarshal([]byte(in), &typed); err != nil {
			t.Fatalf("typed unmarshal %s: %v", in, err)
		}
		var legacy legacyTodoChangedEvent
		if err := json.Unmarshal([]byte(in), &legacy); err != nil {
			t.Fatalf("legacy unmarshal %s: %v", in, err)
		}
		typedOut, err := json.Marshal(typed)
		if err != nil {
			t.Fatalf("typed marshal: %v", err)
		}
		legacyOut, err := json.Marshal(legacy)
		if err != nil {
			t.Fatalf("legacy marshal: %v", err)
		}
		if string(typedOut) != string(legacyOut) {
			t.Errorf("changed %s:\n typed  %s\n legacy %s", in, typedOut, legacyOut)
		}
	}

	decisionPayloads := []string{
		`{"id":"todo_1","title":"Ship","thread":{"channel":"feishu","chat_id":"oc_1","thread_id":"omt_1","title":"Release"},"decision":{"id":"dec_1","question":"q","choice":"c","reason":"r","source":"thread","supersedes_id":"dec_0"}}`,
		`{"id":"todo_1","title":"x","decision":{"id":"dec_1","question":"q","choice":"c","source":"manual"}}`,
		`{"id":"todo_1","title":"x","decision":{"id":null,"question":"q","choice":"c","source":"manual","supersedes_id":null}}`,
	}
	for _, in := range decisionPayloads {
		var typed TodoDecisionEvent
		if err := json.Unmarshal([]byte(in), &typed); err != nil {
			t.Fatalf("typed unmarshal %s: %v", in, err)
		}
		var legacy legacyTodoDecisionEvent
		if err := json.Unmarshal([]byte(in), &legacy); err != nil {
			t.Fatalf("legacy unmarshal %s: %v", in, err)
		}
		typedOut, _ := json.Marshal(typed)
		legacyOut, _ := json.Marshal(legacy)
		if string(typedOut) != string(legacyOut) {
			t.Errorf("decision %s:\n typed  %s\n legacy %s", in, typedOut, legacyOut)
		}
	}
}

// TestTodoEventUnknownEnumsPassThrough pins forward compatibility: a value this side does not know is kept verbatim,
// reported as not Valid, never rejected, and written back on the wire unchanged. The types have no UnmarshalJSON, so
// the standard string decode applies.
func TestTodoEventUnknownEnumsPassThrough(t *testing.T) {
	var changed TodoChangedEvent
	in := `{"id":"todo_1","title":"x","kind":"future_kind","what":"updated"}`
	if err := json.Unmarshal([]byte(in), &changed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if string(changed.Kind) != "future_kind" || changed.Kind.Valid() {
		t.Fatalf("unknown kind = %q (Valid=%v), want the raw string kept and not Valid", changed.Kind, changed.Kind.Valid())
	}
	out, err := json.Marshal(changed)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(out) != in {
		t.Errorf("unknown kind round trip wrote %s, want %s", out, in)
	}

	var responsible TodoEventResponsible
	rin := `{"kind":"robot","name":"R2"}`
	if err := json.Unmarshal([]byte(rin), &responsible); err != nil {
		t.Fatalf("unmarshal responsible: %v", err)
	}
	if string(responsible.Kind) != "robot" || responsible.Kind.Valid() {
		t.Fatalf("unknown responsible kind = %q (Valid=%v)", responsible.Kind, responsible.Kind.Valid())
	}
	if out, _ := json.Marshal(responsible); string(out) != rin {
		t.Errorf("unknown responsible kind round trip wrote %s, want %s", out, rin)
	}
}

// TestTodoEventScalarNull pins encoding/json's scalar null semantics for the named types: null never errors, never
// overwrites a scalar with a value, and omitted/empty optional IDs and enums stay off the wire.
func TestTodoEventScalarNull(t *testing.T) {
	var changed TodoChangedEvent
	if err := json.Unmarshal([]byte(`{"id":null,"title":"x","what":"updated","kind":null}`), &changed); err != nil {
		t.Fatalf("null scalars: %v", err)
	}
	if changed.ID != "" || changed.Kind != "" {
		t.Fatalf("null scalars must leave zero values, got id=%q kind=%q", changed.ID, changed.Kind)
	}

	var responsible TodoEventResponsible
	if err := json.Unmarshal([]byte(`{"kind":"person","name":"Sam","machine_id":null,"session_id":null}`), &responsible); err != nil {
		t.Fatalf("null optional ids: %v", err)
	}
	if responsible.MachineID != "" || responsible.SessionID != "" {
		t.Fatalf("null optional ids must leave zero values, got %+v", responsible)
	}
	out, err := json.Marshal(responsible)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if want := `{"kind":"person","name":"Sam"}`; string(out) != want {
		t.Errorf("empty optional ids wrote %s, want %s", out, want)
	}

	var withThread TodoChangedEvent
	if err := json.Unmarshal([]byte(`{"id":"todo_1","title":"x","what":"updated","thread":null}`), &withThread); err != nil {
		t.Fatalf("null thread: %v", err)
	}
	if withThread.Thread != nil {
		t.Fatalf("null thread must decode to nil, got %+v", withThread.Thread)
	}

	// A null over an already populated scalar keeps the existing value, the standard string behavior.
	pre := TodoChangedEvent{ID: TodoID("todo_1"), Title: "x", What: "updated", Kind: TodoChangedEventKindConcern}
	if err := json.Unmarshal([]byte(`{"id":null,"kind":null}`), &pre); err != nil {
		t.Fatalf("null over populated scalars: %v", err)
	}
	if pre.ID != TodoID("todo_1") || pre.Kind != TodoChangedEventKindConcern {
		t.Fatalf("null must not overwrite populated scalars, got id=%q kind=%q", pre.ID, pre.Kind)
	}
}

func assertGoldenRoundTrip(t *testing.T, name string, v any, want string) {
	t.Helper()
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("%s marshal: %v", name, err)
	}
	if string(out) != want {
		t.Fatalf("%s wrote %s\n want %s", name, out, want)
	}
	decoded := reflect.New(reflect.TypeOf(v))
	if err := json.Unmarshal(out, decoded.Interface()); err != nil {
		t.Fatalf("%s unmarshal: %v", name, err)
	}
	if !reflect.DeepEqual(decoded.Elem().Interface(), v) {
		t.Fatalf("%s round trip changed the value:\n got  %#v\n want %#v", name, decoded.Elem().Interface(), v)
	}
	again, err := json.Marshal(decoded.Interface())
	if err != nil || string(again) != want {
		t.Fatalf("%s second marshal = %s (%v), want %s", name, again, err, want)
	}
}
