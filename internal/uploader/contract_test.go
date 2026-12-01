package uploader

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/contracttest"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
)

// seedFromExample persists a canonical request example's events through the
// normal capture storage path and returns the decoded example.
func seedFromExample(t *testing.T, db *storage.DB, raw []byte) BatchRequest {
	t.Helper()
	req, err := DecodeRequest(raw)
	if err != nil {
		t.Fatalf("canonical example does not decode: %v", err)
	}
	var runs []storage.RunInput
	var events []storage.EventInput
	seenRun := map[string]bool{}
	for _, ev := range req.Events {
		if !seenRun[ev.Run.ClientRunID] {
			seenRun[ev.Run.ClientRunID] = true
			started, _ := time.Parse("2006-01-02T15:04:05.000000000Z", ev.Run.ChallengeModeStartInstant)
			runs = append(runs, storage.RunInput{
				ClientRunID: ev.Run.ClientRunID, ChallengeModeStartInstant: ev.Run.ChallengeModeStartInstant,
				ChallengeMapID: ev.Run.ChallengeMapID, KeystoneLevel: ev.Run.KeystoneLevel,
				Status: storage.RunStatusCompleted, StartedAt: started,
			})
		}
		in := storage.EventInput{
			ClientEventID: ev.ClientEventID, ClientRunID: ev.Run.ClientRunID, CharacterGUID: ev.CharacterGUID,
			DeathInstant: ev.DeathInstant, Ordinal: ev.Ordinal,
		}
		if ev.Encounter != nil {
			in.HasEncounter, in.EncounterID = true, ev.Encounter.EncounterID
		}
		for _, c := range ev.Causes {
			in.Causes = append(in.Causes, storage.CauseInput{
				Rank: c.Rank, SourceType: c.SourceType, SpellID: c.SpellID,
				CreatureID: c.CreatureID, HasCreatureID: c.CreatureID != 0,
				EnvironmentalType: c.EnvironmentalType, Amount: c.Amount, Overkill: c.Overkill, Confidence: c.Confidence,
			})
		}
		events = append(events, in)
	}
	if err := db.Commit(context.Background(), storage.CommitInput{
		Runs: runs, Events: events, File: storage.FileState{Path: "fixture", FileIdentity: "fixture"},
	}); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	return req
}

func TestBuiltRequestsMatchCanonicalExamples(t *testing.T) {
	c := contracttest.Open(t)
	schema := c.Schema(t, "schema/ingest-batch-request.schema.json")
	for _, name := range []string{
		"minimal-trash-death.json",
		"boss-context-death.json",
		"repeated-death-after-resurrection.json",
		"mixed-duplicate-needs-review.json",
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := openDB(t)
			example := seedFromExample(t, db, c.Read(t, "examples/request/"+name))

			claimed, err := db.ClaimUploadBatch(context.Background(), storage.ClaimOptions{
				Now: time.Now().Add(time.Second), Lease: time.Minute, MaxEvents: 25,
			}, batchBuilder(strings.NewReader(strings.Repeat("\x42", 16)), "b2000002-0002-4000-8000-000000000002"))
			if err != nil || claimed == nil {
				t.Fatalf("claim = %v, %v", claimed, err)
			}
			if err := schema.ValidateJSON(claimed.Body); err != nil {
				t.Fatalf("built body violates the canonical schema: %v", err)
			}
			built, err := DecodeRequest(claimed.Body)
			if err != nil {
				t.Fatal(err)
			}
			// The companion omits the optional season hint (it does not track
			// Yeetcraft season IDs yet) and category (server default).
			for i := range example.Events {
				example.Events[i].Category = ""
				example.Events[i].Run.SeasonID = ""
			}
			want, _ := json.Marshal(example.Events)
			got, _ := json.Marshal(built.Events)
			if !bytes.Equal(want, got) {
				t.Fatalf("built events differ from the canonical example\nwant %s\ngot  %s", want, got)
			}
		})
	}
}

// Expected stable codes from the canonical examples/request/invalid/README.md.
var invalidRequestCodes = map[string]string{
	"category-yeet.json":                 CodeCategoryNotAllowed,
	"extra-envelope-field.json":          CodeSchemaValidationFailed,
	"spell-without-spell-id.json":        CodeCauseFieldMissing,
	"invalid-instant-precision.json":     CodeInvalidInstant,
	"empty-events.json":                  CodeEmptyEvents,
	"invalid-batch-id.json":              CodeInvalidBatchID,
	"invalid-character-guid.json":        CodeInvalidCharacterGUID,
	"invalid-ordinal.json":               CodeInvalidOrdinal,
	"invalid-encounter.json":             CodeInvalidEncounter,
	"too-many-causes.json":               CodeTooManyCauses,
	"extra-cause-field.json":             CodeCauseForbiddenField,
	"schema-version-mismatch.json":       CodeSchemaVersionMismatch,
	"cause-rank-gap.json":                CodeCauseRankNonContiguous,
	"cause-rank-duplicate.json":          CodeCauseRankDuplicate,
	"client-run-id-hash-mismatch.json":   CodeInvalidClientRunID,
	"client-event-id-hash-mismatch.json": CodeInvalidClientEventID,
	"death-before-run-start.json":        CodeDeathBeforeRunStart,
}

func TestLocalValidationMatchesCanonicalInvalidExamples(t *testing.T) {
	c := contracttest.Open(t)
	seen := 0
	for _, rel := range c.Files(t, "examples/request/invalid/") {
		if !strings.HasSuffix(rel, ".json") {
			continue
		}
		want, ok := invalidRequestCodes[path.Base(rel)]
		if !ok {
			t.Errorf("%s: new canonical invalid example; add its expected code", rel)
			continue
		}
		seen++
		_, err := DecodeRequest(c.Read(t, rel))
		if got := ValidationCode(err); got != want {
			t.Errorf("%s: code %q (%v), want %q", rel, got, err, want)
		}
	}
	if seen != len(invalidRequestCodes) {
		t.Errorf("checked %d invalid examples, expected %d", seen, len(invalidRequestCodes))
	}
	for _, name := range []string{"minimal-trash-death.json", "boss-context-death.json", "repeated-death-after-resurrection.json", "mixed-duplicate-needs-review.json"} {
		if _, err := DecodeRequest(c.Read(t, "examples/request/"+name)); err != nil {
			t.Errorf("%s: valid example rejected: %v", name, err)
		}
	}
}

// HTTP status per canonical error example (examples/error/README.md) and the
// disposition the contract's retry guidance requires.
var errorExamples = map[string]struct {
	status int
	want   Disposition
}{
	"invalid-json.txt":                    {400, Reject},
	"missing-api-key.json":                {401, Pause},
	"invalid-api-key.json":                {401, Pause},
	"batch-conflict.json":                 {409, Review},
	"event-id-conflict.json":              {409, Review},
	"payload-too-large.json":              {413, Reject},
	"unsupported-media-type.json":         {415, Reject},
	"unsupported-content-encoding.json":   {415, Reject},
	"schema-validation-failed.json":       {422, Reject},
	"schema-version-mismatch.json":        {422, Reject},
	"empty-events.json":                   {422, Reject},
	"batch-size-exceeded.json":            {422, Reject},
	"json-depth-exceeded.json":            {422, Reject},
	"trailing-json-not-allowed.json":      {422, Reject},
	"invalid-batch-id.json":               {422, Reject},
	"rate-limit-exceeded.json":            {429, Retry},
	"companion-api-unconfigured.json":     {503, Retry},
	"ingest-temporarily-unavailable.json": {503, Retry},
}

func TestClientClassifiesCanonicalErrorExamples(t *testing.T) {
	c := contracttest.Open(t)
	for _, rel := range c.Files(t, "examples/error/") {
		name := path.Base(rel)
		if name == "README.md" {
			continue
		}
		tc, ok := errorExamples[name]
		if !ok {
			t.Errorf("%s: new canonical error example; add its status and disposition", rel)
			continue
		}
		body := c.Read(t, rel)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.status)
			_, _ = w.Write(body)
		}))
		client, err := NewClient(srv.URL, testAPIKey, time.Second, "")
		if err != nil {
			t.Fatal(err)
		}
		res := client.Send(context.Background(), []byte(`{}`), time.Now())
		srv.Close()
		if res.Disposition != tc.want || res.HTTPStatus != tc.status {
			t.Errorf("%s: disposition %v status %d, want %v %d", name, res.Disposition, res.HTTPStatus, tc.want, tc.status)
		}
		var envelope ErrorResponse
		if json.Unmarshal(body, &envelope) == nil && envelope.Error.Code != res.Code {
			t.Errorf("%s: code %q, want %q", name, res.Code, envelope.Error.Code)
		}
	}
}

// TestCanonicalMixedResponseIsAcknowledged feeds the canonical mixed response
// bytes back for the canonical mixed request.
func TestCanonicalMixedResponseIsAcknowledged(t *testing.T) {
	c := contracttest.Open(t)
	responseBytes := c.Read(t, "examples/response/mixed-duplicate-needs-review.json")
	db, _ := openDB(t)
	example := seedFromExample(t, db, c.Read(t, "examples/request/mixed-duplicate-needs-review.json"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(responseBytes)
	}))
	defer srv.Close()
	u := newTestUploader(t, db, srv.URL, newClock(), &logBuffer{}, nil)
	// Make the generated batchId equal the example's so the echo matches.
	raw, _ := hex.DecodeString(strings.ReplaceAll(example.BatchID, "-", ""))
	u.random = bytes.NewReader(raw)

	r := mustRun(t, u)
	if r.Result != "acknowledged" || r.BatchID != example.BatchID {
		t.Fatalf("report = %+v", r)
	}
	want := []struct{ state, outcome, code string }{
		{storage.UploadStateUploaded, "accepted", "accepted"},
		{storage.UploadStateUploaded, "duplicate", "duplicate"},
		{storage.UploadStateNeedsReview, "needs_review", "unknown_character"},
	}
	for i, w := range want {
		rec := upload(t, db, example.Events[i].ClientEventID)
		if rec.State != w.state || rec.Outcome != w.outcome || rec.OutcomeCode != w.code {
			t.Errorf("event %d = %+v, want %+v", i, rec, w)
		}
	}
}

func TestCanonicalResponseExamplesPassResponseChecks(t *testing.T) {
	c := contracttest.Open(t)
	for _, rel := range c.Files(t, "examples/response/") {
		name := path.Base(rel)
		if !strings.HasSuffix(name, ".json") || name == "unsupported-version.json" {
			continue
		}
		var resp BatchResponse
		if err := json.Unmarshal(c.Read(t, rel), &resp); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		claimed := &storage.ClaimedBatch{BatchID: resp.BatchID}
		for _, r := range resp.Results {
			claimed.ClientEventIDs = append(claimed.ClientEventIDs, r.ClientEventID)
		}
		if err := checkResponse(claimed, &resp); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
