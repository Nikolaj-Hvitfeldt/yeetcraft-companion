package appservice

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testGUID  = "Player-9999-00000001"
	testGUID2 = "Player-9999-00000002"
	testKey   = "synthetic-companion-key-0123456789abcdef"
)

func fieldMessages(errs []FieldError) map[string]string {
	out := map[string]string{}
	for _, e := range errs {
		out[e.Field] = e.Message
	}
	return out
}

func TestValidateSetup(t *testing.T) {
	logsDir := t.TempDir()
	logFile := filepath.Join(logsDir, "WoWCombatLog-011526_200000.txt")
	if err := os.WriteFile(logFile, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(logsDir, "notes.txt")
	os.WriteFile(other, nil, 0o600)

	valid := SetupInput{
		LogPath:      logsDir,
		APIBaseURL:   "https://ingest.example.test/",
		APIKey:       testKey,
		TrackedGUIDs: testGUID + "\n" + testGUID2 + " ,",
		LogTimezone:  "Europe/Copenhagen",
		WebsiteURL:   "https://yeetcraft.example.test",
	}
	tests := []struct {
		name      string
		mutate    func(*SetupInput)
		storedKey bool
		wantField string
		check     func(t *testing.T, s Settings, key string)
	}{
		{name: "valid", check: func(t *testing.T, s Settings, key string) {
			if s.LogsDir != logsDir || s.APIBaseURL != "https://ingest.example.test" || len(s.TrackedGUIDs) != 2 || key != testKey {
				t.Fatalf("settings = %+v key=%v", s, key != "")
			}
			if s.InstallationID == "" || s.RetentionDays != DefaultRetentionDays {
				t.Fatalf("defaults missing: %+v", s)
			}
		}},
		{name: "combat log file resolves to its folder", mutate: func(in *SetupInput) { in.LogPath = `"` + logFile + `"` },
			check: func(t *testing.T, s Settings, _ string) {
				if s.LogsDir != logsDir {
					t.Fatalf("LogsDir = %q", s.LogsDir)
				}
			}},
		{name: "missing folder", mutate: func(in *SetupInput) { in.LogPath = filepath.Join(logsDir, "nope") }, wantField: FieldLogPath},
		{name: "empty folder", mutate: func(in *SetupInput) { in.LogPath = " " }, wantField: FieldLogPath},
		{name: "not a combat log", mutate: func(in *SetupInput) { in.LogPath = other }, wantField: FieldLogPath},
		{name: "no characters", mutate: func(in *SetupInput) { in.TrackedGUIDs = " , " }, wantField: FieldTrackedGUIDs},
		{name: "bad guid", mutate: func(in *SetupInput) { in.TrackedGUIDs = "TrackedAlpha-Realm" }, wantField: FieldTrackedGUIDs},
		{name: "timezone required", mutate: func(in *SetupInput) { in.LogTimezone = "" }, wantField: FieldLogTimezone},
		{name: "unknown timezone", mutate: func(in *SetupInput) { in.LogTimezone = "Mars/Olympus" }, wantField: FieldLogTimezone},
		{name: "plain http off loopback", mutate: func(in *SetupInput) { in.APIBaseURL = "http://ingest.example.test" }, wantField: FieldAPIBaseURL},
		{name: "url with query", mutate: func(in *SetupInput) { in.APIBaseURL = "https://ingest.example.test/?x=1" }, wantField: FieldAPIBaseURL},
		{name: "loopback http allowed", mutate: func(in *SetupInput) { in.APIBaseURL = "http://127.0.0.1:18080" }},
		{name: "key required", mutate: func(in *SetupInput) { in.APIKey = "" }, wantField: FieldAPIKey},
		{name: "stored key kept", mutate: func(in *SetupInput) { in.APIKey = "" }, storedKey: true,
			check: func(t *testing.T, _ Settings, key string) {
				if key != "" {
					t.Fatal("no new key expected")
				}
			}},
		{name: "short key", mutate: func(in *SetupInput) { in.APIKey = "too-short" }, wantField: FieldAPIKey},
		{name: "key with space", mutate: func(in *SetupInput) { in.APIKey = "synthetic companion key 0123456789abcdef" }, wantField: FieldAPIKey},
		{name: "capture only", mutate: func(in *SetupInput) { in.APIBaseURL, in.APIKey = "", "" },
			check: func(t *testing.T, s Settings, key string) {
				if s.UploadEnabled() || key != "" {
					t.Fatalf("upload should be off: %+v", s)
				}
			}},
		{name: "key without url", mutate: func(in *SetupInput) { in.APIBaseURL = "" }, wantField: FieldAPIBaseURL},
		{name: "bad website", mutate: func(in *SetupInput) { in.WebsiteURL = "javascript:alert(1)" }, wantField: FieldWebsiteURL},
		{name: "retention bounds", mutate: func(in *SetupInput) { in.RetentionDays = -3 }, wantField: FieldRetentionDays},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := valid
			if tt.mutate != nil {
				tt.mutate(&in)
			}
			s, key, errs := ValidateSetup(in, tt.storedKey, nil)
			msgs := fieldMessages(errs)
			if tt.wantField != "" {
				if msgs[tt.wantField] == "" {
					t.Fatalf("want error on %s, got %v", tt.wantField, errs)
				}
				if strings.Contains(msgs[tt.wantField], in.APIKey) && in.APIKey != "" {
					t.Fatal("error message echoes the key")
				}
				return
			}
			if len(errs) > 0 {
				t.Fatalf("unexpected errors: %v", errs)
			}
			if tt.check != nil {
				tt.check(t, s, key.Reveal())
			}
		})
	}
}

// Picking the WoW folder one level too high resolves to its Logs folder; an
// unrelated empty folder is refused instead of waiting forever for a log.
func TestValidateSetupResolvesLogsFolder(t *testing.T) {
	root := filepath.Join(t.TempDir(), "World of Warcraft")
	logs := filepath.Join(root, "_retail_", "Logs")
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	unrelated := t.TempDir()
	for _, tt := range []struct {
		pick, want string
		ok         bool
	}{
		{root, logs, true},
		{filepath.Join(root, "_retail_"), logs, true},
		{logs, logs, true}, // empty, but named Logs: WoW has not logged yet
		{unrelated, "", false},
	} {
		s, _, errs := ValidateSetup(SetupInput{LogPath: tt.pick, TrackedGUIDs: testGUID, LogTimezone: "UTC"}, false, nil)
		msg := fieldMessages(errs)[FieldLogPath]
		if tt.ok && (msg != "" || s.LogsDir != tt.want) {
			t.Errorf("pick %s: LogsDir=%q err=%q, want %q", tt.pick, s.LogsDir, msg, tt.want)
		}
		if !tt.ok && msg == "" {
			t.Errorf("pick %s: want a logPath error", tt.pick)
		}
	}
}

func TestValidateSetupKeepsInstallationAndPause(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Logs")
	os.MkdirAll(dir, 0o700)
	existing := &Settings{InstallationID: "11111111-2222-4333-8444-555555555555", Paused: true, RetentionDays: 30}
	s, _, errs := ValidateSetup(SetupInput{LogPath: dir, TrackedGUIDs: testGUID, LogTimezone: "UTC"}, false, existing)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	if s.InstallationID != existing.InstallationID || !s.Paused || s.RetentionDays != 30 {
		t.Fatalf("settings = %+v", s)
	}
}

func TestSettingsRoundTripAndCorruptFile(t *testing.T) {
	p := PathsIn(t.TempDir())
	if s, err := LoadSettings(p.Config); s != nil || err != nil {
		t.Fatalf("first run = %v, %v", s, err)
	}
	want := Settings{LogsDir: `C:\WoW\Logs`, TrackedGUIDs: []string{testGUID}, LogTimezone: "UTC", RetentionDays: 14}
	if err := SaveSettings(p.Config, want); err != nil {
		t.Fatal(err)
	}
	got, err := LoadSettings(p.Config)
	if err != nil || got.LogsDir != want.LogsDir || got.RetentionDays != 14 || got.Version != SettingsVersion {
		t.Fatalf("round trip = %+v, %v", got, err)
	}
	os.WriteFile(p.Config, []byte("{not json"), 0o600)
	if _, err := LoadSettings(p.Config); err == nil {
		t.Fatal("corrupt settings must error")
	}
	if _, err := os.Stat(p.Config + ".unreadable"); err != nil {
		t.Fatal("corrupt file should be set aside")
	}
	if s, err := LoadSettings(p.Config); s != nil || err != nil {
		t.Fatalf("after set-aside = %v, %v", s, err)
	}
}

func TestDefaultPathsUseLocalAppData(t *testing.T) {
	p, err := DefaultPaths(mapLookup(map[string]string{"LOCALAPPDATA": `C:\Users\someone\AppData\Local`}))
	if err != nil {
		t.Fatal(err)
	}
	if p.DB != filepath.Join(`C:\Users\someone\AppData\Local`, AppDirName, "companion.db") {
		t.Fatalf("db path = %s", p.DB)
	}
	p, _ = DefaultPaths(mapLookup(map[string]string{EnvDataDir: "X", "LOCALAPPDATA": "Y"}))
	if p.Dir != "X" {
		t.Fatalf("override ignored: %s", p.Dir)
	}
}

func TestDiscoverFromFindsNewestLog(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(b, "WoWCombatLog-011526_200000.txt"), []byte("x"), 0o600)
	got := discoverFrom([]string{a, b, b, filepath.Join(a, "missing")})
	if len(got) != 2 || got[0].Dir != filepath.Clean(b) || got[0].NewestLog == "" || got[1].NewestLog != "" {
		t.Fatalf("candidates = %+v", got)
	}
}

func TestMemoryCredentialsRoundTrip(t *testing.T) {
	testCredentialStore(t, &MemoryCredentials{})
}

func testCredentialStore(t *testing.T, store CredentialStore) {
	t.Helper()
	if _, ok, err := store.Load(); ok || err != nil {
		t.Fatalf("empty store: ok=%v err=%v", ok, err)
	}
	if err := store.Save(testKey); err != nil {
		t.Fatal(err)
	}
	key, ok, err := store.Load()
	if err != nil || !ok || key.Reveal() != testKey {
		t.Fatalf("load after save: ok=%v err=%v match=%v", ok, err, key.Reveal() == testKey)
	}
	if err := store.Delete(); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(); err != nil {
		t.Fatalf("second delete: %v", err)
	}
	if _, ok, _ := store.Load(); ok {
		t.Fatal("key still present after delete")
	}
}
