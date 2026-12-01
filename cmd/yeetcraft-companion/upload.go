package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/config"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/uploader"
)

const (
	// onceMaxBatches bounds upload work in --once and retry runs.
	onceMaxBatches  = 20
	envInstallation = "COMPANION_INSTALLATION_ID"
)

// commandIO carries process dependencies for subcommands (swappable in tests).
type commandIO struct {
	Stdout io.Writer
	Stderr io.Writer
	Lookup func(string) (string, bool)
	// ReadFile reads COMPANION_API_KEY_FILE; nil means config.ReadKeyFile
	// (size-capped).
	ReadFile func(string) ([]byte, error)
	// UploadTuning overrides uploader timing (tests only).
	UploadTuning *uploader.Config
}

type subcommand func(ctx context.Context, args []string, cio commandIO) int

var subcommands = map[string]subcommand{
	"status":  runStatus,
	"retry":   runRetry,
	"requeue": runRequeue,
	"ignore":  runIgnore,
	"restore": runRestore,
	"review":  runReview,
}

func resolveDBPath(flagValue string, lookup func(string) (string, bool)) string {
	if flagValue != "" {
		return flagValue
	}
	if value, ok := lookup(envCompanionDBPath); ok && strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	return filepath.Join("data", "companion.db")
}

// loadUploadConfig reads and validates upload settings without touching disk
// state, so a bad URL or missing credential fails before the database opens.
func loadUploadConfig(lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (config.UploadConfig, error) {
	if readFile == nil {
		readFile = config.ReadKeyFile
	}
	cfg, err := config.LoadUpload(lookup, readFile)
	if err != nil || !cfg.Enabled {
		return cfg, err
	}
	if _, err := uploader.EndpointURL(cfg.BaseURL); err != nil {
		return config.UploadConfig{}, err
	}
	return cfg, nil
}

// newUploader returns nil when upload is disabled.
func newUploader(db *storage.DB, cfg config.UploadConfig, installationID string, tuning *uploader.Config, logOut io.Writer) (*uploader.Uploader, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	upCfg := uploader.Config{}
	if tuning != nil {
		upCfg = *tuning
	}
	upCfg.BaseURL = cfg.BaseURL
	upCfg.APIKey = cfg.APIKey
	upCfg.InstallationID = installationID
	upCfg.UserAgent = appName + "/" + appVersion
	return uploader.New(db, upCfg, uploader.WithLogger(func(format string, args ...any) {
		fmt.Fprintf(logOut, format+"\n", args...)
	}))
}

func openExistingDB(path string, stderr io.Writer) (*storage.DB, int) {
	if _, err := os.Stat(path); err != nil {
		fmt.Fprintf(stderr, "no companion database at %s (run capture first, or pass --db-path)\n", path)
		return nil, exitFailure
	}
	db, err := storage.Open(path)
	if err != nil {
		fmt.Fprintf(stderr, "open database: %v\n", err)
		return nil, exitFailure
	}
	return db, exitOK
}

// runStatus prints capture health and sync health separately, read from
// SQLite so it never reports "synced" from in-memory state.
func runStatus(ctx context.Context, args []string, cio commandIO) int {
	flags, dbFlag := newFlags("status", cio.Stderr)
	pos, code, ok := parseFlags(flags, args)
	if !ok {
		return code
	}
	if len(pos) != 0 {
		fmt.Fprintln(cio.Stderr, "usage: status [--db-path <path>]")
		return exitUsage
	}
	// Status still works with a broken upload configuration; sync health
	// reports the problem instead of claiming upload is simply off.
	uploadCfg, uploadErr := loadUploadConfig(cio.Lookup, cio.ReadFile)
	path := resolveDBPath(*dbFlag, cio.Lookup)
	db, code := openExistingDB(path, cio.Stderr)
	if db == nil {
		return code
	}
	defer db.Close()
	if err := writeStatus(ctx, cio.Stdout, db, path, uploadCfg, uploadErr); err != nil {
		fmt.Fprintf(cio.Stderr, "status: %v\n", err)
		return exitFailure
	}
	return exitOK
}

// runRetry is the manual "retry now": it makes pending work due, clears a
// pause, and (unless --no-send) delivers immediately. Attempt history is kept.
func runRetry(ctx context.Context, args []string, cio commandIO) int {
	flags, dbFlag := newFlags("retry", cio.Stderr)
	noSend := flags.Bool("no-send", false, "only mark uploads due; a running companion sends them")
	pos, code, ok := parseFlags(flags, args)
	if !ok {
		return code
	}
	if len(pos) != 0 {
		fmt.Fprintln(cio.Stderr, "usage: retry [--no-send] [--db-path <path>]")
		return exitUsage
	}
	uploadCfg, err := loadUploadConfig(cio.Lookup, cio.ReadFile)
	if err != nil {
		writeConfigError(cio.Stderr, err)
		return exitConfig
	}
	path := resolveDBPath(*dbFlag, cio.Lookup)
	db, code := openExistingDB(path, cio.Stderr)
	if db == nil {
		return code
	}
	defer db.Close()

	pending, err := db.RetryUploadsNow(ctx, time.Now().UTC())
	if err != nil {
		fmt.Fprintf(cio.Stderr, "retry: %v\n", err)
		return exitFailure
	}
	fmt.Fprintf(cio.Stdout, "retry: %d pending uploads are due now; pause cleared\n", pending)

	if !*noSend {
		if !uploadCfg.Enabled {
			fmt.Fprintln(cio.Stdout, "retry: upload is disabled (YEETCRAFT_API_BASE_URL not set); nothing sent")
		} else {
			installationID, _ := cio.Lookup(envInstallation)
			up, err := newUploader(db, uploadCfg, strings.TrimSpace(installationID), cio.UploadTuning, cio.Stderr)
			if err != nil {
				writeConfigError(cio.Stderr, err)
				return exitConfig
			}
			if _, err := up.Drain(ctx, onceMaxBatches); err != nil {
				fmt.Fprintf(cio.Stderr, "upload: %v\n", err)
				return exitFailure
			}
		}
	}
	if err := writeStatus(ctx, cio.Stdout, db, path, uploadCfg, nil); err != nil {
		fmt.Fprintf(cio.Stderr, "status: %v\n", err)
		return exitFailure
	}
	return exitOK
}

// runRequeue moves failed or needs_review uploads back to pending after the
// cause was corrected (for example a server-side mapping was added).
func runRequeue(ctx context.Context, args []string, cio commandIO) int {
	flags, dbFlag := newFlags("requeue", cio.Stderr)
	state := flags.String("state", "", "failed or needs_review")
	pos, code, ok := parseFlags(flags, args)
	if !ok {
		return code
	}
	if len(pos) != 0 || *state == "" {
		fmt.Fprintln(cio.Stderr, "usage: requeue --state failed|needs_review [--db-path <path>]")
		return exitUsage
	}
	db, code := openExistingDB(resolveDBPath(*dbFlag, cio.Lookup), cio.Stderr)
	if db == nil {
		return code
	}
	defer db.Close()
	n, err := db.RequeueUploads(ctx, time.Now().UTC(), *state)
	if err != nil {
		fmt.Fprintf(cio.Stderr, "requeue: %v\n", err)
		return exitFailure
	}
	fmt.Fprintf(cio.Stdout, "requeue: %d uploads moved from %s to pending\n", n, *state)
	return exitOK
}

// runIgnore and runRestore are the Phase 4 single-event commands for outbox
// events. They share the audited transition path with `review ignore` /
// `review restore`; ignore requires a reason.
func runIgnore(ctx context.Context, args []string, cio commandIO) int {
	return runTransition(ctx, "ignore", args, cio, (*storage.DB).IgnoreUpload)
}

func runRestore(ctx context.Context, args []string, cio commandIO) int {
	return runTransition(ctx, "restore", args, cio, (*storage.DB).RestoreIgnoredUpload)
}

func runTransition(ctx context.Context, name string, args []string, cio commandIO,
	apply func(*storage.DB, context.Context, time.Time, string, string) error) int {
	flags, dbFlag := newFlags(name, cio.Stderr)
	eventID := flags.String("event", "", "clientEventId (sha256:...)")
	reason := flags.String("reason", "", "why (required for ignore; stored in the audit log)")
	pos, code, ok := parseFlags(flags, args)
	if !ok {
		return code
	}
	if len(pos) != 0 || *eventID == "" || (name == "ignore" && strings.TrimSpace(*reason) == "") {
		if name == "ignore" {
			fmt.Fprintf(cio.Stderr, "usage: ignore --event <clientEventId> --reason <text> [--db-path <path>]\n")
		} else {
			fmt.Fprintf(cio.Stderr, "usage: %s --event <clientEventId> [--reason <text>] [--db-path <path>]\n", name)
		}
		return exitUsage
	}
	db, code := openExistingDB(resolveDBPath(*dbFlag, cio.Lookup), cio.Stderr)
	if db == nil {
		return code
	}
	defer db.Close()
	if err := apply(db, ctx, time.Now().UTC(), *eventID, *reason); err != nil {
		if errors.Is(err, storage.ErrUploadNotFound) {
			fmt.Fprintf(cio.Stderr, "%s: no upload for %s\n", name, *eventID)
		} else {
			fmt.Fprintf(cio.Stderr, "%s: %v\n", name, err)
		}
		return exitFailure
	}
	fmt.Fprintf(cio.Stdout, "%s: %s done\n", name, *eventID)
	return exitOK
}

func writeStatus(ctx context.Context, w io.Writer, db *storage.DB, dbPath string, uploadCfg config.UploadConfig, uploadErr error) error {
	capture, err := db.CaptureStatus(ctx)
	if err != nil {
		return err
	}
	sync, err := db.UploadStatus(ctx)
	if err != nil {
		return err
	}

	fmt.Fprintln(w, "Capture health")
	fmt.Fprintf(w, "  database:             %s\n", dbPath)
	fmt.Fprintf(w, "  events captured:      %d (%d held locally, not uploadable)\n", capture.Events, capture.HeldEvents)
	active := "none"
	if capture.ActiveRunID != "" {
		active = capture.ActiveRunID
	}
	fmt.Fprintf(w, "  runs:                 %d (active: %s)\n", capture.Runs, active)
	fmt.Fprintf(w, "  untracked deaths:     %d in runs (party members not in YEETCRAFT_TRACKED_GUIDS; counted, not stored)\n", capture.UntrackedDeaths)
	fmt.Fprintf(w, "  last capture commit:  %s\n", formatOptionalTime(capture.LastCommitAt, "never"))
	if err := writeLogStatus(ctx, w, db); err != nil {
		return err
	}

	if err := writeReviewStatus(ctx, w, db); err != nil {
		return err
	}

	fmt.Fprintln(w, "Sync health")
	switch {
	case uploadErr != nil:
		fmt.Fprintf(w, "  upload:               misconfigured (%v); nothing will be sent\n", uploadErr)
	case uploadCfg.Enabled:
		endpoint, _ := uploader.EndpointURL(uploadCfg.BaseURL)
		fmt.Fprintf(w, "  upload:               enabled (%s)\n", endpoint)
	default:
		fmt.Fprintln(w, "  upload:               disabled (YEETCRAFT_API_BASE_URL not set)")
	}
	c := sync.Counts
	pending := c[storage.UploadStatePending] + c[storage.UploadStateUploading]
	detail := fmt.Sprintf("%d in flight", c[storage.UploadStateUploading])
	if sync.NextAttemptAt != nil && c[storage.UploadStatePending] > 0 {
		detail += ", next attempt " + sync.NextAttemptAt.Format(time.RFC3339)
	}
	if sync.OpenBatches > 0 {
		detail += fmt.Sprintf(", %d batch awaiting retry (%d attempts", sync.OpenBatches, sync.OpenBatchAttempts)
		if sync.OpenBatchCreatedAt != nil {
			detail += fmt.Sprintf(", first sent %s, %s ago", sync.OpenBatchCreatedAt.UTC().Format(time.RFC3339),
				time.Since(*sync.OpenBatchCreatedAt).Truncate(time.Minute))
		}
		detail += ")"
	}
	if sync.SplitLimit > 0 {
		detail += fmt.Sprintf(", isolating a 409 event_id_conflict in batches of at most %d", sync.SplitLimit)
	}
	fmt.Fprintf(w, "  pending:              %d (%s)\n", pending, detail)
	fmt.Fprintf(w, "  uploaded:             %d\n", c[storage.UploadStateUploaded])
	fmt.Fprintf(w, "  needs review:         %d\n", c[storage.UploadStateNeedsReview])
	fmt.Fprintf(w, "  failed:               %d\n", c[storage.UploadStateFailed])
	fmt.Fprintf(w, "  ignored:              %d\n", c[storage.UploadStateIgnored])
	fmt.Fprintf(w, "  last successful sync: %s\n", formatOptionalTime(sync.LastSuccessAt, "never"))
	if sync.LastErrorCode != "" {
		status := ""
		if sync.LastErrorStatus != "" && sync.LastErrorStatus != "0" {
			status = "http " + sync.LastErrorStatus + " "
		}
		fmt.Fprintf(w, "  last error:           %s%s at %s\n", status, printable(sync.LastErrorCode), formatOptionalTime(sync.LastErrorAt, "unknown"))
	}
	if sync.PausedCode != "" {
		fix := "fix COMPANION_API_KEY / YEETCRAFT_API_BASE_URL"
		if sync.PausedCode == uploader.CodeTLSCertificateInvalid {
			fix = "the server certificate could not be verified; check the system clock, the URL's host, and any TLS-intercepting proxy or antivirus"
		}
		fmt.Fprintf(w, "  paused:               %s since %s; %s, then run `%s retry`\n",
			printable(sync.PausedCode), formatOptionalTime(sync.PausedAt, "unknown"), fix, appName)
	}
	return nil
}

func formatOptionalTime(t *time.Time, fallback string) string {
	if t == nil {
		return fallback
	}
	return t.UTC().Format(time.RFC3339)
}
