package assistant

import (
	"path/filepath"
	"testing"
)

func BenchmarkReadsOnlyMemory(b *testing.B) {
	root := b.TempDir()
	mem := filepath.Join(root, ".claude", "projects", "assistant", "memory")
	cwd := filepath.Join(root, "workspace")
	memSlash := filepath.ToSlash(mem)

	cases := []struct {
		name string
		cmd  string
	}{
		{name: "cat_memory", cmd: "cat " + memSlash + "/MEMORY.md"},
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
