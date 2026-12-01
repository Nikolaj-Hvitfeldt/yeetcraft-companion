package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/config"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/detection"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/logwatcher"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/session"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
)

const (
	regHeader = "COMBAT_LOG_VERSION,22,ADVANCED_LOG_ENABLED,1,BUILD_VERSION,12.0.0,PROJECT_ID,1\n"
	regStart  = `1/15/2026 20:00:00.0000 CHALLENGE_MODE_START,"Synthetic Dungeon",501,100,12,[1]` + "\n"
)

func regDeath(clock string) string {
	return "1/15/2026 " + clock + " UNIT_DIED,0000000000000000,nil,0x80000000,0x80000000," + testTrackedGUID + `,"TrackedAlpha-SyntheticRealm",0x512,0x0,0,0` + "\n"
}

type regEvent struct {
	clientEventID string
	runClientID   string
	holdReason    string
}

func regEvents(t *testing.T, dbPath string) []regEvent {
	t.Helper()
	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.SQL().Query(`SELECT e.client_event_id, r.client_run_id, e.hold_reason FROM events e JOIN runs r ON r.id = e.run_id ORDER BY e.id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []regEvent
	for rows.Next() {
		var e regEvent
		if err := rows.Scan(&e.clientEventID, &e.runClientID, &e.holdReason); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func regRunStatus(t *testing.T, dbPath string) string {
	t.Helper()
	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	runID, _ := expectedSpellDamageIDs(t)
	run, err := db.GetRunByClientRunID(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if run == nil {
		return ""
	}
	return run.Status
}

// C1-01: after a failed CHALLENGE_MODE_END the run is abandoned and a later
// death is held (run_context_incomplete, filed under the last run for review
// context as docs/PHASE_5_LOCAL_REVIEW.md describes), never uploadable under
// the old key.
func TestFailedEndAbandonsRunAndHoldsLaterDeaths(t *testing.T) {
	dir := t.TempDir()
	log := regHeader + regStart + regDeath("20:01:00.0000") +
		"1/15/2026 20:10:00.0000 CHALLENGE_MODE_END,501,0,12,600000,0,0\n" +
		regDeath("20:40:00.0000")
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", log)
	dbPath := filepath.Join(dir, "companion.db")
	if code := runOnce(t, logPath, dbPath, testLookup(nil)); code != exitOK {
		t.Fatalf("exit = %d", code)
	}
	runID, _ := expectedSpellDamageIDs(t)
	events := regEvents(t, dbPath)
	if len(events) != 2 {
		t.Fatalf("events = %+v", events)
	}
	if events[0].runClientID != runID || events[0].holdReason != "" {
		t.Fatalf("death in run = %+v", events[0])
	}
	if !strings.HasPrefix(events[1].clientEventID, "local:held:") || !strings.Contains(events[1].holdReason, string(detection.DeathHoldRunContextIncomplete)) {
		t.Fatalf("death after failed END = %+v, want held", events[1])
	}
	if status := regRunStatus(t, dbPath); status != storage.RunStatusAbandoned {
		t.Fatalf("run status = %q, want abandoned", status)
	}
}

// C1-01: a run the session abandons for inactivity also ends in the tracker.
func TestInactivityAbandonEndsTrackerRun(t *testing.T) {
	dir := t.TempDir()
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", regHeader+regStart)
	dbPath := filepath.Join(dir, "companion.db")
	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tz, _ := time.LoadLocation("UTC")
	tracker, err := detection.NewTracker([]string{testTrackedGUID}, tz)
	if err != nil {
		t.Fatal(err)
	}
	svc := &captureService{
		cfg:     config.Config{LogTimezone: tz},
		db:      db,
		tracker: tracker,
		session: session.NewManager(time.Millisecond),
	}
	ctx := context.Background()
	if err := svc.openLog(ctx, logPath); err != nil {
		t.Fatal(err)
	}
	if err := svc.pollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if !tracker.RunActive() {
		t.Fatal("run should be active after START")
	}
	time.Sleep(5 * time.Millisecond)
	if err := svc.tick(ctx); err != nil {
		t.Fatal(err)
	}
	if tracker.RunActive() {
		t.Fatal("tracker run must end when the session abandons it")
	}
	appendTestLog(t, logPath, regDeath("21:00:00.0000"))
	if err := svc.pollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	events := regEvents(t, dbPath)
	if len(events) != 1 || !strings.HasPrefix(events[0].clientEventID, "local:held:") || events[0].holdReason != string(detection.DeathHoldRunContextIncomplete) {
		t.Fatalf("events = %+v, want one held death", events)
	}
	if status := regRunStatus(t, dbPath); status != storage.RunStatusAbandoned {
		t.Fatalf("run status = %q, want abandoned", status)
	}
}

// C3-01: Ctrl+C during a key exits 0 and leaves the run active, so a restart
// mid-key keeps binding deaths to it.
func TestShutdownKeepsActiveRunAndExitsZero(t *testing.T) {
	dir := t.TempDir()
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", regHeader+regStart+regDeath("20:00:01.0001"))
	dbPath := filepath.Join(dir, "companion.db")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		done <- runCapture(ctx, captureOptions{
			LogFile:           logPath,
			DBPath:            dbPath,
			PollInterval:      5 * time.Millisecond,
			InactivityTimeout: time.Hour,
			Lookup:            testLookup(nil),
		}, io.Discard)
	}()
	// Wait until capture has committed the run instead of sleeping a fixed
	// time, so a slow runner cannot cancel before the first poll.
	waitForActiveRun(t, dbPath)
	cancel()
	select {
	case code := <-done:
		if code != exitOK {
			t.Fatalf("exit = %d, want %d", code, exitOK)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("capture did not stop")
	}
	if status := regRunStatus(t, dbPath); status != storage.RunStatusActive {
		t.Fatalf("run status = %q, want active after shutdown", status)
	}

	// Restart mid-key: a new death still binds to the restored run.
	appendTestLog(t, logPath, regDeath("20:05:00.0000"))
	if code := runOnce(t, logPath, dbPath, testLookup(nil)); code != exitOK {
		t.Fatalf("restart exit = %d", code)
	}
	runID, _ := expectedSpellDamageIDs(t)
	for _, e := range regEvents(t, dbPath) {
		if e.runClientID != runID || e.holdReason != "" {
			t.Fatalf("event %+v should bind to the restored run", e)
		}
	}
}

// C3-01: when the ticker wins the race against cancellation, the poll's
// context error is a clean shutdown, not a failure.
func TestCanceledPollIsCleanShutdown(t *testing.T) {
	dir := t.TempDir()
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", regHeader)
	db, err := storage.Open(filepath.Join(dir, "companion.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tracker, _ := detection.NewTracker([]string{testTrackedGUID}, time.UTC)
	svc := &captureService{db: db, tracker: tracker, session: session.NewManager(time.Hour)}
	if err := svc.openLog(context.Background(), logPath); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = svc.tick(ctx)
	if err == nil || !shutdownRequested(ctx, err) {
		t.Fatalf("tick error %v should count as shutdown", err)
	}
	if shutdownRequested(context.Background(), err) {
		t.Fatal("a cancellation error without a canceled context is a real failure")
	}
}

// C3-04: poll interval and inactivity timeout parsing.
func TestParsePollInterval(t *testing.T) {
	tests := []struct {
		raw     string
		want    time.Duration
		wantErr bool
	}{
		{"", defaultPollInterval, false},
		{"250ms", 250 * time.Millisecond, false},
		{"1s", time.Second, false},
		{"1m", time.Minute, false},
		{"1h", time.Hour, false},
		{"500us", 500 * time.Microsecond, false},
		{"500", 500 * time.Millisecond, false},
		{"0", 0, true},
		{"0s", 0, true},
		{"0ms", 0, true},
		{"-5ms", 0, true},
		{"-1", 0, true},
		{"fast", 0, true},
		{"99999999999999999", 0, true}, // overflows time.Duration
	}
	for _, tt := range tests {
		got, err := parsePollInterval(tt.raw)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Fatalf("parsePollInterval(%q) = %v, %v; want %v, err=%v", tt.raw, got, err, tt.want, tt.wantErr)
		}
	}
	for _, raw := range []string{"0", "0s", "-1m"} {
		if _, err := parseInactivityTimeout(raw); err == nil {
			t.Fatalf("parseInactivityTimeout(%q) should fail", raw)
		}
	}
	if got, err := parseInactivityTimeout("45m"); err != nil || got != 45*time.Minute {
		t.Fatalf("parseInactivityTimeout(45m) = %v, %v", got, err)
	}
}

// C3-04: a zero poll interval fails before anything is written.
func TestZeroPollIntervalWritesNothing(t *testing.T) {
	dir := t.TempDir()
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", regHeader)
	dbPath := filepath.Join(dir, "data", "companion.db")
	stderr, err := os.Create(filepath.Join(dir, "stderr.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	for _, args := range [][]string{
		{"--log-file", logPath, "--db-path", dbPath, "--poll-interval", "0"},
		{"--log-file", logPath, "--db-path", dbPath, "--inactivity-timeout", "0s"},
	} {
		if code := run(args, stderr); code != exitFailure {
			t.Fatalf("run(%v) = %d, want %d", args, code, exitFailure)
		}
	}
	// runCapture itself refuses too (callers other than run).
	if code := runCapture(context.Background(), captureOptions{LogFile: logPath, DBPath: dbPath, Lookup: testLookup(nil)}, io.Discard); code != exitFailure {
		t.Fatalf("runCapture with zero interval = %d", code)
	}
	if _, err := os.Stat(filepath.Dir(dbPath)); !os.IsNotExist(err) {
		t.Fatalf("database directory must not be created, stat err = %v", err)
	}
}

// C1-02: an oversized garbage line no longer wedges capture; later deaths
// are captured and status reports the skipped line.
func TestOversizedLineIsSkippedAndReported(t *testing.T) {
	dir := t.TempDir()
	garbage := strings.Repeat("\x00", 300<<10) + "\n"
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", regHeader+regStart+garbage+regDeath("20:00:01.0001"))
	dbPath := filepath.Join(dir, "companion.db")
	if code := runOnce(t, logPath, dbPath, testLookup(nil)); code != exitOK {
		t.Fatalf("exit = %d", code)
	}
	if events := regEvents(t, dbPath); len(events) != 1 || events[0].holdReason != "" {
		t.Fatalf("events = %+v", events)
	}
	mustContain(t, statusOutput(t, dbPath, nil), "skipped lines:        1 oversized, 0 malformed")

	// The head fingerprint of a log over 4 KiB is persisted (C1-05).
	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	identity, _, err := logwatcher.ResolveIdentity(logPath)
	if err != nil {
		t.Fatal(err)
	}
	state, err := db.GetFileState(context.Background(), logPath, identity.StorageKey())
	if err != nil || state == nil || state.HeadFingerprint == "" {
		t.Fatalf("file state = %+v, err %v; want a head fingerprint", state, err)
	}
}

// C1-03: after the old log is read to its end, capture follows a newer
// WoWCombatLog-*.txt in the same folder, keeping the active run.
func TestCaptureFollowsNewerCombatLog(t *testing.T) {
	dir := t.TempDir()
	oldPath := writeTestLog(t, dir, "WoWCombatLog-011526_200000.txt", regHeader+regStart)
	newPath := writeTestLog(t, dir, "WoWCombatLog-011526_200500.txt", regHeader+regDeath("20:00:01.0001"))
	base := time.Now().Add(-time.Hour)
	if err := os.Chtimes(oldPath, base, base); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newPath, base.Add(time.Minute), base.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "companion.db")
	if code := runOnce(t, oldPath, dbPath, testLookup(nil)); code != exitOK {
		t.Fatalf("exit = %d", code)
	}
	runID, eventID := expectedSpellDamageIDs(t)
	events := regEvents(t, dbPath)
	if len(events) != 1 || events[0].clientEventID != eventID || events[0].runClientID != runID {
		t.Fatalf("events = %+v, want the new file's death bound to the run", events)
	}
	// Restarting on the old path neither duplicates nor misses anything.
	if code := runOnce(t, oldPath, dbPath, testLookup(nil)); code != exitOK {
		t.Fatalf("restart exit = %d", code)
	}
	if n := len(regEvents(t, dbPath)); n != 1 {
		t.Fatalf("events after restart = %d, want 1", n)
	}
	mustContain(t, statusOutput(t, dbPath, nil), "combat log:           "+newPath)
}

// waitForActiveRun polls the database (tolerating a busy or not yet created
// file) until the synthetic run is stored as active.
func waitForActiveRun(t *testing.T, dbPath string) {
	t.Helper()
	runID, _ := expectedSpellDamageIDs(t)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(dbPath); err == nil {
			if db, err := storage.Open(dbPath); err == nil {
				run, err := db.GetRunByClientRunID(context.Background(), runID)
				db.Close()
				if err == nil && run != nil && run.Status == storage.RunStatusActive {
					return
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("capture never committed the active run")
}

// A followed log deleted from the Logs folder is replaced by a newer one
// instead of stopping capture.
func TestDeletedLogFollowsNewerOne(t *testing.T) {
	dir := t.TempDir()
	oldPath := writeTestLog(t, dir, "WoWCombatLog-011526_200000.txt", regHeader+regStart)
	dbPath := filepath.Join(dir, "companion.db")
	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tracker, _ := detection.NewTracker([]string{testTrackedGUID}, time.UTC)
	svc := &captureService{cfg: config.Config{LogTimezone: time.UTC}, db: db, tracker: tracker, session: session.NewManager(time.Hour), followEvery: time.Hour}
	ctx := context.Background()
	if err := svc.openLog(ctx, oldPath); err != nil {
		t.Fatal(err)
	}
	if err := svc.pollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	newPath := writeTestLog(t, dir, "WoWCombatLog-011526_200500.txt", regHeader+regDeath("20:00:01.0001"))
	if err := os.Remove(oldPath); err != nil {
		t.Fatal(err)
	}
	if err := svc.pollOnce(ctx); err != nil {
		t.Fatalf("poll after deletion: %v", err)
	}
	if svc.watcher.Path != newPath {
		t.Fatalf("watching %q, want %q", svc.watcher.Path, newPath)
	}
	if n := len(regEvents(t, dbPath)); n != 1 {
		t.Fatalf("events = %d, want the new log's death", n)
	}
}
