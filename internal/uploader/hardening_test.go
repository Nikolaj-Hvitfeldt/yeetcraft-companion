package uploader

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
)

// Regression (C2-01): a 63-byte environmental type with one invalid UTF-8
// byte passed the 64-byte check, but json.Marshal widened it to 65 bytes, the
// self-check failed, and the claim rolled back on every poll: nothing uploaded
// again. It must become a local hold while the other events still upload.
func TestInvalidUTF8EnvironmentalTypeIsHeldNotWedged(t *testing.T) {
	db, _ := openDB(t)
	envType := strings.Repeat("a", 62) + "\xff"
	if len(envType) != 63 {
		t.Fatalf("fixture length = %d", len(envType))
	}
	ids := seed(t, db,
		eventSpec{GUID: testGUID, Death: "2026-02-10T18:40:00.000000000Z", Causes: []storage.CauseInput{{
			Rank: 1, SourceType: "environmental", EnvironmentalType: envType, Amount: 100, Confidence: "high",
		}}},
		eventSpec{GUID: testGUID, Death: "2026-02-10T18:41:00.000000000Z"},
	)
	mock := newMockIngest(t)
	u := newTestUploader(t, db, mock.srv.URL, newClock(), &logBuffer{}, nil)

	r := mustRun(t, u)
	if r.Result != "acknowledged" || r.Events != 1 {
		t.Fatalf("report = %+v", r)
	}
	if rec := upload(t, db, ids[0]); rec.State != storage.UploadStateFailed || rec.LastErrorCode != "local_"+CodeSchemaValidationFailed {
		t.Fatalf("invalid event = %+v", rec)
	}
	if rec := upload(t, db, ids[1]); rec.State != storage.UploadStateUploaded {
		t.Fatalf("valid event = %+v", rec)
	}
	if bytes.Contains(mock.request(0).Body, []byte(`�`)) || bytes.Contains(mock.request(0).Body, []byte("�")) {
		t.Fatal("invalid UTF-8 reached the wire as U+FFFD")
	}
	if r := mustRun(t, u); r.Result != "idle" {
		t.Fatalf("second pass = %+v", r)
	}
}

func TestValidateEventRejectsInvalidUTF8BelowTheLimit(t *testing.T) {
	db, _ := openDB(t)
	seed(t, db, eventSpec{GUID: testGUID, Death: "2026-02-10T18:40:00.000000000Z", Causes: []storage.CauseInput{{
		Rank: 1, SourceType: "environmental", EnvironmentalType: "Lava\xc3", Amount: 100, Confidence: "high",
	}}})
	ev := EventFromCandidate(loadCandidates(t, db)[0])
	if err := ValidateEvent(ev); ValidationCode(err) != CodeSchemaValidationFailed {
		t.Fatalf("ValidateEvent = %v", err)
	}
	ev.Causes[0].EnvironmentalType = "Lava"
	if err := ValidateEvent(ev); err != nil {
		t.Fatalf("valid environmental type rejected: %v", err)
	}
}

// C2-01 general case: when the built body fails the self-check for one event
// that local validation missed, that event is held (and recorded as the last
// error) and the batch is rebuilt from the rest instead of failing the claim.
func TestSelfCheckFailureHoldsOnlyTheOffendingEvent(t *testing.T) {
	db, _ := openDB(t)
	seed(t, db, twoDeaths()...)
	candidates := loadCandidates(t, db)
	calls := 0
	build := batchBuilderWithCheck(bytes.NewReader(bytes.Repeat([]byte{7}, 64)), "", func(body []byte) error {
		calls++
		if calls == 1 {
			return &ValidationError{Code: CodeSchemaValidationFailed, Index: 1, Detail: "injected"}
		}
		_, err := DecodeRequest(body)
		return err
	})
	built, err := build(candidates)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if len(built.EventIDs) != 1 || built.EventIDs[0] != candidates[0].EventID {
		t.Fatalf("built events = %v", built.EventIDs)
	}
	if len(built.Holds) != 1 || built.Holds[0].EventID != candidates[1].EventID ||
		built.Holds[0].Code != "local_schema_validation_failed" || !built.Holds[0].RecordLastError {
		t.Fatalf("holds = %+v", built.Holds)
	}
	req, err := DecodeRequest(built.Body)
	if err != nil || len(req.Events) != 1 || req.Events[0].ClientEventID != candidates[0].ClientEventID {
		t.Fatalf("rebuilt body = %+v, %v", req, err)
	}

	// An envelope-level failure cannot be pinned on one event: it fails the
	// claim, and the storage layer records local_build_failed for status.
	envelope := batchBuilderWithCheck(bytes.NewReader(bytes.Repeat([]byte{7}, 64)), "", func([]byte) error {
		return envelopeError(CodeSchemaValidationFailed, "injected")
	})
	if _, err := envelope(candidates); err == nil {
		t.Fatal("envelope self-check failure must fail the build")
	}
}

// Regression (C2-02): a batch the server never acknowledges (here a 500 for
// every attempt) used to be resent forever with every later death stuck
// behind it. After the attempt and age limits it moves to needs_review with
// local_retry_exhausted, and new events upload in a new batch.
func TestRetryExhaustedBatchMovesToNeedsReview(t *testing.T) {
	db, _ := openDB(t)
	ids := seed(t, db, twoDeaths()...)
	mock := newMockIngest(t)
	stuck := ""
	mock.before = func(n int, w http.ResponseWriter, _ *http.Request) bool {
		batchID := mock.request(n).BatchID
		if stuck == "" {
			stuck = batchID
		}
		if batchID != stuck {
			return false
		}
		writeError(w, http.StatusInternalServerError, "internal_error")
		return true
	}
	clock, logs := newClock(), &logBuffer{}
	u := newTestUploader(t, db, mock.srv.URL, clock, logs, func(c *Config) {
		c.MaxBatchAttempts = 3
		c.MaxBatchAge = time.Hour
	})

	for attempt := 1; attempt <= 4; attempt++ {
		r := mustRun(t, u)
		if r.Result != "retry" || r.Attempt != attempt {
			// Three attempts, but the batch is younger than MaxBatchAge: keep
			// retrying (a burst of fast retries must not give up early).
			t.Fatalf("attempt %d = %+v", attempt, r)
		}
		clock.Advance(5 * time.Minute)
	}
	s := syncStatus(t, db)
	if s.OpenBatches != 1 || s.OpenBatchAttempts != 4 || s.OpenBatchCreatedAt == nil {
		t.Fatalf("status while stuck = %+v", s)
	}
	clock.Advance(time.Hour)
	r := mustRun(t, u)
	if r.Result != ResultRetryExhausted || r.Code != storage.LocalCodeRetryExhausted || !r.Progressed() {
		t.Fatalf("exhausted = %+v", r)
	}
	for _, id := range ids {
		rec := upload(t, db, id)
		if rec.State != storage.UploadStateNeedsReview || rec.LastErrorCode != storage.LocalCodeRetryExhausted ||
			!strings.Contains(rec.LastErrorMessage, "http 500 internal_error") {
			t.Fatalf("upload = %+v", rec)
		}
	}
	if batch, _ := db.GetUploadBatch(context.Background(), stuck); batch.State != storage.BatchStateFailed {
		t.Fatalf("batch = %+v", batch)
	}
	if s := syncStatus(t, db); s.OpenBatches != 0 || s.LastErrorCode != storage.LocalCodeRetryExhausted {
		t.Fatalf("status = %+v", s)
	}
	// A later death is no longer blocked.
	more := seed(t, db, eventSpec{GUID: testGUID, Death: "2026-02-10T19:30:00.000000000Z"})
	clock.Advance(time.Second)
	if r := mustRun(t, u); r.Result != "acknowledged" || r.Events != 1 {
		t.Fatalf("new death = %+v", r)
	}
	if rec := upload(t, db, more[0]); rec.State != storage.UploadStateUploaded {
		t.Fatalf("new death = %+v", rec)
	}
	// requeue puts the exhausted events back in a new batch.
	if n, err := db.RequeueUploads(context.Background(), clock.Now(), storage.UploadStateNeedsReview); err != nil || n != 2 {
		t.Fatalf("requeue = %d, %v", n, err)
	}
	if r := mustRun(t, u); r.Result != "acknowledged" || r.Events != 2 {
		t.Fatalf("requeued = %+v", r)
	}
}

func TestShutdownInterruptionNeverExhaustsRetries(t *testing.T) {
	u := &Uploader{cfg: Config{MaxBatchAttempts: 1, MaxBatchAge: time.Minute}}
	claimed := &storage.ClaimedBatch{Attempt: 10, CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	now := claimed.CreatedAt.Add(time.Hour)
	if u.retryExhausted(claimed, now, SendResult{Disposition: Retry, Code: CodeInterrupted}) {
		t.Fatal("a shutdown interruption counted toward the retry limit")
	}
	if !u.retryExhausted(claimed, now, SendResult{Disposition: Retry, Code: CodeNetworkError}) {
		t.Fatal("limits reached but not exhausted")
	}
	if u.retryExhausted(&storage.ClaimedBatch{Attempt: 10}, now, SendResult{Code: CodeNetworkError}) {
		t.Fatal("unknown batch age must not exhaust")
	}
}

// C2-04: the key stays redacted in every fmt form of Config, Client and
// Uploader (a future diagnostic or a panic printing them must not leak it).
func TestCredentialIsRedactedInConfigAndClient(t *testing.T) {
	db, _ := openDB(t)
	cfg := Config{BaseURL: "https://ingest.example.test", APIKey: testAPIKey}
	u, err := New(db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		fmt.Sprintf("%v %+v %#v %s", cfg, cfg, cfg, cfg.APIKey),
		fmt.Sprintf("%v %+v %#v", *u.client, *u.client, *u.client),
		fmt.Sprintf("%v %+v %#v", u.client, u.client, u.client),
		fmt.Sprintf("%v %+v %#v", *u, *u, *u),
	} {
		if strings.Contains(s, testAPIKey) {
			t.Fatalf("credential leaked through fmt: %s", s)
		}
	}
}

// C2-06: a certificate the client cannot verify is reported as
// tls_certificate_invalid (not network_error) and pauses uploads.
func TestUntrustedCertificatePausesWithStableCode(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("request reached a server whose certificate was not verified")
	}))
	defer srv.Close()
	db, _ := openDB(t)
	ids := seed(t, db, twoDeaths()...)
	logs := &logBuffer{}
	u := newTestUploader(t, db, srv.URL, newClock(), logs, nil)

	r := mustRun(t, u)
	if r.Result != "paused" || r.Code != CodeTLSCertificateInvalid {
		t.Fatalf("report = %+v", r)
	}
	if s := syncStatus(t, db); s.PausedCode != CodeTLSCertificateInvalid || s.LastErrorCode != CodeTLSCertificateInvalid {
		t.Fatalf("status = %+v", s)
	}
	rec := upload(t, db, ids[0])
	if rec.State != storage.UploadStatePending || strings.Contains(rec.LastErrorMessage, "127.0.0.1") {
		t.Fatalf("upload = %+v", rec)
	}
	if !strings.Contains(logs.String(), "certificate") {
		t.Fatalf("log does not point at the certificate: %s", logs.String())
	}
}

// Server-provided codes are stored without control characters, so status
// and review output cannot carry terminal escape sequences.
func TestServerCodesAreStrippedOfControlCharacters(t *testing.T) {
	for in, want := range map[string]string{
		"invalid_api_key":    "invalid_api_key",
		"\x1b[2Jevil":        "[2Jevil",
		"a\u009bb\x7fc\r\nd": "abcd",
		"bad\xffutf8":        "badutf8",
	} {
		if got := SanitizeCode(in); got != want {
			t.Errorf("SanitizeCode(%q) = %q, want %q", in, got, want)
		}
	}
	if code, _ := decodeError([]byte(`{"error":{"code":"\u001b\u0007","message":"x"}}`), 500); code != "http_500" {
		t.Errorf("all-control code = %q, want the http fallback", code)
	}

	db, _ := openDB(t)
	ids := seed(t, db, twoDeaths()...)
	mock := newMockIngest(t)
	mock.rejectEvents[ids[0]] = "invalid_ordinal"
	mock.before = func(n int, w http.ResponseWriter, _ *http.Request) bool {
		if n != 0 {
			return false
		}
		writeError(w, http.StatusServiceUnavailable, "\x1b]0;pwned\x07unavailable")
		return true
	}
	u := newTestUploader(t, db, mock.srv.URL, newClock(), &logBuffer{}, func(c *Config) {
		c.Backoff = Backoff{Base: time.Millisecond, Max: time.Millisecond}
	})
	if r := mustRun(t, u); r.Code != "]0;pwnedunavailable" {
		t.Fatalf("report code = %q", r.Code)
	}
	if s := syncStatus(t, db); s.LastErrorCode != "]0;pwnedunavailable" {
		t.Fatalf("stored last error = %q", s.LastErrorCode)
	}

	resp := &BatchResponse{Results: []EventResult{{Code: "rejected\x1b[0m", ServerEventID: "\x1bid"}}}
	sanitizeResponse(resp)
	if resp.Results[0].Code != "rejected[0m" || resp.Results[0].ServerEventID != "id" {
		t.Fatalf("sanitized response = %+v", resp.Results[0])
	}
}

func TestDecodeErrorKeepsMessageForOverlongCode(t *testing.T) {
	raw := []byte(`{"error":{"code":"` + strings.Repeat("x", 70) + `","message":"ordinal must be >= 0"}}`)
	if code, msg := decodeError(raw, 422); code != "http_422" || msg != "ordinal must be >= 0" {
		t.Fatalf("decodeError = %q, %q", code, msg)
	}
}
