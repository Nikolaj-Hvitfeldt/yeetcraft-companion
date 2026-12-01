package logwatcher

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fullHead(fill byte) string {
	return strings.Repeat(string(fill), defaultHeadSize-1) + "\n"
}

// C1-05: two complete head fingerprints that differ mean an in-place rewrite,
// even when the file grew past the committed offset.
func TestIsReplacementCompleteHeads(t *testing.T) {
	a := fingerprint([]byte(fullHead('a')))
	b := fingerprint([]byte(fullHead('b')))
	tests := []struct {
		name      string
		committed Identity
		current   Identity
		size      int64
		want      bool
	}{
		{"complete heads differ, file larger", Identity{DeviceInode: "x", HeadFingerprint: a, HeadComplete: true}, Identity{DeviceInode: "x", HeadFingerprint: b, HeadComplete: true}, 99999, true},
		{"complete heads equal", Identity{DeviceInode: "x", HeadFingerprint: a, HeadComplete: true}, Identity{DeviceInode: "x", HeadFingerprint: a, HeadComplete: true}, 99999, false},
		{"committed head incomplete, file grew", Identity{DeviceInode: "x", HeadFingerprint: a}, Identity{DeviceInode: "x", HeadFingerprint: b, HeadComplete: true}, 99999, false},
		{"committed head incomplete, file shorter", Identity{DeviceInode: "x", HeadFingerprint: a}, Identity{DeviceInode: "x", HeadFingerprint: b}, 10, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isReplacement(tt.committed, tt.current, nil, stubFileInfo{size: tt.size}, 100); got != tt.want {
				t.Fatalf("isReplacement = %v, want %v", got, tt.want)
			}
		})
	}
}

// C1-05: a head rewritten while the companion was stopped is detected on
// restart through the persisted fingerprint, though the file is now longer.
func TestWatcherDetectsRewriteAcrossRestart(t *testing.T) {
	ctx := testContext(t)
	path := filepath.Join(t.TempDir(), "WoWCombatLog.txt")
	if err := writeFile(path, fullHead('a')+"old-1\nold-2\n"); err != nil {
		t.Fatal(err)
	}
	identity, _, err := ResolveIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	watcher := New(path, ResetOffset(0), identity)
	_, first := pollOnce(t, watcher, ctx)
	watcher.AckCommitted(first.Committed)
	stored := watcher.Identity().PersistedHead()
	if stored == "" {
		t.Fatal("complete head fingerprint should be persistable")
	}

	// Rewrite in place (same file handle identity) and grow past the offset.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(fullHead('b') + "new-1\nnew-2\nnew-3\nnew-4\n"); err != nil {
		t.Fatal(err)
	}
	file.Close()

	restarted, _, err := ResolveIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	watcher = New(path, first.Committed, restarted.WithPersistedHead(stored))
	resets := 0
	watcher.OnReset = func() { resets++ }
	events, result := pollOnce(t, watcher, ctx)
	if !result.Replaced || result.Committed.Generation != 1 || resets != 1 {
		t.Fatalf("replaced=%v generation=%d resets=%d", result.Replaced, result.Committed.Generation, resets)
	}
	if !strings.Contains(strings.Join(events, ","), "new-1") {
		t.Fatalf("new content must be read from the start, events=%v", events)
	}
}

// C1-05: truncation counts the buffered partial line, not only the offset.
func TestWatcherTruncationIncludesPartialLine(t *testing.T) {
	ctx := testContext(t)
	path := filepath.Join(t.TempDir(), "WoWCombatLog.txt")
	if err := writeFile(path, "line1\npartial-line-content"); err != nil {
		t.Fatal(err)
	}
	identity, _, err := ResolveIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	watcher := New(path, ResetOffset(0), identity)
	_, first := pollOnce(t, watcher, ctx)
	watcher.AckCommitted(first.Committed)
	if first.Committed.ByteOffset != 6 || first.Committed.PartialLine == "" {
		t.Fatalf("committed = %#v", first.Committed)
	}
	// Shorter than offset+partial but longer than the offset alone.
	if err := writeFile(path, "line1\nxy\n"); err != nil {
		t.Fatal(err)
	}
	_, result := pollOnce(t, watcher, ctx)
	if !result.Truncated && !result.Replaced {
		t.Fatalf("expected a new generation, result=%#v", result)
	}
	if result.Committed.Generation != 1 {
		t.Fatalf("generation = %d", result.Committed.Generation)
	}
}

// Appends to a small file keep refreshing the head until it is complete and
// do not count as replacement.
func TestWatcherGrowingHeadIsNotReplacement(t *testing.T) {
	ctx := testContext(t)
	path := filepath.Join(t.TempDir(), "WoWCombatLog.txt")
	if err := writeFile(path, "a\n"); err != nil {
		t.Fatal(err)
	}
	identity, _, err := ResolveIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	watcher := New(path, ResetOffset(0), identity)
	for i := 0; i < 3; i++ {
		_, result := pollOnce(t, watcher, ctx)
		if result.Replaced || result.Truncated {
			t.Fatalf("poll %d: unexpected reset %#v", i, result)
		}
		watcher.AckCommitted(result.Committed)
		if err := appendFile(path, strings.Repeat("b", 3000)+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	if !watcher.Identity().HeadComplete {
		t.Fatal("head fingerprint should be complete once the file passed the window")
	}
}

// C1-03: a newer WoWCombatLog-*.txt in the same folder is found; older,
// unrelated and equal-time files are not.
func TestNewerCombatLog(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 1, 15, 20, 0, 0, 0, time.UTC)
	write := func(name string, mod time.Time) string {
		path := filepath.Join(dir, name)
		if err := writeFile(path, "x\n"); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
		return path
	}
	current := write("WoWCombatLog-011526_200000.txt", base)
	write("WoWCombatLog-011426_200000.txt", base.Add(-time.Hour))
	write("notes.txt", base.Add(time.Hour))
	write("WoWCombatLog-same.txt", base)

	if _, ok, err := NewerCombatLog(current); err != nil || ok {
		t.Fatalf("no newer log expected, ok=%v err=%v", ok, err)
	}

	newer := write("WoWCombatLog-011526_210000.txt", base.Add(2*time.Minute))
	newest := write("WoWCombatLog-011526_220000.txt", base.Add(5*time.Minute))
	got, ok, err := NewerCombatLog(current)
	if err != nil || !ok || got != newest {
		t.Fatalf("got %q ok=%v err=%v, want %q (not %q)", got, ok, err, newest, newer)
	}

	// An unrelated file name is never swapped out.
	if _, ok, _ := NewerCombatLog(filepath.Join(dir, "notes.txt")); ok {
		t.Fatal("non combat-log path must not follow")
	}

	// A removed current log falls through to the newest one.
	if err := os.Remove(current); err != nil {
		t.Fatal(err)
	}
	if got, ok, _ := NewerCombatLog(current); !ok || got != newest {
		t.Fatalf("removed current: got %q ok=%v", got, ok)
	}
}
