package config

import (
	"errors"
	"fmt"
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

// Secret holds a credential. Its String and GoString forms are redacted so it
// cannot leak through fmt verbs, %v of a containing struct, or panics.
type Secret string

// String implements fmt.Stringer with a redacted value.
func (Secret) String() string { return "[redacted]" }

// GoString implements fmt.GoStringer with a redacted value.
func (Secret) GoString() string { return "[redacted]" }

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

// LoadUpload reads upload settings. readFile is os.ReadFile in production.
func LoadUpload(lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (UploadConfig, error) {
	baseURL, _ := lookup(envAPIBaseURL)
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return UploadConfig{}, nil
	}

	if key, ok := lookup(envAPIKey); ok && strings.TrimSpace(key) != "" {
		return UploadConfig{Enabled: true, BaseURL: baseURL, APIKey: Secret(strings.TrimSpace(key))}, nil
	}
	if path, ok := lookup(envAPIKeyFile); ok && strings.TrimSpace(path) != "" {
		raw, err := readFile(strings.TrimSpace(path))
		if err != nil {
			return UploadConfig{}, fmt.Errorf("%w: cannot read %s", ErrUploadCredentialFile, envAPIKeyFile)
		}
		key := strings.TrimSpace(string(raw))
		if key == "" || strings.ContainsAny(key, "\r\n") {
			return UploadConfig{}, fmt.Errorf("%w: %s must contain exactly one non-empty line", ErrUploadCredentialFile, envAPIKeyFile)
		}
		return UploadConfig{Enabled: true, BaseURL: baseURL, APIKey: Secret(key)}, nil
	}
	return UploadConfig{}, ErrUploadCredentialMissing
}
