package assistant

import (
	"path/filepath"
	"testing"
)

func BenchmarkReadsOnlyMemory(b *testing.B) {
	root := b.TempDir()
	mem := filepath.Join(root, "workspace", "store", "notes")
	cwd := filepath.Join(root, "workspace", "work")
	memSlash := filepath.ToSlash(mem)

	cases := []struct {
		name string
		cmd  string
	}{
		{name: "cat_memory", cmd: "cat " + memSlash + "/index.md"},
		{name: "pipe_head", cmd: "cat " + memSlash + "/a.md 2>/dev/null | head -5"},
		{name: "rg_memory", cmd: "rg -n topic " + memSlash},
		{name: "sed_print", cmd: "sed -n '1,40p' " + memSlash + "/a.md"},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = ReadsOnlyMemory(tc.cmd, cwd, mem, testIsTimeout, testSafeRedirect)
			}
		})
	}
}
