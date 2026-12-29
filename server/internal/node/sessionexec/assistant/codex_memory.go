package assistant

import (
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/localpath"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/shellcmd"
)

func memoryPath(p string) string { return localpath.ResolveExisting(p, filepath.EvalSymlinks) }

// ReadsOnlyMemory: a command that only reads, and only the memory directory (cat / head / rg … on paths in it, a
// timeout in front, output to /dev/null at most). What it reads is what the "Memory" page shows anyway.
func ReadsOnlyMemory(command, cwd, dir string, isTimeout, safeRedirect func(string) bool) bool {
	if dir == "" || safeRedirect == nil {
		return false
	}
	segs, ok := shellcmd.Split(command)
	if !ok || len(segs) == 0 {
		return false
	}
	resolvedDir := memoryPath(dir)
	touched := false
	pos := 0
	for idx, sg := range segs {
		rawIdx := strings.Index(command[pos:], sg.Text)
		if rawIdx < 0 {
			return false
		}
		fromPipe := false
		if idx > 0 {
			sep := strings.TrimSpace(command[pos : pos+rawIdx])
			fromPipe = sep == "|" || sep == "|&"
		}
		pos += rawIdx + len(sg.Text)

		w := sg.Words
		if len(w) > 2 && w[0] == "timeout" && isTimeout != nil && isTimeout(w[1]) {
			w = w[2:]
		}
		if len(w) == 0 || sg.Subst || !safeRedirect(sg.Redirect) || strings.Contains(sg.Redirect, "/tmp/") {
			return false
		}
		segTouched, segOK := checkMemoryReaderSegment(w, cwd, resolvedDir, fromPipe && touched)
		if !segOK {
			return false
		}
		if segTouched {
			touched = true
		}
	}
	return touched
}

var (
	headTailValueFlags = map[string]bool{"-n": true, "-c": true, "--lines": true, "--bytes": true}
	nlValueFlags       = map[string]bool{
		"-b": true, "-d": true, "-f": true, "-h": true, "-i": true, "-l": true, "-n": true, "-s": true, "-v": true, "-w": true,
		"--body-numbering": true, "--section-delimiter": true, "--footer-numbering": true, "--header-numbering": true,
		"--line-increment": true, "--join-blank-lines": true, "--number-format": true, "--number-separator": true,
		"--starting-line-number": true, "--number-width": true,
	}
	searchValueFlags = map[string]bool{
		"-m": true, "--max-count": true, "-A": true, "--after-context": true,
		"-B": true, "--before-context": true, "-C": true, "--context": true,
		"-g": true, "--glob": true, "--iglob": true, "-t": true, "--type": true,
		"-T": true, "--type-not": true, "--max-depth": true, "--max-columns": true,
		"--color": true, "--encoding": true,
	}
)

func checkMemoryReaderSegment(w []string, cwd, resolvedDir string, pipedFromMemory bool) (touched, ok bool) {
	cmd, args := w[0], w[1:]
	switch cmd {
	case "cat":
		return checkMemoryPathArgs(args, cwd, resolvedDir, pipedFromMemory, nil, nil)
	case "ls":
		// ls never reads stdin, so it must always name at least one path inside memory.
		return checkMemoryPathArgs(args, cwd, resolvedDir, false, nil, nil)
	case "head":
		return checkMemoryPathArgs(args, cwd, resolvedDir, pipedFromMemory, nil, headTailValueFlags)
	case "tail":
		return checkMemoryPathArgs(args, cwd, resolvedDir, pipedFromMemory,
			func(a string) bool {
				if a == "--follow" || strings.HasPrefix(a, "--follow=") || a == "--retry" || a == "--pid" || strings.HasPrefix(a, "--pid=") {
					return false
				}
				if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") {
					return !strings.ContainsAny(a[1:], "fF")
				}
				return true
			},
			headTailValueFlags)
	case "wc":
		return checkMemoryPathArgs(args, cwd, resolvedDir, pipedFromMemory,
			func(a string) bool {
				return a != "--files0-from" && !strings.HasPrefix(a, "--files0-from=")
			}, nil)
	case "nl":
		return checkMemoryPathArgs(args, cwd, resolvedDir, pipedFromMemory, nil, nlValueFlags)
	case "grep", "rg":
		return checkMemorySearchArgs(cmd, args, cwd, resolvedDir, pipedFromMemory)
	case "sed":
		return checkMemorySedArgs(args, cwd, resolvedDir, pipedFromMemory)
	default:
		return false, false
	}
}

func checkMemoryPathArgs(args []string, cwd, resolvedDir string, allowStdin bool, checkFlag func(string) bool, valueFlags map[string]bool) (touched, ok bool) {
	afterDoubleDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(a, "-") && a != "-" {
			if checkFlag != nil && !checkFlag(a) {
				return false, false
			}
			if valueFlags[a] {
				if i+1 >= len(args) {
					return false, false
				}
				i++
			}
			continue
		}
		if !inMemoryOrDir(a, cwd, resolvedDir) {
			return false, false
		}
		touched = true
	}
	if !touched && !allowStdin {
		return false, false
	}
	return touched, true
}

func checkMemorySearchArgs(cmd string, args []string, cwd, resolvedDir string, allowStdin bool) (touched, ok bool) {
	hasPattern := false
	afterDoubleDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(a, "-") && a != "-" {
			if a == "--file" || strings.HasPrefix(a, "--file=") ||
				a == "--exclude-from" || strings.HasPrefix(a, "--exclude-from=") ||
				(cmd == "rg" && (a == "--pre" || strings.HasPrefix(a, "--pre=") ||
					a == "--pre-glob" || strings.HasPrefix(a, "--pre-glob=") ||
					a == "--ignore-file" || strings.HasPrefix(a, "--ignore-file="))) {
				return false, false
			}
			if a == "--regexp" {
				if i+1 >= len(args) {
					return false, false
				}
				hasPattern = true
				i++
				continue
			}
			if strings.HasPrefix(a, "--regexp=") {
				hasPattern = true
				continue
			}
			if searchValueFlags[a] {
				if i+1 >= len(args) {
					return false, false
				}
				i++
				continue
			}
			if !strings.HasPrefix(a, "--") {
				short := a[1:]
				for j := 0; j < len(short); j++ {
					switch short[j] {
					case 'f':
						return false, false
					case 'e':
						hasPattern = true
						if j == len(short)-1 {
							if i+1 >= len(args) {
								return false, false
							}
							i++
						}
						j = len(short) // remaining bytes are the inline pattern
					case 'm', 'A', 'B', 'C', 'g', 't', 'T':
						if j == len(short)-1 {
							if i+1 >= len(args) {
								return false, false
							}
							i++
						}
						j = len(short) // remaining bytes are the inline value
					}
				}
			}
			continue
		}
		if !hasPattern {
			hasPattern = true
			continue
		}
		if !inMemoryOrDir(a, cwd, resolvedDir) {
			return false, false
		}
		touched = true
	}
	if !hasPattern || (!touched && !allowStdin) {
		return false, false
	}
	return touched, true
}

func checkMemorySedArgs(args []string, cwd, resolvedDir string, allowStdin bool) (touched, ok bool) {
	hasScript := false
	afterDoubleDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(a, "-") && a != "-" {
			if a == "--in-place" || strings.HasPrefix(a, "--in-place=") ||
				a == "--file" || strings.HasPrefix(a, "--file=") ||
				a == "--follow-symlinks" {
				return false, false
			}
			if a == "--expression" {
				if i+1 >= len(args) || !safeSedScript(args[i+1]) {
					return false, false
				}
				hasScript = true
				i++
				continue
			}
			if expr, ok := strings.CutPrefix(a, "--expression="); ok {
				if !safeSedScript(expr) {
					return false, false
				}
				hasScript = true
				continue
			}
			if !strings.HasPrefix(a, "--") {
				short := a[1:]
				for j := 0; j < len(short); j++ {
					switch short[j] {
					case 'i', 'f':
						return false, false
					case 'e':
						var expr string
						if j == len(short)-1 {
							if i+1 >= len(args) {
								return false, false
							}
							i++
							expr = args[i]
						} else {
							expr = short[j+1:]
						}
						if !safeSedScript(expr) {
							return false, false
						}
						hasScript = true
						j = len(short)
					}
				}
			}
			continue
		}
		if !hasScript {
			if !safeSedScript(a) {
				return false, false
			}
			hasScript = true
			continue
		}
		if !inMemoryOrDir(a, cwd, resolvedDir) {
			return false, false
		}
		touched = true
	}
	if !hasScript || (!touched && !allowStdin) {
		return false, false
	}
	return touched, true
}

func safeSedScript(script string) bool {
	return script != "" && !strings.ContainsAny(script, "wWeErR")
}

func inMemoryOrDir(p, cwd, resolvedDir string) bool {
	if p == "" || p == "-" || strings.HasPrefix(p, "~") || strings.Contains(p, "$") {
		return false
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	rel, err := filepath.Rel(resolvedDir, memoryPath(filepath.Clean(p)))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

// UnderMemory: there are paths, and each (relative ones from cwd) is inside dir. filepath.Rel answers in the system's
// own separator: on Windows a path outside dir comes back as ..\x, which a "../" test took for one inside it and so
// accepted Codex's edits anywhere on the memory's drive unasked (#32626).
func UnderMemory(paths []string, cwd, dir string) bool {
	if dir == "" || len(paths) == 0 {
		return false
	}
	dir = memoryPath(dir)
	for _, p := range paths {
		if p == "" {
			return false
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		rel, err := filepath.Rel(dir, memoryPath(filepath.Clean(p)))
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return false
		}
	}
	return true
}

func truncateUTF8Bytes(b []byte, limit int) []byte {
	if len(b) <= limit {
		return b
	}
	cut := limit
	for cut > 0 && limit-cut < utf8.UTFMax && !utf8.RuneStart(b[cut]) {
		cut--
	}
	if cut < limit {
		if r, size := utf8.DecodeRune(b[cut:limit]); r == utf8.RuneError && size == 1 {
			return b[:cut]
		}
	}
	return b[:limit]
}

// CodexMemoryPrompt tells Codex about the assistant's memory: the same directory and format as Claude Code's
// auto-memory for the assistant's directory (memory.go), so both agents read and write one memory and the app's
// "Memory" page shows it whichever runs. The index (MEMORY.md) goes in as it is now; the files are read when needed.
func CodexMemoryPrompt(dir string, cfg proto.AssistantLark) string {
	if cfg.AutoMemoryOff {
		if !cfg.PrimaryMemoryWriter {
			return ""
		}
		dir = ""
	}
	m := prompts.CodexMemory{Dir: dir, PrimaryMemoryWriter: cfg.PrimaryMemoryWriter}
	if dir == "" {
		return prompts.RenderCodexMemory(m)
	}
	index, _ := os.ReadFile(filepath.Join(dir, "MEMORY.md"))
	if len(index) > 24*1024 {
		m.Index, m.Truncated = strings.TrimLeftFunc(string(truncateUTF8Bytes(index, 24*1024)), unicode.IsSpace), true
	} else {
		m.Index = strings.TrimSpace(string(index))
	}
	return prompts.RenderCodexMemory(m)
}
