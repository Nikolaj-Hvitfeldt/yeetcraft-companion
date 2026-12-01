// Package appservice is the desktop companion's application layer: settings
// and the credential store, first-run setup validation, the capture and
// upload loops, status mapping, review actions, retention, and diagnostics.
//
// It is the only thing the Wails shell talks to, and it has no Wails or GUI
// dependency, so everything here is tested with `go test ./...`. Parsing,
// persistence, and upload logic stay in their own packages; this layer wires
// them together and turns their state into views.
package appservice

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// AppDirName is the per-user data directory name under %LOCALAPPDATA%.
const AppDirName = "YeetcraftCompanion"

// EnvDataDir overrides the data directory (tests, smoke runs, portable use).
const EnvDataDir = "YEETCRAFT_COMPANION_DATA_DIR"

// Paths are the desktop app's files. Everything lives in the per-user
// app-data directory, never next to the executable, so an upgrade or an
// uninstall that replaces the program never touches the database.
type Paths struct {
	Dir         string
	Config      string
	DB          string
	LogDir      string
	Diagnostics string
}

// PathsIn returns the layout under dir.
func PathsIn(dir string) Paths {
	return Paths{
		Dir:         dir,
		Config:      filepath.Join(dir, "config.json"),
		DB:          filepath.Join(dir, "companion.db"),
		LogDir:      filepath.Join(dir, "logs"),
		Diagnostics: filepath.Join(dir, "diagnostics"),
	}
}

// DefaultPaths resolves %LOCALAPPDATA%\YeetcraftCompanion (or EnvDataDir).
// Local, not Roaming: the database and logs belong to this PC.
func DefaultPaths(lookup func(string) (string, bool)) (Paths, error) {
	if dir, ok := lookup(EnvDataDir); ok && strings.TrimSpace(dir) != "" {
		return PathsIn(strings.TrimSpace(dir)), nil
	}
	if dir, ok := lookup("LOCALAPPDATA"); ok && strings.TrimSpace(dir) != "" {
		return PathsIn(filepath.Join(strings.TrimSpace(dir), AppDirName)), nil
	}
	dir, err := os.UserCacheDir() // %LOCALAPPDATA% on Windows
	if err != nil {
		return Paths{}, fmt.Errorf("find the per-user app-data directory: %w", err)
	}
	return PathsIn(filepath.Join(dir, AppDirName)), nil
}

// SettingsVersion is the config.json format version.
const SettingsVersion = 1

// DefaultRetentionDays bounds how long acknowledged history stays locally.
const DefaultRetentionDays = 90

// Settings is config.json. It never holds the companion key (that lives in
// Windows Credential Manager) and is safe to show in diagnostics except for
// the tracked GUIDs, which diagnostics count instead of listing.
type Settings struct {
	Version int `json:"version"`
	// LogsDir is the WoW Logs folder; capture follows the newest
	// WoWCombatLog*.txt in it.
	LogsDir string `json:"logsDir"`
	// APIBaseURL enables upload when set.
	APIBaseURL string `json:"apiBaseUrl,omitempty"`
	// WebsiteURL is what the tray's "Open Yeetcraft" opens.
	WebsiteURL     string   `json:"websiteUrl,omitempty"`
	TrackedGUIDs   []string `json:"trackedGuids"`
	LogTimezone    string   `json:"logTimezone"`
	InstallationID string   `json:"installationId"`
	RetentionDays  int      `json:"retentionDays"`
	// Paused survives a restart: a paused companion stays paused.
	Paused bool `json:"paused"`
}

// UploadEnabled reports whether an API URL is configured.
func (s Settings) UploadEnabled() bool { return strings.TrimSpace(s.APIBaseURL) != "" }

// ErrSettingsCorrupt means config.json exists but cannot be read; it is moved
// aside and setup runs again.
var ErrSettingsCorrupt = errors.New("settings file unreadable")

// LoadSettings reads config.json. A missing file returns nil, nil (first run).
func LoadSettings(path string) (*Settings, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read settings: %w", err)
	}
	var s Settings
	if err := json.Unmarshal(raw, &s); err != nil || s.Version < 1 || s.Version > SettingsVersion {
		bad := path + ".unreadable"
		_ = os.Remove(bad)
		_ = os.Rename(path, bad)
		return nil, fmt.Errorf("%w (moved to %s)", ErrSettingsCorrupt, filepath.Base(bad))
	}
	if s.RetentionDays <= 0 {
		s.RetentionDays = DefaultRetentionDays
	}
	return &s, nil
}

// SaveSettings writes config.json atomically (temp file + rename).
func SaveSettings(path string, s Settings) error {
	s.Version = SettingsVersion
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("encode settings: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create settings directory: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return fmt.Errorf("write settings: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("replace settings: %w", err)
	}
	return nil
}

// newInstallationID returns a random lowercase UUID v4. It is sent as the
// contract's optional diagnostics-only installationId; it is never a hash
// input or a credential.
func newInstallationID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
