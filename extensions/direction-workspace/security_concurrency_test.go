package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/nwverse/persona/sdk/go/wire"
	"pgregory.net/rapid"
)

func TestSyncAndImportRejectSymlinkCrossDirectionAndWipEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}

	t.Run("sync rejects symlink into sibling direction under shared projects.json", func(t *testing.T) {
		root := t.TempDir()
		s := store(t.TempDir())
		put(t, filepath.Join(root, "projects.json"), `{"directions":{"alpha":{"project_id":"parks"},"beta":{"project_id":"secret-proj"}}}`)
		alpha := filepath.Join(root, "alpha")
		beta := filepath.Join(root, "beta")
		put(t, filepath.Join(alpha, directionFile), `{"workspace_id":"alpha","title":"Alpha"}`)
		put(t, filepath.Join(beta, directionFile), `{"workspace_id":"beta","title":"Beta"}`)
		put(t, filepath.Join(beta, currentFile), "PRIVATE-BETA-SECRET\n")
		if err := os.Symlink(filepath.Join("..", "beta", currentFile), filepath.Join(alpha, currentFile)); err != nil {
			t.Fatal(err)
		}

		if _, err := s.syncDir(alpha); err == nil {
			t.Fatal("syncDir followed symlink into sibling direction")
		}
		if _, err := s.load("alpha"); !os.IsNotExist(err) {
			t.Fatalf("failed syncDir wrote alpha state: %v", err)
		}
	})

	t.Run("sync rejects symlink into wip scratch", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "walk")
		s := store(t.TempDir())
		put(t, filepath.Join(dir, directionFile), `{"workspace_id":"walk","title":"Walk"}`)
		put(t, filepath.Join(dir, wipDir, "secret.txt"), "WIP-SYMLINK-SECRET\n")
		if err := os.Symlink(filepath.Join(wipDir, "secret.txt"), filepath.Join(dir, currentFile)); err != nil {
			t.Fatal(err)
		}

		if _, err := s.syncDir(dir); err == nil {
			t.Fatal("syncDir followed symlink into wip/")
		}
		if _, err := s.load("walk"); !os.IsNotExist(err) {
			t.Fatalf("failed syncDir wrote walk state: %v", err)
		}
	})

	t.Run("sync rejects symlinked direction.json and projects.json", func(t *testing.T) {
		root := t.TempDir()
		s := store(t.TempDir())
		put(t, filepath.Join(root, "real.json"), `{"workspace_id":"walk","title":"Walk"}`)
		dir := filepath.Join(root, "walk")
		check(t, os.MkdirAll(dir, 0700))
		if err := os.Symlink(filepath.Join("..", "real.json"), filepath.Join(dir, directionFile)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.syncDir(dir); err == nil {
			t.Fatal("syncDir followed symlinked direction.json")
		}

		root2 := t.TempDir()
		put(t, filepath.Join(root2, "secret.json"), `{"walk":"parks"}`)
		if err := os.Symlink("secret.json", filepath.Join(root2, "projects.json")); err != nil {
			t.Fatal(err)
		}
		dir2 := filepath.Join(root2, "walk")
		put(t, filepath.Join(dir2, directionFile), `{"workspace_id":"walk","title":"Walk"}`)
		if _, err := s.syncDir(dir2); err == nil {
			t.Fatal("syncDir followed symlinked ancestor projects.json")
		}
	})

	t.Run("import rejects symlinked CURRENT.md into wip or sibling", func(t *testing.T) {
		root := t.TempDir()
		s := store(t.TempDir())
		put(t, filepath.Join(root, "alpha", directionFile), `{"workspace_id":"alpha","title":"Alpha"}`)
		put(t, filepath.Join(root, "alpha", wipDir, "draft.md"), "WIP-SECRET\n")
		if err := os.Symlink(filepath.Join(wipDir, "draft.md"), filepath.Join(root, "alpha", currentFile)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.importPilot(root); err == nil {
			t.Fatal("importPilot followed symlink into wip/")
		}
		if _, err := s.load("alpha"); !os.IsNotExist(err) {
			t.Fatalf("failed importPilot wrote alpha state: %v", err)
		}
	})

	t.Run("load rejects symlinked workspace.json", func(t *testing.T) {
		s := store(t.TempDir())
		target := filepath.Join(t.TempDir(), "outside.json")
		put(t, target, `{"workspace_id":"walk","title":"Outside"}`)
		dir, err := s.dir("walk")
		check(t, err)
		check(t, os.MkdirAll(dir, 0700))
		if err := os.Symlink(target, filepath.Join(dir, "workspace.json")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.load("walk"); err == nil {
			t.Fatal("store.load followed symlinked workspace.json")
		}
	})
}

func TestSyncDerivesWorkspaceIDFromBasename(t *testing.T) {
	root := t.TempDir()
	s := store(t.TempDir())
	put(t, filepath.Join(root, "projects.json"), `{"walk":{"project_id":"parks","project_name":"Parks"}}`)
	dir := filepath.Join(root, "walk")
	put(t, filepath.Join(dir, directionFile), `{}`)
	put(t, filepath.Join(dir, currentFile), "Basename derived brief.\n")
	res, err := s.syncDir(dir)
	check(t, err)
	if res.WorkspaceID != "walk" || !res.Changed {
		t.Fatalf("unexpected sync result: %+v", res)
	}
	w := load(t, s, "walk")
	if w.Project != "parks" || w.Name != "Parks" || w.Current != "Basename derived brief.\n" {
		t.Fatalf("unexpected workspace: %+v", w)
	}
	// Equivalent import from the shared root sees the same projects.json and is a no-op.
	ids, err := s.importPilot(root)
	check(t, err)
	if strings.Join(ids, ",") != "walk" {
		t.Fatalf("importPilot ids = %v", ids)
	}
}

func TestProjectPeersFailsClosedWhenStoreUninitialized(t *testing.T) {
	// Even if a relative "directions" directory exists in CWD, an uninitialized
	// app must refuse instead of reading CWD or silently returning empty results.
	tmp := t.TempDir()
	origWD, err := os.Getwd()
	check(t, err)
	check(t, os.Chdir(tmp))
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	a := &app{}
	if _, err := a.projectPeers(context.Background(), "parks", ""); err == nil {
		t.Fatal("projectPeers succeeded with empty store")
	}

	params := wire.MCPToolCallParams{
		Contribution: peersTool,
		Args:         wire.MCPToolArguments(`{"project_id":"parks"}`),
	}
	if _, err := a.call(context.Background(), mustJSON(t, params)); err == nil {
		t.Fatal("MCP call project_peers succeeded with empty store")
	}
}

func TestInitValidatesBeforeMutatingFilesystem(t *testing.T) {
	t.Run("conflicting existing direction.json does not write scaffold files", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "walk")
		s := store(t.TempDir())
		put(t, filepath.Join(dir, directionFile), `{"workspace_id":"other","title":"Other"}`)

		if _, err := s.initDir(dir, initRequest{WorkspaceID: "walk", Title: "Walk"}); err == nil {
			t.Fatal("initDir adopted conflicting workspace_id")
		}
		for _, name := range []string{currentFile, decisionsFile, historyFile, indexFile, wipDir} {
			if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
				t.Fatalf("failed initDir created %s in foreign direction directory", name)
			}
		}
	})

	t.Run("invalid workspace_id does not create directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "bad..dir")
		s := store(t.TempDir())
		if _, err := s.initDir(dir, initRequest{}); err == nil {
			t.Fatal("initDir accepted invalid workspace_id")
		}
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Fatalf("failed initDir created directory %s", dir)
		}
	})

	t.Run("project_name without project_id is rejected before writing", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "walk")
		s := store(t.TempDir())
		if _, err := s.initDir(dir, initRequest{WorkspaceID: "walk", ProjectName: "Parks"}); err == nil {
			t.Fatal("initDir accepted project_name without project_id")
		}
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Fatalf("failed initDir created directory %s", dir)
		}
	})
}

func TestDecisionSupersessionCyclesRejected(t *testing.T) {
	t.Run("import rejects two-node supersession cycle", func(t *testing.T) {
		root := t.TempDir()
		s := store(t.TempDir())
		put(t, filepath.Join(root, "walk", directionFile), `{"workspace_id":"walk","title":"Walk"}`)
		put(t, filepath.Join(root, "walk", decisionsFile), `| id | decision | status | reason | supersedes_id |
| --- | --- | --- | --- | --- |
| d1 | Choice A | confirmed | Reason A | d2 |
| d2 | Choice B | confirmed | Reason B | d1 |
`)
		if _, err := s.importPilot(root); err == nil {
			t.Fatal("importPilot accepted cyclic supersession")
		}
	})

	t.Run("sync rejects cross-source supersession cycle", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "walk")
		s := store(t.TempDir())
		runInit(t, s, dir, `{"workspace_id":"walk","title":"Walk"}`)
		writeDirectionFiles(t, dir, map[string]string{
			decisionsFile: `| id | decision | status | reason | supersedes_id |
| --- | --- | --- | --- | --- |
| d1 | Choice A | confirmed | Reason A | |
`,
		})
		_, err := s.syncDir(dir)
		check(t, err)
		// Confirm d2 superseding d1 via CLI/review so store has d2 -> d1.
		command(t, s, "decision", "walk", `{"id":"d2","text":"Choice B","status":"confirmed","reason":"Better","supersedes_id":"d1"}`)

		// Now DECISIONS.md edits d1 to supersede d2, closing a cycle d1 -> d2 -> d1.
		writeDirectionFiles(t, dir, map[string]string{
			decisionsFile: `| id | decision | status | reason | supersedes_id |
| --- | --- | --- | --- | --- |
| d1 | Choice A | confirmed | Reason A | d2 |
`,
		})
		if _, err := s.syncDir(dir); err == nil {
			t.Fatal("syncDir accepted cross-source supersession cycle")
		}
		w := load(t, s, "walk")
		if w.find("d2").Status != "confirmed" || w.find("d1").Status != "superseded" {
			t.Fatalf("failed sync mutated decision ledger: %+v", w.Decisions)
		}
	})

	t.Run("mergeDecisions rejects cross-source supersession cycle directly", func(t *testing.T) {
		existing := []decision{
			{ID: "d1", Text: "Choice A", Status: "confirmed", Reason: "R1", Supersedes: "d2"},
			{ID: "d2", Text: "Choice B", Status: "superseded", Reason: "R2"},
		}
		incoming := []decision{
			{ID: "d2", Text: "Choice B", Status: "confirmed", Reason: "R2", Supersedes: "d1"},
		}
		if _, _, err := mergeDecisions(existing, incoming); err == nil {
			t.Fatal("mergeDecisions accepted cross-source supersession cycle")
		}
	})

	t.Run("valid multi-step supersession chain still succeeds", func(t *testing.T) {
		root := t.TempDir()
		s := store(t.TempDir())
		put(t, filepath.Join(root, "walk", directionFile), `{"workspace_id":"walk","title":"Walk"}`)
		put(t, filepath.Join(root, "walk", decisionsFile), `| id | decision | status | reason | supersedes_id |
| --- | --- | --- | --- | --- |
| d1 | V1 | superseded | First | |
| d2 | V2 | superseded | Second | d1 |
| d3 | V3 | confirmed | Third | d2 |
`)
		ids, err := s.importPilot(root)
		check(t, err)
		if strings.Join(ids, ",") != "walk" {
			t.Fatalf("ids = %v", ids)
		}
		w := load(t, s, "walk")
		if w.find("d1").Status != "superseded" || w.find("d2").Status != "superseded" || w.find("d3").Status != "confirmed" {
			t.Fatalf("unexpected chain statuses: %+v", w.Decisions)
		}
	})
}

func TestImportRejectsConflictingProjectAliasesAndInvalidBindings(t *testing.T) {
	cases := []struct {
		name      string
		direction string
		mapping   string
	}{
		{
			name:      "conflicting project_id and project in direction.json",
			direction: `{"workspace_id":"walk","title":"Walk","project_id":"parks","project":"lake"}`,
		},
		{
			name:      "conflicting project_id and project in projects.json",
			direction: `{"workspace_id":"walk","title":"Walk"}`,
			mapping:   `[{"workspace_id":"walk","project_id":"parks","project":"lake"}]`,
		},
		{
			name:      "whitespace-only project_id in direction.json",
			direction: `{"workspace_id":"walk","title":"Walk","project_id":"   "}`,
		},
		{
			name:      "negative binding_revision with project in direction.json",
			direction: `{"workspace_id":"walk","title":"Walk","project_id":"parks","binding_revision":-2}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			s := store(t.TempDir())
			put(t, filepath.Join(root, "walk", directionFile), tc.direction)
			if tc.mapping != "" {
				put(t, filepath.Join(root, "projects.json"), tc.mapping)
			}
			if _, err := s.importPilot(root); err == nil {
				t.Fatalf("importPilot accepted %s", tc.name)
			}
		})
	}
}

func TestImportCountsProjectsJSONAgainstTotalBudget(t *testing.T) {
	root := t.TempDir()
	s := store(t.TempDir())
	// Five distinct 4 MiB projects.json files exceed the 16 MiB total budget.
	pad := strings.Repeat(" ", (4<<20)-32)
	for i := range 5 {
		sub := filepath.Join(root, fmt.Sprintf("g%d", i))
		put(t, filepath.Join(sub, "projects.json"), fmt.Sprintf(`{"w%d":"parks"}%s`, i, pad))
		put(t, filepath.Join(sub, fmt.Sprintf("w%d", i), directionFile), fmt.Sprintf(`{"workspace_id":"w%d","title":"W%d"}`, i, i))
	}
	if _, err := s.importPilot(root); err == nil {
		t.Fatal("importPilot bypassed maxImportTotalBytes via projects.json files")
	}
}

func TestGrantAndPublicationZeroRevisionAndEmptyBriefRefused(t *testing.T) {
	s := store(t.TempDir())
	// Write a damaged workspace.json with binding_revision=0 and a projection grant.
	code := "secret-grant-code"
	dir, err := s.dir("damaged")
	check(t, err)
	check(t, os.MkdirAll(dir, 0700))
	damaged := workspace{
		ID:      "damaged",
		Title:   "Damaged",
		binding: binding{Project: "parks", Revision: 0},
		Handoffs: map[string]grant{
			"": {selection: selection{Brief: "bad empty scope"}, Digest: digest(code)},
		},
		Projection: &grant{
			selection: selection{Brief: "stale rev 0"},
			Digest:    digest(code),
		},
	}
	check(t, os.WriteFile(filepath.Join(dir, "workspace.json"), encoded(t, damaged), 0600))

	w := load(t, s, "damaged")
	if _, err := w.read(access{Workspace: "damaged", Project: "parks", Revision: 0, Code: code}, true); err == nil {
		t.Fatal("allowed projection read with binding_revision=0")
	}
	if _, err := w.read(access{Workspace: "damaged", Scope: "", Code: code}, false); err == nil {
		t.Fatal("allowed handoff read with empty scope")
	}
	if _, err := w.authorize("", selection{Brief: "New"}); err == nil {
		t.Fatal("authorized projection with binding_revision=0")
	}

	// Empty brief in KB projection is skipped by both projectPeers and projectContext.
	blank := workspace{
		ID:      "blank",
		Title:   "Blank",
		binding: binding{Project: "parks", Revision: 1},
		Projection: &grant{
			selection: selection{Brief: "   "},
			Digest:    digest(code),
			KB:        &publicationBinding{Workspace: "blank", Project: "parks", Revision: 1},
		},
	}
	blankDir, err := s.dir("blank")
	check(t, err)
	check(t, os.MkdirAll(blankDir, 0700))
	check(t, os.WriteFile(filepath.Join(blankDir, "workspace.json"), encoded(t, blank), 0600))

	a := &app{store: s}
	raw, err := a.projectContext(context.Background(), json.RawMessage(`{"contribution":"`+projectionTool+`"}`))
	check(t, err)
	rows, ok := raw.([]publication)
	if !ok || len(rows) != 0 {
		t.Fatalf("projectContext emitted empty-brief publication: %+v", raw)
	}
}

func TestCreateAndImportDoNotClobberTitlelessExistingWorkspace(t *testing.T) {
	s := store(t.TempDir())
	dir, err := s.dir("legacy")
	check(t, err)
	check(t, os.MkdirAll(dir, 0700))
	legacy := workspace{
		ID:      "legacy",
		Current: "Do not lose this draft",
	}
	check(t, os.WriteFile(filepath.Join(dir, "workspace.json"), encoded(t, legacy), 0600))

	if _, err := s.run([]string{"create", "legacy"}, strings.NewReader(`{"title":"Overwrite"}`)); err == nil {
		t.Fatal("create overwrote existing titleless workspace")
	}
	if load(t, s, "legacy").Current != "Do not lose this draft" {
		t.Fatal("create clobbered existing workspace data")
	}

	root := t.TempDir()
	put(t, filepath.Join(root, "legacy", directionFile), `{"workspace_id":"legacy","title":"Imported"}`)
	if _, err := s.importPilot(root); err == nil {
		t.Fatal("import overwrote existing titleless workspace")
	}
	if load(t, s, "legacy").Current != "Do not lose this draft" {
		t.Fatal("import clobbered existing workspace data")
	}
}

func TestConcurrentSyncSubmitReviewAndReadsRaceFree(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "walk")
	s := store(t.TempDir())
	runInit(t, s, dir, `{"workspace_id":"walk","title":"Walk","project_id":"parks","project_name":"Parks"}`)
	writeDirectionFiles(t, dir, map[string]string{
		currentFile: "Initial brief.\n",
		decisionsFile: `| id | decision | status | reason | supersedes_id |
| --- | --- | --- | --- | --- |
| base | Keep it simple | confirmed | Clear | |
`,
	})
	_, err := s.syncDir(dir)
	check(t, err)
	workerGrant := command(t, s, "handoff", "walk", `{"scope":"crew","brief":"Work brief","decision_ids":["base"]}`).(access)
	projGrant := command(t, s, "publish", "walk", `{"project_id":"parks","binding_revision":1,"brief":"Initial brief.","decision_ids":["base"],"share_with_kb":true}`).(access)

	a := &app{store: s, locale: "en"}
	var wg sync.WaitGroup
	// Concurrent workers submitting distinct candidates.
	for i := range 8 {
		wg.Go(func() {
			for j := range 4 {
				id := fmt.Sprintf("w%d-c%d", i, j)
				err := s.update("walk", false, func(w *workspace) error {
					return w.submit(workerGrant, candidate{ID: id, Kind: "draft", Text: "PRIVATE-CANDIDATE-" + id})
				})
				if err != nil {
					t.Errorf("submit %s: %v", id, err)
				}
			}
		})
	}
	// Concurrent syncers.
	for range 4 {
		wg.Go(func() {
			for range 6 {
				res, err := s.syncDir(dir)
				if err != nil {
					t.Errorf("syncDir: %v", err)
					return
				}
				if res.WorkspaceID != "walk" || res.CurrentBytes == 0 {
					t.Errorf("syncDir returned incomplete result: %+v", res)
				}
			}
		})
	}
	// Concurrent readers verifying zero private candidate leakage under writes.
	for range 4 {
		wg.Go(func() {
			ctx := context.Background()
			for range 8 {
				w, err := s.load("walk")
				if err != nil {
					t.Errorf("load: %v", err)
					return
				}
				if b, err := w.read(projGrant, true); err != nil {
					t.Errorf("projection read: %v", err)
				} else if strings.Contains(string(encoded(t, b)), "PRIVATE-CANDIDATE") {
					t.Errorf("projection leaked private candidate: %+v", b)
				}
				if peers, err := a.projectPeers(ctx, "parks", ""); err != nil {
					t.Errorf("projectPeers: %v", err)
				} else if strings.Contains(string(encoded(t, peers)), "PRIVATE-CANDIDATE") {
					t.Errorf("projectPeers leaked private candidate: %+v", peers)
				}
				if raw, err := a.projectContext(ctx, json.RawMessage(`{"contribution":"`+projectionTool+`"}`)); err != nil {
					t.Errorf("projectContext: %v", err)
				} else if strings.Contains(string(encoded(t, raw)), "PRIVATE-CANDIDATE") {
					t.Errorf("projectContext leaked private candidate: %v", raw)
				}
			}
		})
	}
	wg.Wait()

	final := load(t, s, "walk")
	if len(final.Candidates) != 32 {
		t.Fatalf("expected 32 committed candidates under concurrent sync/submit, got %d", len(final.Candidates))
	}
}

// TestRapidHandoffAndIsolationStateMachine exercises the workspace grant,
// binding revision, publication, review, and cross-direction isolation state
// machine against an independent reference model across generated command traces.
func TestRapidHandoffAndIsolationStateMachine(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		s := store(t.TempDir())
		command(t, s, "create", "alpha", `{"title":"Alpha"}`)
		command(t, s, "create", "beta", `{"title":"Beta"}`)
		command(t, s, "current", "alpha", `{"text":"PRIVATE-ALPHA-DRAFT"}`)
		command(t, s, "current", "beta", `{"text":"PRIVATE-BETA-DRAFT"}`)
		command(t, s, "decision", "alpha", `{"id":"d1","text":"Confirmed A","reason":"PRIVATE-REASON","status":"confirmed"}`)
		command(t, s, "artifact", "alpha", `{"id":"pub1","summary":"Public A","source":"PRIVATE-SRC-PUB","date":"2026-02-01","status":"ready","public":true}`)
		command(t, s, "artifact", "alpha", `{"id":"priv1","summary":"PRIVATE-ART","source":"PRIVATE-SRC","date":"2026-02-01","status":"new"}`)

		var (
			project           string
			revision          int
			activeProj        *access
			staleProjs        []access
			kbShared          bool
			activeHandoffs    = map[string]access{}
			revokedHandoffs   []access
			pendingCandidates = map[string]string{} // "scope/id" -> text
		)

		a := &app{store: s, locale: "en"}
		steps := rapid.IntRange(5, 25).Draw(rt, "steps")
		for step := 0; step < steps; step++ {
			action := rapid.IntRange(0, 6).Draw(rt, fmt.Sprintf("action-%d", step))
			switch action {
			case 0: // bind / rebind / unbind
				nextProj := rapid.SampledFrom([]string{"", "parks", "lake"}).Draw(rt, fmt.Sprintf("proj-%d", step))
				if nextProj != project {
					if activeProj != nil {
						staleProjs = append(staleProjs, *activeProj)
						activeProj = nil
					}
					kbShared = false
					project = nextProj
					revision++
				}
				command(t, s, "bind", "alpha", fmt.Sprintf(`{"project_id":%q}`, nextProj))
			case 1: // publish (with or without KB sharing)
				if project == "" {
					continue
				}
				share := rapid.Bool().Draw(rt, fmt.Sprintf("share-%d", step))
				if activeProj != nil {
					staleProjs = append(staleProjs, *activeProj)
				}
				briefText := fmt.Sprintf("Published brief step %d", step)
				payload := fmt.Sprintf(`{"project_id":%q,"binding_revision":%d,"brief":%q,"decision_ids":["d1"],"artifact_ids":["pub1"],"share_with_kb":%t}`, project, revision, briefText, share)
				k := command(t, s, "publish", "alpha", payload).(access)
				activeProj = &k
				kbShared = share
			case 2: // unpublish
				if activeProj != nil {
					staleProjs = append(staleProjs, *activeProj)
					activeProj = nil
				}
				kbShared = false
				command(t, s, "unpublish", "alpha", "")
			case 3: // issue/rotate handoff
				scope := rapid.SampledFrom([]string{"w1", "w2"}).Draw(rt, fmt.Sprintf("scope-%d", step))
				if old, ok := activeHandoffs[scope]; ok {
					revokedHandoffs = append(revokedHandoffs, old)
				}
				k := command(t, s, "handoff", "alpha", fmt.Sprintf(`{"scope":%q,"brief":"Task %d","decision_ids":["d1"],"artifact_ids":["pub1"]}`, scope, step)).(access)
				activeHandoffs[scope] = k
			case 4: // revoke handoff
				scope := rapid.SampledFrom([]string{"w1", "w2"}).Draw(rt, fmt.Sprintf("rscope-%d", step))
				if old, ok := activeHandoffs[scope]; ok {
					revokedHandoffs = append(revokedHandoffs, old)
					delete(activeHandoffs, scope)
				}
				command(t, s, "revoke", "alpha", fmt.Sprintf(`{"scope":%q}`, scope))
			case 5: // submit candidate through active handoff
				scope := rapid.SampledFrom([]string{"w1", "w2"}).Draw(rt, fmt.Sprintf("sscope-%d", step))
				k, ok := activeHandoffs[scope]
				if !ok {
					continue
				}
				cid := fmt.Sprintf("c%d", step)
				text := fmt.Sprintf("PRIVATE-CANDIDATE-%d", step)
				err := s.update("alpha", false, func(w *workspace) error {
					return w.submit(k, candidate{ID: cid, Kind: "draft", Text: text})
				})
				if err != nil {
					rt.Fatalf("active grant submit failed: %v", err)
				}
				pendingCandidates[scope+"/"+cid] = text
			case 6: // reject one pending candidate
				for key := range pendingCandidates {
					parts := strings.SplitN(key, "/", 2)
					command(t, s, "reject", "alpha", fmt.Sprintf(`{"scope":%q,"id":%q}`, parts[0], parts[1]))
					delete(pendingCandidates, key)
					break
				}
			}

			// Verify ALL security and isolation invariants after every step.
			w := load(t, s, "alpha")
			if w.Project != project || w.Revision != revision {
				rt.Fatalf("binding mismatch: got (%q,%d), want (%q,%d)", w.Project, w.Revision, project, revision)
			}
			for _, stale := range staleProjs {
				if _, err := w.read(stale, true); err == nil {
					rt.Fatalf("stale projection grant %+v still accepted", stale)
				}
			}
			for _, rev := range revokedHandoffs {
				if _, err := w.read(rev, false); err == nil {
					rt.Fatalf("revoked handoff grant %+v still accepted", rev)
				}
			}
			if activeProj != nil {
				view, err := w.read(*activeProj, true)
				if err != nil {
					rt.Fatalf("active projection grant rejected: %v", err)
				}
				blob := string(encoded(t, view))
				for _, secret := range []string{"PRIVATE-ALPHA-DRAFT", "PRIVATE-BETA-DRAFT", "PRIVATE-ART", "PRIVATE-SRC", "PRIVATE-CANDIDATE"} {
					if strings.Contains(blob, secret) {
						rt.Fatalf("projection leaked %q: %s", secret, blob)
					}
				}
				// Cross-direction isolation: alpha's grant must never read beta.
				beta := load(t, s, "beta")
				cross := *activeProj
				cross.Workspace = "beta"
				if _, err := beta.read(cross, true); err == nil {
					rt.Fatal("alpha projection grant worked on beta")
				}
			}
			// Check KB context and project peers match kbShared exactly.
			ctx := context.Background()
			rawCtx, err := a.projectContext(ctx, json.RawMessage(`{"contribution":"`+projectionTool+`"}`))
			if err != nil {
				rt.Fatalf("projectContext: %v", err)
			}
			pubs := rawCtx.([]publication)
			if kbShared != (len(pubs) == 1) {
				rt.Fatalf("kbShared=%v but projectContext returned %d rows", kbShared, len(pubs))
			}
			if project != "" {
				peers, err := a.projectPeers(ctx, project, "")
				if err != nil {
					rt.Fatalf("projectPeers: %v", err)
				}
				if kbShared != (len(peers) == 1) {
					rt.Fatalf("kbShared=%v but projectPeers(%q) returned %d rows", kbShared, project, len(peers))
				}
				// Wrong project must always return zero peers.
				otherProject := "lake"
				if project == "lake" {
					otherProject = "parks"
				}
				otherPeers, err := a.projectPeers(ctx, otherProject, "")
				if err != nil {
					rt.Fatalf("projectPeers(%q): %v", otherProject, err)
				}
				if len(otherPeers) != 0 {
					rt.Fatalf("cross-project peer leak into %q: %+v", otherProject, otherPeers)
				}
			}
		}
	})
}

// TestMultiSeedDecisionSupersessionAcyclicityProperty runs deterministic
// multi-seed graph generation against validateDecisions to verify that every
// accepted supersession graph is acyclic and every retired predecessor is
// marked superseded.
func TestMultiSeedDecisionSupersessionAcyclicityProperty(t *testing.T) {
	seeds := []uint64{1, 7, 42, 99, 1337, 20261230, 88888, 999999}
	statuses := []string{"confirmed", "superseded", "proposed", "withdrawn"}
	for _, seed := range seeds {
		rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
		for trial := 0; trial < 25; trial++ {
			n := 2 + rng.IntN(6)
			ds := make([]decision, n)
			for i := 0; i < n; i++ {
				sup := ""
				if rng.IntN(3) != 0 {
					sup = fmt.Sprintf("d%d", rng.IntN(n))
				}
				ds[i] = decision{
					ID:         fmt.Sprintf("d%d", i),
					Text:       fmt.Sprintf("Decision %d", i),
					Status:     statuses[rng.IntN(len(statuses))],
					Reason:     "Reason",
					Supersedes: sup,
				}
			}
			// Independent oracle: check whether active supersession edges contain any cycle
			// or self-loop or invalid target.
			byID := make(map[string]decision, n)
			for _, d := range ds {
				byID[d.ID] = d
			}
			wantErr := false
			for _, d := range ds {
				if d.Supersedes == d.ID {
					wantErr = true
					break
				}
				if d.Supersedes == "" || (d.Status != "confirmed" && d.Status != "superseded") {
					continue
				}
				prior, ok := byID[d.Supersedes]
				if !ok || (prior.Status != "confirmed" && prior.Status != "superseded") {
					wantErr = true
					break
				}
			}
			if !wantErr {
				for _, d := range ds {
					seen := map[string]bool{}
					cur := d
					for cur.Supersedes != "" && (cur.Status == "confirmed" || cur.Status == "superseded") {
						if seen[cur.ID] {
							wantErr = true
							break
						}
						seen[cur.ID] = true
						cur = byID[cur.Supersedes]
					}
					if wantErr {
						break
					}
				}
			}

			gotCopy := append([]decision(nil), ds...)
			err := validateDecisions(gotCopy)
			if (err != nil) != wantErr {
				t.Fatalf("seed=%d trial=%d err=%v wantErr=%v ds=%+v", seed, trial, err, wantErr, ds)
			}
			if err == nil {
				// Every active supersession target must be retired as superseded.
				gotByID := make(map[string]decision, n)
				for _, d := range gotCopy {
					gotByID[d.ID] = d
				}
				for _, d := range gotCopy {
					if d.Supersedes != "" && (d.Status == "confirmed" || d.Status == "superseded") {
						if gotByID[d.Supersedes].Status != "superseded" {
							t.Fatalf("seed=%d trial=%d target %s not marked superseded", seed, trial, d.Supersedes)
						}
					}
				}
			}
		}
	}
}

