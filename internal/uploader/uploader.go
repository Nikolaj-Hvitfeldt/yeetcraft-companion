package uploader

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/config"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
)

// Defaults chosen for a Render free-tier backend that may sleep. They are
// recorded in docs/IMPLEMENTATION_PLAN.md §7.2.
const (
	// DefaultRequestTimeout covers a cold start (Render documents spin-up of
	// up to about a minute) plus the ingest transaction.
	DefaultRequestTimeout = 90 * time.Second
	// DefaultLeaseMargin is added to the request timeout to form the lease on
	// in-flight uploads, so a live worker always finishes before its lease
	// expires and a crashed worker's batch is reclaimed soon after.
	DefaultLeaseMargin    = 60 * time.Second
	DefaultMaxBatchEvents = 25
	DefaultIdlePoll       = 5 * time.Second
	DefaultBackoffBase    = 5 * time.Second
	DefaultBackoffMax     = 15 * time.Minute
	DefaultMaxRetryAfter  = time.Hour
	// DefaultMaxBatchAttempts and DefaultMaxBatchAge bound retries of one
	// batch. Only when both are reached (at least this many attempts, first
	// sent at least this long ago) does the batch move to needs_review with
	// local_retry_exhausted, so a batch the server never acknowledges cannot
	// hold back every later death. Both must hold so that a computer that was
	// off or offline for a weekend (few attempts, old batch) or a short burst
	// of fast retries (many attempts, young batch) does not trip it. With the
	// default backoff, 30 attempts take about 4.5 hours of failures.
	DefaultMaxBatchAttempts = 30
	DefaultMaxBatchAge      = 6 * time.Hour
)

// Backoff is capped exponential backoff with equal jitter.
type Backoff struct {
	Base time.Duration
	Max  time.Duration
}

// Delay returns the wait before the next attempt after `attempt` failed
// attempts (1-based). jitter in [0,1) spreads the result over [d/2, d).
func (b Backoff) Delay(attempt int, jitter float64) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := b.Base
	for i := 1; i < attempt && d < b.Max; i++ {
		d *= 2
	}
	if d > b.Max {
		d = b.Max
	}
	if jitter < 0 {
		jitter = 0
	}
	if jitter >= 1 {
		jitter = 0.999999
	}
	half := d / 2
	return half + time.Duration(jitter*float64(d-half))
}

// Config configures an Uploader. APIKey is a redacting config.Secret, so
// printing a Config (or a panic that does) never shows the credential.
type Config struct {
	BaseURL        string
	APIKey         config.Secret
	InstallationID string
	UserAgent      string
	RequestTimeout time.Duration
	Lease          time.Duration
	MaxBatchEvents int
	IdlePoll       time.Duration
	Backoff        Backoff
	MaxRetryAfter  time.Duration
	// MaxBatchAttempts and MaxBatchAge: see DefaultMaxBatchAttempts.
	MaxBatchAttempts int
	MaxBatchAge      time.Duration
}

func (c Config) withDefaults() Config {
	if c.RequestTimeout <= 0 {
		c.RequestTimeout = DefaultRequestTimeout
	}
	if c.Lease <= 0 {
		c.Lease = c.RequestTimeout + DefaultLeaseMargin
	}
	if c.MaxBatchEvents <= 0 {
		c.MaxBatchEvents = DefaultMaxBatchEvents
	}
	if c.MaxBatchEvents > MaxEventsPerBatch {
		c.MaxBatchEvents = MaxEventsPerBatch
	}
	if c.IdlePoll <= 0 {
		c.IdlePoll = DefaultIdlePoll
	}
	if c.Backoff.Base <= 0 {
		c.Backoff.Base = DefaultBackoffBase
	}
	if c.Backoff.Max <= 0 {
		c.Backoff.Max = DefaultBackoffMax
	}
	if c.MaxRetryAfter <= 0 {
		c.MaxRetryAfter = DefaultMaxRetryAfter
	}
	if c.MaxBatchAttempts <= 0 {
		c.MaxBatchAttempts = DefaultMaxBatchAttempts
	}
	if c.MaxBatchAge <= 0 {
		c.MaxBatchAge = DefaultMaxBatchAge
	}
	return c
}

// Uploader drains the SQLite outbox to the ingest API. Capture and upload are
// separate stages: the uploader only reads persisted events and never holds a
// database transaction across a network call.
type Uploader struct {
	db     *storage.DB
	client *Client
	cfg    Config
	now    func() time.Time
	random io.Reader
	jitter func() float64
	logf   func(format string, args ...any)
}

// Option customizes an Uploader (mainly for tests).
type Option func(*Uploader)

// WithClock overrides the wall clock.
func WithClock(now func() time.Time) Option { return func(u *Uploader) { u.now = now } }

// WithJitter overrides the backoff jitter source (values in [0,1)).
func WithJitter(jitter func() float64) Option { return func(u *Uploader) { u.jitter = jitter } }

// WithLogger sets a printf-style diagnostic logger. Log lines carry batch IDs,
// counts, HTTP statuses, and stable codes only.
func WithLogger(logf func(format string, args ...any)) Option {
	return func(u *Uploader) { u.logf = logf }
}

// New builds an uploader. It fails when the base URL or credential is unusable.
func New(db *storage.DB, cfg Config, opts ...Option) (*Uploader, error) {
	cfg = cfg.withDefaults()
	client, err := NewClient(cfg.BaseURL, cfg.APIKey, cfg.RequestTimeout, cfg.UserAgent)
	if err != nil {
		return nil, err
	}
	// Only the client keeps the key: u.cfg is an unexported field, where fmt
	// would print the Secret's raw value without calling its String method.
	cfg.APIKey = ""
	u := &Uploader{
		db:     db,
		client: client,
		cfg:    cfg,
		now:    func() time.Time { return time.Now().UTC() },
		random: cryptorand.Reader,
		jitter: rand.Float64,
		logf:   func(string, ...any) {},
	}
	for _, opt := range opts {
		opt(u)
	}
	return u, nil
}

// Endpoint returns the ingest URL (safe to print).
func (u *Uploader) Endpoint() string { return u.client.Endpoint() }

// Report results that are not a Disposition string.
const (
	// ResultSplit: a multi-event batch got 409 event_id_conflict; its members
	// went back to pending to be resent in smaller batches.
	ResultSplit = "split"
	// ResultRetryExhausted: a batch the server kept failing to acknowledge
	// moved to needs_review (storage.LocalCodeRetryExhausted).
	ResultRetryExhausted = "retry_exhausted"
)

// Report describes one RunOnce pass.
type Report struct {
	// Result is "idle", "paused", "busy", a Disposition string, ResultSplit,
	// or ResultRetryExhausted.
	Result        string
	BatchID       string
	Attempt       int
	Resumed       bool
	Events        int
	HTTPStatus    int
	Code          string
	NextAttemptAt time.Time
	Outcomes      map[string]int
}

// Progressed reports whether the pass finished a batch, so another pass may
// find more work immediately.
func (r Report) Progressed() bool {
	switch r.Result {
	case Acknowledged.String(), Review.String(), Reject.String(), ResultSplit, ResultRetryExhausted:
		return true
	}
	return false
}

// RunOnce claims at most one batch, sends it, and records the outcome.
func (u *Uploader) RunOnce(ctx context.Context) (Report, error) {
	if code, paused, err := u.db.UploadPause(ctx); err != nil {
		return Report{}, err
	} else if paused {
		return Report{Result: "paused", Code: code}, nil
	}

	claimed, err := u.db.ClaimUploadBatch(ctx, storage.ClaimOptions{
		Now:       u.now(),
		Lease:     u.cfg.Lease,
		MaxEvents: u.cfg.MaxBatchEvents,
	}, batchBuilder(u.random, u.cfg.InstallationID))
	if err != nil {
		return Report{}, err
	}
	if claimed == nil {
		return Report{Result: "idle"}, nil
	}

	report := Report{
		BatchID: claimed.BatchID,
		Attempt: claimed.Attempt,
		Resumed: claimed.Resumed,
		Events:  len(claimed.ClientEventIDs),
	}
	result := u.client.Send(ctx, claimed.Body, u.now())
	if result.Disposition == Acknowledged {
		sanitizeResponse(result.Response)
		if err := checkResponse(claimed, result.Response); err != nil {
			result = SendResult{Disposition: Retry, HTTPStatus: result.HTTPStatus, Code: CodeInvalidResponse, Message: err.Error()}
		}
	}
	report.Result = result.Disposition.String()
	report.HTTPStatus = result.HTTPStatus
	report.Code = result.Code

	// Record the outcome even if ctx was cancelled mid-request (shutdown).
	dbCtx := context.WithoutCancel(ctx)
	now := u.now()
	failure := storage.BatchFailure{HTTPStatus: result.HTTPStatus, Code: result.Code, Message: result.Message}

	switch result.Disposition {
	case Acknowledged:
		results := make([]storage.EventResult, len(result.Response.Results))
		report.Outcomes = map[string]int{}
		for i, r := range result.Response.Results {
			results[i] = storage.EventResult{ClientEventID: r.ClientEventID, Outcome: r.Outcome, Code: r.Code, ServerEventID: r.ServerEventID}
			report.Outcomes[r.Outcome]++
		}
		err = u.db.AcknowledgeUploadBatch(dbCtx, claimed.BatchID, now, results)
		u.logf("upload: batch %s attempt %d acknowledged: accepted=%d duplicate=%d needs_review=%d rejected=%d",
			claimed.BatchID, claimed.Attempt,
			report.Outcomes[storage.OutcomeAccepted], report.Outcomes[storage.OutcomeDuplicate],
			report.Outcomes[storage.OutcomeNeedsReview], report.Outcomes[storage.OutcomeRejected])
	case Retry:
		if u.retryExhausted(claimed, now, result) {
			report.Result = ResultRetryExhausted
			report.Code = storage.LocalCodeRetryExhausted
			exhausted := storage.BatchFailure{
				HTTPStatus: result.HTTPStatus,
				Code:       storage.LocalCodeRetryExhausted,
				Message: fmt.Sprintf("not acknowledged after %d attempts since %s; last error %s",
					claimed.Attempt, claimed.CreatedAt.UTC().Format(time.RFC3339), describe(result)),
			}
			err = u.db.FailUploadBatch(dbCtx, claimed, now, storage.UploadStateNeedsReview, exhausted)
			u.logf("upload: batch %s gave up after %d attempts (%s); %d events need review (`review requeue` sends them again)",
				claimed.BatchID, claimed.Attempt, describe(result), report.Events)
			break
		}
		next := now.Add(u.retryDelay(claimed.Attempt, result))
		report.NextAttemptAt = next
		err = u.db.RescheduleUploadBatch(dbCtx, claimed, now, next, failure)
		u.logf("upload: batch %s attempt %d not acknowledged (%s); retrying at %s",
			claimed.BatchID, claimed.Attempt, describe(result), next.Format(time.RFC3339))
	case Pause:
		err = u.db.PauseUploads(dbCtx, claimed, now, failure)
		fix := "fix the credential or URL"
		if result.Code == CodeTLSCertificateInvalid {
			fix = "check the server certificate, the system clock, and any TLS-intercepting proxy"
		}
		u.logf("upload: paused after batch %s attempt %d (%s); %s, then run `retry`",
			claimed.BatchID, claimed.Attempt, describe(result), fix)
	case Review:
		if result.Code == CodeEventIDConflict && len(claimed.ClientEventIDs) > 1 {
			// The 409 does not say which event conflicts. Split the batch until
			// the conflicting event is alone, so the valid deaths still upload
			// and only that one waits for review.
			limit := (len(claimed.ClientEventIDs) + 1) / 2
			report.Result = ResultSplit
			err = u.db.SplitUploadBatch(dbCtx, claimed, now, limit, failure)
			u.logf("upload: batch %s conflict (%s); resending its %d events in batches of at most %d to isolate the conflict",
				claimed.BatchID, describe(result), report.Events, limit)
			break
		}
		err = u.db.FailUploadBatch(dbCtx, claimed, now, storage.UploadStateNeedsReview, failure)
		u.logf("upload: batch %s conflict (%s); %d events need review", claimed.BatchID, describe(result), report.Events)
	case Reject:
		err = u.db.FailUploadBatch(dbCtx, claimed, now, storage.UploadStateFailed, failure)
		u.logf("upload: batch %s rejected (%s); %d events quarantined as failed", claimed.BatchID, describe(result), report.Events)
	}
	if errors.Is(err, storage.ErrBatchNotOpen) {
		// Another attempt (after a lease expiry) already finished this batch.
		u.logf("upload: batch %s already finished by another attempt", claimed.BatchID)
		err = nil
	}
	return report, err
}

// CodeEventIDConflict is the 409 code for a known clientEventId whose
// immutable fields differ (contract "Conflicts").
const CodeEventIDConflict = "event_id_conflict"

// retryExhausted reports whether a Retry outcome should end the batch instead
// of rescheduling it. A shutdown interruption never counts.
func (u *Uploader) retryExhausted(claimed *storage.ClaimedBatch, now time.Time, result SendResult) bool {
	if result.Code == CodeInterrupted || claimed.CreatedAt.IsZero() {
		return false
	}
	return claimed.Attempt >= u.cfg.MaxBatchAttempts && now.Sub(claimed.CreatedAt) >= u.cfg.MaxBatchAge
}

// sanitizeResponse strips control characters from server-provided strings
// that are stored and printed (per-event codes and server event IDs).
func sanitizeResponse(resp *BatchResponse) {
	if resp == nil {
		return
	}
	for i := range resp.Results {
		resp.Results[i].Code = SanitizeCode(resp.Results[i].Code)
		resp.Results[i].ServerEventID = SanitizeCode(resp.Results[i].ServerEventID)
	}
}

func (u *Uploader) retryDelay(attempt int, result SendResult) time.Duration {
	if result.Code == CodeInterrupted {
		return 0
	}
	if result.HasRetryAfter {
		d := result.RetryAfter
		if d > u.cfg.MaxRetryAfter {
			d = u.cfg.MaxRetryAfter
		}
		if d < time.Second {
			d = time.Second
		}
		return d
	}
	return u.cfg.Backoff.Delay(attempt, u.jitter())
}

func describe(r SendResult) string {
	if r.HTTPStatus == 0 {
		return r.Code
	}
	return fmt.Sprintf("http %d %s", r.HTTPStatus, r.Code)
}

// checkResponse enforces the contract's 200 cardinality and ordering rules.
func checkResponse(claimed *storage.ClaimedBatch, resp *BatchResponse) error {
	if resp == nil {
		return errors.New("missing response body")
	}
	if resp.SchemaVersion != SchemaVersion {
		return fmt.Errorf("response schemaVersion %d", resp.SchemaVersion)
	}
	if resp.BatchID != claimed.BatchID {
		return errors.New("response batchId does not echo the request")
	}
	if len(resp.Results) != len(claimed.ClientEventIDs) {
		return fmt.Errorf("response has %d results for %d events", len(resp.Results), len(claimed.ClientEventIDs))
	}
	for i, r := range resp.Results {
		if r.ClientEventID != claimed.ClientEventIDs[i] {
			return fmt.Errorf("result %d does not match request order", i)
		}
		switch r.Outcome {
		case storage.OutcomeAccepted, storage.OutcomeDuplicate:
			if !uuidPattern.MatchString(r.ServerEventID) {
				return fmt.Errorf("result %d: %s without serverEventId", i, r.Outcome)
			}
		case storage.OutcomeNeedsReview, storage.OutcomeRejected:
		default:
			return fmt.Errorf("result %d: unknown outcome", i)
		}
		if r.Code == "" || len(r.Code) > 64 {
			return fmt.Errorf("result %d: invalid code", i)
		}
	}
	return nil
}

// Drain runs passes until nothing more can be sent now, or maxBatches passes.
func (u *Uploader) Drain(ctx context.Context, maxBatches int) ([]Report, error) {
	var reports []Report
	for i := 0; i < maxBatches; i++ {
		report, err := u.RunOnce(ctx)
		if err != nil {
			return reports, err
		}
		reports = append(reports, report)
		if !report.Progressed() || ctx.Err() != nil {
			break
		}
	}
	return reports, nil
}

// Run drains the outbox until ctx is cancelled. A new process may carry a
// corrected credential, so a pause recorded by an earlier process is cleared
// at start. Database errors are logged and retried; they never stop capture.
func (u *Uploader) Run(ctx context.Context) {
	if err := u.db.ClearUploadPause(ctx); err != nil {
		u.logf("upload: clear pause: %v", err)
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		report, err := u.RunOnce(ctx)
		if err != nil {
			u.logf("upload: %v", err)
		}
		wait := u.cfg.IdlePoll
		if err == nil && report.Progressed() {
			wait = 0
		}
		timer.Reset(wait)
	}
}
