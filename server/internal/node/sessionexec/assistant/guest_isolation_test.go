package assistant

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// TestClaudeMdExcludeFilesConfigDirOrder pins the traversal order carried over
// from node's guestIsolation: CLAUDE_CONFIG_DIR (passed as extraConfigDirs) is
// visited before the profile configDir, so when both are set and distinct the
// env-config entries precede the profile-config entries in the output.
func TestClaudeMdExcludeFilesConfigDirOrder(t *testing.T) {
	envDir := filepath.Join(t.TempDir(), "env-claude-config")
	profileDir := filepath.Join(t.TempDir(), "profile-claude-config")

	got := ClaudeMdExcludeFiles("", "", profileDir, nil, envDir)
	want := []string{
		filepath.Join(envDir, "CLAUDE.md"),
		filepath.Join(envDir, "AGENTS.md"),
		filepath.Join(envDir, "rules", "**"),
		filepath.Join(profileDir, "CLAUDE.md"),
		filepath.Join(profileDir, "AGENTS.md"),
		filepath.Join(profileDir, "rules", "**"),
	}
	if len(got) != len(want) {
		t.Fatalf("ClaudeMdExcludeFiles() len = %d (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d = %q, want %q; full list: %v", i, got[i], want[i], got)
		}
	}
}

func TestClaudeMdExcludeFilesEmptyCwdDoesNotResolveProcessCwd(t *testing.T) {
	profileDir := filepath.Join(t.TempDir(), "profile")
	called := false
	got := ClaudeMdExcludeFiles("", "", profileDir, func(p string) string {
		called = true
		return "/process/cwd/should/not/be/used"
	})
	if called {
		t.Fatalf("realPath was invoked for empty cwd and home; got excludes %v", got)
	}
	want := ClaudeMdExcludeFiles("", "", profileDir, nil)
	if len(got) != 3 || !slices.Equal(got, want) {
		t.Fatalf("ClaudeMdExcludeFiles empty cwd = %v, want %v", got, want)
	}
	prefix := profileDir + string(filepath.Separator)
	for _, p := range got {
		if !strings.HasPrefix(p, prefix) {
			t.Fatalf("exclude entry %q does not stay under profile dir %q", p, profileDir)
		}
	}
}

func TestGuestDirMemoZeroResolverAndNilNodePath(t *testing.T) {
	root := t.TempDir()
	roomDir := filepath.Join(root, "guest-meeting", "12345678-1234-1234-1234-123456789abc")
	if err := os.MkdirAll(roomDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var memo GuestDirMemo
	matched := memo.Match("guest-meeting", roomDir, []string{root}, PathResolver{}, nil, func(cwd string, bases []string) bool {
		return MeetingRoomCwdIn(cwd, bases, PathResolver{})
	})
	if !matched {
		t.Fatal("GuestDirMemo.Match with zero PathResolver did not match valid room dir")
	}
	if memo.Match("guest-meeting", roomDir, []string{root}, PathResolver{}, nil, nil) {
		t.Fatal("GuestDirMemo.Match with nil check callback must fail closed")
	}
}

func TestResolveGuestSessionInfoHonorsPrimaryRoomState(t *testing.T) {
	isGuest, isRoom, kind, tools, cwd := ResolveGuestSessionInfo(
		"sess-room", "sess-room", "/non-room/fallback",
		nil,
		func(sid string) (string, string, []string, bool, bool) {
			if sid == "sess-room" {
				return "/migrated/room", "", []string{"archive_items"}, true, true
			}
			return "", "", nil, false, false
		},
		nil, nil, nil,
		func(string) bool { return false },
		func(string) bool { return false },
		nil,
	)
	if !isGuest || !isRoom || kind != GuestMeeting {
		t.Fatalf("ResolveGuestSessionInfo = (guest=%v, room=%v, kind=%q, tools=%v, cwd=%q), want guest=true room=true kind=%q",
			isGuest, isRoom, kind, tools, cwd, GuestMeeting)
	}
}

func TestRapidResolveGuestSessionInfoRoomStateInvariant(t *testing.T) {
	var sawPrimaryRoom, sawNonGuest, sawTranscriptRoom int
	rapid.Check(t, func(rt *rapid.T) {
		sid := rapid.SampledFrom([]string{"s1", "s2", "s3"}).Draw(rt, "sid")
		tid := rapid.SampledFrom([]string{"t1", "t2"}).Draw(rt, "tid")
		kindIn := rapid.SampledFrom([]string{"", GuestBotGroup, GuestMeeting}).Draw(rt, "kindIn")
		check := func(primaryRoom, transcriptRoom bool, k string) {
			isGuest, isRoom, kind, _, _ := ResolveGuestSessionInfo(
				sid, sid, "/tmp/work",
				nil,
				func(id string) (string, string, []string, bool, bool) {
					if id == sid {
						return "/tmp/work", k, nil, primaryRoom, true
					}
					if id == tid {
						return "/tmp/other", "", nil, transcriptRoom, true
					}
					return "", "", nil, false, false
				},
				nil, nil,
				func(string) string { return tid },
				func(string) bool { return false },
				func(string) bool { return false },
				nil,
			)
			wantRoom := primaryRoom || k == GuestMeeting || transcriptRoom
			if isRoom != wantRoom {
				rt.Fatalf("isRoom=%v want %v (primaryRoom=%v kindIn=%q transcriptRoom=%v)", isRoom, wantRoom, primaryRoom, k, transcriptRoom)
			}
			if wantRoom && !isGuest {
				rt.Fatalf("room session was not classified as guest (kind=%q)", kind)
			}
			if wantRoom && k == "" && kind != GuestMeeting {
				rt.Fatalf("room session with empty kindIn got kind=%q, want %q", kind, GuestMeeting)
			}
			switch {
			case primaryRoom && k == "":
				sawPrimaryRoom++
			case !wantRoom && k == "":
				sawNonGuest++
			case !primaryRoom && transcriptRoom && k == "":
				sawTranscriptRoom++
			}
		}
		check(rapid.Bool().Draw(rt, "primaryRoom"), rapid.Bool().Draw(rt, "transcriptRoom"), kindIn)
		// Exercise the three key empty-kind state combinations on every drawn session/transcript pair.
		check(true, false, "")
		check(false, false, "")
		check(false, true, "")
	})
	if sawPrimaryRoom == 0 || sawNonGuest == 0 || sawTranscriptRoom == 0 {
		t.Fatalf("incomplete coverage: primaryRoom=%d nonGuest=%d transcriptRoom=%d", sawPrimaryRoom, sawNonGuest, sawTranscriptRoom)
	}
}
