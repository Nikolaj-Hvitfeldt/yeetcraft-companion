package uploader

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/session"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
)

const (
	testRunStart = "2026-02-10T18:30:00.000000000Z"
	testGUID     = "Player-0001-00000001"
	otherGUID    = "Player-0001-00000002"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock {
	// Capture enqueues with the real wall clock, so the fake clock starts just
	// after it.
	return &fakeClock{t: time.Now().UTC().Truncate(time.Second).Add(2 * time.Second)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type eventSpec struct {
	GUID      string
	Death     string
	Ordinal   int
	Encounter int64
	// Causes replaces the default melee cause when set.
	Causes []storage.CauseInput
}

func openDB(t *testing.T) (*storage.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "companion.db")
	db, err := storage.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db, path
}

func testRunID(t *testing.T) string {
	t.Helper()
	id, err := session.ClientRunID(session.RunIDParams{ChallengeModeStartInstant: testRunStart, ChallengeMapID: 375, KeystoneLevel: 12})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// seed commits events through the normal capture path (which enqueues the
// outbox rows) and returns their clientEventIds in order.
func seed(t *testing.T, db *storage.DB, specs ...eventSpec) []string {
	t.Helper()
	runID := testRunID(t)
	var events []storage.EventInput
	var ids []string
	for _, s := range specs {
		id, err := session.ClientEventID(session.EventIDParams{ClientRunID: runID, CharacterGUID: s.GUID, DeathInstant: s.Death, Ordinal: s.Ordinal})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		causes := s.Causes
		if causes == nil {
			causes = []storage.CauseInput{{
				Rank: 1, SourceType: "melee", CreatureID: 165251, HasCreatureID: true,
				Amount: 98450, Overkill: 1200, Confidence: "high",
			}}
		}
		events = append(events, storage.EventInput{
			ClientEventID: id,
			ClientRunID:   runID,
			CharacterGUID: s.GUID,
			DeathInstant:  s.Death,
			Ordinal:       s.Ordinal,
			EncounterID:   s.Encounter,
			HasEncounter:  s.Encounter > 0,
			Causes:        causes,
		})
	}
	err := db.Commit(context.Background(), storage.CommitInput{
		Runs: []storage.RunInput{{
			ClientRunID: runID, ChallengeModeStartInstant: testRunStart, ChallengeMapID: 375, KeystoneLevel: 12,
			Status: storage.RunStatusActive, StartedAt: time.Date(2026, 2, 10, 18, 30, 0, 0, time.UTC),
		}},
		Events: events,
		File:   storage.FileState{Path: "WoWCombatLog.txt", FileIdentity: "test", ByteOffset: int64(len(specs))},
	})
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	return ids
}

func twoDeaths() []eventSpec {
	return []eventSpec{
		{GUID: testGUID, Death: "2026-02-10T18:45:12.123456789Z"},
		{GUID: testGUID, Death: "2026-02-10T19:02:33.987654321Z", Encounter: 2901},
	}
}

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(&l.buf, format+"\n", args...)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func newTestUploader(t *testing.T, db *storage.DB, baseURL string, clock *fakeClock, logs *logBuffer, tune func(*Config)) *Uploader {
	t.Helper()
	cfg := Config{
		BaseURL:        baseURL,
		APIKey:         testAPIKey,
		RequestTimeout: 2 * time.Second,
		Backoff:        Backoff{Base: 10 * time.Second, Max: 5 * time.Minute},
	}
	if tune != nil {
		tune(&cfg)
	}
	u, err := New(db, cfg, WithClock(clock.Now), WithJitter(func() float64 { return 0.5 }), WithLogger(logs.logf))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return u
}

func mustRun(t *testing.T, u *Uploader) Report {
	t.Helper()
	r, err := u.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	return r
}

func upload(t *testing.T, db *storage.DB, id string) storage.UploadRecord {
	t.Helper()
	rec, err := db.GetUpload(context.Background(), id)
	if err != nil || rec == nil {
		t.Fatalf("GetUpload(%s): %v %v", id, rec, err)
	}
	return *rec
}

func syncStatus(t *testing.T, db *storage.DB) storage.UploadStatus {
	t.Helper()
	s, err := db.UploadStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func assertNoSecretLeak(t *testing.T, logs *logBuffer, db *storage.DB, ids []string) {
	t.Helper()
	if strings.Contains(logs.String(), testAPIKey) {
		t.Fatal("logs contain the API key")
	}
	for _, id := range ids {
		if rec := upload(t, db, id); strings.Contains(rec.LastErrorMessage, testAPIKey) {
			t.Fatal("stored error message contains the API key")
		}
	}
}

func TestAcceptedBatchMarksUploadedAndRecordsSync(t *testing.T) {
	db, _ := openDB(t)
	ids := seed(t, db, twoDeaths()...)
	mock := newMockIngest(t)
	clock, logs := newClock(), &logBuffer{}
	u := newTestUploader(t, db, mock.srv.URL, clock, logs, nil)

	r := mustRun(t, u)
	if r.Result != "acknowledged" || r.Events != 2 || r.Outcomes["accepted"] != 2 {
		t.Fatalf("report = %+v", r)
	}
	for _, id := range ids {
		rec := upload(t, db, id)
		if rec.State != storage.UploadStateUploaded || rec.Outcome != "accepted" || rec.ServerEventID == "" || rec.Attempts != 1 {
			t.Fatalf("upload = %+v", rec)
		}
	}
	req := mock.request(0)
	if got := req.Header.Get("X-API-Key"); got != testAPIKey {
		t.Fatal("credential not sent in X-API-Key")
	}
	if req.Header.Get("Idempotency-Key") != "" {
		t.Fatal("v1 has no Idempotency-Key header")
	}
	if bytes.Contains(req.Body, []byte(`"category"`)) {
		t.Fatal("companion must not send category")
	}
	status := syncStatus(t, db)
	if status.LastSuccessAt == nil || !status.LastSuccessAt.Equal(clock.Now()) {
		t.Fatalf("last successful sync = %v", status.LastSuccessAt)
	}
	if r := mustRun(t, u); r.Result != "idle" {
		t.Fatalf("second pass = %+v, want idle", r)
	}
	if mock.requestCount() != 1 {
		t.Fatalf("requests = %d, want 1", mock.requestCount())
	}
	assertNoSecretLeak(t, logs, db, ids)
}

func TestDuplicateAcknowledgementIsUploaded(t *testing.T) {
	db, _ := openDB(t)
	ids := seed(t, db, twoDeaths()...)
	mock := newMockIngest(t)
	// Another installation (or a lost local DB) already delivered these.
	candidates := loadCandidates(t, db)
	for _, c := range candidates {
		mock.preload(EventFromCandidate(c))
	}
	before := mock.committedRows()

	u := newTestUploader(t, db, mock.srv.URL, newClock(), &logBuffer{}, nil)
	r := mustRun(t, u)
	if r.Outcomes["duplicate"] != 2 {
		t.Fatalf("report = %+v", r)
	}
	for _, id := range ids {
		if rec := upload(t, db, id); rec.State != storage.UploadStateUploaded || rec.Outcome != "duplicate" || rec.ServerEventID == "" {
			t.Fatalf("upload = %+v", rec)
		}
	}
	if mock.committedRows() != before {
		t.Fatal("duplicate changed the server count")
	}
}

// loadCandidates reads the outbox rows the way the builder sees them, without
// leaving a batch behind.
func loadCandidates(t *testing.T, db *storage.DB) []storage.UploadCandidate {
	t.Helper()
	var out []storage.UploadCandidate
	errStop := fmt.Errorf("stop")
	_, err := db.ClaimUploadBatch(context.Background(), storage.ClaimOptions{Now: time.Now().Add(time.Hour), Lease: time.Minute, MaxEvents: 100},
		func(c []storage.UploadCandidate) (storage.BuiltBatch, error) {
			out = c
			return storage.BuiltBatch{}, errStop
		})
	if err == nil {
		t.Fatal("expected the probe builder to abort the claim")
	}
	return out
}

func TestMixedOutcomes(t *testing.T) {
	db, _ := openDB(t)
	ids := seed(t, db,
		eventSpec{GUID: testGUID, Death: "2026-02-10T18:40:00.000000000Z"},  // accepted
		eventSpec{GUID: testGUID, Death: "2026-02-10T18:41:00.000000000Z"},  // duplicate
		eventSpec{GUID: otherGUID, Death: "2026-02-10T18:42:00.000000000Z"}, // needs_review
		eventSpec{GUID: testGUID, Death: "2026-02-10T18:43:00.000000000Z"},  // rejected
	)
	mock := newMockIngest(t)
	candidates := loadCandidates(t, db)
	mock.preload(EventFromCandidate(candidates[1]))
	mock.needsReviewGUIDs[otherGUID] = "unknown_character"
	mock.rejectEvents[ids[3]] = "invalid_ordinal"

	u := newTestUploader(t, db, mock.srv.URL, newClock(), &logBuffer{}, nil)
	r := mustRun(t, u)
	if r.Result != "acknowledged" {
		t.Fatalf("report = %+v", r)
	}
	want := []struct{ state, outcome, code string }{
		{storage.UploadStateUploaded, "accepted", "accepted"},
		{storage.UploadStateUploaded, "duplicate", "duplicate"},
		{storage.UploadStateNeedsReview, "needs_review", "unknown_character"},
		{storage.UploadStateFailed, "rejected", "invalid_ordinal"},
	}
	for i, w := range want {
		rec := upload(t, db, ids[i])
		if rec.State != w.state || rec.Outcome != w.outcome || rec.OutcomeCode != w.code {
			t.Errorf("event %d = %s/%s/%s, want %s/%s/%s", i, rec.State, rec.Outcome, rec.OutcomeCode, w.state, w.outcome, w.code)
		}
	}
	// needs_review and rejected are final for this attempt: nothing resends.
	if r := mustRun(t, u); r.Result != "idle" || mock.requestCount() != 1 {
		t.Fatalf("follow-up pass = %+v, requests %d", r, mock.requestCount())
	}
	// A server-side mapping fix plus an operator requeue sends the
	// needs_review event again, in a new batch.
	delete(mock.needsReviewGUIDs, otherGUID)
	if n, err := db.RequeueUploads(context.Background(), time.Now(), storage.UploadStateNeedsReview); err != nil || n != 1 {
		t.Fatalf("requeue = %d, %v", n, err)
	}
	u2 := newTestUploader(t, db, mock.srv.URL, &fakeClock{t: time.Now().UTC().Add(time.Second)}, &logBuffer{}, nil)
	if r := mustRun(t, u2); r.Result != "acknowledged" || r.Events != 1 {
		t.Fatalf("requeued pass = %+v", r)
	}
	if mock.request(1).BatchID == mock.request(0).BatchID {
		t.Fatal("requeued event must go in a new batch")
	}
	if rec := upload(t, db, ids[2]); rec.State != storage.UploadStateUploaded || rec.Attempts != 2 {
		t.Fatalf("requeued upload = %+v", rec)
	}
}

func failFirst(status int, code string, header map[string]string) func(int, http.ResponseWriter, *http.Request) bool {
	return func(n int, w http.ResponseWriter, _ *http.Request) bool {
		if n != 0 {
			return false
		}
		for k, v := range header {
			w.Header().Set(k, v)
		}
		writeError(w, status, code)
		return true
	}
}

func TestPermanentRejectsAreQuarantined(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusBadRequest, "invalid_json"},
		{http.StatusRequestEntityTooLarge, "payload_too_large"},
		{http.StatusUnsupportedMediaType, "unsupported_media_type"},
		{http.StatusUnprocessableEntity, "schema_validation_failed"},
		{http.StatusUnprocessableEntity, "batch_size_exceeded"},
	} {
		t.Run(fmt.Sprintf("%d_%s", tc.status, tc.code), func(t *testing.T) {
			db, _ := openDB(t)
			ids := seed(t, db, twoDeaths()...)
			mock := newMockIngest(t)
			mock.before = failFirst(tc.status, tc.code, nil)
			u := newTestUploader(t, db, mock.srv.URL, newClock(), &logBuffer{}, nil)

			if r := mustRun(t, u); r.Result != "failed" || r.Code != tc.code || r.HTTPStatus != tc.status {
				t.Fatalf("report = %+v", r)
			}
			for _, id := range ids {
				rec := upload(t, db, id)
				if rec.State != storage.UploadStateFailed || rec.LastErrorCode != tc.code || rec.LastHTTPStatus != tc.status {
					t.Fatalf("upload = %+v", rec)
				}
			}
			batch, _ := db.GetUploadBatch(context.Background(), mock.request(0).BatchID)
			if batch.State != storage.BatchStateFailed {
				t.Fatalf("batch state = %s", batch.State)
			}
			// No blind retry.
			if r := mustRun(t, u); r.Result != "idle" || mock.requestCount() != 1 {
				t.Fatalf("retried a permanent reject: %+v", r)
			}
			if s := syncStatus(t, db); s.LastSuccessAt != nil || s.LastErrorCode != tc.code {
				t.Fatalf("status = %+v", s)
			}
		})
	}
}

func TestAuthFailurePausesUntilRetryNow(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusUnauthorized, "invalid_api_key"},
		{http.StatusUnauthorized, "missing_api_key"},
		{http.StatusForbidden, "http_403"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			db, _ := openDB(t)
			ids := seed(t, db, twoDeaths()...)
			mock := newMockIngest(t)
			mock.before = func(n int, w http.ResponseWriter, _ *http.Request) bool {
				if n != 0 {
					return false
				}
				if tc.status == http.StatusForbidden {
					w.WriteHeader(http.StatusForbidden)
					return true
				}
				writeError(w, tc.status, tc.code)
				return true
			}
			clock, logs := newClock(), &logBuffer{}
			u := newTestUploader(t, db, mock.srv.URL, clock, logs, nil)

			if r := mustRun(t, u); r.Result != "paused" || r.Code != tc.code {
				t.Fatalf("report = %+v", r)
			}
			for _, id := range ids {
				if rec := upload(t, db, id); rec.State != storage.UploadStatePending || rec.LastErrorCode != tc.code {
					t.Fatalf("upload = %+v", rec)
				}
			}
			if s := syncStatus(t, db); s.PausedCode != tc.code {
				t.Fatalf("paused code = %q", s.PausedCode)
			}
			// Paused: even when due, nothing is sent.
			clock.Advance(time.Hour)
			if r := mustRun(t, u); r.Result != "paused" || mock.requestCount() != 1 {
				t.Fatalf("paused uploader sent: %+v", r)
			}
			// Operator fixes the key and asks for a retry.
			if _, err := db.RetryUploadsNow(context.Background(), clock.Now()); err != nil {
				t.Fatal(err)
			}
			r := mustRun(t, u)
			if r.Result != "acknowledged" || r.Attempt != 2 || !r.Resumed {
				t.Fatalf("after retry = %+v", r)
			}
			if mock.request(1).BatchID != mock.request(0).BatchID || !bytes.Equal(mock.request(1).Body, mock.request(0).Body) {
				t.Fatal("retry must reuse the batchId and exact body")
			}
			if s := syncStatus(t, db); s.PausedCode != "" || s.LastSuccessAt == nil {
				t.Fatalf("status after retry = %+v", s)
			}
			if !strings.Contains(logs.String(), "paused") {
				t.Fatal("pause not logged")
			}
			assertNoSecretLeak(t, logs, db, ids)
		})
	}
}

func TestConflictMovesBatchToNeedsReview(t *testing.T) {
	for _, tc := range []struct {
		code  string
		specs []eventSpec
	}{
		// batch_conflict is about the batchId, not one event: whole batch.
		{code: "batch_conflict", specs: twoDeaths()},
		// A single-event batch with event_id_conflict needs no isolation.
		{code: "event_id_conflict", specs: twoDeaths()[:1]},
	} {
		t.Run(tc.code, func(t *testing.T) {
			db, _ := openDB(t)
			ids := seed(t, db, tc.specs...)
			mock := newMockIngest(t)
			mock.before = failFirst(http.StatusConflict, tc.code, nil)
			u := newTestUploader(t, db, mock.srv.URL, newClock(), &logBuffer{}, nil)

			if r := mustRun(t, u); r.Result != "needs_review" || r.Code != tc.code {
				t.Fatalf("report = %+v", r)
			}
			for _, id := range ids {
				if rec := upload(t, db, id); rec.State != storage.UploadStateNeedsReview || rec.LastErrorCode != tc.code || rec.LastHTTPStatus != 409 {
					t.Fatalf("upload = %+v", rec)
				}
			}
			if r := mustRun(t, u); r.Result != "idle" || mock.requestCount() != 1 {
				t.Fatalf("409 was retried: %+v", r)
			}
		})
	}
}

// X-01: the server rejects the whole batch with event_id_conflict and does not
// say which event conflicts. The companion splits the batch until the
// conflicting event is alone; only it needs review and the rest upload.
func TestEventIDConflictFromRealFingerprintMismatch(t *testing.T) {
	db, _ := openDB(t)
	ids := seed(t, db, twoDeaths()...)
	mock := newMockIngest(t)
	altered := EventFromCandidate(loadCandidates(t, db)[0])
	altered.Encounter = &Encounter{EncounterID: 9999}
	mock.preload(altered)

	u := newTestUploader(t, db, mock.srv.URL, newClock(), &logBuffer{}, nil)
	if r := mustRun(t, u); r.Result != ResultSplit || r.Code != "event_id_conflict" {
		t.Fatalf("report = %+v", r)
	}
	if r := mustRun(t, u); r.Result != "needs_review" || r.Events != 1 {
		t.Fatalf("isolated conflict = %+v", r)
	}
	if r := mustRun(t, u); r.Result != "acknowledged" || r.Events != 1 {
		t.Fatalf("innocent event = %+v", r)
	}
	if rec := upload(t, db, ids[0]); rec.State != storage.UploadStateNeedsReview || rec.LastErrorCode != "event_id_conflict" {
		t.Fatalf("conflicting event = %+v", rec)
	}
	if rec := upload(t, db, ids[1]); rec.State != storage.UploadStateUploaded {
		t.Fatalf("innocent batch member = %+v", rec)
	}
}

func TestEventIDConflictIsIsolatedInALargeBatch(t *testing.T) {
	db, _ := openDB(t)
	var specs []eventSpec
	for i := 0; i < 7; i++ {
		specs = append(specs, eventSpec{GUID: testGUID, Death: fmt.Sprintf("2026-02-10T18:%02d:00.000000000Z", 40+i)})
	}
	ids := seed(t, db, specs...)
	mock := newMockIngest(t)
	candidates := loadCandidates(t, db)
	altered := EventFromCandidate(candidates[4])
	altered.Encounter = &Encounter{EncounterID: 9999}
	mock.preload(altered)
	u := newTestUploader(t, db, mock.srv.URL, newClock(), &logBuffer{}, nil)

	reports, err := u.Drain(context.Background(), 20)
	if err != nil {
		t.Fatal(err)
	}
	if last := reports[len(reports)-1]; last.Result != "idle" {
		t.Fatalf("drain did not finish: %+v", reports)
	}
	for i, id := range ids {
		want := storage.UploadStateUploaded
		if i == 4 {
			want = storage.UploadStateNeedsReview
		}
		if rec := upload(t, db, id); rec.State != want {
			t.Errorf("event %d = %s, want %s", i, rec.State, want)
		}
	}
	// 7 (409) → 4 ok + 3 (409) → 2 (409) → 1 (409, held) + 1 ok + 1 ok.
	if n := mock.requestCount(); n != 7 {
		t.Fatalf("requests = %d, want 7", n)
	}
	seen := map[string]bool{}
	for i := 0; i < mock.requestCount(); i++ {
		if seen[mock.request(i).BatchID] {
			t.Fatalf("batchId reused across split batches")
		}
		seen[mock.request(i).BatchID] = true
	}
	if s := syncStatus(t, db); s.SplitLimit != 0 {
		t.Fatalf("split still active after isolation: %+v", s)
	}
	// New deaths batch normally again.
	more := seed(t, db, eventSpec{GUID: testGUID, Death: "2026-02-10T19:30:00.000000000Z"}, eventSpec{GUID: testGUID, Death: "2026-02-10T19:31:00.000000000Z"})
	u2 := newTestUploader(t, db, mock.srv.URL, &fakeClock{t: time.Now().UTC().Add(time.Second)}, &logBuffer{}, nil)
	if r := mustRun(t, u2); r.Result != "acknowledged" || r.Events != len(more) {
		t.Fatalf("after isolation = %+v", r)
	}
}

func TestRateLimitHonoursRetryAfter(t *testing.T) {
	db, _ := openDB(t)
	ids := seed(t, db, twoDeaths()...)
	mock := newMockIngest(t)
	mock.before = failFirst(http.StatusTooManyRequests, "rate_limit_exceeded", map[string]string{"Retry-After": "120"})
	clock := newClock()
	u := newTestUploader(t, db, mock.srv.URL, clock, &logBuffer{}, nil)

	start := clock.Now()
	r := mustRun(t, u)
	if r.Result != "retry" || r.Code != "rate_limit_exceeded" || !r.NextAttemptAt.Equal(start.Add(120*time.Second)) {
		t.Fatalf("report = %+v", r)
	}
	if rec := upload(t, db, ids[0]); rec.State != storage.UploadStatePending || !rec.NextAttemptAt.Equal(start.Add(120*time.Second)) {
		t.Fatalf("upload = %+v", rec)
	}
	clock.Advance(119 * time.Second)
	if r := mustRun(t, u); r.Result != "idle" || mock.requestCount() != 1 {
		t.Fatalf("sent before Retry-After elapsed: %+v", r)
	}
	clock.Advance(time.Second)
	if r := mustRun(t, u); r.Result != "acknowledged" {
		t.Fatalf("after Retry-After: %+v", r)
	}
	if mock.request(1).BatchID != mock.request(0).BatchID || !bytes.Equal(mock.request(1).Body, mock.request(0).Body) {
		t.Fatal("retry must reuse the batchId and exact body")
	}
}

func TestServiceUnavailableRetriesWithCappedBackoff(t *testing.T) {
	db, _ := openDB(t)
	ids := seed(t, db, twoDeaths()...)
	mock := newMockIngest(t)
	mock.before = func(n int, w http.ResponseWriter, _ *http.Request) bool {
		switch n {
		case 0:
			writeError(w, http.StatusServiceUnavailable, "ingest_temporarily_unavailable")
		case 1:
			writeError(w, http.StatusServiceUnavailable, "companion_api_unconfigured")
		case 2:
			w.WriteHeader(http.StatusBadGateway) // proxy page during a Render cold start, no JSON
		default:
			return false
		}
		return true
	}
	clock := newClock()
	u := newTestUploader(t, db, mock.srv.URL, clock, &logBuffer{}, func(c *Config) {
		c.Backoff = Backoff{Base: 10 * time.Second, Max: 25 * time.Second}
	})

	// jitter 0.5 → delay = d/2 + d/4: 7.5s, 15s, then capped 25s → 18.75s.
	wantDelays := []time.Duration{7500 * time.Millisecond, 15 * time.Second, 18750 * time.Millisecond}
	wantCodes := []string{"ingest_temporarily_unavailable", "companion_api_unconfigured", "http_502"}
	for i, want := range wantDelays {
		now := clock.Now()
		r := mustRun(t, u)
		if r.Result != "retry" || r.Code != wantCodes[i] || !r.NextAttemptAt.Equal(now.Add(want)) {
			t.Fatalf("attempt %d report = %+v, want delay %v", i+1, r, want)
		}
		clock.Advance(want - time.Millisecond)
		if r := mustRun(t, u); r.Result != "idle" {
			t.Fatalf("attempt %d resent early: %+v", i+1, r)
		}
		clock.Advance(time.Millisecond)
	}
	if r := mustRun(t, u); r.Result != "acknowledged" || r.Attempt != 4 {
		t.Fatalf("final = %+v", r)
	}
	for i := 1; i < mock.requestCount(); i++ {
		if mock.request(i).BatchID != mock.request(0).BatchID || !bytes.Equal(mock.request(i).Body, mock.request(0).Body) {
			t.Fatalf("request %d changed batchId or body", i)
		}
	}
	if rec := upload(t, db, ids[0]); rec.Attempts != 4 || rec.State != storage.UploadStateUploaded {
		t.Fatalf("upload = %+v", rec)
	}
}

func TestTimeoutAfterServerCommitDoesNotDoubleCount(t *testing.T) {
	for _, tc := range []struct {
		name          string
		forgetBatches bool
		wantOutcome   string
	}{
		// Same batchId + identical body: the server replays its stored results.
		{name: "batch replay", wantOutcome: "accepted"},
		// Server without a replay record: per-event dedupe answers duplicate.
		{name: "per-event duplicate", forgetBatches: true, wantOutcome: "duplicate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, _ := openDB(t)
			ids := seed(t, db, twoDeaths()...)
			mock := newMockIngest(t)
			mock.forgetBatches = tc.forgetBatches
			release := make(chan struct{})
			mock.afterCommit = func(n int) {
				if n == 0 {
					<-release // hold the response until the client gave up
				}
			}
			clock, logs := newClock(), &logBuffer{}
			u := newTestUploader(t, db, mock.srv.URL, clock, logs, func(c *Config) { c.RequestTimeout = 200 * time.Millisecond })

			r := mustRun(t, u)
			close(release)
			if r.Result != "retry" || r.Code != CodeNetworkTimeout {
				t.Fatalf("first attempt = %+v", r)
			}
			if mock.committedRows() != 2 {
				t.Fatalf("server should have committed before the timeout, rows = %d", mock.committedRows())
			}
			for _, id := range ids {
				if rec := upload(t, db, id); rec.State != storage.UploadStatePending {
					t.Fatalf("timed-out upload must stay pending: %+v", rec)
				}
			}
			clock.Advance(time.Minute)
			r = mustRun(t, u)
			if r.Result != "acknowledged" || r.Outcomes[tc.wantOutcome] != 2 {
				t.Fatalf("resend = %+v", r)
			}
			if mock.committedRows() != 2 {
				t.Fatalf("resend double-counted: rows = %d", mock.committedRows())
			}
			if !bytes.Equal(mock.request(1).Body, mock.request(0).Body) {
				t.Fatal("resend body changed")
			}
			for _, id := range ids {
				if rec := upload(t, db, id); rec.State != storage.UploadStateUploaded {
					t.Fatalf("upload = %+v", rec)
				}
			}
		})
	}
}

func TestCrashMidUploadResumesSameBatchAfterLease(t *testing.T) {
	for _, tc := range []struct {
		name         string
		serverCommit bool
	}{
		{name: "crash before send"},
		{name: "crash after server commit", serverCommit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, path := openDB(t)
			ids := seed(t, db, twoDeaths()...)
			mock := newMockIngest(t)
			clock := newClock()
			first := newTestUploader(t, db, mock.srv.URL, clock, &logBuffer{}, nil)

			// The first process claims a batch (persisting batchId and body)
			// and dies before recording any response.
			claimed, err := db.ClaimUploadBatch(context.Background(), storage.ClaimOptions{
				Now: clock.Now(), Lease: first.cfg.Lease, MaxEvents: first.cfg.MaxBatchEvents,
			}, batchBuilder(first.random, ""))
			if err != nil || claimed == nil {
				t.Fatalf("claim = %v, %v", claimed, err)
			}
			if tc.serverCommit {
				if res := first.client.Send(context.Background(), claimed.Body, clock.Now()); res.Disposition != Acknowledged {
					t.Fatalf("send = %+v", res)
				}
			}
			db.Close()

			reopened, err := storage.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			for _, id := range ids {
				if rec := upload(t, reopened, id); rec.State != storage.UploadStateUploading {
					t.Fatalf("after crash = %+v", rec)
				}
			}
			second := newTestUploader(t, reopened, mock.srv.URL, clock, &logBuffer{}, nil)
			sent := mock.requestCount()

			// The lease is still live: a second worker must not double-send.
			clock.Advance(first.cfg.Lease - time.Second)
			if r := mustRun(t, second); r.Result != "idle" || mock.requestCount() != sent {
				t.Fatalf("sent during a live lease: %+v", r)
			}
			clock.Advance(time.Second)
			r := mustRun(t, second)
			if r.Result != "acknowledged" || r.BatchID != claimed.BatchID || !r.Resumed || r.Attempt != 2 {
				t.Fatalf("resume = %+v", r)
			}
			last := mock.request(mock.requestCount() - 1)
			if last.BatchID != claimed.BatchID || !bytes.Equal(last.Body, claimed.Body) {
				t.Fatal("resumed send must reuse the persisted batchId and body")
			}
			if mock.committedRows() != 2 {
				t.Fatalf("rows = %d, want 2", mock.committedRows())
			}
			for _, id := range ids {
				if rec := upload(t, reopened, id); rec.State != storage.UploadStateUploaded {
					t.Fatalf("upload = %+v", rec)
				}
			}
		})
	}
}

func TestInvalidResponseIsRetriedSafely(t *testing.T) {
	db, _ := openDB(t)
	ids := seed(t, db, twoDeaths()...)
	mock := newMockIngest(t)
	mock.before = func(n int, w http.ResponseWriter, _ *http.Request) bool {
		if n != 0 {
			return false
		}
		// 200 with too few results: cannot be matched to the request.
		writeJSON(w, http.StatusOK, BatchResponse{SchemaVersion: 1, BatchID: "a1000001-0001-4000-8000-000000000001", Results: []EventResult{}})
		return true
	}
	clock := newClock()
	u := newTestUploader(t, db, mock.srv.URL, clock, &logBuffer{}, nil)
	if r := mustRun(t, u); r.Result != "retry" || r.Code != CodeInvalidResponse {
		t.Fatalf("report = %+v", r)
	}
	if rec := upload(t, db, ids[0]); rec.State != storage.UploadStatePending {
		t.Fatalf("upload = %+v", rec)
	}
	clock.Advance(time.Minute)
	if r := mustRun(t, u); r.Result != "acknowledged" {
		t.Fatalf("retry = %+v", r)
	}
}

func TestNetworkFailureRetries(t *testing.T) {
	db, _ := openDB(t)
	ids := seed(t, db, twoDeaths()...)
	mock := newMockIngest(t)
	url := mock.srv.URL
	mock.srv.Close() // connection refused
	u := newTestUploader(t, db, url, newClock(), &logBuffer{}, nil)
	if r := mustRun(t, u); r.Result != "retry" || r.Code != CodeNetworkError {
		t.Fatalf("report = %+v", r)
	}
	if rec := upload(t, db, ids[0]); rec.State != storage.UploadStatePending || rec.Attempts != 1 {
		t.Fatalf("upload = %+v", rec)
	}
}

func TestShutdownMidRequestReschedulesImmediately(t *testing.T) {
	db, _ := openDB(t)
	ids := seed(t, db, twoDeaths()...)
	mock := newMockIngest(t)
	ctx, cancel := context.WithCancel(context.Background())
	mock.before = func(n int, w http.ResponseWriter, r *http.Request) bool {
		cancel()
		<-r.Context().Done()
		return true
	}
	clock := newClock()
	u := newTestUploader(t, db, mock.srv.URL, clock, &logBuffer{}, nil)
	r, err := u.RunOnce(ctx)
	if err != nil || r.Result != "retry" || r.Code != CodeInterrupted {
		t.Fatalf("report = %+v, %v", r, err)
	}
	if rec := upload(t, db, ids[0]); rec.State != storage.UploadStatePending || !rec.NextAttemptAt.Equal(clock.Now()) {
		t.Fatalf("interrupted upload = %+v", rec)
	}
}

func TestLegacyEventsWithoutEncounterAreHeldForReview(t *testing.T) {
	db, _ := openDB(t)
	ids := seed(t, db, twoDeaths()...)
	if _, err := db.SQL().Exec(`UPDATE events SET encounter_known = 0 WHERE client_event_id = ?`, ids[0]); err != nil {
		t.Fatal(err)
	}
	mock := newMockIngest(t)
	u := newTestUploader(t, db, mock.srv.URL, newClock(), &logBuffer{}, nil)
	if r := mustRun(t, u); r.Result != "acknowledged" || r.Events != 1 {
		t.Fatalf("report = %+v", r)
	}
	if rec := upload(t, db, ids[0]); rec.State != storage.UploadStateNeedsReview || rec.LastErrorCode != storage.LocalCodeEncounterUnknown {
		t.Fatalf("legacy upload = %+v", rec)
	}
}

func TestBatchesAreSmallAndSequential(t *testing.T) {
	db, _ := openDB(t)
	var specs []eventSpec
	for i := 0; i < 7; i++ {
		specs = append(specs, eventSpec{GUID: testGUID, Death: fmt.Sprintf("2026-02-10T18:%02d:00.000000000Z", 31+i)})
	}
	seed(t, db, specs...)
	mock := newMockIngest(t)
	u := newTestUploader(t, db, mock.srv.URL, newClock(), &logBuffer{}, func(c *Config) { c.MaxBatchEvents = 3 })
	reports, err := u.Drain(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	var sizes []int
	for _, r := range reports {
		if r.Result == "acknowledged" {
			sizes = append(sizes, r.Events)
		}
	}
	if fmt.Sprint(sizes) != "[3 3 1]" {
		t.Fatalf("batch sizes = %v", sizes)
	}
	if s := syncStatus(t, db); s.Counts[storage.UploadStateUploaded] != 7 {
		t.Fatalf("counts = %v", s.Counts)
	}
}

func TestRunStopsOnCancelAndDeliversInBackground(t *testing.T) {
	db, _ := openDB(t)
	ids := seed(t, db, twoDeaths()...)
	mock := newMockIngest(t)
	u := newTestUploader(t, db, mock.srv.URL, &fakeClock{t: time.Now().UTC()}, &logBuffer{}, func(c *Config) { c.IdlePoll = 10 * time.Millisecond })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { u.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for upload(t, db, ids[1]).State != storage.UploadStateUploaded {
		if time.Now().After(deadline) {
			t.Fatal("background uploader did not deliver")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop after cancel")
	}
}
