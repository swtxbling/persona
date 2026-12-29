package main

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
)

// Directory-backed workspaces keep their live Markdown files outside the
// extension data directory. sync ingests those files idempotently; unlike
// import it tolerates in-place edits and merges them with grants and
// candidates that live in workspace.json. The wip/ tree is never read: only
// the fixed direction files below are opened.
const (
	directionFile = "direction.json"
	currentFile   = "CURRENT.md"
	decisionsFile = "DECISIONS.md"
	historyFile   = "HISTORY.md"
	indexFile     = "INDEX.md"
	wipDir        = "wip"
)

type initRequest struct {
	WorkspaceID string `json:"workspace_id"`
	Title       string `json:"title"`
	Project     string `json:"project_id"`
	ProjectName string `json:"project_name"`
}

type initResult struct {
	WorkspaceID string   `json:"workspace_id"`
	Title       string   `json:"title"`
	Created     []string `json:"created"`
	Existing    []string `json:"existing,omitempty"`
}

type syncResult struct {
	WorkspaceID         string `json:"workspace_id"`
	CurrentBytes        int    `json:"current_bytes"`
	Decisions           int    `json:"decisions"`
	Artifacts           int    `json:"artifacts"`
	Changed             bool   `json:"changed"`
	ProjectionRefreshed bool   `json:"projection_refreshed,omitempty"`
}

// resolveExternalDir canonicalizes an existing directory. A missing leaf is
// resolved through its nearest existing ancestor so path overlap checks still
// work before init creates the directory.
func resolveExternalDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	parent := abs
	for {
		if _, err := os.Lstat(parent); err == nil {
			break
		} else if errors.Is(err, os.ErrNotExist) {
			parent = filepath.Dir(parent)
			continue
		} else {
			return "", err
		}
	}
	real, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(parent, abs)
	if err != nil {
		return "", err
	}
	return filepath.Join(real, rel), nil
}

func resolveStoreDir(s store) (string, error) {
	if s == "" {
		return "", errors.New("set PERSONA_EXTENSION_DATA")
	}
	abs, err := filepath.Abs(string(s))
	if err != nil {
		return "", err
	}
	parent := abs
	for {
		if _, err := os.Lstat(parent); err == nil {
			break
		} else if errors.Is(err, os.ErrNotExist) {
			parent = filepath.Dir(parent)
			continue
		} else {
			return "", err
		}
	}
	real, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(parent, abs)
	if err != nil {
		return "", err
	}
	return filepath.Join(real, rel), nil
}

// ensureSeparate rejects a pilot/source tree nested inside the extension
// data directory or vice versa. It mirrors importPilot's boundary.
func ensureSeparate(src, dst string) error {
	if rel, err := filepath.Rel(src, dst); err != nil || filepath.IsLocal(rel) {
		return errors.New("data directory must be outside the direction directory")
	}
	if rel, err := filepath.Rel(filepath.Join(dst, "directions"), src); err != nil || filepath.IsLocal(rel) {
		return errors.New("direction directory overlaps workspace storage")
	}
	return nil
}

func (s store) initDir(dir string, req initRequest) (initResult, error) {
	src, err := resolveExternalDir(dir)
	if err != nil {
		return initResult{}, err
	}
	dst, err := resolveStoreDir(s)
	if err != nil {
		return initResult{}, err
	}
	if err = ensureSeparate(src, dst); err != nil {
		return initResult{}, err
	}
	id := strings.TrimSpace(req.WorkspaceID)
	if id == "" {
		id = filepath.Base(src)
	}
	if !validID.MatchString(id) {
		return initResult{}, errors.New("workspace_id must be 1-96 ASCII letters, digits, underscores or hyphens")
	}
	project := strings.TrimSpace(req.Project)
	projectName := strings.TrimSpace(req.ProjectName)
	if req.Project != "" && project == "" || project == "" && projectName != "" {
		return initResult{}, errors.New("invalid project")
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = id
	}
	// If the directory already exists, validate any existing direction.json
	// before creating scaffold files or wip/ so a mismatch never mutates a
	// foreign direction directory.
	if info, statErr := os.Stat(src); statErr == nil {
		if !info.IsDir() {
			return initResult{}, errors.New("direction path is not a directory")
		}
		checkRoot, err := os.OpenRoot(src)
		if err != nil {
			return initResult{}, err
		}
		err = verifyDirectionIdentity(checkRoot, filepath.Base(src), id)
		closeErr := checkRoot.Close()
		if err != nil {
			return initResult{}, err
		}
		if closeErr != nil {
			return initResult{}, closeErr
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return initResult{}, statErr
	}

	if err = os.MkdirAll(src, 0755); err != nil {
		return initResult{}, err
	}
	root, err := os.OpenRoot(src)
	if err != nil {
		return initResult{}, err
	}
	defer root.Close()

	result := initResult{WorkspaceID: id, Title: title}

	// Minimal direction.json: the importer also accepts the "project" alias
	// and ancestor projects.json, but the scaffold writes the canonical keys.
	fileMeta := struct {
		WorkspaceID string `json:"workspace_id"`
		Title       string `json:"title"`
		Project     string `json:"project_id,omitempty"`
		ProjectName string `json:"project_name,omitempty"`
		Revision    int    `json:"binding_revision,omitempty"`
	}{
		WorkspaceID: id,
		Title:       title,
		Project:     project,
		ProjectName: projectName,
	}
	if fileMeta.Project != "" {
		fileMeta.Revision = 1
	}
	metaRaw, err := json.MarshalIndent(fileMeta, "", "  ")
	if err != nil {
		return result, err
	}
	scaffold := map[string][]byte{
		directionFile: append(metaRaw, '\n'),
		currentFile:   []byte("# Current\n\nOne screen only: active goal, current state, next step and blockers. Move older timeline entries to HISTORY.md.\n"),
		decisionsFile: []byte("# Decisions\n\n| id | decision | status | reason | supersedes_id |\n| --- | --- | --- | --- | --- |\n"),
		historyFile:   []byte("# History\n\nOlder timeline entries rolled from CURRENT.md.\n"),
		indexFile:     []byte("# Artifact index\n\n| id | summary | source | status | date |\n| --- | --- | --- | --- | --- |\n"),
	}
	for _, name := range []string{directionFile, currentFile, decisionsFile, historyFile, indexFile} {
		f, openErr := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if errors.Is(openErr, os.ErrExist) {
			result.Existing = append(result.Existing, name)
			continue
		}
		if openErr != nil {
			return result, openErr
		}
		_, writeErr := f.Write(scaffold[name])
		if closeErr := f.Close(); writeErr == nil {
			writeErr = closeErr
		}
		if writeErr != nil {
			return result, writeErr
		}
		result.Created = append(result.Created, name)
	}
	if err = root.Mkdir(wipDir, 0755); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return result, err
		}
		info, lerr := root.Lstat(wipDir)
		if lerr != nil {
			return result, lerr
		}
		if !info.IsDir() {
			return result, errors.New("wip path is not a directory")
		}
	}
	// Re-verify direction.json in case another writer created it concurrently.
	if err = verifyDirectionIdentity(root, filepath.Base(src), id); err != nil {
		return result, err
	}
	return result, nil
}

func verifyDirectionIdentity(root *os.Root, fallbackBase, wantID string) error {
	raw, err := readRegularFromRoot(root, directionFile, nil)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var existing pilotMeta
	if err = json.Unmarshal(raw, &existing); err != nil {
		return err
	}
	// Stable ID precedence matches parsePilotFromRoot and the documented contract.
	if cmpID := cmpOr(existing.Stable, existing.Workspace, existing.Direction, existing.ID, fallbackBase); cmpID != wantID {
		return errors.New("existing direction.json names a different workspace_id")
	}
	return nil
}

// mappingRoot finds the nearest ancestor carrying projects.json. Mapping
// files are only ever parsed for binding metadata; their path values are
// never opened.
func mappingRoot(src string) (string, string, bool) {
	cur := src
	for {
		if info, err := os.Lstat(filepath.Join(cur, "projects.json")); err == nil && !info.IsDir() {
			rel, err := filepath.Rel(cur, src)
			if err == nil {
				return cur, rel, true
			}
			return cur, ".", true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", "", false
		}
		cur = parent
	}
}

func (s store) syncDir(dir string) (syncResult, error) {
	if s == "" {
		return syncResult{}, errors.New("set PERSONA_EXTENSION_DATA")
	}
	src, err := resolveExternalDir(dir)
	if err != nil {
		return syncResult{}, err
	}
	if info, err := os.Stat(src); err != nil {
		return syncResult{}, err
	} else if !info.IsDir() {
		return syncResult{}, errors.New("direction directory not found")
	}
	dst, err := resolveStoreDir(s)
	if err != nil {
		return syncResult{}, err
	}
	if err = ensureSeparate(src, dst); err != nil {
		return syncResult{}, err
	}
	// Confine all direction file reads strictly to src so symlinks cannot
	// escape into sibling directions even when an ancestor projects.json exists.
	dirRoot, err := os.OpenRoot(src)
	if err != nil {
		return syncResult{}, err
	}
	defer dirRoot.Close()

	var total int64
	mapDir, mapRel, hasMap := mappingRoot(src)
	readMapping := func(_ string) ([]byte, string, error) {
		if !hasMap {
			return nil, "", fs.ErrNotExist
		}
		mapRoot, err := os.OpenRoot(mapDir)
		if err != nil {
			return nil, "", err
		}
		defer mapRoot.Close()
		raw, err := readRegularFromRoot(mapRoot, "projects.json", &total)
		if err != nil {
			return nil, "", err
		}
		return raw, filepath.ToSlash(mapRel), nil
	}
	incoming, err := parsePilotFromRoot(dirRoot, ".", filepath.Base(src), readMapping, &total)
	if err != nil {
		return syncResult{}, err
	}
	result := syncResult{WorkspaceID: incoming.ID}
	err = s.update(incoming.ID, true, func(w *workspace) error {
		changed, refreshed, mergeErr := mergeSynced(w, incoming)
		if mergeErr != nil {
			return mergeErr
		}
		result.CurrentBytes = len(w.Current)
		result.Decisions = len(w.Decisions)
		result.Artifacts = len(w.Index)
		if !changed {
			return unchanged
		}
		result.Changed = true
		result.ProjectionRefreshed = refreshed
		return nil
	})
	if err != nil {
		return syncResult{}, err
	}
	return result, nil
}

// mergeSynced applies directory content onto the store while preserving
// candidates, worker grants and the KB projection selection. The directory
// owns the brief and the decisions/artifact rows it lists; store-only rows
// (approved through MCP/CLI) are retained. It reports whether the stored state
// changed and whether the active KB brief was refreshed.
func mergeSynced(w *workspace, in workspace) (changed, refreshed bool, err error) {
	before := *w
	if in.Title != "" && w.Title != in.Title {
		w.Title = in.Title
	}
	// A non-empty binding in the directory is authoritative. A project or
	// display-name change goes through bind, which bumps the revision and
	// drops the projection; an unchanged binding keeps the live revision and
	// stamp even if an external mapping advertises another revision.
	if in.Project != "" || in.Name != "" {
		if w.Project != in.Project || w.Name != in.Name {
			if err = w.bind(in.Project, in.Name); err != nil {
				return false, false, err
			}
		}
	}
	if w.Current != in.Current {
		w.Current = in.Current
	}
	var decisions []decision
	if decisions, _, err = mergeDecisions(w.Decisions, in.Decisions); err != nil {
		return false, false, err
	}
	w.Decisions = decisions
	var artifacts []artifact
	if artifacts, _ = mergeArtifacts(w.Index, in.Index); err != nil {
		return false, false, err
	}
	w.Index = artifacts
	if w.Imported != in.Imported {
		w.Imported = in.Imported
	}
	if w.Projection != nil && w.Projection.Digest != "" && w.Projection.KB != nil &&
		*w.Projection.KB == w.publicationBinding() &&
		w.Project != "" && validProjectID(w.Project) && w.Revision > 0 &&
		strings.TrimSpace(w.Current) != "" && w.Projection.Brief != w.Current {
		// Refresh only the shared brief text. The grant digest, KB stamp and
		// selected IDs stay untouched; selected decisions and artifacts are
		// resolved from current records on every read.
		w.Projection.Brief = w.Current
		refreshed = true
	}
	// before shares the Projection pointer, so a brief-only mutation is
	// invisible to DeepEqual; refreshed is the authoritative signal.
	changed = refreshed || !reflect.DeepEqual(before, *w)
	return changed, refreshed, nil
}

func mergeDecisions(existing, incoming []decision) ([]decision, bool, error) {
	out := append([]decision(nil), existing...)
	index := make(map[string]int, len(out))
	for i := range out {
		index[out[i].ID] = i
	}
	changed := false
	for _, d := range incoming {
		if i, ok := index[d.ID]; ok {
			if out[i] != d {
				out[i] = d
				changed = true
			}
			continue
		}
		index[d.ID] = len(out)
		out = append(out, d)
		changed = true
	}
	if err := validateDecisions(out); err != nil {
		return nil, false, err
	}
	return out, changed, nil
}

// validateDecisions mirrors the DECISIONS.md parser rules for the merged
// set, including cross-source supersession and cycle rejection. It mutates
// statuses only on the copy it is given.
func validateDecisions(ds []decision) error {
	byID := make(map[string]int, len(ds))
	for i, d := range ds {
		if !validID.MatchString(d.ID) || strings.TrimSpace(d.Text) == "" || strings.TrimSpace(d.Reason) == "" {
			return errors.New("invalid decision")
		}
		if d.Status != "confirmed" && d.Status != "proposed" && d.Status != "withdrawn" && d.Status != "superseded" {
			return errors.New("invalid decision status")
		}
		if d.Supersedes == d.ID {
			return errors.New("invalid supersession")
		}
		if _, dup := byID[d.ID]; dup {
			return errors.New("duplicate decision ID")
		}
		byID[d.ID] = i
	}
	activeEdge := func(d decision) (int, bool) {
		if d.Supersedes == "" || (d.Status != "confirmed" && d.Status != "superseded") {
			return -1, false
		}
		idx, ok := byID[d.Supersedes]
		return idx, ok
	}
	for i, d := range ds {
		if d.Supersedes == "" || (d.Status != "confirmed" && d.Status != "superseded") {
			continue
		}
		priorIdx, ok := byID[d.Supersedes]
		if !ok || priorIdx == i || (ds[priorIdx].Status != "confirmed" && ds[priorIdx].Status != "superseded") {
			return errors.New("invalid supersession")
		}
	}
	// Reject supersession cycles (e.g., A -> B -> A) so every active
	// replacement chain terminates cleanly.
	state := make([]uint8, len(ds)) // 0=unvisited, 1=visiting, 2=visited
	for i := range ds {
		if state[i] != 0 {
			continue
		}
		var path []int
		cur := i
		for {
			next, ok := activeEdge(ds[cur])
			if !ok {
				break
			}
			if state[cur] == 2 {
				break
			}
			state[cur] = 1
			path = append(path, cur)
			if state[next] == 1 {
				return errors.New("invalid supersession")
			}
			if state[next] == 2 {
				break
			}
			cur = next
		}
		for _, idx := range path {
			state[idx] = 2
		}
	}
	for _, d := range ds {
		if d.Supersedes == "" || (d.Status != "confirmed" && d.Status != "superseded") {
			continue
		}
		ds[byID[d.Supersedes]].Status = "superseded"
	}
	return nil
}

func mergeArtifacts(existing, incoming []artifact) ([]artifact, bool) {
	out := append([]artifact(nil), existing...)
	index := make(map[string]int, len(out))
	for i := range out {
		index[out[i].ID] = i
	}
	changed := false
	for _, a := range incoming {
		if i, ok := index[a.ID]; ok {
			// The public flag is owner-controlled outside the Markdown index;
			// refreshing metadata must never silently unpublish an artifact.
			a.Public = out[i].Public
			if out[i] != a {
				out[i] = a
				changed = true
			}
			continue
		}
		index[a.ID] = len(out)
		out = append(out, a)
		changed = true
	}
	return out, changed
}

func decodeOptional(r io.Reader, v any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		if err == nil {
			return errors.New("expected one JSON object")
		}
		return err
	}
	return nil
}

func cmpOr(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
