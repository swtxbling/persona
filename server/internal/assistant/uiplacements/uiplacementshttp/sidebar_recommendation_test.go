package uiplacementshttp

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestPublicSidebarRecommendationKeepsAcceptedLayoutUntilScopedAdoption(t *testing.T) {
	const (
		hub                                             = "example-hub"
		conversations assistantwire.UIPlacementRegionID = "core/navigation.sidebar-conversations"
		agents        assistantwire.UIPlacementRegionID = "core/navigation.sidebar-agents"
		footer        assistantwire.UIPlacementRegionID = "core/navigation.sidebar-footer"
		regular       assistantwire.UIPlacementScope    = "web:regular"
		compact       assistantwire.UIPlacementScope    = "web:compact"
		create        assistantwire.UIPlacementID       = "core/navigation.conversation-create"
		display       assistantwire.UIPlacementID       = "core/navigation.conversation-display"
	)
	oldConversations := assistantwire.UIPlacementBucket{
		Scope: "global", RegionID: conversations, Limit: new(5),
		Entries: []assistantwire.UIPlacementEntry{
			hostedPlacement(display, "pinned", "web"),
			hostedPlacement(create, "pinned", "web"),
		},
	}
	accepted := assistantwire.UIPlacementLayout{
		Owner:    assistantwire.UIPlacementOwnerRef{Kind: assistantwire.UIPlacementOwnerKindHubPublic, HubScope: hub, ManagerID: "carrier"},
		Revision: "accepted-before-sidebar-expansion",
		Baseline: []assistantwire.UIPlacementBucket{oldConversations},
		Overrides: []assistantwire.UIPlacementBucket{{
			Scope: regular, RegionID: conversations, Limit: new(3),
			Entries: []assistantwire.UIPlacementEntry{{ID: create, Visibility: "hidden"}},
			Order:   []assistantwire.UIPlacementID{create, display},
		}},
	}
	store := &platformtest.MemStore{}
	key := settingKey(accepted.Owner)
	original := encode(t, accepted)
	store.SetRaw(key, original)
	mux := http.NewServeMux()
	var published []assistantwire.UIPlacementInvalidation
	Routes(muxBinder(mux), "carrier", func() Store { return store }, func(_ context.Context, event assistantwire.UIPlacementInvalidation) {
		published = append(published, event)
	}, nil)
	get := func() assistantwire.UIPlacementState {
		t.Helper()
		return response[assistantwire.UIPlacementState](t,
			uiPlacementRequest(mux, http.MethodGet, assistantwire.UIPlacementsPath, hub, "full", nil), http.StatusOK)
	}
	checkOriginal := func() {
		t.Helper()
		if raw, _ := store.Raw(key); !bytes.Equal(raw, original) {
			t.Fatal("the accepted sidebar layout was rewritten")
		}
	}

	before := get()
	checkOriginal()
	// Reconstruct the catalog before the sidebar expansion to get the digest a previous preview would use.
	var oldCatalog []assistantwire.UIPlacementBucket
	for _, bucket := range before.Recommendation.Baseline {
		switch bucket.RegionID {
		case conversations:
			oldCatalog = append(oldCatalog, oldConversations)
		case agents, footer:
		default:
			oldCatalog = append(oldCatalog, bucket)
		}
	}
	oldDigest := recommendation(oldCatalog).Digest
	if before.Recommendation.Digest == oldDigest {
		t.Fatal("the sidebar expansion did not change the recommendation digest")
	}

	patch := assistantwire.UIPlacementPatch{Owner: accepted.Owner, Revision: accepted.Revision, Operations: []assistantwire.UIPlacementOp{{
		Op: assistantwire.UIPlacementOpAdoptRecommendation, Revision: accepted.Revision, RecommendationDigest: oldDigest,
		Confirmed: []assistantwire.UIPlacementConfirmation{
			{Target: assistantwire.UIPlacementTarget{Scope: regular, RegionID: conversations, ID: "core/navigation.conversation-view-all"}, Leaf: assistantwire.UIPlacementLeafBinding},
			{Target: assistantwire.UIPlacementTarget{Scope: regular, RegionID: agents, ID: "core/navigation.sidebar-agents-section"}, Leaf: assistantwire.UIPlacementLeafBinding},
			{Target: assistantwire.UIPlacementTarget{Scope: compact, RegionID: footer, ID: "core/navigation.sidebar-usage"}, Leaf: assistantwire.UIPlacementLeafBinding},
		},
	}}}
	send := func() *httptest.ResponseRecorder {
		t.Helper()
		return uiPlacementRequest(mux, http.MethodPatch, assistantwire.UIPlacementsPath, hub, "full", encode(t, patch))
	}
	rejected := response[assistantwire.UIPlacementRejection](t, send(), http.StatusConflict)
	if rejected.Code != assistantwire.UIPlacementRejectCodeRecommendationConflict || !rejected.Reread || len(published) != 0 {
		t.Fatalf("stale recommendation produced rejection %+v and %d invalidations", rejected, len(published))
	}
	checkOriginal()

	patch.Operations[0].RecommendationDigest = before.Recommendation.Digest
	receipt := response[assistantwire.UIPlacementReceipt](t, send(), http.StatusOK)
	after := get()
	if after.Layout.Revision == before.Layout.Revision || after.Layout.Revision != receipt.Layout.Revision ||
		len(published) != 1 || published[0].Revision != after.Layout.Revision ||
		!slices.Equal(published[0].Scopes, []assistantwire.UIPlacementScope{regular, compact}) {
		t.Fatalf("adoption did not commit and invalidate both confirmed scopes: revision %q, receipt %q, invalidations %+v",
			after.Layout.Revision, receipt.Layout.Revision, published)
	}

	regularConversations := []string{"core/navigation.conversation-create=hidden", "core/navigation.conversation-display=pinned"}
	compactConversations := []string{"core/navigation.conversation-display=pinned", "core/navigation.conversation-create=pinned"}
	for _, tc := range []struct {
		scope         assistantwire.UIPlacementScope
		region        assistantwire.UIPlacementRegionID
		before, after []string
	}{
		{regular, conversations, regularConversations, append(slices.Clone(regularConversations), "core/navigation.conversation-view-all=pinned")},
		{compact, conversations, compactConversations, compactConversations},
		{regular, agents, nil, []string{"core/navigation.sidebar-agents-section=pinned"}},
		{compact, agents, nil, nil},
		{regular, footer, nil, nil},
		{compact, footer, nil, []string{"core/navigation.sidebar-usage=pinned"}},
	} {
		if got := placementsOn(before.Effective, tc.scope, tc.region, "web"); !slices.Equal(got, tc.before) {
			t.Errorf("%s %s before adoption = %v, want %v", tc.scope, tc.region, got, tc.before)
		}
		if got := placementsOn(after.Effective, tc.scope, tc.region, "web"); !slices.Equal(got, tc.after) {
			t.Errorf("%s %s after adoption = %v, want %v", tc.scope, tc.region, got, tc.after)
		}
	}
	for scope, limit := range map[assistantwire.UIPlacementScope]int{regular: 3, compact: 5} {
		index := slices.IndexFunc(after.Effective, func(bucket assistantwire.UIPlacementBucket) bool {
			return bucket.Scope == scope && bucket.RegionID == conversations
		})
		if index < 0 || after.Effective[index].Limit == nil || *after.Effective[index].Limit != limit {
			t.Errorf("%s conversation limit changed after adoption, want %d", scope, limit)
		}
	}
}

func TestConversationRowDecorationsDefaultHiddenAndAdoptPerScope(t *testing.T) {
	const (
		hub                                             = "example-hub"
		conversations assistantwire.UIPlacementRegionID = "core/navigation.sidebar-conversations"
		badge         assistantwire.UIPlacementID       = "core/navigation.conversation-row-direction-badge"
		machine       assistantwire.UIPlacementID       = "core/navigation.conversation-row-machine"
		origin        assistantwire.UIPlacementID       = "core/navigation.conversation-row-origin"
		regular       assistantwire.UIPlacementScope    = "web:regular"
		compact       assistantwire.UIPlacementScope    = "web:compact"
	)

	// 1. Fresh installs hide all three decorations on Web and offer only origin and the badge on iOS.
	freshStore := &platformtest.MemStore{}
	freshMux := http.NewServeMux()
	Routes(muxBinder(freshMux), "carrier", func() Store { return freshStore }, nil, nil)
	fresh := response[assistantwire.UIPlacementState](t,
		uiPlacementRequest(freshMux, http.MethodGet, assistantwire.UIPlacementsPath, hub, "full", nil), http.StatusOK)
	for _, scope := range []assistantwire.UIPlacementScope{regular, compact} {
		got := placementsOn(fresh.Effective, scope, conversations, "web")
		for _, id := range []assistantwire.UIPlacementID{machine, origin, badge} {
			if !slices.Contains(got, id.String()+"=hidden") {
				t.Errorf("%s fresh install placements = %v, want %s=hidden", scope, got, id)
			}
		}
	}
	for _, tc := range []struct {
		scope assistantwire.UIPlacementScope
		want  string
	}{
		{"android:compact", badge.String() + "=hidden"},
		{"android:regular", badge.String() + "=hidden"},
		{"harmony:compact", badge.String() + "=hidden"},
		{"harmony:regular", badge.String() + "=hidden"},
		{"ios:compact", origin.String() + "=hidden " + badge.String() + "=hidden"},
		{"ios:regular", origin.String() + "=hidden " + badge.String() + "=hidden"},
		{"macos:regular", badge.String() + "=hidden"},
	} {
		host, _, _ := strings.Cut(tc.scope.String(), ":")
		got := placementsOn(fresh.Effective, tc.scope, conversations, host)
		if want := strings.Fields(tc.want); !slices.Equal(got, want) {
			t.Errorf("%s fresh install placements = %v, want %v", tc.scope, got, want)
		}
	}

	// 2. An upgraded Hub leaves the accepted layout untouched until each decoration is adopted.
	owner := assistantwire.UIPlacementOwnerRef{Kind: assistantwire.UIPlacementOwnerKindHubPublic, HubScope: hub, ManagerID: "carrier"}
	accepted := assistantwire.UIPlacementLayout{
		Owner:    owner,
		Revision: "accepted-before-conversation-row-decorations",
		Baseline: []assistantwire.UIPlacementBucket{{
			Scope: "global", RegionID: conversations, Limit: new(5),
			Entries: []assistantwire.UIPlacementEntry{
				web("core/navigation.conversation-row-todo-tag", pinned),
				web("core/navigation.conversation-row-timestamp", pinned),
			},
		}},
	}
	store := &platformtest.MemStore{}
	key, original := settingKey(owner), encode(t, accepted)
	store.SetRaw(key, original)
	mux := http.NewServeMux()
	Routes(muxBinder(mux), "carrier", func() Store { return store }, func(context.Context, assistantwire.UIPlacementInvalidation) {}, nil)
	get := func() assistantwire.UIPlacementState {
		t.Helper()
		return response[assistantwire.UIPlacementState](t,
			uiPlacementRequest(mux, http.MethodGet, assistantwire.UIPlacementsPath, hub, "full", nil), http.StatusOK)
	}

	before := get()
	if raw, _ := store.Raw(key); !bytes.Equal(raw, original) {
		t.Fatal("adding conversation-row recommendations rewrote the accepted layout")
	}
	wantBefore := []string{"core/navigation.conversation-row-todo-tag=pinned", "core/navigation.conversation-row-timestamp=pinned"}
	for _, scope := range []assistantwire.UIPlacementScope{regular, compact} {
		if got := placementsOn(before.Effective, scope, conversations, "web"); !slices.Equal(got, wantBefore) {
			t.Fatalf("%s before adoption = %v, want %v", scope, got, wantBefore)
		}
	}

	// 3. Adoption and pinning on web:regular leave web:compact untouched.
	targets := []assistantwire.UIPlacementTarget{
		{Scope: regular, RegionID: conversations, ID: machine},
		{Scope: regular, RegionID: conversations, ID: origin},
		{Scope: regular, RegionID: conversations, ID: badge},
	}
	adopt := assistantwire.UIPlacementOp{
		Op:                   assistantwire.UIPlacementOpAdoptRecommendation,
		Revision:             before.Layout.Revision,
		RecommendationDigest: before.Recommendation.Digest,
	}
	for _, target := range targets {
		adopt.Confirmed = append(adopt.Confirmed, assistantwire.UIPlacementConfirmation{
			Target: target, Leaf: assistantwire.UIPlacementLeafBinding,
		})
	}
	operations := []assistantwire.UIPlacementOp{adopt}
	for i := range targets {
		operations = append(operations, assistantwire.UIPlacementOp{
			Op: assistantwire.UIPlacementOpSetVisibility, Target: &targets[i], Visibility: pinned,
		})
	}
	response[assistantwire.UIPlacementReceipt](t, uiPlacementRequest(mux, http.MethodPatch, assistantwire.UIPlacementsPath, hub, "full", encode(t, assistantwire.UIPlacementPatch{
		Owner: owner, Revision: before.Layout.Revision, Operations: operations,
	})), http.StatusOK)

	after := get()
	wantRegularAfter := append(slices.Clone(wantBefore), machine.String()+"=pinned", origin.String()+"=pinned", badge.String()+"=pinned")
	if got := placementsOn(after.Effective, regular, conversations, "web"); !slices.Equal(got, wantRegularAfter) {
		t.Fatalf("%s after adoption+pin = %v, want %v", regular, got, wantRegularAfter)
	}
	if got := placementsOn(after.Effective, compact, conversations, "web"); !slices.Equal(got, wantBefore) {
		t.Fatalf("%s after regular-only adoption = %v, want %v", compact, got, wantBefore)
	}

	// 4. iOS adopts origin on one form factor without adding machine or changing the other form factor.
	iosTarget := assistantwire.UIPlacementTarget{Scope: "ios:compact", RegionID: conversations, ID: origin}
	response[assistantwire.UIPlacementReceipt](t, uiPlacementRequest(mux, http.MethodPatch, assistantwire.UIPlacementsPath, hub, "full", encode(t, assistantwire.UIPlacementPatch{
		Owner: owner, Revision: after.Layout.Revision,
		Operations: []assistantwire.UIPlacementOp{
			{
				Op: assistantwire.UIPlacementOpAdoptRecommendation, Revision: after.Layout.Revision, RecommendationDigest: after.Recommendation.Digest,
				Confirmed: []assistantwire.UIPlacementConfirmation{{Target: iosTarget, Leaf: assistantwire.UIPlacementLeafBinding}},
			},
			{Op: assistantwire.UIPlacementOpSetVisibility, Target: &iosTarget, Visibility: pinned},
		},
	})), http.StatusOK)
	afterIOS := get()
	if got, want := placementsOn(afterIOS.Effective, "ios:compact", conversations, "ios"), []string{origin.String() + "=pinned"}; !slices.Equal(got, want) {
		t.Errorf("ios:compact after origin adoption = %v, want %v", got, want)
	}
	if got := placementsOn(afterIOS.Effective, "ios:regular", conversations, "ios"); len(got) != 0 {
		t.Errorf("ios:regular after compact-only adoption = %v, want no entries", got)
	}
	if got := placementsOn(afterIOS.Effective, regular, conversations, "web"); !slices.Equal(got, wantRegularAfter) {
		t.Errorf("%s after iOS adoption = %v, want %v", regular, got, wantRegularAfter)
	}
}
