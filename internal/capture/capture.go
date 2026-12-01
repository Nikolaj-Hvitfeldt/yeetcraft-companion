// Package capture runs headless combat-log capture: it tails a combat log,
// feeds the session and detection state machines, and commits runs, deaths,
// and the file offset to SQLite in one transaction per poll. The CLI and the
// desktop app share it; it has no UI or process concerns.
package capture

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/config"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/detection"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/logwatcher"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/parser"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/session"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
)

// FollowCheckInterval throttles the Logs-folder listing that looks for a newer
// combat-log file while the current one is idle (continuous capture).
const FollowCheckInterval = 2 * time.Second

// Engine is one capture pipeline over one database. It is not safe for
// concurrent use; one goroutine polls it.
type Engine struct {
	cfg              config.Config
	db               *storage.DB
	tracker          *detection.Tracker
	session          *session.Manager
	watcher          *logwatcher.Watcher
	lastPersistedRun string
	heldSeen         map[string]int
	// followEvery is the minimum time between checks for a newer combat log;
	// zero checks on every idle poll (--once).
	followEvery     time.Duration
	lastFollowCheck time.Time
}

// NewEngine assembles an engine from prepared parts. Most callers use Prepare.
func NewEngine(db *storage.DB, cfg config.Config, tracker *detection.Tracker, sessionMgr *session.Manager, followEvery time.Duration) *Engine {
	return &Engine{cfg: cfg, db: db, tracker: tracker, session: sessionMgr, followEvery: followEvery}
}

// Prepare persists the capture settings, builds the tracker, and restores an
// active run from the database. Call Open before polling.
func Prepare(ctx context.Context, db *storage.DB, cfg config.Config, inactivityTimeout, followEvery time.Duration) (*Engine, error) {
	if err := persistSettings(ctx, db, cfg); err != nil {
		return nil, fmt.Errorf("persist settings: %w", err)
	}
	tracker, err := detection.NewTracker(cfg.TrackedGUIDs, cfg.LogTimezone)
	if err != nil {
		return nil, fmt.Errorf("tracker: %w", err)
	}
	sessionMgr := session.NewManager(inactivityTimeout)
	if err := restoreActiveRun(ctx, db, sessionMgr, tracker); err != nil {
		return nil, fmt.Errorf("restore active run: %w", err)
	}
	return NewEngine(db, cfg, tracker, sessionMgr, followEvery), nil
}

// LogPath is the combat log currently followed ("" before Open).
func (s *Engine) LogPath() string {
	if s.watcher == nil {
		return ""
	}
	return s.watcher.Path
}

// ShutdownRequested reports whether err is only the cancellation of ctx by
// shutdown. Every write is a single transaction, so nothing is half-done.
func ShutdownRequested(ctx context.Context, err error) bool {
	return ctx.Err() != nil && errors.Is(err, context.Canceled)
}

// Tick runs one continuous-mode iteration: poll, then close runs the session
// ended by inactivity or by the log.
func (s *Engine) Tick(ctx context.Context) error {
	if err := s.PollOnce(ctx); err != nil {
		return fmt.Errorf("capture poll: %w", err)
	}
	if abandoned := s.session.CheckInactivity(); abandoned != nil {
		s.tracker.EndRun()
		if err := s.persistRunClosure(ctx, abandoned, storage.RunStatusAbandoned); err != nil {
			return fmt.Errorf("abandon run: %w", err)
		}
	}
	if completed := s.session.TakeCompleted(); completed != nil {
		if err := s.persistRunClosure(ctx, completed, storage.RunStatusCompleted); err != nil {
			return fmt.Errorf("complete run: %w", err)
		}
	}
	return nil
}

// observe feeds one event to both state machines. session.Manager owns the
// run lifecycle; the tracker follows it, so a run the session closed (by a
// failed END, inactivity, or a superseding START) can never keep binding
// deaths in the tracker.
func (s *Engine) observe(event parser.Event) error {
	s.session.Observe(event, s.cfg.LogTimezone)
	if !s.session.HasRun() {
		s.tracker.EndRun()
	}
	return s.tracker.Observe(event)
}

func (s *Engine) PollOnce(ctx context.Context) error {
	for {
		result, err := s.watcher.Poll(ctx, s.observe)
		if err != nil {
			// The followed log was deleted (for example the Logs folder was
			// cleaned up). Move on to a newer log instead of stopping.
			if errors.Is(err, fs.ErrNotExist) {
				if switched, followErr := s.switchToNewerLog(ctx); followErr == nil && switched {
					continue
				}
			}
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
			if err := s.persistRunClosure(ctx, completed, storage.RunStatusCompleted); err != nil {
				return err
			}
		}

		// Poll reads to the end of the file as it was when polled. In
		// continuous mode a file is also left only after an idle poll, so
		// bytes WoW was still flushing to the old log are not missed. --once
		// follows straight away; each switch is to a strictly newer file, so
		// the loop ends.
		if s.followEvery > 0 && (result.Summary.BytesConsumed > 0 || result.Truncated || result.Replaced) {
			return nil
		}
		switched, err := s.followNewerLog(ctx)
		if err != nil || !switched {
			return err
		}
	}
}

// Open points capture at path, resuming from its committed offset and
// restoring the persisted head fingerprint so a rewrite while the companion
// was stopped is detected.
func (s *Engine) Open(ctx context.Context, path string) error {
	identity, _, err := logwatcher.ResolveIdentity(path)
	if err != nil {
		return fmt.Errorf("resolve combat log identity: %w", err)
	}
	committed, storedHead, err := loadCommittedOffset(ctx, s.db, path, identity)
	if err != nil {
		return fmt.Errorf("load file offset: %w", err)
	}
	watcher := logwatcher.New(path, committed, identity.WithPersistedHead(storedHead))
	watcher.OnReset = s.tracker.ResetFileState
	s.watcher = watcher
	return nil
}

// followNewerLog switches to a newer WoWCombatLog*.txt in the same folder.
// Retail starts a new file each time logging is turned on (assumption, see
// logwatcher.IsCombatLogName), so without this capture would keep polling a
// file WoW no longer writes. The active run carries over: a /combatlog toggle
// mid-key does not end the key.
func (s *Engine) followNewerLog(ctx context.Context) (bool, error) {
	now := time.Now()
	if s.followEvery > 0 && now.Sub(s.lastFollowCheck) < s.followEvery {
		return false, nil
	}
	s.lastFollowCheck = now
	return s.switchToNewerLog(ctx)
}

// switchToNewerLog switches to a newer combat log now, without throttling.
func (s *Engine) switchToNewerLog(ctx context.Context) (bool, error) {
	next, ok, err := logwatcher.NewerCombatLog(s.watcher.Path)
	if err != nil || !ok {
		return false, err
	}
	if err := s.Open(ctx, next); err != nil {
		return false, err
	}
	// Line numbers restart in the new file.
	s.tracker.ResetFileState()
	return true, nil
}

// persistSupersededRuns closes runs that a later CHALLENGE_MODE_START replaced
// before they completed. Without this they would stay active in the database.
func (s *Engine) persistSupersededRuns(ctx context.Context) error {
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

func (s *Engine) persistPoll(ctx context.Context, result logwatcher.PollResult) error {
	// The tracker holds only candidates not yet persisted; they are released
	// after the commit so a long-running process does not keep them.
	newDeaths := s.tracker.Deaths()
	newUntracked := s.tracker.UntrackedDeaths()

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
		HeadFingerprint: s.watcher.Identity().PersistedHead(),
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
	s.tracker.ReleaseDeaths(len(newDeaths))
	s.tracker.ReleaseUntrackedDeaths(len(newUntracked))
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
func (s *Engine) heldOccurrence(death detection.DeathCandidate) int {
	if s.heldSeen == nil {
		s.heldSeen = map[string]int{}
	}
	key := death.Timestamp + "\x00" + death.VictimGUID
	n := s.heldSeen[key]
	s.heldSeen[key] = n + 1
	return n
}

func (s *Engine) persistRunClosure(ctx context.Context, snapshot *session.RunSnapshot, status string) error {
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

func (s *Engine) sessionNow(snapshot *session.RunSnapshot) time.Time {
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

// loadCommittedOffset returns the committed offset for path and the head
// fingerprint stored with it (empty when none was persisted).
func loadCommittedOffset(ctx context.Context, db *storage.DB, path string, identity logwatcher.Identity) (logwatcher.CommittedOffset, string, error) {
	state, err := db.GetFileState(ctx, path, identity.StorageKey())
	if err != nil {
		return logwatcher.CommittedOffset{}, "", err
	}
	if state == nil {
		return logwatcher.ResetOffset(0), "", nil
	}

	parserState, err := parser.DecodeParserState(state.ParserStateJSON)
	if err != nil {
		return logwatcher.CommittedOffset{}, "", err
	}
	return logwatcher.CommittedOffset{
		Generation:  state.Generation,
		ByteOffset:  state.ByteOffset,
		PartialLine: state.PartialLine,
		LineNumber:  state.LineNumber,
		ParserState: parserState,
	}, state.HeadFingerprint, nil
}
