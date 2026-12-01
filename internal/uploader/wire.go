package uploader

// Go mirrors of the companion v1 wire shapes. The canonical definitions are
// Yeetcraft contracts/companion/v1/schema/*.json; these structs are derived
// from them and are tested against the canonical schema and examples. They are
// not an alternative source of truth.

// SchemaVersion is the only request/response schema version this client speaks.
const SchemaVersion = 1

// EndpointPath is the v1 ingest route, appended to the configured base URL.
const EndpointPath = "/api/companion/v1/deaths/batch"

// Contract limits (CONTRACT.md "Limits").
const (
	MaxEventsPerBatch = 500
	MaxBodyBytes      = 1 << 20
	maxCauses         = 3
	maxIDValue        = 999999
	maxAmount         = 9999999999
	maxKeystoneLevel  = 99
	maxEnvTypeBytes   = 64
)

// BatchRequest is the POST body.
type BatchRequest struct {
	SchemaVersion  int          `json:"schemaVersion"`
	BatchID        string       `json:"batchId"`
	InstallationID string       `json:"installationId,omitempty"`
	Events         []DeathEvent `json:"events"`
}

// DeathEvent is one tracked-player death. The builder never sets Category: the
// server assigns the default "death" and the website owns reclassification.
// The field exists so decoded contract examples round-trip.
type DeathEvent struct {
	ClientEventID string     `json:"clientEventId"`
	CharacterGUID string     `json:"characterGuid"`
	Category      string     `json:"category,omitempty"`
	DeathInstant  string     `json:"deathInstant"`
	Ordinal       int        `json:"ordinal"`
	Run           Run        `json:"run"`
	Encounter     *Encounter `json:"encounter"`
	Causes        []Cause    `json:"causes,omitempty"`
}

// Run is the Mythic+ context used for ID hashing and server resolution.
type Run struct {
	ClientRunID               string `json:"clientRunId"`
	ChallengeModeStartInstant string `json:"challengeModeStartInstant"`
	ChallengeMapID            int64  `json:"challengeMapId"`
	KeystoneLevel             int64  `json:"keystoneLevel"`
	SeasonID                  string `json:"seasonId,omitempty"`
}

// Encounter is the boss context; nil (JSON null) for trash deaths.
type Encounter struct {
	EncounterID int64 `json:"encounterId"`
}

// Cause is privacy-safe ranked cause evidence.
type Cause struct {
	Rank              int    `json:"rank"`
	SourceType        string `json:"sourceType"`
	SpellID           int64  `json:"spellId,omitempty"`
	CreatureID        int64  `json:"creatureId,omitempty"`
	EnvironmentalType string `json:"environmentalType,omitempty"`
	Amount            int64  `json:"amount"`
	Overkill          int64  `json:"overkill"`
	Confidence        string `json:"confidence"`
}

// BatchResponse is the HTTP 200 body.
type BatchResponse struct {
	SchemaVersion int           `json:"schemaVersion"`
	BatchID       string        `json:"batchId"`
	Results       []EventResult `json:"results"`
}

// EventResult is one ordered per-event acknowledgement.
type EventResult struct {
	ClientEventID string `json:"clientEventId"`
	Outcome       string `json:"outcome"`
	Code          string `json:"code"`
	ServerEventID string `json:"serverEventId,omitempty"`
}

// ErrorResponse is the non-200 error envelope.
type ErrorResponse struct {
	Error ErrorBody `json:"error"`
}

// ErrorBody carries a stable machine code.
type ErrorBody struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable *bool  `json:"retryable,omitempty"`
}
