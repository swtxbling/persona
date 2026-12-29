package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	maxImportFileBytes  = 4 << 20
	maxImportTotalBytes = 16 << 20
	maxImportDepth      = 32
	maxMappingDepth     = 16
)

// readRegularFromRoot reads a single non-symlink regular file confined to
// root with a hard size cap. When budget is non-nil, the bytes also count
// against the total retained import budget.
func readRegularFromRoot(root *os.Root, name string, budget *int64) ([]byte, error) {
	osName := filepath.FromSlash(name)
	info, err := root.Lstat(osName)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("non-regular pilot file")
	}
	f, err := root.Open(osName)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || !os.SameFile(info, fi) {
		return nil, errors.New("non-regular pilot file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxImportFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxImportFileBytes {
		return nil, errors.New("pilot file too large")
	}
	if budget != nil {
		*budget += int64(len(data))
		if *budget > maxImportTotalBytes {
			return nil, errors.New("pilot is too large")
		}
	}
	return data, nil
}

func pathDepth(file string) int {
	if file == "." {
		return 0
	}
	return strings.Count(file, "/") + 1
}

// importPilot discovers direction folders without following paths from the
// mapping or Markdown. The destination must be outside the read-only tree.
func (s store) importPilot(root string) ([]string, error) {
	if s == "" {
		return nil, errors.New("set PERSONA_EXTENSION_DATA")
	}
	src, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	src, err = filepath.EvalSymlinks(src)
	if err != nil {
		return nil, err
	}
	dst, err := filepath.Abs(string(s))
	if err != nil {
		return nil, err
	}
	// Resolve the nearest existing ancestor before creating any directories.
	parent := dst
	for {
		_, err := os.Lstat(parent)
		if !errors.Is(err, os.ErrNotExist) {
			break
		}
		parent = filepath.Dir(parent)
	}
	real, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return nil, err
	}
	suffix, err := filepath.Rel(parent, dst)
	if err != nil {
		return nil, err
	}
	dst = filepath.Join(real, suffix)
	if rel, err := filepath.Rel(src, dst); err != nil || filepath.IsLocal(rel) {
		return nil, errors.New("data directory must be outside the pilot")
	}
	if rel, err := filepath.Rel(filepath.Join(dst, "directions"), src); err != nil || filepath.IsLocal(rel) {
		return nil, errors.New("pilot overlaps workspace storage")
	}
	tree, err := os.OpenRoot(src)
	if err != nil {
		return nil, err
	}
	defer tree.Close()
	var pending []workspace
	seen := map[string]bool{}
	mappingCache := map[string][]byte{}
	var total int64
	readAncestorMapping := func(dir string) ([]byte, string, error) {
		for at := dir; ; at = path.Dir(at) {
			mapPath := path.Join(at, "projects.json")
			if cached, ok := mappingCache[mapPath]; ok {
				return cached, dirRelative(at, dir), nil
			}
			raw, err := readRegularFromRoot(tree, mapPath, &total)
			if err == nil {
				mappingCache[mapPath] = raw
				return raw, dirRelative(at, dir), nil
			}
			if !errors.Is(err, fs.ErrNotExist) {
				return nil, "", err
			}
			if at == "." {
				return nil, "", fs.ErrNotExist
			}
		}
	}
	err = fs.WalkDir(tree.FS(), ".", func(file string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && pathDepth(file) >= maxImportDepth {
			return fs.SkipDir
		}
		// wip/ is the reserved local scratch area for a directory-backed
		// workspace; it is never ingested, even if it contains direction.json.
		if d.IsDir() && path.Base(file) == wipDir {
			return fs.SkipDir
		}
		if d.Type().IsRegular() && path.Base(file) == "direction.json" {
			dir := path.Dir(file)
			fallbackName := path.Base(dir)
			if dir == "." {
				fallbackName = filepath.Base(src)
			}
			w, err := parsePilotFromRoot(tree, dir, fallbackName, readAncestorMapping, &total)
			if err != nil {
				return fmt.Errorf("%s: %w", file, err)
			}
			if seen[w.ID] {
				return errors.New("duplicate workspace ID")
			}
			seen[w.ID] = true
			pending = append(pending, w)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(pending) == 0 {
		return nil, errors.New("no direction.json found")
	}
	var ids []string
	for _, incoming := range pending {
		err = s.updateChecked(incoming.ID, true, func(w *workspace, existed bool) error {
			if existed {
				if w.Imported != "" && w.Imported == incoming.Imported {
					return unchanged
				}
				return errors.New("workspace already exists with different data")
			}
			*w = incoming
			return nil
		})
		if err != nil {
			return ids, fmt.Errorf("%s: %w", incoming.ID, err)
		}
		ids = append(ids, incoming.ID)
	}
	return ids, nil
}

type pilotMeta struct {
	Stable    string `json:"stable_workspace_id"`
	Workspace string `json:"workspace_id"`
	Direction string `json:"direction_id"`
	ID        string `json:"id"`
	Title     string `json:"title"`
	Name      string `json:"name"`
	Folder    string `json:"folder"`
	Project   string `json:"project"`
	binding
}

// descriptorBinding applies the documented projects.json aliases. The outer
// name in a {project, name, direction_id, folder} descriptor is the direction
// label, not the project display name, so it never maps to project_name; only
// an explicit project_name decoded into binding is kept.
func (m pilotMeta) descriptorBinding() (binding, error) {
	if m.binding.Project != "" && m.Project != "" && m.binding.Project != m.Project {
		return binding{}, errors.New("conflicting project bindings")
	}
	b := m.binding
	if b.Project == "" {
		b.Project = m.Project
	}
	if b.Project != "" && strings.TrimSpace(b.Project) == "" || b.Revision < 0 {
		return binding{}, errors.New("invalid binding")
	}
	return b, nil
}

// mapping accepts a keyed map or a list of direction records. ids match the
// direction identifiers and folders are slash paths relative to the mapping
// file directory. A path in the mapping is never opened.
func mapping(raw []byte, ids, folders []string) (binding, error) {
	return mappingDepth(raw, ids, folders, 0)
}

func mappingDepth(raw []byte, ids, folders []string, depth int) (binding, error) {
	if depth > maxMappingDepth {
		return binding{}, errors.New("project mapping nested too deeply")
	}
	var list []pilotMeta
	if json.Unmarshal(raw, &list) == nil {
		var match binding
		for _, item := range list {
			matched := false
			for _, key := range []string{item.Stable, item.Workspace, item.Direction, item.ID} {
				if key != "" && slices.Contains(ids, key) {
					matched = true
					break
				}
			}
			if !matched && folderMatches(item.Folder, folders) {
				matched = true
			}
			if !matched {
				continue
			}
			b, err := item.descriptorBinding()
			if err != nil {
				return binding{}, err
			}
			if match, err = mergeBinding(match, b); err != nil {
				return binding{}, err
			}
		}
		return match, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return binding{}, err
	}
	for _, group := range []string{"directions", "projects", "workspaces"} {
		if nested, ok := m[group]; ok {
			return mappingDepth(nested, ids, folders, depth+1)
		}
	}
	decode := func(v json.RawMessage) (binding, error) {
		var b binding
		if json.Unmarshal(v, &b.Project) == nil {
			if b.Project != "" && strings.TrimSpace(b.Project) == "" {
				return binding{}, errors.New("invalid binding")
			}
			return b, nil
		}
		var item pilotMeta
		if err := json.Unmarshal(v, &item); err != nil {
			return binding{}, err
		}
		return item.descriptorBinding()
	}
	var match binding
	seenKey := map[string]bool{}
	check := func(key string) error {
		if key == "" || seenKey[key] {
			return nil
		}
		seenKey[key] = true
		v, ok := m[key]
		if !ok {
			return nil
		}
		b, err := decode(v)
		if err != nil {
			return err
		}
		var mergeErr error
		match, mergeErr = mergeBinding(match, b)
		return mergeErr
	}
	for _, key := range ids {
		if err := check(key); err != nil {
			return binding{}, err
		}
	}
	for _, folder := range folders {
		if cleanFolder(folder) == "" {
			continue
		}
		if err := check(folder); err != nil {
			return binding{}, err
		}
	}
	return match, nil
}

// mergeBinding combines matched descriptors for one direction. Empty entries
// do not override a binding, matching project IDs merge their metadata, and
// different project IDs are rejected.
func mergeBinding(match, b binding) (binding, error) {
	if b == (binding{}) {
		return match, nil
	}
	if match == (binding{}) {
		return b, nil
	}
	if match.Project != "" && b.Project != "" && match.Project != b.Project {
		return binding{}, errors.New("ambiguous project mapping")
	}
	if match.Project == "" {
		match.Project = b.Project
	}
	if b.Name != "" {
		if match.Name == "" {
			match.Name = b.Name
		} else if match.Name != b.Name {
			return binding{}, errors.New("ambiguous project mapping")
		}
	}
	match.Revision = max(match.Revision, b.Revision)
	return match, nil
}

// folderMatches compares a descriptor folder with the direction directory
// relative to the nearest projects.json. The documented folder is relative
// to the workspaces root, which can sit above or below that file, so exact
// paths and whole-segment suffixes both identify the same directory.
func folderMatches(folder string, rels []string) bool {
	f := cleanFolder(folder)
	if f == "" {
		return false
	}
	for _, rel := range rels {
		r := cleanFolder(rel)
		if r == "" || r == "." {
			continue
		}
		if f == r || strings.HasSuffix(r, "/"+f) || strings.HasSuffix(f, "/"+r) {
			return true
		}
	}
	return false
}

func cleanFolder(folder string) string {
	folder = strings.TrimSpace(folder)
	if folder == "" || path.IsAbs(folder) {
		return ""
	}
	for _, segment := range strings.Split(folder, "/") {
		if segment == ".." {
			return ""
		}
	}
	clean := path.Clean(folder)
	if clean == "." || clean == ".." {
		return ""
	}
	return clean
}

// dirRelative returns the slash path of dir below base. The lookup walks
// ancestors of dir, so base is always a segment boundary prefix.
func dirRelative(base, dir string) string {
	base = path.Clean(base)
	dir = path.Clean(dir)
	if base == "." {
		return dir
	}
	if dir == base {
		return "."
	}
	return strings.TrimPrefix(dir, base+"/")
}

func parsePilotFromRoot(dirRoot *os.Root, dir, fallbackName string, readMapping func(dir string) ([]byte, string, error), budget *int64) (workspace, error) {
	var w workspace
	data, err := readRegularFromRoot(dirRoot, path.Join(dir, "direction.json"), budget)
	if err != nil {
		return w, err
	}
	var m pilotMeta
	if err = json.Unmarshal(data, &m); err != nil {
		return w, err
	}
	w.ID = cmp.Or(m.Stable, m.Workspace, m.Direction, m.ID, fallbackName)
	if !validID.MatchString(w.ID) {
		return w, errors.New("invalid workspace ID")
	}
	w.Title = cmp.Or(m.Title, m.Name, w.ID)
	w.binding, err = m.descriptorBinding()
	if err != nil {
		return w, err
	}
	if readMapping != nil {
		mappingFile, rel, mapErr := readMapping(dir)
		if mapErr == nil {
			keys := []string{w.ID, m.Stable, m.Workspace, m.Direction, m.ID, fallbackName}
			b, err := mapping(mappingFile, keys, []string{rel})
			if err != nil {
				return w, err
			}
			if b.Project != "" && w.Project != "" && b.Project != w.Project {
				return w, errors.New("conflicting project bindings")
			}
			w.Project = cmp.Or(w.Project, b.Project)
			w.Name = cmp.Or(w.Name, b.Name)
			w.Revision = max(w.Revision, b.Revision)
		} else if !errors.Is(mapErr, fs.ErrNotExist) {
			return w, mapErr
		}
	}
	if w.Revision < 0 || w.Project != "" && strings.TrimSpace(w.Project) == "" {
		return w, errors.New("invalid binding")
	}
	if w.Project != "" {
		w.Revision = max(1, w.Revision)
	} else if w.Name != "" {
		return w, errors.New("invalid binding")
	}
	for _, name := range []string{"CURRENT.md", "DECISIONS.md", "INDEX.md", "FILES.md"} {
		raw, err := readRegularFromRoot(dirRoot, path.Join(dir, name), budget)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return w, err
		}
		if name == "CURRENT.md" {
			w.Current = string(raw)
			continue
		}
		if err = w.markdown(name, string(raw)); err != nil {
			return w, fmt.Errorf("%s: %w", name, err)
		}
	}
	encoded, err := json.Marshal(w)
	if err != nil {
		return w, err
	}
	w.Imported = digest(string(encoded))
	return w, nil
}

var link = regexp.MustCompile(`\[([^\]]+)\]\(([^)]+)\)`)
var isoDate = regexp.MustCompile(`\b\d{4}-\d\d-\d\d\b`)

// markdown recognizes named table columns. Unstructured decisions stay
// proposals and imported artifacts are private until explicitly curated.
func (w *workspace) markdown(name, text string) error {
	var header []string
	for n, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			header = nil
			continue
		}
		row := map[string]string{}
		desc := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "- "), "* "))
		if strings.HasPrefix(line, "|") {
			cells := strings.Split(strings.TrimSuffix(strings.TrimPrefix(line, "|"), "|"), "|")
			if len(header) == 0 {
				for _, h := range cells {
					header = append(header, strings.ToLower(strings.TrimSpace(h)))
				}
				continue
			}
			if strings.Trim(line, "|-: ") == "" {
				continue
			}
			if len(cells) != len(header) {
				return fmt.Errorf("invalid table row %d", n+1)
			}
			for i, v := range cells {
				row[header[i]] = strings.TrimSpace(v)
			}
			desc = cmp.Or(row["text"], row["decision"], row["summary"], row["title"], row["file"], line)
		} else {
			header = nil
		}
		id := cmp.Or(row["id"], fmt.Sprintf("%s-%d", strings.TrimSuffix(name, ".md"), n+1))
		if name == "DECISIONS.md" {
			d := decision{id, desc, cmp.Or(row["status"], "proposed"), cmp.Or(row["reason"], "Imported from DECISIONS.md"), row["supersedes_id"]}
			if !validID.MatchString(id) || w.find(id) != nil {
				return errors.New("invalid or duplicate decision ID")
			}
			switch d.Status {
			case "proposed", "confirmed", "withdrawn", "superseded":
			default:
				return errors.New("unknown decision status")
			}
			w.Decisions = append(w.Decisions, d)
			continue
		}
		src := cmp.Or(row["source"], row["path"], name)
		if parts := link.FindStringSubmatch(desc); parts != nil {
			desc = parts[1]
			src = parts[2]
		}
		a := artifact{ID: id, Summary: desc, Source: src, Status: cmp.Or(row["status"], "imported"), Date: cmp.Or(row["date"], isoDate.FindString(line))}
		if !validID.MatchString(id) {
			return errors.New("invalid artifact ID")
		}
		for _, old := range w.Index {
			if old.ID == id {
				return errors.New("duplicate artifact ID")
			}
		}
		w.Index = append(w.Index, a)
	}
	return validateDecisions(w.Decisions)
}
