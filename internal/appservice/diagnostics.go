package appservice

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/applog"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/uploader"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/version"
)

// diagnosticLogLines is how many recent log lines Diagnostics shows/exports.
const diagnosticLogLines = 200

// DiagnosticsView is the Diagnostics screen.
type DiagnosticsView struct {
	AppVersion          string   `json:"appVersion"`
	Commit              string   `json:"commit"`
	IngestSchemaVersion int      `json:"ingestSchemaVersion"`
	IngestRoute         string   `json:"ingestRoute"`
	DBSchemaVersion     int      `json:"dbSchemaVersion"`
	GoVersion           string   `json:"goVersion"`
	Platform            string   `json:"platform"`
	DataDir             string   `json:"dataDir"`
	DBPath              string   `json:"dbPath"`
	DBSizeBytes         int64    `json:"dbSizeBytes"`
	ConfigPath          string   `json:"configPath"`
	LogDir              string   `json:"logDir"`
	UploadEndpoint      string   `json:"uploadEndpoint"`
	InstallationID      string   `json:"installationId"`
	TrackedCharacters   int      `json:"trackedCharacters"`
	LogTimezone         string   `json:"logTimezone"`
	RetentionDays       int      `json:"retentionDays"`
	KeyStored           bool     `json:"keyStored"`
	LogLines            []string `json:"logLines"`
}

// Diagnostics collects versions, paths, and the redacted recent log.
func (s *Service) Diagnostics(ctx context.Context) (DiagnosticsView, error) {
	p := s.opts.Paths
	v := DiagnosticsView{
		AppVersion:          version.Version,
		Commit:              version.Commit,
		IngestSchemaVersion: version.IngestSchemaVersion,
		IngestRoute:         version.IngestRoute,
		GoVersion:           runtime.Version(),
		Platform:            runtime.GOOS + "/" + runtime.GOARCH,
		DataDir:             p.Dir,
		DBPath:              p.DB,
		ConfigPath:          p.Config,
		LogDir:              p.LogDir,
		RetentionDays:       DefaultRetentionDays,
	}
	schema, err := s.db.SchemaVersion(ctx)
	if err != nil {
		return v, err
	}
	v.DBSchemaVersion = schema
	for _, suffix := range []string{"", "-wal"} {
		if info, err := os.Stat(p.DB + suffix); err == nil {
			v.DBSizeBytes += info.Size()
		}
	}
	if st := s.Settings(); st != nil {
		if st.UploadEnabled() {
			v.UploadEndpoint, _ = uploader.EndpointURL(st.APIBaseURL)
		}
		v.InstallationID = st.InstallationID
		v.TrackedCharacters = len(st.TrackedGUIDs)
		v.LogTimezone = st.LogTimezone
		v.RetentionDays = st.RetentionDays
	}
	_, stored, err := s.opts.Credentials.Load()
	v.KeyStored = err == nil && stored
	if s.opts.LogFile != nil {
		lines, err := s.opts.LogFile.Tail(diagnosticLogLines)
		if err != nil {
			lines = []string{"(log unreadable: " + err.Error() + ")"}
		}
		v.LogLines = lines
	}
	return v, nil
}

// DiagnosticSummary renders a plain-text summary to attach to a bug report:
// versions, paths, capture/sync/review state, and the redacted recent log.
// It never contains the key, GUIDs, or combat-log lines.
func (s *Service) DiagnosticSummary(ctx context.Context, extra map[string]string) (string, error) {
	d, err := s.Diagnostics(ctx)
	if err != nil {
		return "", err
	}
	st, err := s.Status(ctx)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	w("Yeetcraft Companion diagnostic summary")
	w("generated:            %s", time.Now().UTC().Format(time.RFC3339))
	w("app version:          %s %s", d.AppVersion, d.Commit)
	w("ingest schema:        v%d (%s)", d.IngestSchemaVersion, d.IngestRoute)
	w("local db schema:      v%d", d.DBSchemaVersion)
	w("go / platform:        %s %s", d.GoVersion, d.Platform)
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	sort.Strings(keys) // stable output, so two exports diff cleanly
	for _, k := range keys {
		w("%-21s %s", k+":", extra[k])
	}
	w("data dir:             %s", d.DataDir)
	w("database:             %s (%d bytes)", d.DBPath, d.DBSizeBytes)
	w("upload endpoint:      %s", orNone(d.UploadEndpoint))
	w("key stored:           %v", d.KeyStored)
	w("installation id:      %s", orNone(d.InstallationID))
	w("tracked characters:   %d", d.TrackedCharacters)
	w("log timezone:         %s", orNone(d.LogTimezone))
	w("retention:            %d days", d.RetentionDays)
	w("")
	w("Capture health:       %s: %s", st.Capture.Label, st.Capture.Detail)
	w("  events %d (held %d), runs %d, untracked deaths %d, skipped lines %s, last commit %s",
		st.Capture.Events, st.Capture.Held, st.Capture.Runs, st.Capture.Untracked, orNone(st.Capture.SkippedLines), orNone(st.Capture.LastCommitAt))
	w("Sync health:          %s: %s", st.Sync.Label, st.Sync.Detail)
	w("  pending %d (in flight %d), uploaded %d, needs review %d, failed %d, ignored %d, last success %s, last error %s %s",
		st.Sync.Pending, st.Sync.InFlight, st.Sync.Uploaded, st.Sync.NeedsReview, st.Sync.Failed, st.Sync.Ignored,
		orNone(st.Sync.LastSuccessAt), orNone(st.Sync.LastError), st.Sync.LastErrorAt)
	w("Review:               %d need review (%s), %d ignored, hints: low confidence %d, possible yeet %d",
		st.Review.NeedsReview, orNone(st.Review.Breakdown), st.Review.Ignored, st.Review.LowConfidence, st.Review.PossibleYeet)
	w("")
	w("Recent log (redacted, newest last):")
	for _, line := range d.LogLines {
		w("  %s", line)
	}
	return applog.Redact(b.String()), nil
}

// ExportDiagnostics writes DiagnosticSummary to path.
func (s *Service) ExportDiagnostics(ctx context.Context, path string, extra map[string]string) error {
	text, err := s.DiagnosticSummary(ctx, extra)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		return fmt.Errorf("write diagnostic summary: %w", err)
	}
	s.log.Info("diagnostic summary exported", "file", filepath.Base(path))
	return nil
}

// ClearResult reports what ClearDiagnosticHistory removed.
type ClearResult struct {
	LogsCleared bool  `json:"logsCleared"`
	Events      int64 `json:"events"`
	Batches     int64 `json:"batches"`
	Runs        int64 `json:"runs"`
}

// ClearDiagnosticHistory deletes the local diagnostic log and all history the
// server has acknowledged (retention with a cutoff of now). It never deletes
// anything still waiting for upload or for a person: pending, needs-review,
// failed, held, and ignored deaths stay, as do the combat-log position and
// settings.
func (s *Service) ClearDiagnosticHistory(ctx context.Context) (ClearResult, error) {
	var res ClearResult
	pruned, err := s.db.PruneAcknowledged(ctx, time.Now().UTC().Add(time.Second))
	if err != nil {
		return res, err
	}
	res.Events, res.Batches, res.Runs = pruned.Events, pruned.Batches, pruned.Runs
	if s.opts.LogFile != nil {
		if err := s.opts.LogFile.Clear(); err != nil {
			return res, err
		}
		res.LogsCleared = true
	}
	s.log.Info("diagnostic history cleared", "events", res.Events, "batches", res.Batches, "runs", res.Runs)
	return res, nil
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
