package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/uploader"
)

// Regression (C3-10): -h on a subcommand printed usage and exited 1, the same
// code as a runtime failure. Help exits 0; bad arguments exit exitUsage.
func TestSubcommandHelpAndUsageExitCodes(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "none.db")
	for _, tc := range []struct {
		cmd  subcommand
		args []string
		want int
	}{
		{runStatus, []string{"-h"}, exitOK},
		{runStatus, []string{"--help"}, exitOK},
		{runStatus, []string{"extra"}, exitUsage},
		{runStatus, []string{"--bogus"}, exitUsage},
		{runRetry, []string{"-h"}, exitOK},
		{runRetry, []string{"extra"}, exitUsage},
		{runRequeue, []string{"-h"}, exitOK},
		{runRequeue, nil, exitUsage},
		{runIgnore, []string{"-h"}, exitOK},
		{runIgnore, []string{"--event", "sha256:x"}, exitUsage},
		{runRestore, nil, exitUsage},
		{runReview, []string{"-h"}, exitOK},
		{runReview, []string{"show", "-h"}, exitOK},
		{runReview, []string{"ignore", "-h"}, exitOK},
		{runReview, []string{"bogus"}, exitUsage},
		{runReview, []string{"show"}, exitUsage},
		{runReview, []string{"list", "--state", "needs-review"}, exitUsage},
		{runReview, []string{"ignore", "1"}, exitUsage},
		{runReview, []string{"requeue"}, exitUsage},
		{runReview, []string{"list", "--bogus"}, exitUsage},
		// A runtime failure (no database) is still exitFailure.
		{runStatus, nil, exitFailure},
		{runReview, []string{"show", "1"}, exitFailure},
	} {
		args := append(append([]string{}, tc.args...), "--db-path", missing)
		if _, errOut, code := runCLI(t, tc.cmd, args, nil); code != tc.want {
			t.Errorf("%v: exit %d, want %d\n%s", tc.args, code, tc.want, errOut)
		}
	}
}

// Status shows how long the open batch has been retried, the TLS-specific
// pause hint, and never prints control characters from stored codes.
func TestStatusShowsRetryAgeTLSHintAndStripsControlCharacters(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "companion.db")
	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
	for key, value := range map[string]string{
		storage.SettingUploadLastErrorCode:   "\x1b]0;pwned\x07evil_code",
		storage.SettingUploadLastErrorStatus: "0",
		storage.SettingUploadLastErrorAt:     now,
		storage.SettingUploadPausedCode:      uploader.CodeTLSCertificateInvalid,
		storage.SettingUploadPausedAt:        now,
		storage.SettingUploadSplitLimit:      "3",
	} {
		if _, err := db.SQL().Exec(`INSERT INTO settings(key, value, updated_at) VALUES (?, ?, ?)`, key, value, now); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	out, _, code := runCLI(t, runStatus, []string{"--db-path", dbPath}, nil)
	if code != exitOK {
		t.Fatalf("status exit %d", code)
	}
	mustContain(t, out, "last error:           ]0;pwnedevil_code", "paused:               tls_certificate_invalid",
		"server certificate could not be verified", "isolating a 409 event_id_conflict in batches of at most 3")
	if strings.ContainsAny(out, "\x1b\x07") {
		t.Fatalf("status printed control characters: %q", out)
	}
}

func TestReviewOutputStripsControlCharacters(t *testing.T) {
	if got := printable("ok\x1b[31m\u009b\r\n\xff"); got != "ok[31m" {
		t.Fatalf("printable = %q", got)
	}
	// Rows stored before codes were sanitized at upload time.
	it := storage.ReviewItem{EventID: 1, Disposition: storage.DispositionNeedsReview, Code: "\x1b]0;pwned\x07bad",
		Upload: &storage.ReviewUpload{OutcomeCode: "\x1b[2Jx", Outcome: "needs_review", ServerEventID: "\x1bid"}}
	var out bytes.Buffer
	writeReviewTable(&out, []storage.ReviewItem{it})
	writeReviewItem(&out, it, nil)
	if strings.ContainsAny(out.String(), "\x1b\x07") {
		t.Fatalf("review output printed control characters: %q", out.String())
	}
}
