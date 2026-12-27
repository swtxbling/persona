package transcripttail

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/transcript"
	"pgregory.net/rapid"
)

func TestLineTimeSpacedJSONAndTrailingNonDate(t *testing.T) {
	want := time.Date(2026, 5, 1, 12, 34, 56, 789000000, time.UTC)

	cases := []struct {
		name string
		line string
	}{
		{
			name: "space after colon",
			line: `{"type": "user", "timestamp": "2026-05-01T12:34:56.789Z"}`,
		},
		{
			name: "spaces around colon",
			line: `{"type" : "user", "timestamp" : "2026-05-01T12:34:56.789Z"}`,
		},
		{
			name: "trailing non-date timestamp literal in text",
			line: `{"timestamp": "2026-05-01T12:34:56.789Z", "text": "docs say \"timestamp\":\"not-a-date\""}`,
		},
		{
			name: "escaped valid timestamp inside message string",
			line: `{"timestamp": "2026-05-01T12:34:56.789Z", "text": "quoted \"timestamp\":\"2020-01-01T00:00:00Z\""}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := LineTime([]byte(tc.line))
			if !got.Equal(want) {
				t.Fatalf("LineTime(%s) = %v, want %v", tc.line, got, want)
			}
		})
	}
	if got := LineTime([]byte(`{"timestamp": "not-a-date"}`)); !got.IsZero() {
		t.Fatalf("LineTime(invalid) = %v, want zero", got)
	}
}

func TestTranscriptTailLine1UTF8BOM(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.jsonl")
	const line1 = `{"type":"assistant","timestamp":"2026-05-01T10:00:00Z","message":{"role":"assistant","content":[{"type":"text","text":"Hello from BOM"}]}}` + "\n"
	if err := os.WriteFile(path, append([]byte{0xef, 0xbb, 0xbf}, []byte(line1)...), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if qm := ReadQuickMeta(path, st); qm.LastText != "Hello from BOM" {
		t.Fatalf("ReadQuickMeta(BOM) LastText = %q, want %q", qm.LastText, "Hello from BOM")
	}
	if text, _ := LastWordsBefore(f, st.Size()); text != "Hello from BOM" {
		t.Fatalf("LastWordsBefore(BOM) = %q, want %q", text, "Hello from BOM")
	}
	if text, _, _ := StandingWords(f, st.Size(), transcript.Meta{}); text != "Hello from BOM" {
		t.Fatalf("StandingWords(BOM) = %q, want %q", text, "Hello from BOM")
	}
	if lb := lookBack(f, st.Size(), transcript.Meta{}, true, true, true, false); lb.LastText != "Hello from BOM" {
		t.Fatalf("lookBack(BOM) LastText = %q, want %q", lb.LastText, "Hello from BOM")
	}
}

func TestLinesBackAndReadersNilAndInvalidBounds(t *testing.T) {
	// Zero/negative block size must not spin forever.
	done := make(chan struct{})
	go func() {
		defer close(done)
		linesBack(strings.NewReader("a\nb\n"), 4, 0, 0, func([]byte) bool { return true })
		linesBack(strings.NewReader("a\nb\n"), 4, 0, -8, func([]byte) bool { return true })
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("linesBack with non-positive size did not return")
	}

	// Nil readers/callbacks/FileInfo must not panic.
	linesBack(nil, 10, 0, 16, func([]byte) bool { return true })
	linesBack(strings.NewReader("a\n"), 2, 0, 16, nil)
	linesBack(strings.NewReader("a\nb\n"), 4, -5, 16, func([]byte) bool {
		t.Fatal("linesBack must reject negative floor")
		return true
	})
	if text, at, answered := StandingWords(nil, 10, transcript.Meta{}); text != "" || !at.IsZero() || answered {
		t.Fatalf("StandingWords(nil) = (%q, %v, %v), want zero", text, at, answered)
	}
	if text, ok := LastWordsBefore(nil, 10); text != "" || ok {
		t.Fatalf("LastWordsBefore(nil) = (%q, %v), want empty", text, ok)
	}
	if qm := ReadQuickMetaSince("missing.jsonl", nil, QuickMeta{}, ReadHooks{}); qm.Size != 0 {
		t.Fatalf("ReadQuickMetaSince(nil st) = %+v, want zero", qm)
	}
}

func TestLinesBackEnforcesStandingLineMostAcrossBlockBoundary(t *testing.T) {
	// A line whose tail accumulated across blocks is <= standingLineMost while its prefix before '\n'
	// pushes the full line past standingLineMost must be skipped rather than allocated and delivered.
	over := strings.Repeat("x", standingLineMost+100)
	text := "first\n" + over + "\nlast\n"
	var got []string
	linesBack(strings.NewReader(text), int64(len(text)), 0, standingBlock, func(line []byte) bool {
		if len(line) > standingLineMost {
			t.Fatalf("linesBack delivered oversized line of %d bytes (limit %d)", len(line), standingLineMost)
		}
		got = append(got, string(line))
		return true
	})
	if len(got) != 2 || got[0] != "last" || got[1] != "first" {
		t.Fatalf("linesBack got %q, want [last first]", got)
	}

	// A single block larger than standingLineMost must also skip oversized lines inside that block.
	got = nil
	linesBack(strings.NewReader(text), int64(len(text)), 0, int64(len(text)), func(line []byte) bool {
		if len(line) > standingLineMost {
			t.Fatalf("linesBack single-block delivered oversized line of %d bytes", len(line))
		}
		got = append(got, string(line))
		return true
	})
	if len(got) != 2 || got[0] != "last" || got[1] != "first" {
		t.Fatalf("linesBack single-block got %q, want [last first]", got)
	}
}

func TestRapidLinesBackBoundedLineSkip(t *testing.T) {
	var sawSkipped, sawKept int
	rapid.Check(t, func(rt *rapid.T) {
		limit := int64(rapid.IntRange(8, 32).Draw(rt, "limit"))
		block := int64(rapid.IntRange(2, 40).Draw(rt, "block"))
		lineCount := rapid.IntRange(1, 8).Draw(rt, "lineCount")
		lines := make([]string, lineCount)
		var want []string
		for i := range lines {
			var n int
			if rapid.Bool().Draw(rt, "oversized") {
				n = int(limit) + rapid.IntRange(1, 16).Draw(rt, "over")
				sawSkipped++
			} else {
				n = rapid.IntRange(1, int(limit)).Draw(rt, "within")
				sawKept++
			}
			ch := string(rune('a' + (i % 26)))
			lines[i] = strings.Repeat(ch, n)
			if int64(len(lines[i])) <= limit {
				want = append(want, lines[i])
			}
		}
		text := strings.Join(lines, "\n") + "\n"
		for i, j := 0, len(want)-1; i < j; i, j = i+1, j-1 {
			want[i], want[j] = want[j], want[i]
		}
		var got []string
		linesBackWithLimit(strings.NewReader(text), int64(len(text)), 0, block, limit, func(line []byte) bool {
			if int64(len(line)) > limit {
				rt.Fatalf("delivered line of %d bytes above limit %d", len(line), limit)
			}
			got = append(got, string(line))
			return true
		})
		if len(got) != len(want) {
			rt.Fatalf("got %d lines, want %d (limit=%d block=%d)", len(got), len(want), limit, block)
		}
		for i := range want {
			if got[i] != want[i] {
				rt.Fatalf("line %d len=%d want len=%d", i, len(got[i]), len(want[i]))
			}
		}
	})
	if sawSkipped == 0 || sawKept == 0 {
		t.Fatalf("incomplete coverage: skipped=%d kept=%d", sawSkipped, sawKept)
	}
}

func TestRapidLineTimeAndBOMInvariance(t *testing.T) {
	ws := rapid.SampledFrom([]string{"", " ", "\t", "  "})
	rapid.Check(t, func(rt *rapid.T) {
		sec := rapid.Int64Range(1700000000, 1800000000).Draw(rt, "sec")
		nsec := rapid.IntRange(0, 999999999).Draw(rt, "nsec")
		want := time.Unix(sec, int64(nsec)).UTC()
		tsStr := want.Format(time.RFC3339Nano)
		beforeColon := ws.Draw(rt, "beforeColon")
		afterColon := ws.Draw(rt, "afterColon")
		line := fmt.Sprintf(`{"type":"user","timestamp"%s:%s%q}`, beforeColon, afterColon, tsStr)
		got := LineTime([]byte(line))
		if !got.Equal(want) {
			rt.Fatalf("LineTime(%s) = %v, want %v", line, got, want)
		}
	})

	rapid.Check(t, func(rt *rapid.T) {
		msg := rapid.StringMatching(`[A-Za-z0-9 ]{1,24}`).Draw(rt, "msg")
		raw := fmt.Sprintf(`{"type":"assistant","timestamp":"2026-05-01T10:00:00Z","message":{"role":"assistant","content":[{"type":"text","text":%q}]}}`+"\n", msg)
		bom := "\xef\xbb\xbf" + raw
		t1, a1, ans1 := StandingWords(strings.NewReader(raw), int64(len(raw)), transcript.Meta{})
		t2, a2, ans2 := StandingWords(strings.NewReader(bom), int64(len(bom)), transcript.Meta{})
		if t1 != t2 || !a1.Equal(a2) || ans1 != ans2 {
			rt.Fatalf("BOM changed StandingWords: plain=(%q,%v,%v) bom=(%q,%v,%v)", t1, a1, ans1, t2, a2, ans2)
		}
	})
}
