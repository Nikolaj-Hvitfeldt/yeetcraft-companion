package appservice

import (
	"strings"
	"testing"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/uploader"
)

func TestMapCapture(t *testing.T) {
	committed := time.Now().Add(-3 * time.Minute)
	cs := storage.CaptureStatus{LastCommitAt: &committed}
	tests := []struct {
		name string
		rt   runtimeState
		want string
	}{
		{"setup", runtimeState{}, CaptureSetupNeeded},
		{"paused wins over error", runtimeState{Configured: true, Paused: true, CaptureErr: "x"}, CapturePaused},
		{"error", runtimeState{Configured: true, Running: true, CaptureErr: "open: denied"}, CaptureError},
		{"waiting", runtimeState{Configured: true, Running: true, WaitingForLog: true}, CaptureWaitingForLog},
		{"starting", runtimeState{Configured: true, Running: true}, CaptureStarting},
		{"monitoring", runtimeState{Configured: true, Running: true, Polled: true, CurrentFile: `C:\Logs\WoWCombatLog.txt`}, CaptureMonitoring},
	}
	for _, tt := range tests {
		h := mapCapture(tt.rt, `C:\Logs`, cs)
		if h.State != tt.want {
			t.Errorf("%s: state = %s, want %s", tt.name, h.State, tt.want)
		}
		assertNoConnected(t, h)
	}
}

func TestMapSync(t *testing.T) {
	cfg := runtimeState{Configured: true, Running: true}
	earlier := time.Now().Add(-time.Hour)
	later := time.Now().Add(-time.Minute)
	counts := func(kv ...any) map[string]int {
		m := map[string]int{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1].(int)
		}
		return m
	}
	tests := []struct {
		name    string
		rt      runtimeState
		enabled bool
		us      storage.UploadStatus
		want    string
	}{
		{"not configured", runtimeState{}, true, storage.UploadStatus{}, SyncOff},
		{"upload off", cfg, false, storage.UploadStatus{Counts: counts(storage.UploadStatePending, 2)}, SyncOff},
		{"missing key", runtimeState{Configured: true, UploadErr: "No companion key"}, true, storage.UploadStatus{}, SyncMisconfig},
		{"401 pause", cfg, true, storage.UploadStatus{PausedCode: "invalid_api_key", Counts: counts(storage.UploadStatePending, 1)}, SyncAuthPaused},
		{"tls pause", cfg, true, storage.UploadStatus{PausedCode: uploader.CodeTLSCertificateInvalid}, SyncAuthPaused},
		{"monitor paused", runtimeState{Configured: true, Paused: true}, true, storage.UploadStatus{Counts: counts(storage.UploadStatePending, 1)}, SyncPaused},
		{"retrying after error", cfg, true, storage.UploadStatus{Counts: counts(storage.UploadStatePending, 3), LastErrorCode: "network_error", LastErrorAt: &later, LastSuccessAt: &earlier}, SyncRetrying},
		{"old error, now sending", cfg, true, storage.UploadStatus{Counts: counts(storage.UploadStatePending, 1), LastErrorCode: "network_error", LastErrorAt: &earlier, LastSuccessAt: &later}, SyncSending},
		{"needs review", cfg, true, storage.UploadStatus{Counts: counts(storage.UploadStateUploaded, 4, storage.UploadStateNeedsReview, 1)}, SyncAttention},
		{"up to date", cfg, true, storage.UploadStatus{Counts: counts(storage.UploadStateUploaded, 4), LastSuccessAt: &later}, SyncUpToDate},
		{"nothing yet", cfg, true, storage.UploadStatus{Counts: counts()}, SyncNothingYet},
	}
	for _, tt := range tests {
		if tt.us.Counts == nil {
			tt.us.Counts = map[string]int{}
		}
		h := mapSync(tt.rt, tt.enabled, tt.us)
		if h.State != tt.want {
			t.Errorf("%s: state = %s, want %s (%s)", tt.name, h.State, tt.want, h.Detail)
		}
		assertNoConnected(t, h)
		if h.State != SyncUpToDate && strings.Contains(strings.ToLower(h.Label), "up to date") {
			t.Errorf("%s: only acknowledged rows may say up to date", tt.name)
		}
	}
}

// UX rule (plan §12): never show "Connected" as a proxy for "data is safe".
func assertNoConnected(t *testing.T, h Health) {
	t.Helper()
	if strings.Contains(strings.ToLower(h.Label+h.Detail), "connected") {
		t.Errorf("status %q uses 'connected': %q", h.State, h.Label+" "+h.Detail)
	}
}

func TestTrayLine(t *testing.T) {
	v := StatusView{Configured: true, Capture: CaptureView{Health: Health{Label: "Monitoring"}}, Sync: SyncView{Health: Health{Label: "Up to date"}}, Review: ReviewSummaryView{NeedsReview: 2}}
	if got := v.TrayLine(); got != "Capture: Monitoring · Sync: Up to date · 2 to review" {
		t.Fatalf("tray line = %q", got)
	}
}
