package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/capture"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/config"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/session"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/uploader"
)

const (
	envCompanionDBPath  = "COMPANION_DB_PATH"
	defaultPollInterval = 250 * time.Millisecond
)

type captureOptions struct {
	LogFile           string
	DBPath            string
	Once              bool
	PollInterval      time.Duration
	InactivityTimeout time.Duration
	Lookup            func(string) (string, bool)
	// ReadFile reads COMPANION_API_KEY_FILE; nil means os.ReadFile.
	ReadFile func(string) ([]byte, error)
	// UploadTuning overrides uploader timing (tests only).
	UploadTuning *uploader.Config
}

// oneInstallationNote is printed at startup when upload is enabled. Event IDs
// hash instants read from this PC's combat log (local clock and
// WOW_LOG_TIMEZONE), so two installations tracking the same character produce
// different IDs and the server counts each death twice.
const oneInstallationNote = "upload: track each character in exactly one companion installation; a character tracked by two installations has its deaths uploaded twice"

func runCapture(ctx context.Context, opts captureOptions, stderr io.Writer) int {
	// time.NewTicker panics on a non-positive interval; refuse before any
	// configuration is loaded or anything is written.
	if !opts.Once && opts.PollInterval <= 0 {
		fmt.Fprintf(stderr, "poll interval: must be positive, got %s\n", opts.PollInterval)
		return exitFailure
	}

	cfg, err := config.Load(opts.Lookup)
	if err != nil {
		writeConfigError(stderr, err)
		return exitConfig
	}
	// Upload configuration fails closed before anything is written, like
	// tracked-character configuration.
	uploadCfg, err := loadUploadConfig(opts.Lookup, opts.ReadFile)
	if err != nil {
		writeConfigError(stderr, err)
		return exitConfig
	}

	dbPath := resolveDBPath(opts.DBPath, opts.Lookup)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		fmt.Fprintf(stderr, "create database directory: %v\n", err)
		return exitFailure
	}

	db, err := storage.Open(dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "open database: %v\n", err)
		return exitFailure
	}
	defer db.Close()

	followEvery := time.Duration(0)
	if !opts.Once {
		followEvery = capture.FollowCheckInterval
	}
	service, err := capture.Prepare(ctx, db, cfg, opts.InactivityTimeout, followEvery)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitFailure
	}
	if err := service.Open(ctx, opts.LogFile); err != nil {
		fmt.Fprintln(stderr, err)
		return exitFailure
	}

	up, err := newUploader(db, uploadCfg, cfg.InstallationID, opts.UploadTuning, stderr)
	if err != nil {
		writeConfigError(stderr, err)
		return exitConfig
	}
	if up != nil {
		fmt.Fprintf(stderr, "upload: enabled (%s)\n", up.Endpoint())
		fmt.Fprintln(stderr, oneInstallationNote)
	} else {
		fmt.Fprintln(stderr, "upload: disabled (YEETCRAFT_API_BASE_URL not set); events stay in the local outbox")
	}

	if opts.Once {
		if err := service.PollOnce(ctx); err != nil {
			if capture.ShutdownRequested(ctx, err) {
				return exitOK
			}
			fmt.Fprintf(stderr, "capture poll: %v\n", err)
			return exitFailure
		}
		if up != nil {
			// Capture already committed; an upload problem is sync health,
			// not a capture failure, so it does not change the exit code.
			// Like Run, a new process may carry a corrected credential.
			if err := db.ClearUploadPause(ctx); err != nil {
				fmt.Fprintf(stderr, "upload: %v\n", err)
			}
			if _, err := up.Drain(ctx, onceMaxBatches); err != nil {
				fmt.Fprintf(stderr, "upload: %v\n", err)
			}
		}
		return exitOK
	}

	// The uploader runs beside capture with its own goroutine; it never
	// blocks polling, and a slow or offline server only delays sync.
	if up != nil {
		uploadCtx, stopUpload := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			up.Run(uploadCtx)
		}()
		defer func() {
			stopUpload()
			<-done
		}()
	}

	ticker := time.NewTicker(opts.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// Shutdown (Ctrl+C, SIGTERM, closing the console) is not the end of
			// a key: the active run stays active so a restart mid-key re-binds
			// later deaths to it. The inactivity timeout or the next
			// CHALLENGE_MODE_START closes it if the key really ended.
			return exitOK
		case <-ticker.C:
			if err := service.Tick(ctx); err != nil {
				if capture.ShutdownRequested(ctx, err) {
					return exitOK
				}
				fmt.Fprintf(stderr, "%v\n", err)
				return exitFailure
			}
		}
	}
}

func writeConfigError(w io.Writer, err error) {
	fmt.Fprintf(w, "configuration error: %v\n", err)
	switch {
	case errors.Is(err, config.ErrNoTrackedCharacters):
		fmt.Fprintln(w, "Set YEETCRAFT_TRACKED_GUIDS to a comma-separated list of Player- prefixed character GUIDs.")
	case errors.Is(err, config.ErrInvalidTrackedGUID):
		fmt.Fprintln(w, "Every tracked GUID must match the Player-<server>-<id> shape.")
	case errors.Is(err, config.ErrInvalidLogTimezone):
		fmt.Fprintln(w, "Set WOW_LOG_TIMEZONE to a valid IANA timezone name.")
	case errors.Is(err, config.ErrUploadCredentialMissing), errors.Is(err, config.ErrUploadCredentialFile), errors.Is(err, config.ErrUploadCredentialInvalid):
		fmt.Fprintln(w, "Upload is enabled by YEETCRAFT_API_BASE_URL. Set COMPANION_API_KEY, or COMPANION_API_KEY_FILE to a local file holding the key, or unset YEETCRAFT_API_BASE_URL to capture without uploading.")
	case errors.Is(err, uploader.ErrInsecureBaseURL), errors.Is(err, uploader.ErrInvalidBaseURL):
		fmt.Fprintln(w, "Set YEETCRAFT_API_BASE_URL to the API origin, for example https://<service>.onrender.com (no credentials or query string).")
	}
}

func parseDurationFlag(raw string, fallback time.Duration) (time.Duration, error) {
	if raw == "" {
		return fallback, nil
	}
	return time.ParseDuration(raw)
}

// parsePollInterval accepts a Go duration ("250ms", "1s", "1h") or, for
// compatibility, a bare number of milliseconds. The result must be positive:
// time.NewTicker panics on zero or a negative interval.
func parsePollInterval(raw string) (time.Duration, error) {
	if raw == "" {
		return defaultPollInterval, nil
	}
	interval, err := time.ParseDuration(raw)
	if err != nil {
		ms, atoiErr := strconv.Atoi(raw)
		if atoiErr != nil {
			return 0, fmt.Errorf("invalid poll interval %q (use a duration such as 250ms or 1s)", raw)
		}
		// ParseDuration rejects values that overflow, unlike a plain multiply.
		if interval, err = time.ParseDuration(strconv.Itoa(ms) + "ms"); err != nil {
			return 0, fmt.Errorf("invalid poll interval %q: %w", raw, err)
		}
	}
	if interval <= 0 {
		return 0, fmt.Errorf("poll interval must be positive, got %q", raw)
	}
	return interval, nil
}

// parseInactivityTimeout parses --inactivity-timeout and rejects zero or a
// negative value instead of silently falling back to the default.
func parseInactivityTimeout(raw string) (time.Duration, error) {
	timeout, err := parseDurationFlag(raw, session.DefaultInactivityTimeout)
	if err != nil {
		return 0, err
	}
	if timeout <= 0 {
		return 0, fmt.Errorf("must be positive, got %q", raw)
	}
	return timeout, nil
}
