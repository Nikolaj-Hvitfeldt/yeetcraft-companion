package uploader

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"unicode/utf8"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/session"
)

// Request-side stable codes (CONTRACT.md "Request-side semantic validation
// codes" plus the envelope codes the server would answer with).
const (
	CodeSchemaValidationFailed = "schema_validation_failed"
	CodeSchemaVersionMismatch  = "schema_version_mismatch"
	CodeInvalidBatchID         = "invalid_batch_id"
	CodeEmptyEvents            = "empty_events"
	CodeBatchSizeExceeded      = "batch_size_exceeded"
	CodePayloadTooLarge        = "payload_too_large"
	CodeInvalidJSON            = "invalid_json"
	CodeTrailingJSON           = "trailing_json_not_allowed"
	CodeInvalidClientRunID     = "invalid_client_run_id"
	CodeInvalidClientEventID   = "invalid_client_event_id"
	CodeInvalidInstant         = "invalid_instant"
	CodeDeathBeforeRunStart    = "death_before_run_start"
	CodeInvalidCharacterGUID   = "invalid_character_guid"
	CodeInvalidOrdinal         = "invalid_ordinal"
	CodeCategoryNotAllowed     = "category_not_allowed"
	CodeRunContextIncomplete   = "run_context_incomplete"
	CodeInvalidEncounter       = "invalid_encounter"
	CodeTooManyCauses          = "too_many_causes"
	CodeCauseRankNonContiguous = "cause_rank_non_contiguous"
	CodeCauseRankDuplicate     = "cause_rank_duplicate"
	CodeCauseFieldMissing      = "cause_field_missing"
	CodeCauseForbiddenField    = "cause_forbidden_field"
	// CodeDuplicateEventInBatch is local: the contract makes a repeated
	// clientEventId with a different fingerprint a 409; the builder never
	// puts one event in a batch twice.
	CodeDuplicateEventInBatch = "local_duplicate_event_in_batch"
)

var (
	uuidPattern     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	sourceTypes     = map[string]bool{"spell": true, "range": true, "melee": true, "environmental": true}
	confidenceTypes = map[string]bool{"high": true, "medium": true, "low": true}
)

// ValidationError reports a request that the server would reject, with the
// contract's stable code. Index is the event index, or -1 for the envelope.
type ValidationError struct {
	Code   string
	Index  int
	Detail string
}

func (e *ValidationError) Error() string {
	if e.Index < 0 {
		return fmt.Sprintf("%s: %s", e.Code, e.Detail)
	}
	return fmt.Sprintf("event %d: %s: %s", e.Index, e.Code, e.Detail)
}

// ValidationCode returns the stable code of a *ValidationError, or "".
func ValidationCode(err error) string {
	var v *ValidationError
	if errors.As(err, &v) {
		return v.Code
	}
	return ""
}

func envelopeError(code, detail string) error {
	return &ValidationError{Code: code, Index: -1, Detail: detail}
}

// ValidateRequest applies the structural and semantic checks the contract
// says the companion must enforce before upload.
func ValidateRequest(req BatchRequest) error {
	if req.SchemaVersion != SchemaVersion {
		return envelopeError(CodeSchemaVersionMismatch, fmt.Sprintf("schemaVersion %d", req.SchemaVersion))
	}
	if !uuidPattern.MatchString(req.BatchID) {
		return envelopeError(CodeInvalidBatchID, "batchId is not a lowercase UUID")
	}
	if req.InstallationID != "" && !uuidPattern.MatchString(req.InstallationID) {
		return envelopeError(CodeSchemaValidationFailed, "installationId is not a lowercase UUID")
	}
	if len(req.Events) == 0 {
		return envelopeError(CodeEmptyEvents, "events is empty")
	}
	if len(req.Events) > MaxEventsPerBatch {
		return envelopeError(CodeBatchSizeExceeded, fmt.Sprintf("%d events", len(req.Events)))
	}
	seen := make(map[string]bool, len(req.Events))
	for i, ev := range req.Events {
		if err := ValidateEvent(ev); err != nil {
			var v *ValidationError
			if errors.As(err, &v) {
				v.Index = i
			}
			return err
		}
		if seen[ev.ClientEventID] {
			return &ValidationError{Code: CodeDuplicateEventInBatch, Index: i, Detail: "clientEventId repeated in batch"}
		}
		seen[ev.ClientEventID] = true
	}
	return nil
}

// ValidateEvent checks one death event, including ID hash recomputation.
func ValidateEvent(ev DeathEvent) error {
	fail := func(code, detail string) error {
		return &ValidationError{Code: code, Index: 0, Detail: detail}
	}
	run := ev.Run
	if run.ChallengeMapID < 1 || run.ChallengeMapID > maxIDValue {
		return fail(CodeRunContextIncomplete, "challengeMapId out of range")
	}
	if run.KeystoneLevel < 0 || run.KeystoneLevel > maxKeystoneLevel {
		return fail(CodeRunContextIncomplete, "keystoneLevel out of range")
	}
	if run.SeasonID != "" && !uuidPattern.MatchString(run.SeasonID) {
		return fail(CodeSchemaValidationFailed, "seasonId is not a lowercase UUID")
	}
	if !session.IsCanonicalInstant(run.ChallengeModeStartInstant) || !session.IsCanonicalInstant(ev.DeathInstant) {
		return fail(CodeInvalidInstant, "instant is not canonical RFC 3339 UTC with nanoseconds")
	}
	if !session.IsPlayerGUID(ev.CharacterGUID) {
		return fail(CodeInvalidCharacterGUID, "characterGuid is not a player GUID")
	}
	if ev.Ordinal < 0 {
		return fail(CodeInvalidOrdinal, "ordinal is negative")
	}
	if ev.Category != "" && ev.Category != "death" {
		return fail(CodeCategoryNotAllowed, "category must be omitted or death")
	}
	if !session.IsDigest(run.ClientRunID) {
		return fail(CodeInvalidClientRunID, "clientRunId is not a sha256 digest")
	}
	runID, err := session.ClientRunID(session.RunIDParams{
		ChallengeModeStartInstant: run.ChallengeModeStartInstant,
		ChallengeMapID:            int(run.ChallengeMapID),
		KeystoneLevel:             int(run.KeystoneLevel),
	})
	if err != nil {
		return fail(CodeInvalidInstant, "run start instant does not round-trip")
	}
	if runID != run.ClientRunID {
		return fail(CodeInvalidClientRunID, "clientRunId hash mismatch")
	}
	if !session.IsDigest(ev.ClientEventID) {
		return fail(CodeInvalidClientEventID, "clientEventId is not a sha256 digest")
	}
	eventID, err := session.ClientEventID(session.EventIDParams{
		ClientRunID:   run.ClientRunID,
		CharacterGUID: ev.CharacterGUID,
		DeathInstant:  ev.DeathInstant,
		Ordinal:       ev.Ordinal,
	})
	if err != nil {
		return fail(CodeInvalidInstant, "death instant does not round-trip")
	}
	if eventID != ev.ClientEventID {
		return fail(CodeInvalidClientEventID, "clientEventId hash mismatch")
	}
	// Canonical instants are fixed width, so string order is time order.
	if ev.DeathInstant < run.ChallengeModeStartInstant {
		return fail(CodeDeathBeforeRunStart, "deathInstant precedes challengeModeStartInstant")
	}
	if ev.Encounter != nil && (ev.Encounter.EncounterID < 1 || ev.Encounter.EncounterID > maxIDValue) {
		return fail(CodeInvalidEncounter, "encounterId out of range")
	}
	return validateCauses(ev.Causes, fail)
}

func validateCauses(causes []Cause, fail func(code, detail string) error) error {
	if len(causes) > maxCauses {
		return fail(CodeTooManyCauses, fmt.Sprintf("%d causes", len(causes)))
	}
	ranks := make([]int, 0, len(causes))
	seen := map[int]bool{}
	for _, c := range causes {
		if seen[c.Rank] {
			return fail(CodeCauseRankDuplicate, fmt.Sprintf("rank %d repeated", c.Rank))
		}
		seen[c.Rank] = true
		ranks = append(ranks, c.Rank)
		if !sourceTypes[c.SourceType] {
			return fail(CodeSchemaValidationFailed, "unknown cause sourceType")
		}
		if !confidenceTypes[c.Confidence] {
			return fail(CodeSchemaValidationFailed, "unknown cause confidence")
		}
		if (c.SourceType == "spell" || c.SourceType == "range") && c.SpellID == 0 {
			return fail(CodeCauseFieldMissing, "spellId required for spell and range causes")
		}
		if c.SourceType == "environmental" && c.EnvironmentalType == "" {
			return fail(CodeCauseFieldMissing, "environmentalType required for environmental causes")
		}
		// Check UTF-8 first: json.Marshal turns each invalid byte into a
		// 3-byte U+FFFD, so a raw value under the limit could exceed it on
		// the wire (and would silently change below it).
		if !utf8.ValidString(c.EnvironmentalType) {
			return fail(CodeSchemaValidationFailed, "environmentalType is not valid UTF-8")
		}
		if len(c.EnvironmentalType) > maxEnvTypeBytes {
			return fail(CodeSchemaValidationFailed, "environmentalType too long")
		}
		if c.SpellID < 0 || c.SpellID > maxIDValue || c.CreatureID < 0 || c.CreatureID > maxIDValue {
			return fail(CodeSchemaValidationFailed, "cause id out of range")
		}
		if c.Amount < 0 || c.Amount > maxAmount || c.Overkill < 0 || c.Overkill > maxAmount {
			return fail(CodeSchemaValidationFailed, "cause amount out of range")
		}
	}
	sort.Ints(ranks)
	for i, r := range ranks {
		if r != i+1 {
			return fail(CodeCauseRankNonContiguous, "cause ranks are not 1..N")
		}
	}
	return nil
}

var (
	envelopeKeys  = keySet("schemaVersion", "batchId", "installationId", "events")
	eventKeys     = keySet("clientEventId", "characterGuid", "deathInstant", "ordinal", "category", "run", "encounter", "causes")
	runKeys       = keySet("clientRunId", "challengeModeStartInstant", "challengeMapId", "keystoneLevel", "seasonId")
	encounterKeys = keySet("encounterId")
	causeKeys     = keySet("rank", "sourceType", "spellId", "creatureId", "environmentalType", "amount", "overkill", "confidence")
)

func keySet(keys ...string) map[string]bool {
	out := make(map[string]bool, len(keys))
	for _, k := range keys {
		out[k] = true
	}
	return out
}

// DecodeRequest strictly decodes and validates a request body the way the
// contract describes server-side envelope checks: one JSON document, no
// unknown properties, then ValidateRequest. The uploader uses it to self-check
// every body before persisting it; tests use it in the mock server.
func DecodeRequest(body []byte) (BatchRequest, error) {
	var req BatchRequest
	if len(body) > MaxBodyBytes {
		return req, envelopeError(CodePayloadTooLarge, "body exceeds 1 MiB")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var raw any
	if err := dec.Decode(&raw); err != nil {
		return req, envelopeError(CodeInvalidJSON, "body is not JSON")
	}
	if _, err := dec.Token(); err != io.EOF {
		return req, envelopeError(CodeTrailingJSON, "bytes after the first JSON value")
	}
	if err := checkKeys(raw); err != nil {
		return req, err
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return req, envelopeError(CodeSchemaValidationFailed, "field has the wrong JSON type")
	}
	if err := checkRequired(raw); err != nil {
		return req, err
	}
	return req, ValidateRequest(req)
}

func checkKeys(raw any) error {
	env, ok := raw.(map[string]any)
	if !ok {
		return envelopeError(CodeSchemaValidationFailed, "body is not an object")
	}
	if err := onlyKeys(env, envelopeKeys, CodeSchemaValidationFailed, -1); err != nil {
		return err
	}
	events, _ := env["events"].([]any)
	for i, item := range events {
		ev, ok := item.(map[string]any)
		if !ok {
			return &ValidationError{Code: CodeSchemaValidationFailed, Index: i, Detail: "event is not an object"}
		}
		if err := onlyKeys(ev, eventKeys, CodeSchemaValidationFailed, i); err != nil {
			return err
		}
		if run, ok := ev["run"].(map[string]any); ok {
			if err := onlyKeys(run, runKeys, CodeSchemaValidationFailed, i); err != nil {
				return err
			}
		}
		if enc, ok := ev["encounter"].(map[string]any); ok {
			if err := onlyKeys(enc, encounterKeys, CodeSchemaValidationFailed, i); err != nil {
				return err
			}
		}
		causes, _ := ev["causes"].([]any)
		for _, c := range causes {
			cause, ok := c.(map[string]any)
			if !ok {
				return &ValidationError{Code: CodeSchemaValidationFailed, Index: i, Detail: "cause is not an object"}
			}
			if err := onlyKeys(cause, causeKeys, CodeCauseForbiddenField, i); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkRequired(raw any) error {
	env := raw.(map[string]any)
	for _, k := range []string{"schemaVersion", "batchId", "events"} {
		if _, ok := env[k]; !ok {
			return envelopeError(CodeSchemaValidationFailed, "missing "+k)
		}
	}
	events, _ := env["events"].([]any)
	for i, item := range events {
		ev := item.(map[string]any)
		for _, k := range []string{"clientEventId", "characterGuid", "deathInstant", "ordinal", "run", "encounter"} {
			if _, ok := ev[k]; !ok {
				return &ValidationError{Code: CodeSchemaValidationFailed, Index: i, Detail: "missing " + k}
			}
		}
		run, ok := ev["run"].(map[string]any)
		if !ok {
			return &ValidationError{Code: CodeRunContextIncomplete, Index: i, Detail: "run is not an object"}
		}
		for _, k := range []string{"clientRunId", "challengeModeStartInstant", "challengeMapId", "keystoneLevel"} {
			if _, ok := run[k]; !ok {
				return &ValidationError{Code: CodeRunContextIncomplete, Index: i, Detail: "run missing " + k}
			}
		}
	}
	return nil
}

func onlyKeys(obj map[string]any, allowed map[string]bool, code string, index int) error {
	for k := range obj {
		if !allowed[k] {
			return &ValidationError{Code: code, Index: index, Detail: "unknown property " + k}
		}
	}
	return nil
}
