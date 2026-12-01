package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
)

const (
	envAPIBaseURL = "YEETCRAFT_API_BASE_URL"
	envAPIKey     = "COMPANION_API_KEY"
	envAPIKeyFile = "COMPANION_API_KEY_FILE"
)

// ErrUploadCredentialMissing is returned when upload is enabled but no
// companion credential is configured.
var ErrUploadCredentialMissing = errors.New("upload credential missing")

// ErrUploadCredentialFile is returned when COMPANION_API_KEY_FILE cannot be
// read or is empty. The error never contains file contents.
var ErrUploadCredentialFile = errors.New("upload credential file unusable")

// ErrUploadCredentialInvalid is returned when the credential contains characters
// that cannot travel in an HTTP header (anything outside printable ASCII).
// Failing at load time beats retrying a request net/http will always refuse.
var ErrUploadCredentialInvalid = errors.New("upload credential contains invalid characters")

// MinAPIKeyLength is the shortest companion key the Yeetcraft server accepts
// (it refuses to enable ingest with a shorter COMPANION_API_KEY), so a shorter
// local key can never authenticate. Generate one with `openssl rand -hex 32`.
const MinAPIKeyLength = 32

// Secret holds a credential. Its String and GoString forms are redacted so it
// cannot leak through fmt verbs, %v of a containing struct, or panics.
type Secret string

// String implements fmt.Stringer with a redacted value.
func (Secret) String() string { return "[redacted]" }

// GoString implements fmt.GoStringer with a redacted value.
func (Secret) GoString() string { return "[redacted]" }

// LogValue redacts the secret in log/slog output, which would otherwise
// encode the underlying string.
func (Secret) LogValue() slog.Value { return slog.StringValue("[redacted]") }

// MarshalJSON redacts the secret if it is ever encoded as JSON (for example
// inside a struct sent to a UI).
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }

// Reveal returns the raw credential for the one place that needs it: the
// X-API-Key request header.
func (s Secret) Reveal() string { return string(s) }

// UploadConfig enables delivery to the Yeetcraft ingest API.
//
// Upload is enabled only when YEETCRAFT_API_BASE_URL is set. The credential
// comes from COMPANION_API_KEY, or from the file named by
// COMPANION_API_KEY_FILE (a local file kept outside Git). It is the dedicated
// companion key, never the browser API_KEY.
type UploadConfig struct {
	Enabled bool
	BaseURL string
	APIKey  Secret
}

// LoadUpload reads upload settings. readFile is ReadKeyFile in production.
func LoadUpload(lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (UploadConfig, error) {
	baseURL, _ := lookup(envAPIBaseURL)
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return UploadConfig{}, nil
	}

	if key, ok := lookup(envAPIKey); ok && strings.TrimSpace(key) != "" {
		return credentialConfig(baseURL, strings.TrimSpace(key), envAPIKey)
	}
	if path, ok := lookup(envAPIKeyFile); ok && strings.TrimSpace(path) != "" {
		raw, err := readFile(strings.TrimSpace(path))
		if err != nil {
			return UploadConfig{}, fmt.Errorf("%w: cannot read %s", ErrUploadCredentialFile, envAPIKeyFile)
		}
		if len(raw) > MaxAPIKeyFileBytes {
			return UploadConfig{}, fmt.Errorf("%w: %s is larger than %d bytes; is it the right file?", ErrUploadCredentialFile, envAPIKeyFile, MaxAPIKeyFileBytes)
		}
		if isUTF16(raw) {
			// Windows PowerShell 5.1 `>` and Out-File write UTF-16 by default.
			return UploadConfig{}, fmt.Errorf("%w: %s looks UTF-16 encoded; save it as ASCII or UTF-8 (in PowerShell: Set-Content -Encoding ascii)", ErrUploadCredentialFile, envAPIKeyFile)
		}
		raw = bytes.TrimPrefix(raw, utf8BOM) // Notepad and PowerShell 7 may add one
		key := strings.TrimSpace(string(raw))
		if key == "" || strings.ContainsAny(key, "\r\n") {
			return UploadConfig{}, fmt.Errorf("%w: %s must contain exactly one non-empty line", ErrUploadCredentialFile, envAPIKeyFile)
		}
		return credentialConfig(baseURL, key, envAPIKeyFile)
	}
	return UploadConfig{}, ErrUploadCredentialMissing
}

// MaxAPIKeyFileBytes caps COMPANION_API_KEY_FILE. A key is under 100 bytes;
// the cap stops a wrong path from loading a large file into memory.
const MaxAPIKeyFileBytes = 4096

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// isUTF16 reports a UTF-16 byte-order mark, or NUL bytes (UTF-16 text
// without a BOM; a NUL never appears in a valid ASCII key).
func isUTF16(raw []byte) bool {
	return bytes.HasPrefix(raw, []byte{0xFF, 0xFE}) || bytes.HasPrefix(raw, []byte{0xFE, 0xFF}) ||
		bytes.IndexByte(raw, 0) >= 0
}

// ReadKeyFile reads COMPANION_API_KEY_FILE for LoadUpload, reading at most
// one byte past MaxAPIKeyFileBytes so an oversized file is rejected without
// being loaded whole.
func ReadKeyFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, MaxAPIKeyFileBytes+1))
}

func credentialConfig(baseURL, key, source string) (UploadConfig, error) {
	for i := 0; i < len(key); i++ {
		if key[i] < 0x21 || key[i] > 0x7e {
			return UploadConfig{}, fmt.Errorf("%w: check %s (printable ASCII without spaces only)", ErrUploadCredentialInvalid, source)
		}
	}
	if len(key) < MinAPIKeyLength {
		return UploadConfig{}, fmt.Errorf("%w: %s is shorter than %d characters", ErrUploadCredentialInvalid, source, MinAPIKeyLength)
	}
	return UploadConfig{Enabled: true, BaseURL: baseURL, APIKey: Secret(key)}, nil
}
