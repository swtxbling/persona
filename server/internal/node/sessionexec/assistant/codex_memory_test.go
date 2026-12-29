package assistant

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/proto"
	"pgregory.net/rapid"
)

func testSafeRedirect(r string) bool {
	for _, t := range strings.Fields(r) {
		if strings.ContainsAny(t, "$`*?[]{}~\"'\\") || strings.HasSuffix(t, ">") || strings.HasSuffix(t, "<") {
			return false
		}
		if t == "2>&1" || t == "2>/dev/null" || t == ">/dev/null" {
			continue
		}
		t = strings.TrimLeft(t, "0123456789&>")
		if t == "/dev/null" || strings.HasPrefix(t, "/tmp/") {
			continue
		}
		return false
	}
	return true
}

func testIsTimeout(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func TestReadsOnlyMemoryBoundaryCases(t *testing.T) {
	root := t.TempDir()
	mem := filepath.Join(root, "workspace", "store", "notes")
	cwd := filepath.Join(root, "workspace", "work")
	for _, d := range []string{mem, cwd} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	memSlash := filepath.ToSlash(mem)

	cases := []struct {
		name string
		cmd  string
		cwd  string
		want bool
	}{
		// Legitimate reads under memory.
		{name: "cat memory file", cmd: "cat " + memSlash + "/index.md", cwd: cwd, want: true},
		{name: "piped filter head", cmd: "cat " + memSlash + "/a.md 2>/dev/null | head -5", cwd: cwd, want: true},
		{name: "piped filter grep and wc", cmd: "cat " + memSlash + "/a.md | grep -n item | wc -l", cwd: cwd, want: true},
		{name: "sed print range", cmd: "sed -n '1,40p' " + memSlash + "/a.md", cwd: cwd, want: true},
		{name: "sed explicit expression print", cmd: "sed -n -e '1,20p' " + memSlash + "/a.md", cwd: cwd, want: true},
		{name: "rg search memory dir", cmd: "rg -n note " + memSlash, cwd: cwd, want: true},
		{name: "ls memory dir", cmd: "ls -la " + memSlash, cwd: cwd, want: true},
		{name: "ls relative to memory dir from parent", cmd: "ls ./notes", cwd: filepath.Dir(mem), want: true},
		{name: "cat bare file when cwd is memory", cmd: "cat index.md", cwd: mem, want: true},

		// Security boundary rejections: non-slash relative files in cwd.
		{name: "cat bare cwd file alongside memory", cmd: "cat .env " + memSlash + "/index.md", cwd: cwd, want: false},
		{name: "head bare cwd file alongside memory", cmd: "head -n 20 secrets.txt " + memSlash + "/a.md", cwd: cwd, want: false},
		{name: "tail bare cwd file alongside memory", cmd: "tail secrets.txt " + memSlash + "/a.md", cwd: cwd, want: false},
		{name: "ls dot alongside memory", cmd: "ls . " + memSlash, cwd: cwd, want: false},
		{name: "ls dotdot alongside memory", cmd: "ls .. " + memSlash, cwd: cwd, want: false},
		{name: "wc bare cwd file alongside memory", cmd: "wc -l .env " + memSlash + "/a.md", cwd: cwd, want: false},
		{name: "nl bare cwd file alongside memory", cmd: "nl .env " + memSlash + "/a.md", cwd: cwd, want: false},
		{name: "rg dot alongside memory", cmd: "rg -n KEY . " + memSlash, cwd: cwd, want: false},
		{name: "grep bare cwd file alongside memory", cmd: "grep -n KEY .env " + memSlash + "/a.md", cwd: cwd, want: false},
		{name: "cat dash-prefixed filename after double dash", cmd: "cat -- -secret " + memSlash + "/a.md", cwd: cwd, want: false},
		{name: "cat tilde alongside memory", cmd: "cat ~ " + memSlash + "/a.md", cwd: mem, want: false},
		{name: "cat tilde-user path when cwd is memory", cmd: "cat ~root/.ssh/id_rsa", cwd: mem, want: false},
		{name: "cat env var expansion when cwd is memory", cmd: "cat $HOME/.ssh/id_rsa", cwd: mem, want: false},

		// Security boundary rejections: non-piped segments and ls without paths.
		{name: "semicolon ls before memory cat", cmd: "ls; cat " + memSlash + "/index.md", cwd: cwd, want: false},
		{name: "pipe from ls into memory cat", cmd: "ls | cat " + memSlash + "/index.md", cwd: cwd, want: false},
		{name: "pipe from memory cat into bare ls", cmd: "cat " + memSlash + "/index.md | ls", cwd: cwd, want: false},
		{name: "semicolon rg without path after memory cat", cmd: "cat " + memSlash + "/index.md; rg SECRET", cwd: cwd, want: false},
		{name: "and-list rg without path after memory cat", cmd: "cat " + memSlash + "/index.md && rg SECRET", cwd: cwd, want: false},
		{name: "or-list rg without path after memory cat", cmd: "cat " + memSlash + "/index.md || rg SECRET", cwd: cwd, want: false},

		// Security boundary rejections: sed write/exec/read/in-place bypasses.
		{name: "sed combined short flag -ni", cmd: "sed -ni '1,10p' " + memSlash + "/a.md", cwd: cwd, want: false},
		{name: "sed inline -e exec", cmd: "sed '-e1e id' " + memSlash + "/a.md", cwd: cwd, want: false},
		{name: "sed inline -e substitute exec", cmd: "sed '-es/a/b/e' " + memSlash + "/a.md", cwd: cwd, want: false},
		{name: "sed inline -e write", cmd: "sed '-ew /tmp/out' " + memSlash + "/a.md", cwd: cwd, want: false},
		{name: "sed separate -e substitute exec", cmd: "sed -e 's/a/b/e' " + memSlash + "/a.md", cwd: cwd, want: false},
		{name: "sed substitute exec from memory cwd", cmd: "sed 's/a/b/e' " + memSlash + "/a.md", cwd: mem, want: false},
		{name: "sed file read r command", cmd: "sed -n '1r /etc/passwd' " + memSlash + "/a.md", cwd: cwd, want: false},
		{name: "sed inline -e file read r command", cmd: "sed '-e1r /etc/passwd' " + memSlash + "/a.md", cwd: cwd, want: false},
		{name: "sed script file -f", cmd: "sed -f " + memSlash + "/script.sed " + memSlash + "/a.md", cwd: cwd, want: false},
		{name: "sed script file --file", cmd: "sed --file=/etc/passwd " + memSlash + "/a.md", cwd: cwd, want: false},

		// Security boundary rejections: tail/grep/rg/wc forbidden flags.
		{name: "tail combined short flag -nf", cmd: "tail -nf " + memSlash + "/a.md", cwd: cwd, want: false},
		{name: "grep pattern file -f inline", cmd: "grep -f/etc/passwd " + memSlash + "/a.md", cwd: cwd, want: false},
		{name: "grep pattern file --file", cmd: "grep --file=/etc/passwd " + memSlash + "/a.md", cwd: cwd, want: false},
		{name: "rg pattern file -f inline", cmd: "rg -f/etc/passwd " + memSlash + "/a.md", cwd: cwd, want: false},
		{name: "rg ignore file", cmd: "rg --ignore-file=/etc/passwd note " + memSlash, cwd: cwd, want: false},
		{name: "wc files0-from", cmd: "wc --files0-from=/etc/passwd " + memSlash + "/a.md", cwd: cwd, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ReadsOnlyMemory(tc.cmd, tc.cwd, mem, testIsTimeout, testSafeRedirect)
			if got != tc.want {
				t.Fatalf("ReadsOnlyMemory(%q, cwd=%q) = %v, want %v", tc.cmd, tc.cwd, got, tc.want)
			}
		})
	}

	// Nil callbacks and empty paths fail closed without panicking.
	if ReadsOnlyMemory("timeout 5 cat "+memSlash+"/index.md", cwd, mem, nil, testSafeRedirect) {
		t.Fatal("nil isTimeout must not allow timeout prefix")
	}
	if ReadsOnlyMemory("cat "+memSlash+"/index.md", cwd, mem, testIsTimeout, nil) {
		t.Fatal("nil safeRedirect must fail closed")
	}
	if UnderMemory([]string{""}, mem, mem) {
		t.Fatal("UnderMemory accepted empty path when cwd is inside memory")
	}
}

func TestCodexMemoryPromptPreservesUTF8OnTruncation(t *testing.T) {
	// 3-byte UTF-8 runes straddling the 24 KiB truncation boundary (24576 % 3 == 0; add 1 ASCII prefix byte so byte 24576 lands inside a 3-byte rune).
	for _, prefixLen := range []int{0, 1, 2} {
		dir := t.TempDir()
		content := strings.Repeat("a", prefixLen) + strings.Repeat("\u8bb0", 9000)
		if err := os.WriteFile(filepath.Join(dir, "MEMORY.md"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		got := CodexMemoryPrompt(dir, proto.AssistantLark{})
		if !utf8.ValidString(got) {
			t.Fatalf("prefixLen=%d: CodexMemoryPrompt returned invalid UTF-8", prefixLen)
		}
		if strings.ContainsRune(got, utf8.RuneError) {
			t.Fatalf("prefixLen=%d: CodexMemoryPrompt produced replacement rune", prefixLen)
		}
	}
}

func TestRapidReadsOnlyMemoryAndCodexMemoryUTF8(t *testing.T) {
	root := t.TempDir()
	mem := filepath.Join(root, "workspace", "store", "notes")
	cwd := filepath.Join(root, "workspace", "work")
	for _, d := range []string{mem, cwd} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	memSlash := filepath.ToSlash(mem)

	var sawSafe, sawOutside, sawSedDanger, sawNonPipe int
	rapid.Check(t, func(rt *rapid.T) {
		memFile := memSlash + "/" + rapid.SampledFrom([]string{"index.md", "notes.md", "sub/a.md"}).Draw(rt, "memFile")
		outsideFile := rapid.SampledFrom([]string{".env", "secrets.txt", "..", ".", "sub/out.txt"}).Draw(rt, "outsideFile")

		safeCmd := rapid.SampledFrom([]string{
			"cat " + memFile,
			"head -n 20 " + memFile,
			"cat " + memFile + " | head -5",
			"sed -n '1,20p' " + memFile,
			"rg -n topic " + memSlash,
		}).Draw(rt, "safeCmd")
		if !ReadsOnlyMemory(safeCmd, cwd, mem, testIsTimeout, testSafeRedirect) {
			rt.Fatalf("safe command rejected: %q", safeCmd)
		}
		sawSafe++

		reader := rapid.SampledFrom([]string{"cat", "head", "tail", "wc", "nl", "ls"}).Draw(rt, "reader")
		outsideCmd := reader + " " + outsideFile + " " + memFile
		if ReadsOnlyMemory(outsideCmd, cwd, mem, testIsTimeout, testSafeRedirect) {
			rt.Fatalf("outside file command accepted: %q", outsideCmd)
		}
		sawOutside++

		flag := rapid.SampledFrom([]string{"-ni '1p'", "'-e1e id'", "'-es/a/b/e'", "'-ew /tmp/x'", "'-e1r /etc/passwd'", "-f " + memFile}).Draw(rt, "sedDanger")
		sedCmd := "sed " + flag + " " + memFile
		if ReadsOnlyMemory(sedCmd, cwd, mem, testIsTimeout, testSafeRedirect) {
			rt.Fatalf("dangerous sed command accepted: %q", sedCmd)
		}
		sawSedDanger++

		sep := rapid.SampledFrom([]string{";", "&&", "||"}).Draw(rt, "sep")
		tailCmd := rapid.SampledFrom([]string{"ls", "rg SECRET", "grep KEY"}).Draw(rt, "tailCmd")
		nonPipeCmd := "cat " + memFile + " " + sep + " " + tailCmd
		if ReadsOnlyMemory(nonPipeCmd, cwd, mem, testIsTimeout, testSafeRedirect) {
			rt.Fatalf("non-piped second segment accepted: %q", nonPipeCmd)
		}
		sawNonPipe++
	})
	if sawSafe == 0 || sawOutside == 0 || sawSedDanger == 0 || sawNonPipe == 0 {
		t.Fatalf("incomplete property coverage: safe=%d outside=%d sedDanger=%d nonPipe=%d", sawSafe, sawOutside, sawSedDanger, sawNonPipe)
	}

	var sawTruncated, sawUntruncated int
	rapid.Check(t, func(rt *rapid.T) {
		prefixLen := rapid.IntRange(0, 3).Draw(rt, "prefixASCII")
		runeUnit := rapid.SampledFrom([]string{"\u4e2d", "\u00e9", "\U0001f600", "a"}).Draw(rt, "unit")
		for _, over := range []bool{false, true} {
			dir := t.TempDir()
			var body string
			if over {
				reps := (24*1024)/len(runeUnit) + 16
				body = strings.Repeat("x", prefixLen) + strings.Repeat(runeUnit, reps)
				sawTruncated++
			} else {
				body = strings.Repeat("x", prefixLen) + strings.Repeat(runeUnit, 16)
				sawUntruncated++
			}
			if err := os.WriteFile(filepath.Join(dir, "MEMORY.md"), []byte(body), 0o600); err != nil {
				rt.Fatal(err)
			}
			got := CodexMemoryPrompt(dir, proto.AssistantLark{})
			if !utf8.ValidString(got) {
				rt.Fatalf("CodexMemoryPrompt returned invalid UTF-8 (over=%v prefixLen=%d unit=%q)", over, prefixLen, runeUnit)
			}
		}
	})
	if sawTruncated == 0 || sawUntruncated == 0 {
		t.Fatalf("incomplete UTF-8 truncation coverage: truncated=%d untruncated=%d", sawTruncated, sawUntruncated)
	}
}
