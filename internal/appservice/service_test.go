package appservice

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/applog"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/uploader"
)

const (
	logHeader = "COMBAT_LOG_VERSION,22,ADVANCED_LOG_ENABLED,1,BUILD_VERSION,12.0.0,PROJECT_ID,1\n"
	logStart  = `1/15/2026 20:00:00.0000 CHALLENGE_MODE_START,"Synthetic Dungeon",501,100,12,[1]` + "\n"
	logHit    = `1/15/2026 20:00:01.0000 SPELL_DAMAGE,Creature-0-9999-9999-99999-900001-0000000001,"Synthetic Caster",0xa48,0x0,Player-9999-00000001,"TrackedAlpha-SyntheticRealm",0x512,0x0,900001,"Synthetic Bolt",0x40,Player-9999-00000001,0000000000000000,0,100000,0,50000,1000,0,0,0,0,100,100,0,10.00,20.00,9999,0.0000,500,120000,120000,20000,0x40,0,0,0,nil,nil,nil,ST` + "\n"
)

func logDeath(clock string) string {
	return "1/15/2026 " + clock + " UNIT_DIED,0000000000000000,nil,0x80000000,0x80000000," + testGUID + `,"TrackedAlpha-SyntheticRealm",0x512,0x0,0,0` + "\n"
}

// mockIngest accepts every well-formed batch with the right key, like the
// Yeetcraft ingest route, and answers 401 otherwise.
type mockIngest struct {
	mu     sync.Mutex
	events map[string]bool
	posts  int
}

func (m *mockIngest) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-API-Key") != testKey {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":{"code":"invalid_api_key","message":"bad key","retryable":false}}`)
		return
	}
	body, _ := io.ReadAll(r.Body)
	req, err := uploader.DecodeRequest(body)
	if err != nil {
		w.WriteHeader(http.StatusUnprocessableEntity)
		io.WriteString(w, `{"error":{"code":"schema_validation_failed","message":"x","retryable":false}}`)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.events == nil {
		m.events = map[string]bool{}
	}
	m.posts++
	resp := uploader.BatchResponse{SchemaVersion: uploader.SchemaVersion, BatchID: req.BatchID}
	for i, ev := range req.Events {
		outcome := storage.OutcomeAccepted
		if m.events[ev.ClientEventID] {
			outcome = storage.OutcomeDuplicate
		}
		m.events[ev.ClientEventID] = true
		resp.Results = append(resp.Results, uploader.EventResult{
			ClientEventID: ev.ClientEventID, Outcome: outcome, Code: outcome,
			ServerEventID: fmt.Sprintf("d4000004-0004-4000-8000-%012d", len(m.events)*100+i),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (m *mockIngest) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.events)
}

type harness struct {
	t       *testing.T
	paths   Paths
	creds   *MemoryCredentials
	logsDir string
	logPath string
	server  *httptest.Server
	ingest  *mockIngest
}

func newHarness(t *testing.T) *harness {
	dir := t.TempDir()
	h := &harness{t: t, paths: PathsIn(filepath.Join(dir, "appdata")), creds: &MemoryCredentials{}, ingest: &mockIngest{}}
	h.logsDir = filepath.Join(dir, "World of Warcraft", "_retail_", "Logs")
	os.MkdirAll(h.logsDir, 0o700)
	h.logPath = filepath.Join(h.logsDir, "WoWCombatLog-011526_200000.txt")
	h.server = httptest.NewServer(h.ingest)
	t.Cleanup(h.server.Close)
	return h
}

func (h *harness) open() (*Service, *applog.RotatingFile) {
	h.t.Helper()
	lf, err := applog.OpenRotating(h.paths.LogDir, 0, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	svc := New(Options{
		Paths: h.paths, Credentials: h.creds, Logger: applog.NewLogger(lf), LogFile: lf,
		PollInterval: 10 * time.Millisecond,
		UploadTuning: &uploader.Config{IdlePoll: 20 * time.Millisecond, RequestTimeout: 5 * time.Second,
			Backoff: uploader.Backoff{Base: 20 * time.Millisecond, Max: 50 * time.Millisecond}},
	})
	if err := svc.Open(context.Background()); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { svc.Close(); lf.Close() })
	return svc, lf
}

func (h *harness) appendLog(s string) {
	h.t.Helper()
	f, err := os.OpenFile(h.logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		h.t.Fatal(err)
	}
	defer f.Close()
	f.WriteString(s)
}

func (h *harness) input(key string) SetupInput {
	return SetupInput{LogPath: h.logsDir, APIBaseURL: h.server.URL, APIKey: key, TrackedGUIDs: testGUID, LogTimezone: "UTC"}
}

func waitStatus(t *testing.T, svc *Service, what string, ok func(StatusView) bool) StatusView {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var last StatusView
	for time.Now().Before(deadline) {
		v, err := svc.Status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if ok(v) {
			return v
		}
		last = v
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s; capture=%+v sync=%+v", what, last.Capture.Health, last.Sync.Health)
	return last
}

// First run → capture → upload → pause → resume → restart: the full desktop
// lifecycle against a mock ingest server, with the key only in the
// credential store.
func TestServiceLifecycle(t *testing.T) {
	h := newHarness(t)
	svc, lf := h.open()
	ctx := context.Background()

	if !svc.NeedsSetup() {
		t.Fatal("first run should need setup")
	}
	v, _ := svc.Status(ctx)
	if v.Capture.State != CaptureSetupNeeded {
		t.Fatalf("capture = %s", v.Capture.State)
	}

	// Setup before WoW has written a log: capture waits.
	if res := svc.Configure(ctx, h.input(testKey)); !res.Saved {
		t.Fatalf("configure: %+v", res.Errors)
	}
	waitStatus(t, svc, "waiting for log", func(v StatusView) bool { return v.Capture.State == CaptureWaitingForLog })

	h.appendLog(logHeader + logStart + logHit + logDeath("20:00:01.0001"))
	v = waitStatus(t, svc, "first upload", func(v StatusView) bool { return v.Sync.State == SyncUpToDate })
	if v.Capture.State != CaptureMonitoring || v.Capture.Events != 1 || v.Sync.Uploaded != 1 || h.ingest.count() != 1 {
		t.Fatalf("after upload: capture=%+v sync=%+v server=%d", v.Capture, v.Sync, h.ingest.count())
	}
	if !strings.Contains(v.Capture.CurrentRun, "Synthetic Dungeon +12") || v.Capture.LastEvent == "" {
		t.Fatalf("capture detail = %+v", v.Capture)
	}

	// Pause: new lines are not read; resume picks them up from the offset.
	if err := svc.Pause(); err != nil {
		t.Fatal(err)
	}
	v, _ = svc.Status(ctx)
	if v.Capture.State != CapturePaused || !v.Paused {
		t.Fatalf("paused capture = %s", v.Capture.State)
	}
	h.appendLog(logDeath("20:05:00.0000"))
	time.Sleep(100 * time.Millisecond)
	if v, _ = svc.Status(ctx); v.Capture.Events != 1 {
		t.Fatalf("paused companion captured %d events", v.Capture.Events)
	}
	if err := svc.Resume(); err != nil {
		t.Fatal(err)
	}
	v = waitStatus(t, svc, "second upload", func(v StatusView) bool {
		return v.Capture.Events == 2 && v.Sync.State == SyncUpToDate
	})
	// The cached hint counts follow new events: the second death has no
	// damage before it, so it is low confidence.
	if v.Review.LowConfidence != 1 {
		t.Fatalf("low-confidence hints = %d, want 1", v.Review.LowConfidence)
	}

	// The key is in the credential store only.
	for _, path := range []string{h.paths.Config, filepath.Join(h.paths.LogDir, applog.FileName)} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), testKey) {
			t.Fatalf("%s contains the companion key", filepath.Base(path))
		}
	}
	summary, err := svc.DiagnosticSummary(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(summary, testKey) || strings.Contains(summary, testGUID) {
		t.Fatal("diagnostic summary leaks the key or a GUID")
	}

	// Restart: pause state and offsets persist; nothing is sent twice.
	svc.Close()
	lf.Close()
	svc2, _ := h.open()
	if svc2.NeedsSetup() {
		t.Fatal("settings lost on restart")
	}
	h.appendLog(logDeath("20:10:00.0000"))
	waitStatus(t, svc2, "third upload", func(v StatusView) bool {
		return v.Capture.Events == 3 && v.Sync.Uploaded == 3 && v.Sync.State == SyncUpToDate
	})
	if h.ingest.count() != 3 {
		t.Fatalf("server events = %d, want 3", h.ingest.count())
	}

	// Clearing diagnostic history removes acknowledged rows and the log only.
	res, err := svc2.ClearDiagnosticHistory(ctx)
	if err != nil || res.Events != 3 || !res.LogsCleared {
		t.Fatalf("clear = %+v, %v", res, err)
	}
	v, _ = svc2.Status(ctx)
	if v.Capture.Events != 0 || v.Sync.State != SyncUpToDate || v.Capture.CurrentRun == "" {
		t.Fatalf("after clear: capture=%+v sync=%+v", v.Capture, v.Sync.Health)
	}
}

// A rejected key pauses upload (shown as sync health, not capture); saving
// the right key resumes it without losing the captured death.
func TestServiceWrongKeyPausesUntilFixed(t *testing.T) {
	h := newHarness(t)
	h.appendLog(logHeader + logStart + logHit + logDeath("20:00:01.0001"))
	svc, _ := h.open()
	ctx := context.Background()

	wrong := "wrong-companion-key-0123456789abcdef-xx"
	if res := svc.Configure(ctx, h.input(wrong)); !res.Saved {
		t.Fatalf("configure: %+v", res.Errors)
	}
	v := waitStatus(t, svc, "auth pause", func(v StatusView) bool { return v.Sync.State == SyncAuthPaused })
	if v.Capture.State != CaptureMonitoring || v.Sync.Pending != 1 {
		t.Fatalf("capture must keep going while upload is paused: %+v %+v", v.Capture.Health, v.Sync)
	}

	in := h.input(testKey)
	if res := svc.Configure(ctx, in); !res.Saved {
		t.Fatalf("configure: %+v", res.Errors)
	}
	waitStatus(t, svc, "recovered", func(v StatusView) bool { return v.Sync.State == SyncUpToDate })
	if h.ingest.count() != 1 {
		t.Fatalf("server events = %d", h.ingest.count())
	}
	// Leaving the key empty keeps the stored one.
	in.APIKey = ""
	if res := svc.Configure(ctx, in); !res.Saved {
		t.Fatalf("configure keeping key: %+v", res.Errors)
	}
	if key, ok, _ := h.creds.Load(); !ok || key.Reveal() != testKey {
		t.Fatal("stored key changed")
	}
}

// Review actions are audited and requeued items are sent again.
func TestServiceReviewActions(t *testing.T) {
	h := newHarness(t)
	// A death before any CHALLENGE_MODE_START is held locally.
	h.appendLog(logHeader + logDeath("19:00:00.0000"))
	svc, _ := h.open()
	ctx := context.Background()
	in := h.input(testKey)
	in.APIBaseURL, in.APIKey = "", ""
	if res := svc.Configure(ctx, in); !res.Saved {
		t.Fatalf("configure: %+v", res.Errors)
	}
	waitStatus(t, svc, "held item", func(v StatusView) bool { return v.Review.NeedsReview == 1 })

	items, err := svc.ReviewList(ctx, ScopeAttention)
	if err != nil || len(items) != 1 || items[0].State != storage.DispositionHeld || !items[0].CanIgnore || items[0].Why == "" {
		t.Fatalf("review list = %+v, %v", items, err)
	}
	if _, err := svc.ReviewAction(ctx, storage.ReviewActionIgnore, []int64{items[0].ID}, " "); err == nil {
		t.Fatal("ignore without a reason must fail")
	}
	if _, err := svc.ReviewAction(ctx, "delete", []int64{items[0].ID}, "x"); err == nil {
		t.Fatal("unknown action must fail")
	}
	res, err := svc.ReviewAction(ctx, storage.ReviewActionIgnore, []int64{items[0].ID}, "logged in town")
	if err != nil || len(res.Changed) != 1 {
		t.Fatalf("ignore = %+v, %v", res, err)
	}
	detail, err := svc.ReviewDetail(ctx, items[0].ID)
	if err != nil || detail.State != storage.DispositionIgnored || len(detail.History) != 1 || !detail.CanRestore {
		t.Fatalf("detail = %+v, %v", detail, err)
	}
	if items, _ := svc.ReviewList(ctx, ScopeAttention); len(items) != 0 {
		t.Fatalf("attention after ignore = %d", len(items))
	}
	if _, err := svc.ReviewAction(ctx, storage.ReviewActionRestore, []int64{items[0].ID}, ""); err != nil {
		t.Fatal(err)
	}
	if items, _ := svc.ReviewList(ctx, ScopeAttention); len(items) != 1 {
		t.Fatalf("restore should bring it back, got %d", len(items))
	}
}

func TestRetryNowWithoutUpload(t *testing.T) {
	h := newHarness(t)
	svc, _ := h.open()
	res, err := svc.RetryNow(context.Background())
	if err != nil || !strings.Contains(res.Message, "off") {
		t.Fatalf("retry = %+v, %v", res, err)
	}
	if err := svc.Pause(); err == nil {
		t.Fatal("pause before setup must fail")
	}
}

// Retry now must not claim to retry when no uploader can run.
func TestRetryNowReportsMissingKey(t *testing.T) {
	h := newHarness(t)
	svc, lf := h.open()
	ctx := context.Background()
	if res := svc.Configure(ctx, h.input(testKey)); !res.Saved {
		t.Fatalf("configure: %+v", res.Errors)
	}
	svc.Close()
	lf.Close()
	h.creds.Delete() // for example removed in Credential Manager

	svc2, _ := h.open()
	v, err := svc2.Status(ctx)
	if err != nil || v.Sync.State != SyncMisconfig {
		t.Fatalf("sync = %+v, %v", v.Sync.Health, err)
	}
	res, err := svc2.RetryNow(ctx)
	if err != nil || !strings.Contains(res.Message, "Nothing was sent") {
		t.Fatalf("retry = %+v, %v", res, err)
	}
}

// When settings cannot be saved, the previously stored key is put back so
// key and settings never disagree.
func TestConfigureRestoresKeyWhenSettingsFail(t *testing.T) {
	h := newHarness(t)
	svc, _ := h.open()
	ctx := context.Background()
	if res := svc.Configure(ctx, h.input(testKey)); !res.Saved {
		t.Fatalf("configure: %+v", res.Errors)
	}
	// Make config.json unreplaceable: a non-empty directory in its place.
	if err := os.Remove(h.paths.Config); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(h.paths.Config, "blocker"), 0o700); err != nil {
		t.Fatal(err)
	}
	res := svc.Configure(ctx, h.input("another-synthetic-key-0123456789abcdef"))
	if res.Saved || len(res.Errors) == 0 {
		t.Fatalf("configure should fail: %+v", res)
	}
	if key, ok, _ := h.creds.Load(); !ok || key.Reveal() != testKey {
		t.Fatal("previous key was not restored")
	}

	// With no previous key, a failed save leaves none behind.
	h.creds.Delete()
	svc.Configure(ctx, h.input("another-synthetic-key-0123456789abcdef"))
	if _, ok, _ := h.creds.Load(); ok {
		t.Fatal("new key kept although settings were not saved")
	}
}
