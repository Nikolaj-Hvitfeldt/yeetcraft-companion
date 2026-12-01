package uploader

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/contracttest"
)

const testAPIKey = "test-companion-key-7f3a"

// mockIngest is an in-memory stand-in for the Phase 3 ingest endpoint. It
// implements the contract's server behavior that the uploader depends on:
// auth, strict request validation, batchId replay and conflict, per-event
// duplicate detection by immutable fingerprint, and ordered results.
type mockIngest struct {
	t   *testing.T
	srv *httptest.Server

	requestSchema  *contracttest.Schema
	responseSchema *contracttest.Schema

	mu        sync.Mutex
	requests  []recordedRequest
	batches   map[string]storedBatch
	events    map[string]storedEvent
	committed int // canonical rows created; the aggregate the server would count
	idCounter int
	lastID    string
	// forgetBatches models a server whose batch replay record is gone, so a
	// resend is deduplicated per event (duplicate) instead of replayed.
	forgetBatches bool

	needsReviewGUIDs map[string]string // characterGuid → needs_review code
	rejectEvents     map[string]string // clientEventId → rejected code
	// before runs first for request n (0-based); returning true means it wrote
	// the response itself (failure injection).
	before func(n int, w http.ResponseWriter, r *http.Request) bool
	// afterCommit runs after the batch committed, before the response is
	// written (for "timeout after commit").
	afterCommit func(n int)
}

type recordedRequest struct {
	BatchID string
	Body    []byte
	Header  http.Header
}

type storedBatch struct {
	bodyHash [32]byte
	response []byte
}

type storedEvent struct {
	fingerprint   string
	serverEventID string
}

func newMockIngest(t *testing.T) *mockIngest {
	t.Helper()
	m := &mockIngest{
		t:                t,
		batches:          map[string]storedBatch{},
		events:           map[string]storedEvent{},
		needsReviewGUIDs: map[string]string{},
		rejectEvents:     map[string]string{},
	}
	// Every request (and every mock response) is checked against the canonical
	// schemas whenever a Yeetcraft checkout is available.
	if c := contracttest.Lookup(t); c != nil {
		m.withCanonicalSchemas(c)
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

// withCanonicalSchemas makes the mock validate every request and its own
// responses against the canonical contract schemas (skips without a checkout).
func (m *mockIngest) withCanonicalSchemas(c *contracttest.Contract) {
	m.requestSchema = c.Schema(m.t, "schema/ingest-batch-request.schema.json")
	m.responseSchema = c.Schema(m.t, "schema/ingest-batch-response.schema.json")
}

func (m *mockIngest) requestCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.requests)
}

func (m *mockIngest) request(i int) recordedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requests[i]
}

func (m *mockIngest) committedRows() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.committed
}

// preload stores events as already accepted by an earlier upload.
func (m *mockIngest) preload(events ...DeathEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ev := range events {
		m.nextServerID()
		m.events[ev.ClientEventID] = storedEvent{fingerprint: fingerprint(ev), serverEventID: m.lastID}
		m.committed++
	}
}

func fingerprint(ev DeathEvent) string {
	ev.Category = ""
	raw, _ := json.Marshal(ev)
	return string(raw)
}

func (m *mockIngest) nextServerID() string {
	m.idCounter++
	m.lastID = fmt.Sprintf("d4000004-0004-4000-8000-%012d", m.idCounter)
	return m.lastID
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, ErrorResponse{Error: ErrorBody{Code: code, Message: "mock " + code}})
}

func (m *mockIngest) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	m.mu.Lock()
	n := len(m.requests)
	var probe struct {
		BatchID string `json:"batchId"`
	}
	_ = json.Unmarshal(body, &probe)
	m.requests = append(m.requests, recordedRequest{BatchID: probe.BatchID, Body: body, Header: r.Header.Clone()})
	before := m.before
	m.mu.Unlock()

	if r.Method != http.MethodPost || r.URL.Path != EndpointPath {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	if before != nil && before(n, w, r) {
		return
	}
	switch key := r.Header.Get("X-API-Key"); {
	case key == "":
		writeError(w, http.StatusUnauthorized, "missing_api_key")
		return
	case key != testAPIKey:
		writeError(w, http.StatusUnauthorized, "invalid_api_key")
		return
	}
	if r.Header.Get("Content-Type") != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type")
		return
	}
	if m.requestSchema != nil {
		if err := m.requestSchema.ValidateJSON(body); err != nil {
			m.t.Errorf("request %d violates the canonical request schema: %v", n, err)
			writeError(w, http.StatusUnprocessableEntity, "schema_validation_failed")
			return
		}
	}
	req, err := DecodeRequest(body)
	if err != nil {
		m.t.Errorf("request %d fails contract validation: %v", n, err)
		writeError(w, http.StatusUnprocessableEntity, "schema_validation_failed")
		return
	}

	m.mu.Lock()
	hash := sha256.Sum256(body)
	if stored, ok := m.batches[req.BatchID]; ok && !m.forgetBatches {
		m.mu.Unlock()
		if stored.bodyHash != hash {
			writeError(w, http.StatusConflict, "batch_conflict")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(stored.response)
		return
	}

	// Conflicts reject the whole request before anything commits.
	for _, ev := range req.Events {
		if existing, ok := m.events[ev.ClientEventID]; ok && existing.fingerprint != fingerprint(ev) {
			m.mu.Unlock()
			writeError(w, http.StatusConflict, "event_id_conflict")
			return
		}
	}

	resp := BatchResponse{SchemaVersion: 1, BatchID: req.BatchID}
	for _, ev := range req.Events {
		result := EventResult{ClientEventID: ev.ClientEventID}
		switch {
		case m.rejectEvents[ev.ClientEventID] != "":
			result.Outcome, result.Code = "rejected", m.rejectEvents[ev.ClientEventID]
		case m.needsReviewGUIDs[ev.CharacterGUID] != "":
			result.Outcome, result.Code = "needs_review", m.needsReviewGUIDs[ev.CharacterGUID]
		default:
			if existing, ok := m.events[ev.ClientEventID]; ok {
				result.Outcome, result.Code, result.ServerEventID = "duplicate", "duplicate", existing.serverEventID
			} else {
				id := m.nextServerID()
				m.events[ev.ClientEventID] = storedEvent{fingerprint: fingerprint(ev), serverEventID: id}
				m.committed++
				result.Outcome, result.Code, result.ServerEventID = "accepted", "accepted", id
			}
		}
		resp.Results = append(resp.Results, result)
	}
	raw, _ := json.Marshal(resp)
	if m.responseSchema != nil {
		if err := m.responseSchema.ValidateJSON(raw); err != nil {
			m.t.Errorf("mock response violates the canonical response schema: %v", err)
		}
	}
	m.batches[req.BatchID] = storedBatch{bodyHash: hash, response: raw}
	after := m.afterCommit
	m.mu.Unlock()

	if after != nil {
		after(n)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}
