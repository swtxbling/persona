package assistantwire

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"

	"github.com/nwverse/persona/sdk/go/wire"
	"github.com/nwverse/persona/server/internal/buswire"
	"github.com/nwverse/persona/server/internal/kbwire"
	"github.com/nwverse/persona/server/internal/wireids"
)

// Extension-facing knowledge-base calls. The hub checks the extension's granted scope before forwarding these.
const (
	MethodKBList   = "kb.list"
	MethodKBGet    = "kb.get"
	MethodKBDay    = "kb.day"
	MethodKBSearch = "kb.search"
	MethodKBUpdate = "kb.update"
	// MethodKBRecent lists what came in from every source since a time, newest first (#6100).
	MethodKBRecent = "kb.recent"
	// MethodKBExtensionUpdate is how the manager hands the assistant an extension's kb.update: with the extension's
	// id, which the extension cannot set (KBExtensionUpdate). Not on the extensions' allowlist.
	MethodKBExtensionUpdate = "kb.extension_update"
	// MethodKBExtensionDay adds sent provenance after the extension manager checks sent.read.
	MethodKBExtensionDay        = "kb.extension_day"
	MethodKBProviderCheckpoint  = "kb.provider_import_checkpoint"
	MethodKBProviderSentMarkers = "kb.provider_sent_markers"
	// CodeKBConflict: an extension's kb.update touches fields the user or another extension holds; data is
	// KBConflict.
	CodeKBConflict = "conflict"
)

// KBEntityKind is a knowledge-base entity kind accepted by the KB RPC contract.
// Unknown values remain representable so a newer peer's kind can make a lossless wire round trip.
type KBEntityKind string

// Valid reports whether k is an entity kind this version accepts.
func (k KBEntityKind) Valid() bool {
	switch k {
	case "projects", "chats", "people", "docs", "meetings", "events", "recordings", "topics":
		return true
	}
	return false
}

// String returns the kind as it is on the wire.
func (k KBEntityKind) String() string { return string(k) }

// KBEntityID identifies one knowledge-base entity. It is opaque and never parsed.
type KBEntityID string

// Valid reports whether the id carries a value; the empty id names no entity.
func (id KBEntityID) Valid() bool { return id != "" }

// String returns the ID as it is on the wire.
func (id KBEntityID) String() string { return string(id) }

// KBProjectKind is the project kind a kb.update names (short or long).
// Unknown values remain representable so a newer peer's kind can make a lossless wire round trip.
type KBProjectKind string

// Valid reports whether k is a project kind this version accepts.
func (k KBProjectKind) Valid() bool {
	switch k {
	case "short", "long":
		return true
	}
	return false
}

// String returns the kind as it is on the wire.
func (k KBProjectKind) String() string { return string(k) }

// KBUpdateStatus is the status a kb.update writes: people use active, ignored or self, projects active, paused,
// done or ignored.
// Unknown values remain representable so a newer peer's status can make a lossless wire round trip.
type KBUpdateStatus string

// Valid reports whether s is a status this version accepts.
func (s KBUpdateStatus) Valid() bool {
	switch s {
	case "active", "paused", "done", "ignored", "self":
		return true
	}
	return false
}

// String returns the status as it is on the wire.
func (s KBUpdateStatus) String() string { return string(s) }

// KBMyRole is the writer's own role in a project. It is free text, not a closed set: Valid only reports whether the
// update carries a role, and the empty value keeps the current one.
type KBMyRole string

// Valid reports whether the role carries a value.
func (r KBMyRole) Valid() bool { return r != "" }

// String returns the role as it is on the wire.
func (r KBMyRole) String() string { return string(r) }

var (
	KBListMethod            = buswire.Method[KBListParams, KBListResult]{Name: MethodKBList}
	KBRecentMethod          = buswire.Method[KBRecentParams, KBRecentResult]{Name: MethodKBRecent}
	KBGetMethod             = buswire.Method[KBGetParams, KBGetResult]{Name: MethodKBGet}
	KBDayMethod             = buswire.Method[KBDayParams, KBDayResult]{Name: MethodKBDay}
	KBExtensionDayMethod    = buswire.Method[KBDayParams, KBDayResult]{Name: MethodKBExtensionDay}
	KBSearchMethod          = buswire.Method[KBSearchParams, KBSearchResult]{Name: MethodKBSearch}
	KBUpdateMethod          = buswire.Method[KBUpdateParams, KBUpdateResult]{Name: MethodKBUpdate}
	KBExtensionUpdateMethod = buswire.Method[KBExtensionUpdate, KBUpdateResult]{Name: MethodKBExtensionUpdate}

	KBProviderCheckpointMethod  = buswire.Method[KBProviderRequest, wire.KBImportCheckpointResult]{Name: MethodKBProviderCheckpoint}
	KBProviderSentMarkersMethod = buswire.Method[KBProviderRequest, wire.KBSentMarkersResult]{Name: MethodKBProviderSentMarkers}
)

// KBProviderRequest is the manager's authenticated installation and its bounded query.
// InstalledAt identifies the installation across process restarts and upgrades.
type KBProviderRequest struct {
	Extension   wireids.ExtensionID `json:"extension"`
	StorageID   wireids.ExtensionID `json:"storage_id"`
	InstalledAt string              `json:"installed_at"`
	Params      KBImportQuery       `json:"params"`
}

// KBImportQuery holds the only selectors forwarded from the SDK: kb.sent_markers' params as the schema has them
// (KBSentMarkersParams: day and approval always there). A checkpoint takes an empty object and forwards the zero query;
// a marker page must supply a day and its approval.
type KBImportQuery struct {
	Day      string `json:"day"`
	Approval string `json:"approval"`
	After    int    `json:"after,omitempty"`
}

// KBExtensionUpdate is an extension's kb.update params as it sent them, and who it is.
type KBExtensionUpdate struct {
	StorageID wireids.ExtensionID `json:"storage_id,omitempty"`
	Extension string              `json:"extension"`
	Params    json.RawMessage     `json:"params"`
}

func (x KBExtensionUpdate) StorageKey() string {
	if x.StorageID != "" {
		return x.StorageID.String()
	}
	return x.Extension
}

// KBConflict is the data of a conflict error: field → its holder ("user" or "ext:<id>"); fields of a linked entity
// are "<kind>/<id>.<field>".
type KBConflict struct {
	Owners map[string]string `json:"owners"`
}

type KBListParams struct {
	Kind   KBEntityKind `json:"kind"`
	Tag    string       `json:"tag,omitempty"`
	Limit  int          `json:"limit,omitempty"`  // default 30, at most 200
	Offset int          `json:"offset,omitempty"` // default 0; pages reflect the current ranking, without a snapshot
	Since  string       `json:"since,omitempty"`  // RFC 3339: only entities updated at or after it
}

type KBListResult struct {
	Items      []kbwire.Entry `json:"items"`
	Tags       []string       `json:"tags"`
	Total      int            `json:"total"`
	NextOffset *int           `json:"next_offset,omitempty"`
}

type KBRecentParams struct {
	Since      string   `json:"since"`                 // RFC 3339, required
	Until      string   `json:"until,omitempty"`       // RFC 3339: before it; none is now
	Kinds      []string `json:"kinds,omitempty"`       // default chats, docs, meetings, events, recordings
	Limit      int      `json:"limit,omitempty"`       // default 50, at most 200
	Offset     int      `json:"offset,omitempty"`      // default 0
	ByModified bool     `json:"by_modified,omitempty"` // filter and sort by ModifiedAt (falling back to Updated)
}

type KBRecentResult struct {
	Items      []kbwire.Entry `json:"items"`
	Total      int            `json:"total"`
	NextOffset *int           `json:"next_offset,omitempty"`
}

type KBGetParams struct {
	Kind        KBEntityKind `json:"kind"`
	ID          KBEntityID   `json:"id"`
	RecentChars *int         `json:"recent_chars,omitempty"` // default 12000; 0 omits recent messages; at most 20000
}

type KBGetResult struct {
	Detail *kbwire.Detail `json:"detail"`
}

type KBDayParams struct {
	ID  KBEntityID `json:"id"`
	Day string     `json:"day"` // YYYY-MM-DD in the knowledge base's time zone
}

type KBDayResult struct {
	SentOrigin string              `json:"sent_origin"` // available, missing_scope, or unavailable
	Day        string              `json:"day"`
	Messages   []kbwire.DayMessage `json:"messages"` // n is the first source-file line, 1-based
	Prev       string              `json:"prev"`
	Next       string              `json:"next"`
}

type KBSearchParams struct {
	Query    string `json:"query"`
	Messages *bool  `json:"messages,omitempty"` // default true
	Limit    int    `json:"limit,omitempty"`    // default 40, at most 200
}

type KBSearchResult struct {
	Hits []kbwire.Hit `json:"hits"`
}

type KBUpdateParams struct {
	Kind KBEntityKind `json:"kind"`
	ID   KBEntityID   `json:"id"`
	kbwire.Update
	// ProjectKind, Status and MyRole shadow the embedded kbwire.Update string fields that share their JSON names,
	// so the RPC contract carries named types. UnmarshalJSON mirrors each value back into the embedded update the
	// knowledge-base engine reads. The embedded strings stay the engine-level values and are not part of this
	// contract's typing slice.
	ProjectKind KBProjectKind  `json:"project_kind,omitempty"`
	Status      KBUpdateStatus `json:"status,omitempty"`
	MyRole      KBMyRole       `json:"my_role,omitempty"`
	// Evidence: what the written values rest on, kept as the provenance of the fields this write holds (at most 20).
	Evidence []kbwire.Evidence `json:"evidence,omitempty"`
	// Unlock: fields this extension holds that it hands back to the built-in pipeline (unlocking pinned clears it).
	Unlock []string `json:"unlock,omitempty"`
}

// UnmarshalJSON keeps the strict decoding kbDecodeParams relies on (an unknown field is an error), rejects trailing
// tokens as json.Unmarshal does, and preserves fields of a reused receiver that the payload omits. It then mirrors the
// three named fields into the embedded kbwire.Update, so the values the wire carried reach the engine through either
// the typed fields or the embedded strings.
func (p *KBUpdateParams) UnmarshalJSON(data []byte) error {
	type plain KBUpdateParams
	out := plain(*p)
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return err
	}
	var trailing struct{}
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return errors.New("json: unexpected non-whitespace token after the KBUpdateParams value")
		}
		return err
	}
	*p = KBUpdateParams(out)
	// Decode the shadow keys separately only to tell an omitted key from a present empty value. This preserves a
	// reused receiver's embedded-only values while keeping ordinary json.Unmarshal overwrite semantics.
	var present struct {
		ProjectKind json.RawMessage `json:"project_kind"`
		Status      json.RawMessage `json:"status"`
		MyRole      json.RawMessage `json:"my_role"`
	}
	if err := json.Unmarshal(data, &present); err != nil {
		return err
	}
	if present.ProjectKind != nil {
		p.Update.Kind = string(p.ProjectKind)
	}
	if present.Status != nil {
		p.Update.Status = string(p.Status)
	}
	if present.MyRole != nil {
		p.Update.MyRole = string(p.MyRole)
	}
	return nil
}

// MarshalJSON keeps the generated JSON shape while filling the outer typed fields from an embedded kbwire.Update that
// Go callers populated directly. The outer fields still take precedence when both layers carry a value.
func (p KBUpdateParams) MarshalJSON() ([]byte, error) {
	type plain KBUpdateParams
	out := plain(p)
	if out.ProjectKind == "" && out.Update.Kind != "" {
		out.ProjectKind = KBProjectKind(out.Update.Kind)
	}
	if out.Status == "" && out.Update.Status != "" {
		out.Status = KBUpdateStatus(out.Update.Status)
	}
	if out.MyRole == "" && out.Update.MyRole != "" {
		out.MyRole = KBMyRole(out.Update.MyRole)
	}
	return json.Marshal(out)
}

type KBUpdateResult struct {
	ID KBEntityID `json:"id"`
	// Before: the previous value of each field the update wrote (null when unset; summary is the old text, profile the
	// extension's own profile before), for undo.
	Before map[string]json.RawMessage `json:"before,omitempty"`
	// Ignored: fields the update carried that its kind does not use, not applied, each with why.
	Ignored []kbwire.IgnoredField `json:"ignored,omitempty"`
}
