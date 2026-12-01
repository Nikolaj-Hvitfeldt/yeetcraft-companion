package main

import (
	"bytes"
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

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/uploader"
)

const testCompanionKey = "cli-test-companion-key-91c2-0123456789abcdef"

// fakeIngest acknowledges every valid request as accepted unless failing.
type fakeIngest struct {
	mu       sync.Mutex
	failing  bool
	requests int
	accepted map[string]bool
	srv      *httptest.Server
}

func newFakeIngest(t *testing.T) *fakeIngest {
	t.Helper()
	f := &fakeIngest{accepted: map[string]bool{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests++
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("X-API-Key") != testCompanionKey {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":{"code":"invalid_api_key","message":"bad key"}}`)
			return
		}
		if f.failing {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":{"code":"ingest_temporarily_unavailable","message":"try later","retryable":true}}`)
			return
		}
		req, err := uploader.DecodeRequest(body)
		if err != nil {
			t.Errorf("invalid request: %v", err)
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		resp := uploader.BatchResponse{SchemaVersion: 1, BatchID: req.BatchID}
		for i, ev := range req.Events {
			outcome := "accepted"
			if f.accepted[ev.ClientEventID] {
				outcome = "duplicate"
			}
			f.accepted[ev.ClientEventID] = true
			resp.Results = append(resp.Results, uploader.EventResult{
				ClientEventID: ev.ClientEventID, Outcome: outcome, Code: outcome,
				ServerEventID: fmt.Sprintf("d4000004-0004-4000-8000-%012d", i+1),
			})
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeIngest) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

func (f *fakeIngest) setFailing(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failing = v
}

func uploadEnv(baseURL string) map[string]string {
	return map[string]string{
		"YEETCRAFT_API_BASE_URL": baseURL,
		"COMPANION_API_KEY":      testCompanionKey,
	}
}

func captureOnce(t *testing.T, logPath, dbPath string, env map[string]string, stderr io.Writer) int {
	t.Helper()
	return runCapture(context.Background(), captureOptions{
		LogFile:           logPath,
		DBPath:            dbPath,
		Once:              true,
		InactivityTimeout: time.Minute,
		Lookup:            testLookup(env),
		UploadTuning:      &uploader.Config{RequestTimeout: 5 * time.Second},
	}, stderr)
}

func statusOutput(t *testing.T, dbPath string, env map[string]string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	code := runStatus(context.Background(), []string{"--db-path", dbPath}, commandIO{Stdout: &out, Stderr: &errOut, Lookup: testLookup(env)})
	if code != exitOK {
		t.Fatalf("status exit %d: %s", code, errOut.String())
	}
	return out.String()
}

func mustContain(t *testing.T, haystack string, needles ...string) {
	t.Helper()
	for _, n := range needles {
		if !strings.Contains(haystack, n) {
			t.Fatalf("output missing %q:\n%s", n, haystack)
		}
	}
}

func TestOnceCaptureUploadsAndStatusSeparatesCaptureFromSync(t *testing.T) {
	ingest := newFakeIngest(t)
	dir := t.TempDir()
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", readFixture(t, "../../testdata/logs/synthetic/spell-damage-death.txt"))
	dbPath := filepath.Join(dir, "companion.db")
	env := uploadEnv(ingest.srv.URL)

	var stderr bytes.Buffer
	if code := captureOnce(t, logPath, dbPath, env, &stderr); code != exitOK {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if ingest.requestCount() != 1 {
		t.Fatalf("requests = %d, want 1", ingest.requestCount())
	}
	mustContain(t, stderr.String(), "upload: enabled", oneInstallationNote)
	out := statusOutput(t, dbPath, env)
	mustContain(t, out,
		"Capture health", "events captured:      1",
		"Sync health", "upload:               enabled (http://127.0.0.1",
		"pending:              0", "uploaded:             1",
	)
	if strings.Contains(out, "last successful sync: never") {
		t.Fatalf("sync not recorded:\n%s", out)
	}
	if strings.Contains(stderr.String()+out, testCompanionKey) {
		t.Fatal("credential printed")
	}

	// Restarting capture over the same log neither re-captures nor re-sends.
	if code := captureOnce(t, logPath, dbPath, env, io.Discard); code != exitOK {
		t.Fatal("second run failed")
	}
	if ingest.requestCount() != 1 {
		t.Fatalf("restart re-sent: requests = %d", ingest.requestCount())
	}
}

func TestOfflineCaptureKeepsPendingAndRetryNowDelivers(t *testing.T) {
	ingest := newFakeIngest(t)
	ingest.setFailing(true)
	dir := t.TempDir()
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", readFixture(t, "../../testdata/logs/synthetic/spell-damage-death.txt"))
	dbPath := filepath.Join(dir, "companion.db")
	env := uploadEnv(ingest.srv.URL)

	// An offline backend never fails capture.
	if code := captureOnce(t, logPath, dbPath, env, io.Discard); code != exitOK {
		t.Fatalf("capture exit %d with backend down", code)
	}
	out := statusOutput(t, dbPath, env)
	mustContain(t, out, "events captured:      1", "pending:              1", "last successful sync: never",
		"last error:           http 503 ingest_temporarily_unavailable", "1 batch awaiting retry (1 attempts, first sent ")

	ingest.setFailing(false)
	var retryOut, retryErr bytes.Buffer
	code := runRetry(context.Background(), []string{"--db-path", dbPath}, commandIO{
		Stdout: &retryOut, Stderr: &retryErr, Lookup: testLookup(env),
		UploadTuning: &uploader.Config{RequestTimeout: 5 * time.Second},
	})
	if code != exitOK {
		t.Fatalf("retry exit %d: %s", code, retryErr.String())
	}
	mustContain(t, retryOut.String(), "retry: 1 pending uploads are due now", "pending:              0", "uploaded:             1")
	if strings.Contains(retryOut.String()+retryErr.String(), testCompanionKey) {
		t.Fatal("credential printed")
	}
}

func TestRetryNoSendOnlyMarksDue(t *testing.T) {
	ingest := newFakeIngest(t)
	ingest.setFailing(true)
	dir := t.TempDir()
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", readFixture(t, "../../testdata/logs/synthetic/spell-damage-death.txt"))
	dbPath := filepath.Join(dir, "companion.db")
	env := uploadEnv(ingest.srv.URL)
	captureOnce(t, logPath, dbPath, env, io.Discard)

	before := ingest.requestCount()
	var out bytes.Buffer
	if code := runRetry(context.Background(), []string{"--db-path", dbPath, "--no-send"}, commandIO{Stdout: &out, Stderr: io.Discard, Lookup: testLookup(env)}); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	if ingest.requestCount() != before {
		t.Fatal("--no-send sent a request")
	}
	mustContain(t, out.String(), "pending:              1")
}

func TestUploadMisconfigurationFailsClosedBeforeWriting(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"missing credential": {"YEETCRAFT_API_BASE_URL": "https://api.example.test"},
		"plain http":         {"YEETCRAFT_API_BASE_URL": "http://api.example.test", "COMPANION_API_KEY": testCompanionKey},
		"credential in url":  {"YEETCRAFT_API_BASE_URL": "https://user:pw@api.example.test", "COMPANION_API_KEY": testCompanionKey},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			logPath := writeTestLog(t, dir, "WoWCombatLog.txt", "line\n")
			dbPath := filepath.Join(dir, "companion.db")
			var stderr bytes.Buffer
			if code := captureOnce(t, logPath, dbPath, env, &stderr); code != exitConfig {
				t.Fatalf("exit %d, want %d: %s", code, exitConfig, stderr.String())
			}
			if _, err := os.Stat(dbPath); err == nil {
				t.Fatal("database created despite configuration error")
			}
			if strings.Contains(stderr.String(), testCompanionKey) || strings.Contains(stderr.String(), "pw@") {
				t.Fatalf("secret echoed: %s", stderr.String())
			}
		})
	}
}

func TestCaptureWithoutUploadConfigStillWorks(t *testing.T) {
	dir := t.TempDir()
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", readFixture(t, "../../testdata/logs/synthetic/spell-damage-death.txt"))
	dbPath := filepath.Join(dir, "companion.db")
	var stderr bytes.Buffer
	if code := captureOnce(t, logPath, dbPath, nil, &stderr); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	mustContain(t, stderr.String(), "upload: disabled")
	mustContain(t, statusOutput(t, dbPath, nil), "upload:               disabled", "pending:              1")
}

func TestStatusWithoutDatabaseFails(t *testing.T) {
	var errOut bytes.Buffer
	code := runStatus(context.Background(), []string{"--db-path", filepath.Join(t.TempDir(), "missing.db")}, commandIO{Stdout: io.Discard, Stderr: &errOut, Lookup: testLookup(nil)})
	if code != exitFailure || !strings.Contains(errOut.String(), "no companion database") {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
}

func TestStatusReportsMisconfiguredUpload(t *testing.T) {
	dir := t.TempDir()
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", readFixture(t, "../../testdata/logs/synthetic/spell-damage-death.txt"))
	dbPath := filepath.Join(dir, "companion.db")
	captureOnce(t, logPath, dbPath, nil, io.Discard)

	out := statusOutput(t, dbPath, map[string]string{"YEETCRAFT_API_BASE_URL": "https://api.example.test"})
	mustContain(t, out, "upload:               misconfigured (upload credential missing)")
	if strings.Contains(out, "disabled") {
		t.Fatalf("misconfiguration reported as disabled:\n%s", out)
	}
}
