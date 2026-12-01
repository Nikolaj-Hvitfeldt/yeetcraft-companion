package uploader

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
)

// NewBatchID returns a random lowercase RFC 4122 version 4 UUID.
func NewBatchID(r io.Reader) (string, error) {
	var b [16]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return "", fmt.Errorf("generate batch id: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// EventFromCandidate converts a stored outbox candidate into its wire form.
// Player-origin causes never carry a creature ID (contract privacy rules).
func EventFromCandidate(c storage.UploadCandidate) DeathEvent {
	ev := DeathEvent{
		ClientEventID: c.ClientEventID,
		CharacterGUID: c.CharacterGUID,
		DeathInstant:  c.DeathInstant,
		Ordinal:       c.Ordinal,
		Run: Run{
			ClientRunID:               c.Run.ClientRunID,
			ChallengeModeStartInstant: c.Run.ChallengeModeStartInstant,
			ChallengeMapID:            c.Run.ChallengeMapID,
			KeystoneLevel:             c.Run.KeystoneLevel,
		},
	}
	if c.HasEncounter {
		ev.Encounter = &Encounter{EncounterID: c.EncounterID}
	}
	for _, cause := range c.Causes {
		wire := Cause{
			Rank:              cause.Rank,
			SourceType:        cause.SourceType,
			SpellID:           cause.SpellID,
			EnvironmentalType: cause.EnvironmentalType,
			Amount:            cause.Amount,
			Overkill:          cause.Overkill,
			Confidence:        cause.Confidence,
		}
		if cause.HasCreatureID && !cause.PlayerOrigin {
			wire.CreatureID = cause.CreatureID
		}
		ev.Causes = append(ev.Causes, wire)
	}
	return ev
}

// batchBuilder returns a storage.BatchBuilder that validates every candidate
// locally, holds the ones that must not be sent, and marshals the rest.
func batchBuilder(random io.Reader, installationID string) storage.BatchBuilder {
	return batchBuilderWithCheck(random, installationID, func(body []byte) error {
		_, err := DecodeRequest(body)
		return err
	})
}

// batchBuilderWithCheck is batchBuilder with the body self-check injectable,
// so tests can exercise a self-check failure that local validation missed.
func batchBuilderWithCheck(random io.Reader, installationID string, selfCheck func([]byte) error) storage.BatchBuilder {
	return func(candidates []storage.UploadCandidate) (storage.BuiltBatch, error) {
		var built storage.BuiltBatch
		var events []DeathEvent
		var eventIDs []int64
		for _, c := range candidates {
			if !c.EncounterKnown {
				built.Holds = append(built.Holds, storage.LocalHold{
					EventID: c.EventID,
					State:   storage.UploadStateNeedsReview,
					Code:    storage.LocalCodeEncounterUnknown,
					Message: "encounter context was not captured; rescan the combat log to upload",
				})
				continue
			}
			ev := EventFromCandidate(c)
			if err := ValidateEvent(ev); err != nil {
				code := ValidationCode(err)
				if code == "" {
					code = CodeSchemaValidationFailed
				}
				built.Holds = append(built.Holds, storage.LocalHold{
					EventID: c.EventID,
					State:   storage.UploadStateFailed,
					Code:    "local_" + code,
					Message: "failed local contract validation before upload",
				})
				continue
			}
			events = append(events, ev)
			eventIDs = append(eventIDs, c.EventID)
		}
		if len(events) == 0 {
			return built, nil
		}

		batchID, err := NewBatchID(random)
		if err != nil {
			return built, err
		}
		if !uuidPattern.MatchString(installationID) {
			installationID = ""
		}
		for {
			req := BatchRequest{
				SchemaVersion:  SchemaVersion,
				BatchID:        batchID,
				InstallationID: installationID,
				Events:         events,
			}
			body, err := json.Marshal(req)
			if err != nil {
				return built, fmt.Errorf("marshal batch: %w", err)
			}
			if len(body) > MaxBodyBytes {
				if len(events) > 1 {
					// Leave the tail pending for the next batch.
					events = events[:len(events)/2]
					eventIDs = eventIDs[:len(events)]
					continue
				}
				built.Holds = append(built.Holds, storage.LocalHold{
					EventID: eventIDs[0],
					State:   storage.UploadStateFailed,
					Code:    "local_" + CodePayloadTooLarge,
					Message: "single event exceeds the 1 MiB request limit",
				})
				return built, nil
			}
			// Self-check with the same strict decoder the mock server uses.
			if err := selfCheck(body); err != nil {
				var v *ValidationError
				if !errors.As(err, &v) || v.Index < 0 || v.Index >= len(events) {
					// Not attributable to one event: fail the claim (it is
					// recorded as local_build_failed for status).
					return built, fmt.Errorf("built batch fails contract validation: %w", err)
				}
				// Local validation missed something about this event. Hold it,
				// so one bad event cannot block every later upload, and build
				// the batch again from the rest.
				built.Holds = append(built.Holds, storage.LocalHold{
					EventID:         eventIDs[v.Index],
					State:           storage.UploadStateFailed,
					Code:            "local_" + strings.TrimPrefix(v.Code, "local_"),
					Message:         "built request failed the contract self-check before upload",
					RecordLastError: true,
				})
				events = append(events[:v.Index:v.Index], events[v.Index+1:]...)
				eventIDs = append(eventIDs[:v.Index:v.Index], eventIDs[v.Index+1:]...)
				if len(events) == 0 {
					return built, nil
				}
				continue
			}
			built.BatchID = batchID
			built.Body = body
			built.EventIDs = eventIDs
			return built, nil
		}
	}
}
