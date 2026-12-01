//go:build e2e

// Live end-to-end tests against a real Yeetcraft backend (Phase 3 ingest).
// They never run in `go test ./...`; they need the `e2e` build tag and:
//
//	YEETCRAFT_E2E_BASE_URL       loopback URL of a server backed by a seeded
//	                             _test database (see Yeetcraft docs/TESTING.md)
//	YEETCRAFT_E2E_API_KEY_FILE   file holding that server's COMPANION_API_KEY
//
// They write death events into the server's test database, so run them only
// against a disposable, freshly prepared `_test` database, then reset it.
// They rely on the Yeetcraft testdb seed: season [2025-01-01, 2026-01-01),
// challenge map 9002 (Test Dungeon Beta), GUID Player-9999-00000002 (Seb).
package uploader

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/config"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/session"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
)

const (
	liveRunStart = "2025-06-02T18:00:00.000000000Z"
	liveMapID    = 9002
	liveGUID     = "Player-9999-00000002"
	livePlayerID = "eeee0002-0000-4000-8000-000000000001"
	liveDungeon  = "Test Dungeon Beta"
)

type liveServer struct {
	baseURL string
	key     string
}

func requireLive(t *testing.T) liveServer {
	t.Helper()
	base := os.Getenv("YEETCRAFT_E2E_BASE_URL")
	keyFile := os.Getenv("YEETCRAFT_E2E_API_KEY_FILE")
	if base == "" || keyFile == "" {
		t.Fatal("set YEETCRAFT_E2E_BASE_URL and YEETCRAFT_E2E_API_KEY_FILE")
	}
	u, err := url.Parse(base)
	if err != nil || !isLoopback(u.Hostname()) {
		t.Fatal("live e2e only runs against a loopback test server")
	}
	raw, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	return liveServer{baseURL: base, key: strings.TrimSpace(string(raw))}
}

// seedLive commits deaths at the given minute offsets into a fresh local DB.
func seedLive(t *testing.T, db *storage.DB, encounter int64, minutes ...int) []string {
	t.Helper()
	runID, err := session.ClientRunID(session.RunIDParams{ChallengeModeStartInstant: liveRunStart, ChallengeMapID: liveMapID, KeystoneLevel: 10})
	if err != nil {
		t.Fatal(err)
	}
	var events []storage.EventInput
	var ids []string
	for _, m := range minutes {
		death := fmt.Sprintf("2025-06-02T18:%02d:00.000000000Z", m)
		id, err := session.ClientEventID(session.EventIDParams{ClientRunID: runID, CharacterGUID: liveGUID, DeathInstant: death})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		events = append(events, storage.EventInput{
			ClientEventID: id, ClientRunID: runID, CharacterGUID: liveGUID, DeathInstant: death,
			EncounterID: encounter, HasEncounter: encounter > 0,
			Causes: []storage.CauseInput{{Rank: 1, SourceType: "melee", CreatureID: 900001, HasCreatureID: true, Amount: 1000, Overkill: 10, Confidence: "high"}},
		})
	}
	if err := db.Commit(context.Background(), storage.CommitInput{
		Runs: []storage.RunInput{{ClientRunID: runID, ChallengeModeStartInstant: liveRunStart, ChallengeMapID: liveMapID, KeystoneLevel: 10,
			Status: storage.RunStatusCompleted, StartedAt: time.Date(2025, 6, 2, 18, 0, 0, 0, time.UTC)}},
		Events: events, File: storage.FileState{Path: "live", FileIdentity: "live"},
	}); err != nil {
		t.Fatal(err)
	}
	return ids
}

func (s liveServer) uploader(t *testing.T, db *storage.DB, clock *fakeClock) *Uploader {
	t.Helper()
	u, err := New(db, Config{BaseURL: s.baseURL, APIKey: config.Secret(s.key), RequestTimeout: 10 * time.Second}, WithClock(clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// betaDeaths reads the displayed total through the public stats API.
func (s liveServer) betaDeaths(t *testing.T) (int, int) {
	t.Helper()
	resp, err := http.Get(s.baseURL + "/api/players/" + livePlayerID + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Dungeons []struct {
			Dungeon  struct{ Name string } `json:"dungeon"`
			Deaths   int                   `json:"deaths"`
			Revision int                   `json:"revision"`
		} `json:"dungeons"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	for _, d := range body.Dungeons {
		if d.Dungeon.Name == liveDungeon {
			return d.Deaths, d.Revision
		}
	}
	t.Fatalf("%s not in player stats", liveDungeon)
	return 0, 0
}

// TestLiveIdempotency covers replay, timeout/crash after server commit, and
// both 409 conflicts against the real handler and PostgreSQL.
func TestLiveIdempotency(t *testing.T) {
	srv := requireLive(t)
	db, _ := openDB(t)
	clock := newClock()
	ids := seedLive(t, db, 0, 30, 31)
	u := srv.uploader(t, db, clock)
	deaths0, rev0 := srv.betaDeaths(t)

	// Crash after server commit: claim, send (server commits), never record.
	claimed, err := db.ClaimUploadBatch(context.Background(), storage.ClaimOptions{Now: clock.Now(), Lease: u.cfg.Lease, MaxEvents: 25},
		batchBuilder(u.random, ""))
	if err != nil || claimed == nil {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	first := u.client.Send(context.Background(), claimed.Body, clock.Now())
	if first.Disposition != Acknowledged {
		t.Fatalf("first send = %+v", first)
	}
	deaths1, rev1 := srv.betaDeaths(t)
	if deaths1 != deaths0+2 || rev1 != rev0+1 {
		t.Fatalf("after first send deaths %d→%d rev %d→%d, want +2 / +1", deaths0, deaths1, rev0, rev1)
	}

	// After the lease the companion resends the persisted bytes: the server
	// replays its stored results and nothing is counted twice.
	clock.Advance(u.cfg.Lease + time.Second)
	r, err := u.RunOnce(context.Background())
	if err != nil || r.Result != "acknowledged" || r.BatchID != claimed.BatchID || r.Outcomes["accepted"] != 2 {
		t.Fatalf("resume = %+v, %v", r, err)
	}
	if d, rev := srv.betaDeaths(t); d != deaths1 || rev != rev1 {
		t.Fatalf("replay changed totals: deaths %d rev %d", d, rev)
	}
	for i, id := range ids {
		rec := upload(t, db, id)
		if rec.State != storage.UploadStateUploaded || rec.ServerEventID != first.Response.Results[i].ServerEventID {
			t.Fatalf("upload %d = %+v", i, rec)
		}
	}

	// Same batchId, different body → 409 batch_conflict.
	altered := bytes.Replace(claimed.Body, []byte(`"amount":1000`), []byte(`"amount":1001`), 1)
	if res := u.client.Send(context.Background(), altered, clock.Now()); res.Disposition != Review || res.Code != "batch_conflict" {
		t.Fatalf("batch conflict = %+v", res)
	}

	// Known clientEventId with a changed immutable field in a new batch →
	// 409 event_id_conflict, whole batch rolled back.
	var req BatchRequest
	if err := json.Unmarshal(claimed.Body, &req); err != nil {
		t.Fatal(err)
	}
	req.BatchID, _ = NewBatchID(u.random)
	req.Events[0].Encounter = &Encounter{EncounterID: 990009}
	body, _ := json.Marshal(req)
	if res := u.client.Send(context.Background(), body, clock.Now()); res.Disposition != Review || res.Code != "event_id_conflict" {
		t.Fatalf("event id conflict = %+v", res)
	}
	if d, rev := srv.betaDeaths(t); d != deaths1 || rev != rev1 {
		t.Fatalf("conflicts changed totals: deaths %d rev %d", d, rev)
	}
}

// TestLiveWrongKeyPauses checks the uploader pauses on the server's 401 and
// sends nothing further until retry.
func TestLiveWrongKeyPauses(t *testing.T) {
	srv := requireLive(t)
	db, _ := openDB(t)
	clock := newClock()
	seedLive(t, db, 0, 40)
	bad := srv
	bad.key = strings.Repeat("0", 64)
	u := bad.uploader(t, db, clock)
	r, err := u.RunOnce(context.Background())
	if err != nil || r.Result != "paused" || r.HTTPStatus != 401 || r.Code != "invalid_api_key" {
		t.Fatalf("wrong key = %+v, %v", r, err)
	}
	clock.Advance(time.Hour)
	if r, _ := u.RunOnce(context.Background()); r.Result != "paused" {
		t.Fatalf("paused uploader ran: %+v", r)
	}
	if _, err := db.RetryUploadsNow(context.Background(), clock.Now()); err != nil {
		t.Fatal(err)
	}
	good := srv.uploader(t, db, clock)
	if r, err := good.RunOnce(context.Background()); err != nil || r.Result != "acknowledged" || r.Attempt != 2 {
		t.Fatalf("after retry = %+v, %v", r, err)
	}
}

// TestLiveRateLimitRetryAfter drains the server's per-client bucket (default
// burst 10) with replays and checks 429 carries a usable Retry-After. Run it
// last: it leaves the bucket empty for a few seconds.
func TestLiveRateLimitRetryAfter(t *testing.T) {
	srv := requireLive(t)
	db, _ := openDB(t)
	clock := newClock()
	seedLive(t, db, 0, 50)
	u := srv.uploader(t, db, clock)
	claimed, err := db.ClaimUploadBatch(context.Background(), storage.ClaimOptions{Now: clock.Now(), Lease: u.cfg.Lease, MaxEvents: 25},
		batchBuilder(u.random, ""))
	if err != nil || claimed == nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		res := u.client.Send(context.Background(), claimed.Body, clock.Now())
		if res.HTTPStatus == http.StatusTooManyRequests {
			if res.Disposition != Retry || res.Code != "rate_limit_exceeded" || !res.HasRetryAfter || res.RetryAfter <= 0 {
				t.Fatalf("429 = %+v", res)
			}
			// Record it through the uploader path: next attempt honours Retry-After.
			now := clock.Now()
			if err := db.RescheduleUploadBatch(context.Background(), claimed, now, now.Add(u.retryDelay(claimed.Attempt, res)), storage.BatchFailure{HTTPStatus: 429, Code: res.Code}); err != nil {
				t.Fatal(err)
			}
			if rec := upload(t, db, claimed.ClientEventIDs[0]); !rec.NextAttemptAt.Equal(now.Add(res.RetryAfter)) {
				t.Fatalf("next attempt %v, want now+%v", rec.NextAttemptAt, res.RetryAfter)
			}
			return
		}
		if res.Disposition != Acknowledged {
			t.Fatalf("send %d = %+v", i, res)
		}
	}
	t.Fatal("no 429 after 40 rapid requests")
}
