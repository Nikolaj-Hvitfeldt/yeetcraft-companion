package appservice

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/config"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/logwatcher"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/uploader"
)

// SetupInput is the first-run (and settings) form.
type SetupInput struct {
	// LogPath is the WoW Logs folder, or a WoWCombatLog*.txt inside it.
	LogPath    string `json:"logPath"`
	APIBaseURL string `json:"apiBaseUrl"`
	// APIKey is the companion key. Empty keeps the key already stored.
	APIKey string `json:"apiKey"`
	// TrackedGUIDs holds Player- GUIDs separated by commas, semicolons,
	// whitespace, or new lines.
	TrackedGUIDs  string `json:"trackedGuids"`
	LogTimezone   string `json:"logTimezone"`
	WebsiteURL    string `json:"websiteUrl"`
	RetentionDays int    `json:"retentionDays"`
}

// FieldError is a validation problem for one form field.
type FieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// Setup form field names (match SetupInput JSON names).
const (
	FieldLogPath       = "logPath"
	FieldAPIBaseURL    = "apiBaseUrl"
	FieldAPIKey        = "apiKey"
	FieldTrackedGUIDs  = "trackedGuids"
	FieldLogTimezone   = "logTimezone"
	FieldWebsiteURL    = "websiteUrl"
	FieldRetentionDays = "retentionDays"
)

// MaxRetentionDays bounds the retention setting.
const MaxRetentionDays = 3650

// ValidateSetup checks the form with the same rules the headless companion
// enforces (config and uploader packages) and returns the settings to save
// and, when a new key was entered, the key for the credential store.
// haveStoredKey says whether a key is already in the credential store, so an
// empty key field can keep it. existing carries fields setup does not edit
// (installation ID, paused).
func ValidateSetup(in SetupInput, haveStoredKey bool, existing *Settings) (Settings, config.Secret, []FieldError) {
	var errs []FieldError
	add := func(field, msg string) { errs = append(errs, FieldError{Field: field, Message: msg}) }

	out := Settings{Version: SettingsVersion, RetentionDays: DefaultRetentionDays}
	if existing != nil {
		out.InstallationID = existing.InstallationID
		out.Paused = existing.Paused
		if existing.RetentionDays > 0 {
			out.RetentionDays = existing.RetentionDays
		}
	}
	if out.InstallationID == "" {
		out.InstallationID = newInstallationID()
	}

	// Combat-log location.
	logPath := cleanPath(in.LogPath)
	switch info, err := os.Stat(logPath); {
	case logPath == "":
		add(FieldLogPath, "Choose the World of Warcraft Logs folder (…\\_retail_\\Logs).")
	case err != nil:
		add(FieldLogPath, "This folder does not exist or cannot be read.")
	case info.IsDir():
		dir, ok := resolveLogsDir(logPath)
		if !ok {
			add(FieldLogPath, "No WoWCombatLog*.txt here, and this is not a Logs folder. Choose …\\World of Warcraft\\_retail_\\Logs.")
		}
		out.LogsDir = dir
	case logwatcher.IsCombatLogName(filepath.Base(logPath)):
		out.LogsDir = filepath.Dir(logPath)
	default:
		add(FieldLogPath, "Choose the Logs folder or a WoWCombatLog*.txt file in it.")
	}

	// Tracked characters and log timezone, with the headless config rules.
	guids := normalizeGUIDList(in.TrackedGUIDs)
	tz := strings.TrimSpace(in.LogTimezone)
	cfg, err := config.Load(mapLookup(map[string]string{
		"YEETCRAFT_TRACKED_GUIDS": guids,
		"WOW_LOG_TIMEZONE":        tz,
	}))
	switch {
	case errors.Is(err, config.ErrNoTrackedCharacters):
		add(FieldTrackedGUIDs, "Add at least one character GUID (Player-<server>-<id>).")
	case errors.Is(err, config.ErrInvalidTrackedGUID):
		add(FieldTrackedGUIDs, "Every entry must look like Player-1234-0ABCDEF0: "+strings.TrimPrefix(err.Error(), config.ErrInvalidTrackedGUID.Error()+": "))
	case errors.Is(err, config.ErrInvalidLogTimezone):
		add(FieldLogTimezone, "Unknown timezone. Use an IANA name such as Europe/Copenhagen or America/New_York.")
	case err != nil:
		add(FieldTrackedGUIDs, err.Error())
	default:
		out.TrackedGUIDs = cfg.TrackedGUIDs
	}
	// The desktop app requires the timezone (the CLI does not): retail logs
	// may carry timezone-less stamps, and without it those deaths are held
	// instead of uploaded.
	if tz == "" {
		add(FieldLogTimezone, "Set the timezone your PC (and therefore WoW) logs in, for example Europe/Copenhagen.")
	}
	out.LogTimezone = tz

	// Upload: optional. Empty URL means capture only.
	base := strings.TrimSpace(in.APIBaseURL)
	key := strings.TrimSpace(in.APIKey)
	var newKey config.Secret
	if base == "" {
		if key != "" {
			add(FieldAPIBaseURL, "Enter the Yeetcraft API URL for this key, or clear the key to capture without uploading.")
		}
	} else {
		if _, err := uploader.EndpointURL(base); err != nil {
			add(FieldAPIBaseURL, apiURLMessage(err))
		} else {
			out.APIBaseURL = strings.TrimRight(base, "/")
		}
		switch {
		case key == "" && !haveStoredKey:
			add(FieldAPIKey, "Paste the companion key (at least 32 characters) your Yeetcraft admin gave you.")
		case key != "":
			if _, err := config.LoadUpload(mapLookup(map[string]string{
				"YEETCRAFT_API_BASE_URL": "https://placeholder.invalid",
				"COMPANION_API_KEY":      key,
			}), nil); err != nil {
				add(FieldAPIKey, keyMessage(key))
			} else {
				newKey = config.Secret(key)
			}
		}
	}

	if site := strings.TrimSpace(in.WebsiteURL); site != "" {
		u, err := url.Parse(site)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
			add(FieldWebsiteURL, "Enter the website address, for example https://yeetcraft.example.")
		} else {
			out.WebsiteURL = site
		}
	}

	if in.RetentionDays != 0 {
		if in.RetentionDays < 1 || in.RetentionDays > MaxRetentionDays {
			add(FieldRetentionDays, "Keep acknowledged history between 1 and 3650 days.")
		} else {
			out.RetentionDays = in.RetentionDays
		}
	}

	if len(errs) > 0 {
		return Settings{}, "", errs
	}
	return out, newKey, nil
}

// resolveLogsDir accepts a folder that already holds a combat log or is named
// Logs (WoW may not have written one yet). A WoW install or _retail_ folder
// resolves to its Logs subfolder, so picking one level too high still works.
// Anything else is refused instead of waiting forever for a log.
func resolveLogsDir(dir string) (string, bool) {
	if _, _, ok := newestCombatLog(dir); ok || strings.EqualFold(filepath.Base(dir), "Logs") {
		return dir, true
	}
	for _, sub := range []string{"Logs", filepath.Join("_retail_", "Logs")} {
		candidate := filepath.Join(dir, sub)
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			return candidate, true
		}
	}
	return dir, false
}

func cleanPath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.Trim(p, `"`)
	if p == "" {
		return ""
	}
	return filepath.Clean(p)
}

func normalizeGUIDList(raw string) string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	return strings.Join(fields, ",")
}

func mapLookup(values map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := values[k]
		return v, ok
	}
}

func apiURLMessage(err error) string {
	if errors.Is(err, uploader.ErrInsecureBaseURL) {
		return "Use https:// (plain http:// is only allowed for localhost)."
	}
	return "Enter the API origin only, for example https://yeetcraft-api.example (no path, query, or credentials)."
}

func keyMessage(key string) string {
	if len(key) < config.MinAPIKeyLength {
		return "The key is too short: companion keys are at least 32 characters."
	}
	return "The key may only contain printable characters without spaces. Paste it again."
}

// LogsFolderCandidate is a discovered WoW Logs folder.
type LogsFolderCandidate struct {
	Dir string `json:"dir"`
	// NewestLog is the newest WoWCombatLog*.txt in it ("" if none yet).
	NewestLog string `json:"newestLog"`
	// NewestAt is when NewestLog was last written (RFC 3339, "" if none).
	NewestAt string `json:"newestAt"`
}

// DiscoverLogsFolders returns existing WoW Logs folders from the usual install
// locations (and, on Windows, the Blizzard registry key), newest log first.
func DiscoverLogsFolders() []LogsFolderCandidate {
	return discoverFrom(candidateLogsDirs())
}

func discoverFrom(dirs []string) []LogsFolderCandidate {
	seen := map[string]bool{}
	var out []LogsFolderCandidate
	for _, dir := range dirs {
		key := strings.ToLower(filepath.Clean(dir))
		if dir == "" || seen[key] {
			continue
		}
		seen[key] = true
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			continue
		}
		c := LogsFolderCandidate{Dir: filepath.Clean(dir)}
		if path, mod, ok := newestCombatLog(dir); ok {
			c.NewestLog = filepath.Base(path)
			c.NewestAt = mod.UTC().Format(time.RFC3339)
		}
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].NewestAt > out[j].NewestAt })
	return out
}

// newestCombatLog returns the most recently modified WoWCombatLog*.txt in dir.
func newestCombatLog(dir string) (string, time.Time, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", time.Time{}, false
	}
	var best string
	var bestMod time.Time
	for _, e := range entries {
		if e.IsDir() || !logwatcher.IsCombatLogName(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if best == "" || info.ModTime().After(bestMod) {
			best, bestMod = filepath.Join(dir, e.Name()), info.ModTime()
		}
	}
	return best, bestMod, best != ""
}

// installRelativeLogs are WoW install roots relative to a drive or Program
// Files folder.
var installRelativeLogs = []string{
	`World of Warcraft\_retail_\Logs`,
	`Games\World of Warcraft\_retail_\Logs`,
	`Blizzard\World of Warcraft\_retail_\Logs`,
}

func candidateLogsDirs() []string {
	var dirs []string
	dirs = append(dirs, registryLogsDirs()...)
	for _, env := range []string{"ProgramFiles(x86)", "ProgramFiles"} {
		if root := os.Getenv(env); root != "" {
			dirs = append(dirs, filepath.Join(root, `World of Warcraft\_retail_\Logs`))
		}
	}
	for d := 'C'; d <= 'H'; d++ {
		root := string(d) + `:\`
		for _, rel := range installRelativeLogs {
			dirs = append(dirs, filepath.Join(root, rel))
		}
	}
	return dirs
}
