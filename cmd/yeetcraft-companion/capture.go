package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/config"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/detection"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/logwatcher"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/parser"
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

type captureService struct {
	cfg                config.Config
	db                 *storage.DB
	tracker            *detection.Tracker
	session            *session.Manager
	watcher            *logwatcher.Watcher
	persistedDeaths    int
	persistedUntracked int
	lastPersistedRun   string
	heldSeen           map[string]int
}

func runCapture(ctx context.Context, opts captureOptions, stderr io.Writer) int {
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

	if err := persistSettings(ctx, db, cfg); err != nil {
		fmt.Fprintf(stderr, "persist settings: %v\n", err)
		return exitFailure
	}

	tracker, err := detection.NewTracker(cfg.TrackedGUIDs, cfg.LogTimezone)
	if err != nil {
		fmt.Fprintf(stderr, "tracker: %v\n", err)
		return exitFailure
	}

	sessionMgr := session.NewManager(opts.InactivityTimeout)
	if err := restoreActiveRun(ctx, db, sessionMgr, tracker); err != nil {
		fmt.Fprintf(stderr, "restore active run: %v\n", err)
		return exitFailure
	}

	identity, _, err := logwatcher.ResolveIdentity(opts.LogFile)
	if err != nil {
		fmt.Fprintf(stderr, "resolve combat log identity: %v\n", err)
		return exitFailure
	}

	committed, err := loadCommittedOffset(ctx, db, opts.LogFile, identity)
	if err != nil {
		fmt.Fprintf(stderr, "load file offset: %v\n", err)
		return exitFailure
	}

	service := &captureService{
		cfg:     cfg,
		db:      db,
		tracker: tracker,
		session: sessionMgr,
		watcher: logwatcher.New(opts.LogFile, committed, identity),
	}

	up, err := newUploader(db, uploadCfg, cfg.InstallationID, opts.UploadTuning, stderr)
	if err != nil {
		writeConfigError(stderr, err)
		return exitConfig
	}
	if up != nil {
		fmt.Fprintf(stderr, "upload: enabled (%s)\n", up.Endpoint())
	} else {
		fmt.Fprintln(stderr, "upload: disabled (YEETCRAFT_API_BASE_URL not set); events stay in the local outbox")
	}

	if opts.Once {
		if err := service.pollOnce(ctx); err != nil {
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
			if closed := service.session.Close(); closed != nil {
				if err := service.persistRunClosure(ctx, closed, storage.RunStatusAbandoned); err != nil {
					fmt.Fprintf(stderr, "close run: %v\n", err)
					return exitFailure
				}
			}
			return exitOK
		case <-ticker.C:
			if err := service.pollOnce(ctx); err != nil {
				fmt.Fprintf(stderr, "capture poll: %v\n", err)
				return exitFailure
			}
			if abandoned := service.session.CheckInactivity(); abandoned != nil {
				if err := service.persistRunClosure(ctx, abandoned, storage.RunStatusAbandoned); err != nil {
					fmt.Fprintf(stderr, "abandon run: %v\n", err)
					return exitFailure
				}
			}
			if completed := service.session.TakeCompleted(); completed != nil {
				if err := service.persistRunClosure(ctx, completed, storage.RunStatusCompleted); err != nil {
					fmt.Fprintf(stderr, "complete run: %v\n", err)
					return exitFailure
				}
			}
		}
	}
}

func (s *captureService) pollOnce(ctx context.Context) error {
	result, err := s.watcher.Poll(ctx, func(event parser.Event) error {
		s.session.Observe(event, s.cfg.LogTimezone)
		return s.tracker.Observe(event)
	})
	if err != nil {
		return err
	}

	if err := s.persistPoll(ctx, result); err != nil {
		return err
	}
	s.watcher.AckCommitted(result.Committed)
	if err := s.persistSupersededRuns(ctx); err != nil {
		return err
	}
	if completed := s.session.TakeCompleted(); completed != nil {
		return s.persistRunClosure(ctx, completed, storage.RunStatusCompleted)
	}
	return nil
}

// persistSupersededRuns closes runs that a later CHALLENGE_MODE_START replaced
// before they completed. Without this they would stay active in the database.
func (s *captureService) persistSupersededRuns(ctx context.Context) error {
	for {
		abandoned := s.session.TakeAbandoned()
		if abandoned == nil {
			return nil
		}
		if err := s.persistRunClosure(ctx, abandoned, storage.RunStatusAbandoned); err != nil {
			return err
		}
	}
}

func (s *captureService) persistPoll(ctx context.Context, result logwatcher.PollResult) error {
	deaths := s.tracker.Deaths()
	newDeaths := deaths[s.persistedDeaths:]
	untracked := s.tracker.UntrackedDeaths()
	newUntracked := untracked[s.persistedUntracked:]

	if result.Summary.BytesConsumed == 0 && result.Summary.LinesComplete == 0 && len(newDeaths) == 0 && len(newUntracked) == 0 {
		return nil
	}

	parserStateJSON, err := parser.EncodeParserState(result.Committed.ParserState)
	if err != nil {
		return err
	}

	fileKey := s.watcher.Identity().StorageKey()
	fileState := storage.FileState{
		Path:            s.watcher.Path,
		FileIdentity:    fileKey,
		Generation:      result.Committed.Generation,
		ByteOffset:      result.Committed.ByteOffset,
		PartialLine:     result.Committed.PartialLine,
		ParserStateJSON: parserStateJSON,
		LineNumber:      result.Committed.LineNumber,
	}

	runsByID := make(map[string]storage.RunInput)
	var runs []storage.RunInput
	addRun := func(run storage.RunInput) {
		if run.ClientRunID == "" {
			return
		}
		if _, exists := runsByID[run.ClientRunID]; exists {
			return
		}
		runsByID[run.ClientRunID] = run
		runs = append(runs, run)
	}

	events := make([]storage.EventInput, 0, len(newDeaths))
	for _, death := range newDeaths {
		heldID := heldEventID(death, s.heldOccurrence(death), fileKey, result.Committed.Generation)
		eventInput, err := deathToEventInput(death, heldID)
		if err != nil {
			return err
		}
		runID, err := death.PersistClientRunID()
		if err != nil {
			// No run was active (or its start could not be resolved). The
			// death is still persisted, held under the local placeholder run,
			// so it shows up in review instead of wedging capture.
			runID = storage.UnboundRunID
			addRun(storage.UnboundRunInput())
		} else {
			addRun(runInputFromDeath(death, runID))
		}
		eventInput.ClientRunID = runID
		events = append(events, eventInput)
	}

	var untrackedCounts map[string]int
	for _, death := range newUntracked {
		runID, err := session.ClientRunID(session.RunIDParams{
			ChallengeModeStartInstant: death.Run.StartInstant,
			ChallengeMapID:            int(death.Run.MapID),
			KeystoneLevel:             int(death.Run.KeystoneLevel),
		})
		if err != nil {
			continue // the tracker only records untracked deaths in hashable runs
		}
		if untrackedCounts == nil {
			untrackedCounts = map[string]int{}
		}
		untrackedCounts[runID]++
		addRun(runInputFromContext(death.Run, runID))
	}

	if current := s.session.Current(); current != nil && current.ClientRunID != "" {
		addRun(storage.RunInput{
			ClientRunID:               current.ClientRunID,
			ChallengeModeStartInstant: current.ChallengeModeStartInstant,
			ChallengeMapID:            current.ChallengeMapID,
			KeystoneLevel:             current.KeystoneLevel,
			Status:                    storage.RunStatusActive,
			MetadataJSON:              runMetadataJSON(current.DungeonName),
			StartedAt:                 current.StartedAt,
		})
		s.lastPersistedRun = current.ClientRunID
	}

	if err := s.db.Commit(ctx, storage.CommitInput{
		Runs:            runs,
		Events:          events,
		File:            fileState,
		UntrackedDeaths: untrackedCounts,
	}); err != nil {
		return err
	}
	s.persistedDeaths = len(deaths)
	s.persistedUntracked = len(untracked)
	return nil
}

func runInputFromDeath(death detection.DeathCandidate, clientRunID string) storage.RunInput {
	return runInputFromContext(death.Run, clientRunID)
}

func runInputFromContext(run detection.RunContext, clientRunID string) storage.RunInput {
	startedAt, err := time.Parse("2006-01-02T15:04:05.000000000Z", run.StartInstant)
	if err != nil {
		startedAt = time.Now().UTC()
	}
	return storage.RunInput{
		ClientRunID:               clientRunID,
		ChallengeModeStartInstant: run.StartInstant,
		ChallengeMapID:            run.MapID,
		KeystoneLevel:             run.KeystoneLevel,
		Status:                    storage.RunStatusActive,
		MetadataJSON:              runMetadataJSON(run.DungeonName),
		StartedAt:                 startedAt,
	}
}

// runMetadataJSON stores the dungeon name from CHALLENGE_MODE_START as local
// display context. It is game data, not player data, and is never uploaded
// (the wire carries challengeMapId only).
func runMetadataJSON(dungeonName string) string {
	if dungeonName == "" {
		return "{}"
	}
	b, err := json.Marshal(map[string]string{"dungeonName": dungeonName})
	if err != nil {
		return "{}"
	}
	return string(b)
}

// heldEventID is the local ID for a death that cannot get a contract ID.
//
// It hashes what the log says, not where the line sits: the raw envelope
// timestamp (which carries the date), the victim, and an occurrence number
// for the same (timestamp, victim) pair within this process. Re-reading the
// same log from a copy, a restored file, or a fresh database therefore gives
// the same IDs, like the content-hashed contract IDs; distinct deaths cannot
// share a timestamp and victim. Only when the timestamp is missing does it
// fall back to the log position (file identity, generation, line), which is
// stable across restarts because files.line_number is persisted.
func heldEventID(death detection.DeathCandidate, occurrence int, fileKey string, generation int64) string {
	var basis string
	if death.Timestamp != "" {
		basis = fmt.Sprintf("held-v2\x00ts\x00%s\x00%s\x00%d", death.Timestamp, death.VictimGUID, occurrence)
	} else {
		basis = fmt.Sprintf("held-v2\x00pos\x00%s\x00%d\x00%d\x00%s", fileKey, generation, death.LineNumber, death.VictimGUID)
	}
	sum := sha256.Sum256([]byte(basis))
	return "local:held:" + hex.EncodeToString(sum[:])
}

// heldOccurrence numbers deaths that share a raw timestamp and victim.
func (s *captureService) heldOccurrence(death detection.DeathCandidate) int {
	if s.heldSeen == nil {
		s.heldSeen = map[string]int{}
	}
	key := death.Timestamp + "\x00" + death.VictimGUID
	n := s.heldSeen[key]
	s.heldSeen[key] = n + 1
	return n
}

func (s *captureService) persistRunClosure(ctx context.Context, snapshot *session.RunSnapshot, status string) error {
	if snapshot == nil || snapshot.ClientRunID == "" {
		return nil
	}
	endedAt := s.sessionNow(snapshot)
	return s.db.CloseRun(ctx, storage.RunInput{
		ClientRunID:               snapshot.ClientRunID,
		ChallengeModeStartInstant: snapshot.ChallengeModeStartInstant,
		ChallengeMapID:            snapshot.ChallengeMapID,
		KeystoneLevel:             snapshot.KeystoneLevel,
		StartedAt:                 snapshot.StartedAt,
	}, status, endedAt)
}

func (s *captureService) sessionNow(snapshot *session.RunSnapshot) time.Time {
	if snapshot.EndedAt != nil {
		return *snapshot.EndedAt
	}
	return time.Now().UTC()
}

// deathToEventInput maps a candidate to storage. heldID is used when the
// candidate cannot get contract IDs.
func deathToEventInput(death detection.DeathCandidate, heldID string) (storage.EventInput, error) {
	holdReason := string(death.HoldReason)
	if death.DeathInstantHold != "" {
		if holdReason != "" {
			holdReason += ";"
		}
		holdReason += string(death.DeathInstantHold)
	}

	clientEventID := heldID
	reviewStatus := storage.ReviewStatusHeld
	if death.CanComputeIDs() {
		id, err := death.ClientEventID()
		if err != nil {
			return storage.EventInput{}, err
		}
		clientEventID = id
		reviewStatus = storage.ReviewStatusPending
	}

	causes := make([]storage.CauseInput, 0, len(death.Causes))
	for _, candidate := range death.Causes {
		causes = append(causes, storage.CauseInput{
			Rank:              candidate.Rank,
			SourceType:        string(candidate.Cause.SourceType),
			SpellID:           candidate.Cause.SpellID,
			CreatureID:        candidate.Cause.CreatureID,
			HasCreatureID:     candidate.Cause.HasCreatureID,
			EnvironmentalType: candidate.Cause.EnvironmentalType,
			Amount:            candidate.Cause.Amount,
			Overkill:          candidate.Cause.Overkill,
			PlayerOrigin:      candidate.Cause.PlayerOrigin,
			Confidence:        string(candidate.Confidence),
		})
	}

	return storage.EventInput{
		ClientEventID: clientEventID,
		CharacterGUID: death.VictimGUID,
		DeathInstant:  death.DeathInstant,
		Ordinal:       death.Ordinal,
		HoldReason:    holdReason,
		ReviewStatus:  reviewStatus,
		Confidence:    string(confidenceForDeath(death)),
		PayloadJSON:   eventPayloadJSON(death),
		EncounterID:   death.Encounter.EncounterID,
		HasEncounter:  death.Encounter.Active && death.Encounter.EncounterID > 0,
		Causes:        causes,
	}, nil
}

// eventPayloadJSON keeps the raw envelope timestamp as local review context,
// so a held death without a resolvable instant still shows when it happened.
// It is not a log line and is never uploaded.
func eventPayloadJSON(death detection.DeathCandidate) string {
	if death.Timestamp == "" {
		return "{}"
	}
	b, err := json.Marshal(map[string]string{"logTimestamp": death.Timestamp})
	if err != nil {
		return "{}"
	}
	return string(b)
}

func confidenceForDeath(death detection.DeathCandidate) detection.Confidence {
	if len(death.Causes) == 0 {
		return detection.ConfidenceLow
	}
	return death.Causes[0].Confidence
}

func persistSettings(ctx context.Context, db *storage.DB, cfg config.Config) error {
	if cfg.InstallationID != "" {
		if err := db.SetSetting(ctx, storage.SettingInstallationID, cfg.InstallationID); err != nil {
			return err
		}
	}
	if cfg.LogTimezone != nil {
		if err := db.SetSetting(ctx, storage.SettingWoWLogTimezone, cfg.LogTimezone.String()); err != nil {
			return err
		}
	}
	return nil
}

func restoreActiveRun(ctx context.Context, db *storage.DB, sessionMgr *session.Manager, tracker *detection.Tracker) error {
	active, err := db.GetActiveRun(ctx)
	if err != nil {
		return err
	}
	if active == nil {
		return nil
	}
	sessionMgr.RestoreActiveRun(
		active.ClientRunID,
		active.ChallengeModeStartInstant,
		active.ChallengeMapID,
		active.KeystoneLevel,
		active.StartedAt,
	)
	tracker.RestoreRun(detection.RunContext{
		Active:        true,
		MapID:         active.ChallengeMapID,
		KeystoneLevel: active.KeystoneLevel,
		StartInstant:  active.ChallengeModeStartInstant,
	})
	return nil
}

func loadCommittedOffset(ctx context.Context, db *storage.DB, path string, identity logwatcher.Identity) (logwatcher.CommittedOffset, error) {
	state, err := db.GetFileState(ctx, path, identity.StorageKey())
	if err != nil {
		return logwatcher.CommittedOffset{}, err
	}
	if state == nil {
		return logwatcher.ResetOffset(0), nil
	}

	parserState, err := parser.DecodeParserState(state.ParserStateJSON)
	if err != nil {
		return logwatcher.CommittedOffset{}, err
	}
	return logwatcher.CommittedOffset{
		Generation:  state.Generation,
		ByteOffset:  state.ByteOffset,
		PartialLine: state.PartialLine,
		LineNumber:  state.LineNumber,
		ParserState: parserState,
	}, nil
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

func parsePollInterval(raw string) (time.Duration, error) {
	if raw == "" {
		return defaultPollInterval, nil
	}
	if strings.HasSuffix(raw, "ms") || strings.HasSuffix(raw, "s") || strings.HasSuffix(raw, "m") {
		return time.ParseDuration(raw)
	}
	ms, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid poll interval %q", raw)
	}
	return time.Duration(ms) * time.Millisecond, nil
}
