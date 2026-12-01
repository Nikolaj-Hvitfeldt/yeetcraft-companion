package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/session"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/uploader"
)

// Synthetic party for review tests (anonymized, see testdata/logs/synthetic).
const (
	guidAlpha     = "Player-9999-00000001"
	guidBeta      = "Player-9999-00000002"
	guidGamma     = "Player-9999-00000003"
	guidUntracked = "Player-9999-00000005"
	trackedParty  = guidAlpha + "," + guidBeta + "," + guidGamma
)

const logHeader = "COMBAT_LOG_VERSION,22,ADVANCED_LOG_ENABLED,1,BUILD_VERSION,12.0.0,PROJECT_ID,1\n"

func ts(sec int) string { return fmt.Sprintf("1/15/2026 20:00:%02d.0000", sec) }

func startLine(sec int) string {
	return ts(sec) + ` CHALLENGE_MODE_START,"Synthetic Dungeon",501,100,12,[1]` + "\n"
}

func endLine(sec int) string {
	return ts(sec) + " CHALLENGE_MODE_END,501,1,12,1800000,-12.5,1800.000000\n"
}

// spellHitLine is a lethal creature spell hit (amount 120000, overkill 20000).
func spellHitLine(sec int, guid string) string {
	return ts(sec) + ` SPELL_DAMAGE,Creature-0-9999-9999-99999-900001-0000000001,"Synthetic Caster",0xa48,0x0,` + guid +
		`,"Synthetic-SyntheticRealm",0x512,0x0,900001,"Synthetic Bolt",0x40,` + guid +
		`,0000000000000000,0,100000,0,50000,1000,0,0,0,0,100,100,0,10.00,20.00,9999,0.0000,500,120000,120000,20000,0x40,0,0,0,nil,nil,nil,ST` + "\n"
}

// fallLine is lethal Falling damage (amount 105000, overkill 5000).
func fallLine(sec int, guid string) string {
	return ts(sec) + ` ENVIRONMENTAL_DAMAGE,0000000000000000,nil,0x80000000,0x80000000,` + guid +
		`,"Synthetic-SyntheticRealm",0x512,0x0,` + guid +
		`,0000000000000000,0,100000,0,40000,900,0,0,0,0,100,100,0,12.00,22.00,9999,2.0000,500,Falling,105000,105000,5000,0x1,0,0,0,nil,nil,nil` + "\n"
}

func deathLine(sec int, guid string) string {
	return fmt.Sprintf("1/15/2026 20:00:%02d.0001 UNIT_DIED,0000000000000000,nil,0x80000000,0x80000000,%s,\"Synthetic-SyntheticRealm\",0x512,0x0,0,0\n", sec, guid)
}

// reviewIngest answers per characterGuid, or with a fixed HTTP error.
type reviewIngest struct {
	mu       sync.Mutex
	status   int
	errCode  string
	outcomes map[string][2]string // characterGuid → outcome, code
	bodies   [][]byte
	srv      *httptest.Server
}

func newReviewIngest(t *testing.T) *reviewIngest {
	t.Helper()
	f := &reviewIngest{outcomes: map[string][2]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		f.bodies = append(f.bodies, body)
		w.Header().Set("Content-Type", "application/json")
		if f.status != 0 {
			w.WriteHeader(f.status)
			fmt.Fprintf(w, `{"error":{"code":%q,"message":"synthetic","retryable":%t}}`, f.errCode, f.status >= 500)
			return
		}
		req, err := uploader.DecodeRequest(body)
		if err != nil {
			t.Errorf("invalid request: %v", err)
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		resp := uploader.BatchResponse{SchemaVersion: 1, BatchID: req.BatchID}
		for i, ev := range req.Events {
			res := uploader.EventResult{ClientEventID: ev.ClientEventID, Outcome: "accepted", Code: "accepted"}
			if o, ok := f.outcomes[ev.CharacterGUID]; ok {
				res.Outcome, res.Code = o[0], o[1]
			}
			if res.Outcome == "accepted" || res.Outcome == "duplicate" {
				res.ServerEventID = fmt.Sprintf("d4000004-0004-4000-8000-%012d", len(f.bodies)*100+i)
			}
			resp.Results = append(resp.Results, res)
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *reviewIngest) set(fn func(f *reviewIngest)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *reviewIngest) recorded() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.bodies...)
}

func partyEnv(baseURL string) map[string]string {
	env := map[string]string{"YEETCRAFT_TRACKED_GUIDS": trackedParty}
	if baseURL != "" {
		env["YEETCRAFT_API_BASE_URL"] = baseURL
		env["COMPANION_API_KEY"] = testCompanionKey
	}
	return env
}

func runCLI(t *testing.T, cmd subcommand, args []string, env map[string]string) (string, string, int) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := cmd(context.Background(), args, commandIO{
		Stdout: &out, Stderr: &errOut, Lookup: testLookup(env),
		UploadTuning: &uploader.Config{RequestTimeout: 5 * 1e9},
	})
	return out.String(), errOut.String(), code
}

func mustNotContain(t *testing.T, haystack string, needles ...string) {
	t.Helper()
	for _, n := range needles {
		if strings.Contains(haystack, n) {
			t.Fatalf("output unexpectedly contains %q:\n%s", n, haystack)
		}
	}
}

func openDB(t *testing.T, path string) *storage.DB {
	t.Helper()
	db, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func itemsByGUID(t *testing.T, db *storage.DB) map[string][]storage.ReviewItem {
	t.Helper()
	items, err := db.ListReviewItems(context.Background(), storage.ReviewFilter{})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]storage.ReviewItem{}
	for _, it := range items {
		out[it.CharacterGUID] = append(out[it.CharacterGUID], it)
	}
	return out
}

// assertNoSilentLoss checks the Phase 5 invariants over a whole database:
// every event has exactly one disposition, nothing is uploaded without a
// server acknowledgement, and nothing is ignored without an audited operator
// action.
func assertNoSilentLoss(t *testing.T, db *storage.DB) {
	t.Helper()
	ctx := context.Background()
	events, err := db.CountEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	counts, err := db.ReviewCounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sum := 0
	for d, n := range counts {
		switch d {
		case storage.DispositionHeld, storage.DispositionIgnored, storage.DispositionPending, storage.DispositionUploading,
			storage.DispositionUploaded, storage.DispositionFailed, storage.DispositionNeedsReview, storage.DispositionUnqueued:
		default:
			t.Fatalf("unknown disposition %q", d)
		}
		sum += n
	}
	if sum != events {
		t.Fatalf("dispositions %v sum to %d, events = %d", counts, sum, events)
	}
	var bad int
	db.SQL().QueryRow(`SELECT COUNT(*) FROM uploads WHERE state = 'uploaded'
		AND (server_event_id = '' OR outcome NOT IN ('accepted', 'duplicate') OR last_http_status != 200)`).Scan(&bad)
	if bad != 0 {
		t.Fatalf("%d uploads marked uploaded without a server acknowledgement", bad)
	}
	db.SQL().QueryRow(`
		SELECT COUNT(*) FROM events e LEFT JOIN uploads u ON u.event_id = e.id
		WHERE (e.review_status = 'ignored' OR u.state = 'ignored')
		  AND COALESCE((SELECT to_state FROM review_actions a WHERE a.event_id = e.id ORDER BY a.id DESC LIMIT 1), '') != 'ignored'`).Scan(&bad)
	if bad != 0 {
		t.Fatalf("%d events ignored without an audited operator action", bad)
	}
}

// Regression: a tracked death before any CHALLENGE_MODE_START used to fail
// every capture poll ("persist death events without active run") and wedge
// capture forever. It is now held under the local placeholder run.
func TestDeathBeforeAnyRunIsHeldInsteadOfFailingCapture(t *testing.T) {
	dir := t.TempDir()
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", readFixture(t, "../../testdata/logs/synthetic/death-outside-run.txt"))
	dbPath := filepath.Join(dir, "companion.db")
	env := map[string]string{"YEETCRAFT_TRACKED_GUIDS": guidBeta}
	if code := captureOnce(t, logPath, dbPath, env, io.Discard); code != exitOK {
		t.Fatalf("capture exit %d", code)
	}

	db := openDB(t, dbPath)
	items := itemsByGUID(t, db)[guidBeta]
	if len(items) != 3 {
		t.Fatalf("events = %d, want 3 (before run, in run, after run end)", len(items))
	}
	if it := items[0]; it.Disposition != storage.DispositionHeld || !it.Run.Unbound || it.Code != "run_context_incomplete" {
		t.Fatalf("death before run = %+v", it)
	}
	if it := items[1]; it.Disposition != storage.DispositionPending {
		t.Fatalf("death in run = %+v", it)
	}
	if it := items[2]; it.Disposition != storage.DispositionHeld || it.Run.Unbound || it.Run.DungeonName != "Synthetic Dungeon" {
		t.Fatalf("death after run end = %+v", it)
	}
	assertNoSilentLoss(t, db)

	out := statusOutput(t, dbPath, env)
	mustContain(t, out, "events captured:      3 (2 held locally", "runs:                 1 ",
		"needs review:         2 (held 2)")
	list, _, code := runCLI(t, runReview, []string{"--db-path", dbPath}, env)
	if code != exitOK {
		t.Fatalf("review exit %d", code)
	}
	mustContain(t, list, "Review queue: 2 need review (held 2)", "(no run)", "Synthetic Dungeon +12", "run_context_incomplete")
}

// Regression: held IDs used to be "local:held:<line>:<guid>" with a line
// counter that restarted at 0 after a restart, so a later held death could
// reuse an earlier ID and be dropped by ON CONFLICT DO NOTHING.
func TestHeldDeathsSurviveRestartWithStableIDs(t *testing.T) {
	dir := t.TempDir()
	first := logHeader + deathLine(1, guidAlpha)
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", first)
	dbPath := filepath.Join(dir, "companion.db")
	env := partyEnv("")
	if code := captureOnce(t, logPath, dbPath, env, io.Discard); code != exitOK {
		t.Fatalf("first capture exit %d", code)
	}
	// After the restart the appended death lands on the same relative line
	// (2) as the first one did.
	appendTestLog(t, logPath, spellHitLine(2, guidUntracked)+deathLine(3, guidAlpha))
	if code := captureOnce(t, logPath, dbPath, env, io.Discard); code != exitOK {
		t.Fatalf("second capture exit %d", code)
	}
	if code := captureOnce(t, logPath, dbPath, env, io.Discard); code != exitOK {
		t.Fatalf("third capture exit %d", code)
	}
	db := openDB(t, dbPath)
	held := itemsByGUID(t, db)[guidAlpha]
	if len(held) != 2 || held[0].ClientEventID == held[1].ClientEventID {
		t.Fatalf("held deaths = %+v, want 2 distinct", held)
	}
	for _, it := range held {
		if !strings.HasPrefix(it.ClientEventID, "local:held:") || it.Disposition != storage.DispositionHeld {
			t.Fatalf("held item = %+v", it)
		}
	}

	// Capturing the whole log into a fresh database yields the same IDs.
	fresh := filepath.Join(dir, "fresh.db")
	if code := captureOnce(t, logPath, fresh, env, io.Discard); code != exitOK {
		t.Fatal("fresh capture failed")
	}
	again := itemsByGUID(t, openDB(t, fresh))[guidAlpha]
	if len(again) != 2 || again[0].ClientEventID != held[0].ClientEventID || again[1].ClientEventID != held[1].ClientEventID {
		t.Fatalf("fresh IDs %v differ from incremental %v", again, held)
	}

	// The same log read again from a copy (new file identity) into the same
	// database must not duplicate held deaths, just as contract events dedupe.
	content, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	copyPath := writeTestLog(t, dir, "WoWCombatLog-copy.txt", string(content))
	if code := captureOnce(t, copyPath, dbPath, env, io.Discard); code != exitOK {
		t.Fatal("capture of the copy failed")
	}
	if n := len(itemsByGUID(t, db)[guidAlpha]); n != 2 {
		t.Fatalf("held deaths after re-reading a copy = %d, want 2", n)
	}
}

func TestBulkIgnoreByCodeMatchesCompositeCodesAndSkipsFailed(t *testing.T) {
	ingest := newReviewIngest(t)
	ingest.set(func(f *reviewIngest) {
		f.outcomes[guidAlpha] = [2]string{"needs_review", "unknown_character"}
		f.outcomes[guidBeta] = [2]string{"rejected", "unknown_character"}
	})
	dir := t.TempDir()
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", logHeader+startLine(1)+
		spellHitLine(2, guidAlpha)+deathLine(2, guidAlpha)+spellHitLine(3, guidBeta)+deathLine(3, guidBeta))
	dbPath := filepath.Join(dir, "companion.db")
	env := partyEnv(ingest.srv.URL)
	// Held deaths with a composite code (run_context_incomplete;
	// missing_log_timezone) come from a timezone-less capture with no run.
	tzLog := writeTestLog(t, dir, "WoWCombatLog-tz.txt", logHeader+deathLine(10, guidGamma)+deathLine(11, guidGamma))
	tzEnv := partyEnv("")
	tzEnv["WOW_LOG_TIMEZONE"] = ""
	if code := captureOnce(t, tzLog, dbPath, tzEnv, io.Discard); code != exitOK {
		t.Fatalf("tz-less capture exit %d", code)
	}
	if code := captureOnce(t, logPath, dbPath, env, io.Discard); code != exitOK {
		t.Fatalf("capture exit %d", code)
	}

	db := openDB(t, dbPath)
	out, errOut, code := runCLI(t, runReview, []string{"ignore", "--code", "run_context_incomplete", "--reason", "open world", "--db-path", dbPath}, env)
	if code != exitOK {
		t.Fatalf("bulk ignore by composite part: exit %d %s%s", code, out, errOut)
	}
	for _, it := range itemsByGUID(t, db)[guidGamma] {
		if it.Disposition != storage.DispositionIgnored || !strings.Contains(it.Code, ";") {
			t.Fatalf("gamma = %s %q", it.Disposition, it.Code)
		}
	}
	// beta is failed with the same code; ignore is not allowed from failed,
	// so it is skipped instead of aborting the bulk action.
	if _, errOut, code := runCLI(t, runReview, []string{"ignore", "--code", "unknown_character", "--reason", "x", "--db-path", dbPath}, env); code != exitOK {
		t.Fatalf("bulk ignore with a failed match: %s", errOut)
	}
	byGUID := itemsByGUID(t, db)
	if byGUID[guidAlpha][0].Disposition != storage.DispositionIgnored || byGUID[guidBeta][0].Disposition != storage.DispositionFailed {
		t.Fatalf("alpha %s, beta %s", byGUID[guidAlpha][0].Disposition, byGUID[guidBeta][0].Disposition)
	}

	// A mistyped state is an error, not an empty queue.
	if _, errOut, code := runCLI(t, runReview, []string{"list", "--state", "needs-review", "--db-path", dbPath}, env); code == exitOK || !strings.Contains(errOut, "unknown state") {
		t.Fatalf("invalid --state: exit %d %s", code, errOut)
	}
	assertNoSilentLoss(t, db)
}

// Regression: without WOW_LOG_TIMEZONE a timezone-less log could not bind
// deaths to a run (capture failed), and two held deaths of one character
// with an empty instant collided on UNIQUE(run, character, instant, ordinal).
func TestTimezoneLessHeldDeathsAreAllKept(t *testing.T) {
	dir := t.TempDir()
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", logHeader+startLine(0)+
		spellHitLine(1, guidAlpha)+deathLine(1, guidAlpha)+deathLine(5, guidAlpha))
	dbPath := filepath.Join(dir, "companion.db")
	env := partyEnv("")
	env["WOW_LOG_TIMEZONE"] = ""
	if code := captureOnce(t, logPath, dbPath, env, io.Discard); code != exitOK {
		t.Fatalf("capture exit %d", code)
	}
	db := openDB(t, dbPath)
	held := itemsByGUID(t, db)[guidAlpha]
	if len(held) != 2 {
		t.Fatalf("held deaths = %d, want 2", len(held))
	}
	for _, it := range held {
		if it.Disposition != storage.DispositionHeld || !strings.Contains(it.Code, "missing_log_timezone") || it.LogTimestamp == "" {
			t.Fatalf("held = %+v", it)
		}
	}
	assertNoSilentLoss(t, db)
	show, _, _ := runCLI(t, runReview, []string{"show", fmt.Sprint(held[0].EventID), "--db-path", dbPath}, env)
	mustContain(t, show, "log 1/15/2026 20:00:01.0001 (unresolved)", "WOW_LOG_TIMEZONE", "upload:         never")
}

func TestUntrackedPartyDeathsAreCountedNotStored(t *testing.T) {
	dir := t.TempDir()
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", logHeader+
		deathLine(0, guidUntracked)+ // outside a run: not counted
		startLine(1)+spellHitLine(2, guidUntracked)+deathLine(2, guidUntracked)+
		spellHitLine(3, guidAlpha)+deathLine(3, guidAlpha)+endLine(4))
	dbPath := filepath.Join(dir, "companion.db")
	env := partyEnv("")
	if code := captureOnce(t, logPath, dbPath, env, io.Discard); code != exitOK {
		t.Fatalf("capture exit %d", code)
	}
	// Restart over the same log: the count must not grow.
	if code := captureOnce(t, logPath, dbPath, env, io.Discard); code != exitOK {
		t.Fatal("second capture failed")
	}
	mustContain(t, statusOutput(t, dbPath, env), "events captured:      1 ", "untracked deaths:     1 in runs")

	db := openDB(t, dbPath)
	var n int
	db.SQL().QueryRow(`SELECT COUNT(*) FROM events WHERE character_guid = ?`, guidUntracked).Scan(&n)
	if n != 0 {
		t.Fatal("untracked death stored as an event")
	}
	db.SQL().QueryRow(`SELECT COUNT(*) FROM runs WHERE metadata_json LIKE ? OR client_run_id LIKE ?`,
		"%"+guidUntracked+"%", "%"+guidUntracked+"%").Scan(&n)
	if n != 0 {
		t.Fatal("untracked GUID stored on a run")
	}
}

// Every upload outcome ends in a state that status and review show; nothing
// is dropped and nothing is marked uploaded without a server acknowledgement.
func TestEveryUploadPathEndsInAVisibleState(t *testing.T) {
	cases := []struct {
		name        string
		outcome     [2]string
		status      int
		errCode     string
		disposition string
		code        string
		inReview    bool
		statusLine  string
	}{
		{name: "accepted", outcome: [2]string{"accepted", "accepted"}, disposition: storage.DispositionUploaded, statusLine: "uploaded:             1"},
		{name: "duplicate", outcome: [2]string{"duplicate", "duplicate"}, disposition: storage.DispositionUploaded, statusLine: "uploaded:             1"},
		{name: "server needs_review", outcome: [2]string{"needs_review", "unknown_character"}, disposition: storage.DispositionNeedsReview, code: "unknown_character", inReview: true, statusLine: "needs review:         1 (needs_review 1)"},
		{name: "server rejected", outcome: [2]string{"rejected", "invalid_ordinal"}, disposition: storage.DispositionFailed, code: "invalid_ordinal", inReview: true, statusLine: "needs review:         1 (failed 1)"},
		{name: "409 batch conflict", status: 409, errCode: "batch_conflict", disposition: storage.DispositionNeedsReview, code: "batch_conflict", inReview: true, statusLine: "needs review:         1 (needs_review 1)"},
		{name: "422 quarantined", status: 422, errCode: "schema_validation_failed", disposition: storage.DispositionFailed, code: "schema_validation_failed", inReview: true, statusLine: "needs review:         1 (failed 1)"},
		{name: "503 retried", status: 503, errCode: "ingest_temporarily_unavailable", disposition: storage.DispositionPending, code: "ingest_temporarily_unavailable", statusLine: "pending:              1"},
		{name: "401 paused", status: 401, errCode: "invalid_api_key", disposition: storage.DispositionPending, code: "invalid_api_key", statusLine: "paused:               invalid_api_key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ingest := newReviewIngest(t)
			ingest.set(func(f *reviewIngest) {
				f.status, f.errCode = tc.status, tc.errCode
				if tc.outcome[0] != "" {
					f.outcomes[guidAlpha] = tc.outcome
				}
			})
			dir := t.TempDir()
			logPath := writeTestLog(t, dir, "WoWCombatLog.txt", logHeader+startLine(0)+spellHitLine(1, guidAlpha)+deathLine(1, guidAlpha))
			dbPath := filepath.Join(dir, "companion.db")
			env := partyEnv(ingest.srv.URL)
			if code := captureOnce(t, logPath, dbPath, env, io.Discard); code != exitOK {
				t.Fatalf("capture exit %d", code)
			}
			db := openDB(t, dbPath)
			items := itemsByGUID(t, db)[guidAlpha]
			if len(items) != 1 {
				t.Fatalf("events = %d", len(items))
			}
			it := items[0]
			if it.Disposition != tc.disposition || it.Code != tc.code {
				t.Fatalf("disposition = %s / %q, want %s / %q", it.Disposition, it.Code, tc.disposition, tc.code)
			}
			assertNoSilentLoss(t, db)

			mustContain(t, statusOutput(t, dbPath, env), tc.statusLine)
			list, _, _ := runCLI(t, runReview, []string{"--db-path", dbPath}, env)
			row := fmt.Sprintf("\n%d ", it.EventID)
			if tc.inReview {
				mustContain(t, list, row, tc.code)
			} else {
				mustContain(t, list, "nothing needs review")
				all, _, _ := runCLI(t, runReview, []string{"list", "--all", "--db-path", dbPath}, env)
				mustContain(t, all, row, tc.disposition)
			}
		})
	}
}

func TestAbandonedRunDeathsStayInTheOutbox(t *testing.T) {
	dir := t.TempDir()
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", logHeader+startLine(0)+spellHitLine(1, guidAlpha)+deathLine(1, guidAlpha)+
		ts(30)+` CHALLENGE_MODE_START,"Other Dungeon",502,100,10,[1]`+"\n")
	dbPath := filepath.Join(dir, "companion.db")
	env := partyEnv("")
	if code := captureOnce(t, logPath, dbPath, env, io.Discard); code != exitOK {
		t.Fatalf("capture exit %d", code)
	}
	db := openDB(t, dbPath)
	it := itemsByGUID(t, db)[guidAlpha]
	if len(it) != 1 || it[0].Run.Status != storage.RunStatusAbandoned || it[0].Disposition != storage.DispositionPending {
		t.Fatalf("abandoned-run death = %+v", it)
	}
	assertNoSilentLoss(t, db)
	all, _, _ := runCLI(t, runReview, []string{"list", "--all", "--db-path", dbPath}, env)
	mustContain(t, all, "Synthetic Dungeon +12", "abandoned", "pending")
}

func snapshotEvidence(t *testing.T, db *storage.DB) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT id, client_event_id, run_id, character_guid, death_instant, ordinal, hold_reason, category, confidence, payload_json, encounter_id FROM events ORDER BY id`,
		`SELECT event_id, rank, source_type, spell_id, creature_id, environmental_type, amount, overkill, player_origin, confidence FROM event_causes ORDER BY event_id, rank`,
	} {
		rows, err := db.SQL().Query(q)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			rows.Scan(ptrs...)
			fmt.Fprintln(&b, vals...)
		}
		rows.Close()
	}
	return b.String()
}

func TestReviewActionsAreAuditedAndFollowTheStateMachine(t *testing.T) {
	ingest := newReviewIngest(t)
	ingest.set(func(f *reviewIngest) {
		f.outcomes[guidAlpha] = [2]string{"needs_review", "unknown_character"}
		f.outcomes[guidBeta] = [2]string{"rejected", "invalid_ordinal"}
	})
	dir := t.TempDir()
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", logHeader+deathLine(0, guidGamma)+startLine(1)+
		spellHitLine(2, guidAlpha)+deathLine(2, guidAlpha)+spellHitLine(3, guidBeta)+deathLine(3, guidBeta))
	dbPath := filepath.Join(dir, "companion.db")
	env := partyEnv(ingest.srv.URL)
	if code := captureOnce(t, logPath, dbPath, env, io.Discard); code != exitOK {
		t.Fatalf("capture exit %d", code)
	}
	db := openDB(t, dbPath)
	byGUID := itemsByGUID(t, db)
	alpha, beta, gamma := byGUID[guidAlpha][0], byGUID[guidBeta][0], byGUID[guidGamma][0]
	if alpha.Disposition != storage.DispositionNeedsReview || beta.Disposition != storage.DispositionFailed || gamma.Disposition != storage.DispositionHeld {
		t.Fatalf("setup dispositions: %s %s %s", alpha.Disposition, beta.Disposition, gamma.Disposition)
	}
	evidence := snapshotEvidence(t, db)
	id := func(it storage.ReviewItem) string { return fmt.Sprint(it.EventID) }
	disposition := func(it storage.ReviewItem) string {
		t.Helper()
		items, err := db.ListReviewItems(context.Background(), storage.ReviewFilter{EventIDs: []int64{it.EventID}})
		if err != nil || len(items) != 1 {
			t.Fatal(err)
		}
		return items[0].Disposition
	}

	list, _, _ := runCLI(t, runReview, []string{"--db-path", dbPath}, env)
	mustContain(t, list, "Review queue: 3 need review (held 1, needs_review 1, failed 1)",
		"unknown_character", "invalid_ordinal", "run_context_incomplete", guidAlpha)

	steps := []struct {
		args    []string
		ok      bool
		check   storage.ReviewItem
		want    string
		message string
		absent  string
	}{
		{args: []string{"ignore", id(alpha)}, ok: false, check: alpha, want: storage.DispositionNeedsReview, message: "--reason is required"},
		{args: []string{"ignore", id(beta), "--reason", "x"}, ok: false, check: beta, want: storage.DispositionFailed, message: "only allows requeue from failed"},
		// All or nothing: alpha may be ignored, beta may not, so neither is.
		{args: []string{"ignore", id(alpha), id(beta), "--reason", "x"}, ok: false, check: alpha, want: storage.DispositionNeedsReview, message: "nothing changed"},
		{args: []string{"ignore", id(alpha), "--reason", "not one of ours"}, ok: true, check: alpha, want: storage.DispositionIgnored, message: "the server still holds a copy that the website can accept"},
		{args: []string{"ignore", id(alpha), "--reason", "again"}, ok: false, check: alpha, want: storage.DispositionIgnored, message: "ignore from ignored"},
		// A prefix ref prints the full ID it resolved to (C3-07).
		{args: []string{"restore", alpha.ClientEventID[:16]}, ok: true, check: alpha, want: storage.DispositionPending, message: alpha.ClientEventID + " ignored → pending\nPending items upload"},
		{args: []string{"restore", id(alpha)}, ok: false, check: alpha, want: storage.DispositionPending},
		// The same item named twice (number and clientEventId) acts once.
		{args: []string{"requeue", id(beta), beta.ClientEventID, "--reason", "server fixed"}, ok: true, check: beta, want: storage.DispositionPending},
		{args: []string{"requeue", id(gamma)}, ok: false, check: gamma, want: storage.DispositionHeld, message: "no canonical event ID"},
		{args: []string{"ignore", "--code", "run_context_incomplete", "--reason", "open world"}, ok: true, check: gamma, want: storage.DispositionIgnored},
		// Restoring a held event puts nothing in the outbox (C3-08).
		{args: []string{"restore", id(gamma)}, ok: true, check: gamma, want: storage.DispositionHeld, message: "ignored → held", absent: "Pending items upload"},
		{args: []string{"requeue", "999"}, ok: false, check: gamma, want: storage.DispositionHeld, message: "event not found"},
	}
	for i, s := range steps {
		out, errOut, code := runCLI(t, runReview, append(s.args, "--db-path", dbPath), env)
		if (code == exitOK) != s.ok {
			t.Fatalf("step %d %v: exit %d\n%s%s", i, s.args, code, out, errOut)
		}
		if got := disposition(s.check); got != s.want {
			t.Fatalf("step %d %v: disposition %s, want %s", i, s.args, got, s.want)
		}
		if s.message != "" {
			mustContain(t, out+errOut, s.message)
		}
		if s.absent != "" {
			mustNotContain(t, out+errOut, s.absent)
		}
	}

	// The legacy Phase 4 command needs a reason too and is audited.
	if _, _, code := runCLI(t, runIgnore, []string{"--event", gamma.ClientEventID, "--db-path", dbPath}, env); code == exitOK {
		t.Fatal("legacy ignore without --reason succeeded")
	}

	if betaHistory, _ := db.ListReviewActions(context.Background(), beta.EventID); len(betaHistory) != 1 {
		t.Fatalf("beta history = %+v, want one requeue", betaHistory)
	}
	history, err := db.ListReviewActions(context.Background(), alpha.EventID)
	if err != nil || len(history) != 2 {
		t.Fatalf("alpha history = %+v, %v", history, err)
	}
	if h := history[0]; h.Action != "ignore" || h.FromState != "needs_review" || h.ToState != "ignored" || h.Reason != "not one of ours" {
		t.Fatalf("audit row = %+v", h)
	}
	show, _, _ := runCLI(t, runReview, []string{"show", id(alpha), "--db-path", dbPath}, env)
	mustContain(t, show, `ignore  needs_review → ignored  "not one of ours"`, "restore  ignored → pending",
		"confidence:     high: lethal hit with overkill", "1. spell 900001, from creature 900001, amount 120000, overkill 20000")

	if snapshotEvidence(t, db) != evidence {
		t.Fatal("review actions modified event or cause rows")
	}
	assertNoSilentLoss(t, db)
}

// The possible_yeet hint and the local confidence exist only in review and
// status output. The uploaded event is byte-for-byte what detection recorded:
// no category, no hint, the detector's per-cause confidence, and the same
// bytes again after review actions requeue it.
func TestPossibleYeetHintDoesNotChangeUploadPayload(t *testing.T) {
	ingest := newReviewIngest(t)
	ingest.set(func(f *reviewIngest) { f.outcomes[guidGamma] = [2]string{"needs_review", "unknown_character"} })
	dir := t.TempDir()
	logPath := writeTestLog(t, dir, "WoWCombatLog.txt", logHeader+startLine(0)+fallLine(2, guidGamma)+deathLine(2, guidGamma))
	dbPath := filepath.Join(dir, "companion.db")
	env := partyEnv(ingest.srv.URL)
	if code := captureOnce(t, logPath, dbPath, env, io.Discard); code != exitOK {
		t.Fatalf("capture exit %d", code)
	}

	db := openDB(t, dbPath)
	item := itemsByGUID(t, db)[guidGamma][0]
	show, _, _ := runCLI(t, runReview, []string{"show", fmt.Sprint(item.EventID), "--db-path", dbPath}, env)
	mustContain(t, show, "confidence:     low: last damage was environmental (Falling)",
		"hint:           possible_yeet: last damage was environmental (Falling) with no lethal creature or spell hit",
		"1. environmental Falling, amount 105000, overkill 5000, detector confidence high")
	mustContain(t, statusOutput(t, dbPath, env), "hints (local only):   low confidence 1, possible yeet 1")
	hints, _, _ := runCLI(t, runReview, []string{"list", "--hints", "--db-path", dbPath}, env)
	mustContain(t, hints, "Review hints: 1 events", "possible_yeet")

	runID, err := session.ClientRunID(session.RunIDParams{ChallengeModeStartInstant: "2026-01-15T20:00:00.000000000Z", ChallengeMapID: 501, KeystoneLevel: 12})
	if err != nil {
		t.Fatal(err)
	}
	eventID, err := session.ClientEventID(session.EventIDParams{ClientRunID: runID, CharacterGUID: guidGamma, DeathInstant: "2026-01-15T20:00:02.000100000Z"})
	if err != nil {
		t.Fatal(err)
	}
	golden := `{"clientEventId":"` + eventID + `","characterGuid":"` + guidGamma + `","deathInstant":"2026-01-15T20:00:02.000100000Z","ordinal":0,` +
		`"run":{"clientRunId":"` + runID + `","challengeModeStartInstant":"2026-01-15T20:00:00.000000000Z","challengeMapId":501,"keystoneLevel":12},` +
		`"encounter":null,"causes":[{"rank":1,"sourceType":"environmental","environmentalType":"Falling","amount":105000,"overkill":5000,"confidence":"high"}]}`

	eventBytes := func(body []byte) string {
		t.Helper()
		var req struct {
			Events []json.RawMessage `json:"events"`
		}
		if err := json.Unmarshal(body, &req); err != nil || len(req.Events) != 1 {
			t.Fatalf("body: %v", err)
		}
		lower := strings.ToLower(string(body))
		for _, banned := range []string{"yeet", "possible", "category", "hint", "review", "ignored"} {
			if strings.Contains(lower, banned) {
				t.Fatalf("upload body contains %q: %s", banned, body)
			}
		}
		return string(req.Events[0])
	}
	bodies := ingest.recorded()
	if len(bodies) != 1 || eventBytes(bodies[0]) != golden {
		t.Fatalf("uploaded event:\n%s\nwant:\n%s", eventBytes(bodies[0]), golden)
	}

	// ignore → restore → (re)send, then requeue after a second needs_review:
	// the event bytes never change.
	for _, args := range [][]string{{"ignore", fmt.Sprint(item.EventID), "--reason", "checking"}, {"restore", fmt.Sprint(item.EventID)}} {
		if _, errOut, code := runCLI(t, runReview, append(args, "--db-path", dbPath), env); code != exitOK {
			t.Fatalf("%v: %s", args, errOut)
		}
	}
	if _, errOut, code := runCLI(t, runRetry, []string{"--db-path", dbPath}, env); code != exitOK {
		t.Fatalf("retry: %s", errOut)
	}
	ingest.set(func(f *reviewIngest) { delete(f.outcomes, guidGamma) })
	if _, _, code := runCLI(t, runReview, []string{"requeue", fmt.Sprint(item.EventID), "--db-path", dbPath}, env); code != exitOK {
		t.Fatal("requeue failed")
	}
	if _, errOut, code := runCLI(t, runRetry, []string{"--db-path", dbPath}, env); code != exitOK {
		t.Fatalf("retry: %s", errOut)
	}
	bodies = ingest.recorded()
	if len(bodies) != 3 {
		t.Fatalf("requests = %d, want 3", len(bodies))
	}
	for i, b := range bodies {
		if got := eventBytes(b); got != golden {
			t.Fatalf("request %d event changed:\n%s", i+1, got)
		}
	}
	if d := itemsByGUID(t, db)[guidGamma][0].Disposition; d != storage.DispositionUploaded {
		t.Fatalf("final disposition = %s", d)
	}
	assertNoSilentLoss(t, db)
}

func TestReviewWithoutDatabaseFails(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.db")
	_, errOut, code := runCLI(t, runReview, []string{"--db-path", missing}, nil)
	if code == exitOK || !strings.Contains(errOut, "no companion database") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("review created a database")
	}
}
