package appservice

import (
	"fmt"
	"path/filepath"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/review"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/uploader"
)

// Health levels drive the colour of a status card.
const (
	LevelOK    = "ok"
	LevelWarn  = "warn"
	LevelError = "error"
	LevelIdle  = "idle"
)

// Capture states.
const (
	CaptureSetupNeeded   = "setup_needed"
	CapturePaused        = "paused"
	CaptureError         = "error"
	CaptureWaitingForLog = "waiting_for_log"
	CaptureStarting      = "starting"
	CaptureMonitoring    = "monitoring"
)

// Sync states. None of them means "connected": the UX rule (plan §12) is
// that a reachable server is not proof that data is safe, so the only "all
// good" state is computed from acknowledged rows in SQLite.
const (
	SyncOff          = "off"
	SyncMisconfig    = "misconfigured"
	SyncAuthPaused   = "paused_auth"
	SyncPaused       = "paused"
	SyncRetrying     = "retrying"
	SyncSending      = "sending"
	SyncAttention    = "attention"
	SyncUpToDate     = "up_to_date"
	SyncNothingYet   = "nothing_yet"
	timeLayoutForGUI = time.RFC3339
)

// Health is one status card: a stable state, a short label, a sentence of
// detail, and a level.
type Health struct {
	State  string `json:"state"`
	Label  string `json:"label"`
	Detail string `json:"detail"`
	Level  string `json:"level"`
}

// CaptureView is capture health: is the combat log being read and stored?
type CaptureView struct {
	Health
	LogsDir      string `json:"logsDir"`
	CurrentFile  string `json:"currentFile"`
	CurrentRun   string `json:"currentRun"`
	LastEvent    string `json:"lastEvent"`
	LastEventAt  string `json:"lastEventAt"`
	LastCommitAt string `json:"lastCommitAt"`
	Events       int    `json:"events"`
	Held         int    `json:"held"`
	Runs         int    `json:"runs"`
	Untracked    int    `json:"untrackedDeaths"`
	SkippedLines string `json:"skippedLines"`
}

// SyncView is sync health: has Yeetcraft acknowledged what was captured?
type SyncView struct {
	Health
	Endpoint      string `json:"endpoint"`
	Pending       int    `json:"pending"`
	InFlight      int    `json:"inFlight"`
	Uploaded      int    `json:"uploaded"`
	NeedsReview   int    `json:"needsReview"`
	Failed        int    `json:"failed"`
	Ignored       int    `json:"ignored"`
	NextAttemptAt string `json:"nextAttemptAt"`
	LastSuccessAt string `json:"lastSuccessAt"`
	LastError     string `json:"lastError"`
	LastErrorAt   string `json:"lastErrorAt"`
}

// ReviewSummaryView is the review card: items waiting for a person.
type ReviewSummaryView struct {
	NeedsReview   int    `json:"needsReview"`
	Breakdown     string `json:"breakdown"`
	Ignored       int    `json:"ignored"`
	LowConfidence int    `json:"lowConfidence"`
	PossibleYeet  int    `json:"possibleYeet"`
}

// StatusView is the Home screen and the tray tooltip.
type StatusView struct {
	Configured bool              `json:"configured"`
	Paused     bool              `json:"paused"`
	Capture    CaptureView       `json:"capture"`
	Sync       SyncView          `json:"sync"`
	Review     ReviewSummaryView `json:"review"`
	WebsiteURL string            `json:"websiteUrl"`
	UpdatedAt  string            `json:"updatedAt"`
}

// TrayLine is a one-line summary for the tray tooltip.
func (v StatusView) TrayLine() string {
	if !v.Configured {
		return "Yeetcraft Companion: setup needed"
	}
	line := "Capture: " + v.Capture.Label + " · Sync: " + v.Sync.Label
	if v.Review.NeedsReview > 0 {
		line += fmt.Sprintf(" · %d to review", v.Review.NeedsReview)
	}
	return line
}

// runtimeState is what only the running process knows (SQLite knows the rest).
type runtimeState struct {
	Configured    bool
	Paused        bool
	Running       bool
	Polled        bool
	WaitingForLog bool
	CaptureErr    string
	CaptureErrAt  time.Time
	CurrentFile   string
	UploadErr     string
}

// mapCapture turns runtime and SQLite capture state into capture health.
func mapCapture(rt runtimeState, logsDir string, cs storage.CaptureStatus) Health {
	switch {
	case !rt.Configured:
		return Health{CaptureSetupNeeded, "Setup needed", "Finish first-run setup to start reading the combat log.", LevelIdle}
	case rt.Paused:
		return Health{CapturePaused, "Paused",
			"Not reading the combat log. Nothing is lost: on resume capture continues from the last saved position.", LevelWarn}
	case rt.CaptureErr != "":
		return Health{CaptureError, "Capture problem",
			rt.CaptureErr + " (retrying automatically; see Diagnostics).", LevelError}
	case rt.WaitingForLog:
		return Health{CaptureWaitingForLog, "Waiting for a combat log",
			"No WoWCombatLog*.txt in " + logsDir + " yet. Type /combatlog in game (or enable Advanced Combat Logging) to start one.", LevelWarn}
	case !rt.Polled:
		return Health{CaptureStarting, "Starting", "Opening the combat log.", LevelIdle}
	default:
		detail := "Reading " + filepath.Base(rt.CurrentFile) + "."
		if cs.LastCommitAt != nil {
			detail += " Last saved " + humanAgo(*cs.LastCommitAt) + "."
		}
		return Health{CaptureMonitoring, "Monitoring", detail, LevelOK}
	}
}

// mapSync turns SQLite sync state into sync health. It reports "up to date"
// only from acknowledged rows, never from a reachable server.
func mapSync(rt runtimeState, uploadEnabled bool, us storage.UploadStatus) Health {
	c := us.Counts
	pending := c[storage.UploadStatePending] + c[storage.UploadStateUploading]
	attention := c[storage.UploadStateNeedsReview] + c[storage.UploadStateFailed]
	switch {
	case !rt.Configured:
		return Health{SyncOff, "Not set up", "", LevelIdle}
	case rt.UploadErr != "":
		return Health{SyncMisconfig, "Upload not configured", rt.UploadErr + " Deaths stay in the local database until this is fixed in Settings.", LevelError}
	case !uploadEnabled:
		detail := "No Yeetcraft API URL is set, so deaths stay in the local database."
		if pending > 0 {
			detail = deaths(pending) + " stored locally; they upload once an API URL is set."
		}
		return Health{SyncOff, "Upload off", detail, LevelIdle}
	case us.PausedCode != "":
		detail := "Yeetcraft rejected the companion key (" + us.PausedCode + "). Update the key in Settings, then use Retry now."
		if us.PausedCode == uploader.CodeTLSCertificateInvalid {
			detail = "The server certificate could not be verified. Check the PC clock, the API URL, and any antivirus or proxy that inspects HTTPS, then use Retry now."
		}
		if pending > 0 {
			detail += " " + deaths(pending) + " waiting safely in the local database."
		}
		return Health{SyncAuthPaused, "Upload paused", detail, LevelError}
	case rt.Paused && pending > 0:
		return Health{SyncPaused, "Paused", deaths(pending) + " waiting in the local database; they upload after you resume.", LevelWarn}
	case pending > 0 && us.LastErrorCode != "" && (us.LastSuccessAt == nil || (us.LastErrorAt != nil && us.LastErrorAt.After(*us.LastSuccessAt))):
		detail := fmt.Sprintf("%s waiting. The last attempt failed (%s); they are safe locally and retry automatically", deaths(pending), errorLabel(us))
		if us.NextAttemptAt != nil {
			detail += ", next " + humanUntil(*us.NextAttemptAt)
		}
		return Health{SyncRetrying, "Retrying", detail + ".", LevelWarn}
	case pending > 0:
		return Health{SyncSending, fmt.Sprintf("%d waiting to upload", pending), "Captured deaths upload in the background.", LevelWarn}
	case attention > 0:
		return Health{SyncAttention, "Needs review", deaths(attention) + " not accepted as captured; see Review.", LevelWarn}
	case c[storage.UploadStateUploaded] > 0 || us.LastSuccessAt != nil:
		detail := "Every uploadable death captured here has been acknowledged by Yeetcraft."
		if us.LastSuccessAt != nil {
			detail += " Last acknowledgement " + humanAgo(*us.LastSuccessAt) + "."
		}
		return Health{SyncUpToDate, "Up to date", detail, LevelOK}
	default:
		return Health{SyncNothingYet, "Nothing to upload yet", "Deaths of tracked characters in Mythic+ runs upload here once captured.", LevelIdle}
	}
}

func errorLabel(us storage.UploadStatus) string {
	if us.LastErrorStatus != "" && us.LastErrorStatus != "0" {
		return "HTTP " + us.LastErrorStatus + " " + us.LastErrorCode
	}
	return us.LastErrorCode
}

func buildSyncView(h Health, endpoint string, us storage.UploadStatus) SyncView {
	c := us.Counts
	v := SyncView{
		Health:      h,
		Endpoint:    endpoint,
		Pending:     c[storage.UploadStatePending] + c[storage.UploadStateUploading],
		InFlight:    c[storage.UploadStateUploading],
		Uploaded:    c[storage.UploadStateUploaded],
		NeedsReview: c[storage.UploadStateNeedsReview],
		Failed:      c[storage.UploadStateFailed],
		Ignored:     c[storage.UploadStateIgnored],
	}
	v.NextAttemptAt = optTime(us.NextAttemptAt)
	v.LastSuccessAt = optTime(us.LastSuccessAt)
	if us.LastErrorCode != "" {
		v.LastError = errorLabel(us)
		v.LastErrorAt = optTime(us.LastErrorAt)
	}
	return v
}

func buildReviewSummary(s review.Summary) ReviewSummaryView {
	return ReviewSummaryView{
		NeedsReview:   s.TotalNeedsReview(),
		Breakdown:     s.FormatBreakdown(),
		Ignored:       s.Ignored,
		LowConfidence: s.LowConfidence,
		PossibleYeet:  s.PossibleYeet,
	}
}

func optTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(timeLayoutForGUI)
}

// now is swappable in tests.
var now = time.Now

func humanAgo(t time.Time) string {
	d := now().Sub(t)
	switch {
	case d < 0:
		return "just now"
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
}

func humanUntil(t time.Time) string {
	d := t.Sub(now())
	switch {
	case d <= 0:
		return "now"
	case d < time.Minute:
		return fmt.Sprintf("in %d s", int(d.Seconds())+1)
	default:
		return fmt.Sprintf("in %d min", int(d.Minutes())+1)
	}
}

// deaths renders "1 death" / "3 deaths".
func deaths(n int) string {
	if n == 1 {
		return "1 death"
	}
	return fmt.Sprintf("%d deaths", n)
}
