package storage

import (
	"context"
	"testing"
	"time"
)

// C1-05: the head fingerprint round-trips with the file state, and status can
// read the most recent file state.
func TestFileStateHeadFingerprintAndLatest(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	if latest, err := db.GetLatestFileState(ctx); err != nil || latest != nil {
		t.Fatalf("empty db latest = %+v, err %v", latest, err)
	}

	first := testFileState(10)
	first.HeadFingerprint = "abc123"
	if err := db.Commit(ctx, CommitInput{File: first}); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetFileState(ctx, first.Path, first.FileIdentity)
	if err != nil || got == nil || got.HeadFingerprint != "abc123" {
		t.Fatalf("state = %+v, err %v", got, err)
	}

	second := testFileState(5)
	second.Path = "/tmp/WoWCombatLog-2.txt"
	second.FileIdentity = "identity-2"
	if err := db.Commit(ctx, CommitInput{File: second}); err != nil {
		t.Fatal(err)
	}
	latest, err := db.GetLatestFileState(ctx)
	if err != nil || latest == nil || latest.Path != second.Path || latest.HeadFingerprint != "" {
		t.Fatalf("latest = %+v, err %v", latest, err)
	}
}

// Status follows the file committed last, even when it is an older row.
func TestLatestFileStateFollowsLastCommit(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()
	a := testFileState(10)
	b := testFileState(5)
	b.Path, b.FileIdentity = "/tmp/WoWCombatLog-2.txt", "identity-2"
	for _, s := range []FileState{a, b} {
		if err := db.Commit(ctx, CommitInput{File: s}); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(20 * time.Millisecond)
	a.ByteOffset = 20
	if err := db.Commit(ctx, CommitInput{File: a}); err != nil {
		t.Fatal(err)
	}
	latest, err := db.GetLatestFileState(ctx)
	if err != nil || latest == nil || latest.Path != a.Path || latest.ByteOffset != 20 {
		t.Fatalf("latest = %+v, err %v; want the re-committed first file", latest, err)
	}
}
