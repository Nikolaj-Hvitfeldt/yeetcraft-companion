package appservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/applog"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/capture"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/config"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/parser"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/review"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/session"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/uploader"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/version"
)

const (
	defaultPollInterval = 250 * time.Millisecond
	// waitForLogInterval is how often an empty Logs folder is checked.
	waitForLogInterval = 2 * time.Second
	// captureRetryDelay is the pause before capture is rebuilt after an error.
	captureRetryDelay = 10 * time.Second
	// maintenanceInterval is how often retention runs while the app is open.
	maintenanceInterval = 12 * time.Hour
)

// Options configure a Service. Zero values pick production defaults.
type Options struct {
	Paths       Paths
	Credentials CredentialStore
	// Logger receives structured diagnostics; nil discards them.
	Logger *slog.Logger
	// LogFile is the rotating log behind Logger, for Diagnostics (tail,
	// clear); nil disables those features.
	LogFile *applog.RotatingFile
	// UserAgent is sent to the ingest API.
	UserAgent string
	// PollInterval is the capture poll interval (default 250 ms).
	PollInterval time.Duration
	// InactivityTimeout abandons an idle run (default 30 min).
	InactivityTimeout time.Duration
	// UploadTuning overrides uploader timing (tests only).
	UploadTuning *uploader.Config
}

// Service is the desktop companion's application service. All exported
// methods are safe for concurrent use.
type Service struct {
	opts Options
	log  *slog.Logger
	db   *storage.DB

	// lifeMu serializes start, stop, and configuration changes.
	lifeMu sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
	wake   chan struct{}

	maintCancel context.CancelFunc
	maintDone   chan struct{}

	// mu guards the fields below; loops update them.
	mu              sync.Mutex
	settings        *Settings
	settingsWarning string
	rt              runtimeState

	// hintMu guards the cached hint counts (see hintCounts).
	hintMu            sync.Mutex
	hintToken         string
	hintLow, hintYeet int
}

// New creates a service; call Open before use.
func New(opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = defaultPollInterval
	}
	if opts.InactivityTimeout <= 0 {
		opts.InactivityTimeout = session.DefaultInactivityTimeout
	}
	if opts.UserAgent == "" {
		opts.UserAgent = "yeetcraft-companion-desktop/" + version.Version
	}
	return &Service{opts: opts, log: opts.Logger, wake: make(chan struct{}, 1)}
}

// Open creates the data directory, opens (and migrates) the database, applies
// retention, and starts monitoring when setup is complete and not paused.
func (s *Service) Open(ctx context.Context) error {
	if err := os.MkdirAll(s.opts.Paths.Dir, 0o700); err != nil {
		return fmt.Errorf("create data directory: %w", err)
	}
	settings, err := LoadSettings(s.opts.Paths.Config)
	if err != nil {
		if !errors.Is(err, ErrSettingsCorrupt) {
			return err
		}
		s.log.Warn("settings unreadable; setup runs again", "error", err.Error())
		s.settingsWarning = "The saved settings could not be read and were set aside. Please run setup again."
	}
	db, err := storage.Open(s.opts.Paths.DB)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	s.db = db
	s.log.Info("companion started", "version", version.Version, "ingestSchemaVersion", version.IngestSchemaVersion, "dataDir", s.opts.Paths.Dir)

	s.mu.Lock()
	s.settings = settings
	s.rt.Configured = settings != nil
	s.rt.Paused = settings != nil && settings.Paused
	s.mu.Unlock()

	s.applyRetention(ctx)
	mctx, mcancel := context.WithCancel(context.Background())
	s.maintCancel, s.maintDone = mcancel, make(chan struct{})
	go s.maintain(mctx)

	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if settings != nil && !settings.Paused {
		s.startLocked()
	}
	return nil
}

// Close stops monitoring and closes the database. Shutdown leaves an active
// run active, like the CLI, so a restart mid-key keeps binding deaths to it.
func (s *Service) Close() error {
	s.lifeMu.Lock()
	s.stopLocked()
	s.lifeMu.Unlock()
	if s.maintCancel != nil {
		s.maintCancel()
		<-s.maintDone
	}
	s.log.Info("companion stopped")
	return s.db.Close()
}

// DataDir is the app-data folder (known without opening the database).
func (s *Service) DataDir() string { return s.opts.Paths.Dir }

// NeedsSetup reports whether first-run setup has not been completed.
func (s *Service) NeedsSetup() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings == nil
}

// Settings returns a copy of the saved settings (nil before setup).
func (s *Service) Settings() *Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settings == nil {
		return nil
	}
	c := *s.settings
	c.TrackedGUIDs = append([]string(nil), s.settings.TrackedGUIDs...)
	return &c
}

// SetupForm is the setup screen's initial state.
type SetupForm struct {
	Input SetupInput `json:"input"`
	// KeyStored says a key is already in Credential Manager (the field may
	// stay empty to keep it). The key itself is never sent to the UI.
	KeyStored  bool                  `json:"keyStored"`
	Candidates []LogsFolderCandidate `json:"candidates"`
	Warning    string                `json:"warning"`
	FirstRun   bool                  `json:"firstRun"`
}

// SetupDefaults pre-fills the setup form from saved settings, or from the
// first discovered WoW Logs folder on first run.
func (s *Service) SetupDefaults() SetupForm {
	form := SetupForm{Candidates: DiscoverLogsFolders()}
	_, stored, err := s.opts.Credentials.Load()
	form.KeyStored = err == nil && stored
	s.mu.Lock()
	settings, warning := s.settings, s.settingsWarning
	s.mu.Unlock()
	form.Warning = warning
	if settings == nil {
		form.FirstRun = true
		if len(form.Candidates) > 0 {
			form.Input.LogPath = form.Candidates[0].Dir
		}
		form.Input.RetentionDays = DefaultRetentionDays
		return form
	}
	form.Input = SetupInput{
		LogPath:       settings.LogsDir,
		APIBaseURL:    settings.APIBaseURL,
		TrackedGUIDs:  strings.Join(settings.TrackedGUIDs, "\n"),
		LogTimezone:   settings.LogTimezone,
		WebsiteURL:    settings.WebsiteURL,
		RetentionDays: settings.RetentionDays,
	}
	return form
}

// ConfigureResult is returned by Configure.
type ConfigureResult struct {
	Saved  bool         `json:"saved"`
	Errors []FieldError `json:"errors"`
}

// Configure validates and saves setup, stores a new key in the credential
// store, and restarts monitoring with the new settings.
func (s *Service) Configure(ctx context.Context, in SetupInput) ConfigureResult {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()

	oldKey, haveKey, credErr := s.opts.Credentials.Load()
	if credErr != nil {
		haveKey = false
	}
	settings, key, errs := ValidateSetup(in, haveKey, s.Settings())
	if len(errs) > 0 {
		return ConfigureResult{Errors: errs}
	}
	if key != "" {
		if err := s.opts.Credentials.Save(key); err != nil {
			s.log.Error("store companion key", "error", err.Error())
			return ConfigureResult{Errors: []FieldError{{Field: FieldAPIKey, Message: "Could not store the key in Windows Credential Manager: " + err.Error()}}}
		}
		applog.RegisterSecret(key.Reveal())
	}
	if err := SaveSettings(s.opts.Paths.Config, settings); err != nil {
		s.log.Error("save settings", "error", err.Error())
		// Keep the key and settings consistent: nothing was saved, so put
		// the previous key back.
		if key != "" {
			var rerr error
			if haveKey {
				rerr = s.opts.Credentials.Save(oldKey)
			} else {
				rerr = s.opts.Credentials.Delete()
			}
			if rerr != nil {
				s.log.Error("restore previous companion key", "error", rerr.Error())
			}
		}
		return ConfigureResult{Errors: []FieldError{{Field: FieldLogPath, Message: "Could not save settings (nothing was changed): " + err.Error()}}}
	}

	s.stopLocked()
	s.mu.Lock()
	s.settings = &settings
	s.settingsWarning = ""
	s.rt = runtimeState{Configured: true, Paused: settings.Paused}
	s.mu.Unlock()
	if key != "" {
		// A new key may fix a 401/403 pause.
		if err := s.db.ClearUploadPause(ctx); err != nil {
			s.log.Warn("clear upload pause", "error", err.Error())
		}
	}
	s.log.Info("settings saved", "uploadEnabled", settings.UploadEnabled(), "trackedCharacters", len(settings.TrackedGUIDs),
		"retentionDays", settings.RetentionDays, "newKey", key != "")
	s.applyRetention(ctx)
	if !settings.Paused {
		s.startLocked()
	}
	return ConfigureResult{Saved: true}
}

// Pause stops capture and upload until Resume; the choice survives restarts.
func (s *Service) Pause() error { return s.setPaused(true) }

// Resume restarts capture and upload.
func (s *Service) Resume() error { return s.setPaused(false) }

func (s *Service) setPaused(paused bool) error {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	settings := s.Settings()
	if settings == nil {
		return errors.New("setup is not complete")
	}
	if settings.Paused == paused {
		return nil
	}
	settings.Paused = paused
	if err := SaveSettings(s.opts.Paths.Config, *settings); err != nil {
		return err
	}
	s.mu.Lock()
	s.settings = settings
	s.rt.Paused = paused
	s.mu.Unlock()
	if paused {
		s.stopLocked()
		s.log.Info("monitoring paused")
	} else {
		s.startLocked()
		s.log.Info("monitoring resumed")
	}
	return nil
}

// RetryResult is returned by RetryNow.
type RetryResult struct {
	Due     int    `json:"due"`
	Message string `json:"message"`
}

// RetryNow makes every pending upload due now and clears an upload pause,
// without resetting attempt history (plan §7.2), then wakes the uploader.
func (s *Service) RetryNow(ctx context.Context) (RetryResult, error) {
	due, err := s.db.RetryUploadsNow(ctx, time.Now().UTC())
	if err != nil {
		return RetryResult{}, err
	}
	s.log.Info("retry now", "due", due)
	settings := s.Settings()
	s.mu.Lock()
	uploadErr := s.rt.UploadErr
	s.mu.Unlock()
	res := RetryResult{Due: due}
	switch {
	case settings == nil || !settings.UploadEnabled():
		res.Message = "Upload is off; nothing was sent."
	case settings.Paused:
		res.Message = fmt.Sprintf("%d uploads are due; resume monitoring to send them.", due)
	case uploadErr != "":
		res.Message = fmt.Sprintf("Nothing was sent: %s Fix it in Settings; %d uploads are waiting safely.", uploadErr, due)
	default:
		select {
		case s.wake <- struct{}{}:
		default:
		}
		res.Message = fmt.Sprintf("Retrying %d pending uploads now.", due)
	}
	return res, nil
}

// startLocked starts capture and upload loops. lifeMu must be held.
func (s *Service) startLocked() {
	if s.cancel != nil {
		return
	}
	settings := s.Settings()
	if settings == nil {
		return
	}
	cfg := config.Config{TrackedGUIDs: settings.TrackedGUIDs, InstallationID: settings.InstallationID}
	if settings.LogTimezone != "" {
		if loc, err := time.LoadLocation(settings.LogTimezone); err == nil {
			cfg.LogTimezone = loc
		}
	}

	up, uploadErr := s.newUploader(*settings)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.cancel, s.done = cancel, done

	s.mu.Lock()
	s.rt.Running = true
	s.rt.Polled = false
	s.rt.UploadErr = uploadErr
	s.mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.captureLoop(ctx, cfg, settings.LogsDir)
	}()
	if up != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.uploadLoop(ctx, up)
		}()
	}
	go func() {
		wg.Wait()
		close(done)
	}()
	s.log.Info("monitoring started", "logsDir", settings.LogsDir, "upload", up != nil)
}

// stopLocked stops the loops and waits for them. lifeMu must be held.
func (s *Service) stopLocked() {
	if s.cancel == nil {
		return
	}
	s.cancel()
	<-s.done
	s.cancel, s.done = nil, nil
	s.mu.Lock()
	s.rt.Running = false
	s.rt.Polled = false
	s.rt.WaitingForLog = false
	s.rt.CaptureErr = ""
	s.mu.Unlock()
}

// newUploader returns nil and a user-facing reason when upload is on but
// cannot run (no key stored, bad URL).
func (s *Service) newUploader(settings Settings) (*uploader.Uploader, string) {
	if !settings.UploadEnabled() {
		return nil, ""
	}
	key, ok, err := s.opts.Credentials.Load()
	switch {
	case err != nil:
		s.log.Error("read companion key", "error", err.Error())
		return nil, "The companion key could not be read from Windows Credential Manager."
	case !ok:
		return nil, "No companion key is stored in Windows Credential Manager."
	}
	applog.RegisterSecret(key.Reveal())
	cfg := uploader.Config{}
	if s.opts.UploadTuning != nil {
		cfg = *s.opts.UploadTuning
	}
	cfg.BaseURL = settings.APIBaseURL
	cfg.APIKey = key
	cfg.InstallationID = settings.InstallationID
	cfg.UserAgent = s.opts.UserAgent
	up, err := uploader.New(s.db, cfg, uploader.WithLogger(func(format string, args ...any) {
		s.log.Info(fmt.Sprintf(format, args...), "component", "uploader")
	}))
	if err != nil {
		s.log.Error("create uploader", "error", err.Error())
		return nil, "The upload settings are invalid: " + err.Error()
	}
	return up, ""
}

// captureLoop polls the combat log until ctx ends. Unlike the CLI, an error
// never ends it: the engine is rebuilt from SQLite after a delay (every write
// is one transaction, so nothing is half-done) and the error is shown as
// capture health.
func (s *Service) captureLoop(ctx context.Context, cfg config.Config, logsDir string) {
	ticker := time.NewTicker(s.opts.PollInterval)
	defer ticker.Stop()
	var engine *capture.Engine
	var retryAt time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if engine == nil {
			if time.Now().Before(retryAt) {
				continue
			}
			path := s.preferredLog(ctx, logsDir)
			if path == "" {
				s.setCapture(func(rt *runtimeState) { rt.WaitingForLog, rt.CaptureErr = true, "" })
				retryAt = time.Now().Add(waitForLogInterval)
				continue
			}
			eng, err := capture.Prepare(ctx, s.db, cfg, s.opts.InactivityTimeout, capture.FollowCheckInterval)
			if err == nil {
				err = eng.Open(ctx, path)
			}
			if err != nil {
				if capture.ShutdownRequested(ctx, err) {
					return
				}
				s.captureFailed(err)
				retryAt = time.Now().Add(captureRetryDelay)
				continue
			}
			engine = eng
			s.log.Info("following combat log", "file", filepath.Base(path))
		}
		if err := engine.Tick(ctx); err != nil {
			if capture.ShutdownRequested(ctx, err) {
				return
			}
			s.captureFailed(err)
			engine = nil
			retryAt = time.Now().Add(captureRetryDelay)
			continue
		}
		file := engine.LogPath()
		s.setCapture(func(rt *runtimeState) {
			if rt.CurrentFile != file && rt.CurrentFile != "" {
				s.log.Info("following newer combat log", "file", filepath.Base(file))
			}
			rt.WaitingForLog, rt.CaptureErr, rt.Polled, rt.CurrentFile = false, "", true, file
		})
	}
}

func (s *Service) captureFailed(err error) {
	msg := err.Error()
	s.log.Error("capture", "error", msg)
	s.setCapture(func(rt *runtimeState) {
		rt.CaptureErr, rt.CaptureErrAt = msg, time.Now()
	})
}

func (s *Service) setCapture(f func(*runtimeState)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(&s.rt)
}

// preferredLog resumes the file capture last committed in logsDir (so the
// unread tail of an older log is not skipped) and otherwise picks the newest
// combat log. The engine follows newer files from there.
func (s *Service) preferredLog(ctx context.Context, logsDir string) string {
	if state, err := s.db.GetLatestFileState(ctx); err == nil && state != nil &&
		strings.EqualFold(filepath.Clean(filepath.Dir(state.Path)), filepath.Clean(logsDir)) {
		if info, err := os.Stat(state.Path); err == nil && info.Mode().IsRegular() {
			return state.Path
		}
	}
	path, _, ok := newestCombatLog(logsDir)
	if !ok {
		return ""
	}
	return path
}

// uploadLoop drains the outbox like uploader.Run, and also wakes on RetryNow.
func (s *Service) uploadLoop(ctx context.Context, up *uploader.Uploader) {
	// A (re)start may carry a corrected key, so an old pause is cleared, as
	// a new CLI process does.
	if err := s.db.ClearUploadPause(ctx); err != nil && ctx.Err() == nil {
		s.log.Warn("clear upload pause", "error", err.Error())
	}
	idle := uploader.DefaultIdlePoll
	if s.opts.UploadTuning != nil && s.opts.UploadTuning.IdlePoll > 0 {
		idle = s.opts.UploadTuning.IdlePoll
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-s.wake:
		}
		report, err := up.RunOnce(ctx)
		if err != nil && ctx.Err() == nil {
			s.log.Error("upload pass", "error", err.Error())
		}
		wait := idle
		if err == nil && report.Progressed() {
			wait = 0
		}
		timer.Reset(wait)
	}
}

// Status reads capture, sync, and review state. Counts always come from
// SQLite; only "is the loop running / which file" comes from memory.
func (s *Service) Status(ctx context.Context) (StatusView, error) {
	s.mu.Lock()
	rt := s.rt
	var settings Settings
	if s.settings != nil {
		settings = *s.settings
	}
	s.mu.Unlock()

	cs, err := s.db.CaptureStatus(ctx)
	if err != nil {
		return StatusView{}, err
	}
	us, err := s.db.UploadStatus(ctx)
	if err != nil {
		return StatusView{}, err
	}
	counts, err := s.db.ReviewCounts(ctx)
	if err != nil {
		return StatusView{}, err
	}
	summary := review.Summarize(counts, nil)
	summary.LowConfidence, summary.PossibleYeet, err = s.hintCounts(ctx)
	if err != nil {
		return StatusView{}, err
	}

	view := StatusView{
		Configured: rt.Configured,
		Paused:     rt.Paused,
		WebsiteURL: settings.WebsiteURL,
		UpdatedAt:  time.Now().UTC().Format(time.RFC3339),
		Review:     buildReviewSummary(summary),
	}
	view.Capture = CaptureView{
		Health:      mapCapture(rt, settings.LogsDir, cs),
		LogsDir:     settings.LogsDir,
		CurrentFile: rt.CurrentFile,
		Events:      cs.Events,
		Held:        cs.HeldEvents,
		Runs:        cs.Runs,
		Untracked:   cs.UntrackedDeaths,
	}
	view.Capture.LastCommitAt = optTime(cs.LastCommitAt)
	if err := s.fillCaptureDetail(ctx, &view.Capture); err != nil {
		return StatusView{}, err
	}
	endpoint := ""
	if settings.UploadEnabled() {
		endpoint, _ = uploader.EndpointURL(settings.APIBaseURL)
	}
	view.Sync = buildSyncView(mapSync(rt, settings.UploadEnabled(), us), endpoint, us)
	return view, nil
}

// hintCounts returns the local hint counts (low confidence, possible yeet).
// They need every hint-eligible event with its causes, and Status runs every
// few seconds from the UI and the tray, so the result is cached until
// storage.ReviewChangeToken changes.
func (s *Service) hintCounts(ctx context.Context) (low, yeet int, err error) {
	token, err := s.db.ReviewChangeToken(ctx)
	if err != nil {
		return 0, 0, err
	}
	s.hintMu.Lock()
	defer s.hintMu.Unlock()
	if s.hintToken == token && token != "" {
		return s.hintLow, s.hintYeet, nil
	}
	items, err := s.db.ListReviewItems(ctx, storage.ReviewFilter{Dispositions: review.HintDispositions})
	if err != nil {
		return 0, 0, err
	}
	sum := review.Summarize(nil, items)
	s.hintToken, s.hintLow, s.hintYeet = token, sum.LowConfidence, sum.PossibleYeet
	return s.hintLow, s.hintYeet, nil
}

func (s *Service) fillCaptureDetail(ctx context.Context, v *CaptureView) error {
	active, err := s.db.GetActiveRun(ctx)
	if err != nil {
		return err
	}
	if active != nil {
		v.CurrentRun = fmt.Sprintf("%s, started %s", runTitle(active.MetadataJSON, active.ChallengeMapID, active.KeystoneLevel),
			active.StartedAt.UTC().Format("2006-01-02 15:04 UTC"))
	}
	id, err := s.db.LatestEventID(ctx)
	if err != nil {
		return err
	}
	if id > 0 {
		items, err := s.db.ListReviewItems(ctx, storage.ReviewFilter{EventIDs: []int64{id}})
		if err != nil {
			return err
		}
		if len(items) == 1 {
			it := items[0]
			v.LastEvent = fmt.Sprintf("Death of %s in %s (%s)", it.CharacterGUID, review.DungeonLabel(it.Run), it.Disposition)
			v.LastEventAt = review.EventTime(it)
		}
	}
	state, err := s.db.GetLatestFileState(ctx)
	if err != nil {
		return err
	}
	if state != nil {
		if ps, err := parser.DecodeParserState(state.ParserStateJSON); err == nil {
			v.SkippedLines = fmt.Sprintf("%d oversized, %d malformed", ps.OversizedLines, ps.MalformedLines)
		}
		if v.CurrentFile == "" {
			v.CurrentFile = state.Path
		}
	}
	return nil
}

func runTitle(metadataJSON string, mapID, level int64) string {
	var meta struct {
		DungeonName string `json:"dungeonName"`
	}
	_ = json.Unmarshal([]byte(metadataJSON), &meta)
	if meta.DungeonName != "" {
		return fmt.Sprintf("%s +%d", meta.DungeonName, level)
	}
	return fmt.Sprintf("map %d +%d", mapID, level)
}

// maintain applies retention periodically while the app runs.
func (s *Service) maintain(ctx context.Context) {
	defer close(s.maintDone)
	ticker := time.NewTicker(maintenanceInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.applyRetention(ctx)
		}
	}
}

// applyRetention prunes acknowledged history older than the retention window.
func (s *Service) applyRetention(ctx context.Context) {
	days := DefaultRetentionDays
	if st := s.Settings(); st != nil && st.RetentionDays > 0 {
		days = st.RetentionDays
	}
	res, err := s.db.PruneAcknowledged(ctx, time.Now().UTC().AddDate(0, 0, -days))
	if err != nil {
		s.log.Error("retention", "error", err.Error())
		return
	}
	if res != (storage.PruneResult{}) {
		s.log.Info("retention pruned acknowledged history", "events", res.Events, "batches", res.Batches, "runs", res.Runs, "days", days)
	}
}
