package config

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func lookupFrom(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := values[key]
		return v, ok
	}
}

func TestLoadUpload(t *testing.T) {
	const key = "test-companion-key-value-0123456789abcdef"
	files := func(name string) ([]byte, error) {
		switch name {
		case "key.txt":
			return []byte(key + "\n"), nil
		case "empty.txt":
			return []byte("  \n"), nil
		case "two-lines.txt":
			return []byte("a\nb\n"), nil
		case "unicode.txt":
			return []byte("k\u00e9y\n"), nil
		}
		return nil, errors.New("not found")
	}
	tests := []struct {
		name    string
		env     map[string]string
		enabled bool
		wantErr error
	}{
		{name: "disabled without base url", env: map[string]string{"COMPANION_API_KEY": key}},
		{name: "blank base url disables", env: map[string]string{"YEETCRAFT_API_BASE_URL": "  "}},
		{name: "env key", env: map[string]string{"YEETCRAFT_API_BASE_URL": "https://api.example.test", "COMPANION_API_KEY": key}, enabled: true},
		{name: "key file", env: map[string]string{"YEETCRAFT_API_BASE_URL": "https://api.example.test", "COMPANION_API_KEY_FILE": "key.txt"}, enabled: true},
		{name: "missing key fails closed", env: map[string]string{"YEETCRAFT_API_BASE_URL": "https://api.example.test"}, wantErr: ErrUploadCredentialMissing},
		{name: "browser key name is not used", env: map[string]string{"YEETCRAFT_API_BASE_URL": "https://api.example.test", "YEETCRAFT_API_KEY": key}, wantErr: ErrUploadCredentialMissing},
		{name: "unreadable file", env: map[string]string{"YEETCRAFT_API_BASE_URL": "https://api.example.test", "COMPANION_API_KEY_FILE": "missing.txt"}, wantErr: ErrUploadCredentialFile},
		{name: "empty file", env: map[string]string{"YEETCRAFT_API_BASE_URL": "https://api.example.test", "COMPANION_API_KEY_FILE": "empty.txt"}, wantErr: ErrUploadCredentialFile},
		{name: "multi-line file", env: map[string]string{"YEETCRAFT_API_BASE_URL": "https://api.example.test", "COMPANION_API_KEY_FILE": "two-lines.txt"}, wantErr: ErrUploadCredentialFile},
		{name: "control character in env key", env: map[string]string{"YEETCRAFT_API_BASE_URL": "https://api.example.test", "COMPANION_API_KEY": "abc\x00def"}, wantErr: ErrUploadCredentialInvalid},
		{name: "embedded newline in env key", env: map[string]string{"YEETCRAFT_API_BASE_URL": "https://api.example.test", "COMPANION_API_KEY": "abc\ndef"}, wantErr: ErrUploadCredentialInvalid},
		{name: "space in env key", env: map[string]string{"YEETCRAFT_API_BASE_URL": "https://api.example.test", "COMPANION_API_KEY": "abc def"}, wantErr: ErrUploadCredentialInvalid},
		{name: "key shorter than server minimum", env: map[string]string{"YEETCRAFT_API_BASE_URL": "https://api.example.test", "COMPANION_API_KEY": "short-key-31-characters-xxxxxxx"}, wantErr: ErrUploadCredentialInvalid},
		{name: "non-ascii in file key", env: map[string]string{"YEETCRAFT_API_BASE_URL": "https://api.example.test", "COMPANION_API_KEY_FILE": "unicode.txt"}, wantErr: ErrUploadCredentialInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := LoadUpload(lookupFrom(tt.env), files)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				if strings.Contains(err.Error(), key) {
					t.Fatal("error message leaks the credential")
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadUpload: %v", err)
			}
			if cfg.Enabled != tt.enabled {
				t.Fatalf("Enabled = %v, want %v", cfg.Enabled, tt.enabled)
			}
			if tt.enabled && cfg.APIKey.Reveal() != key {
				t.Fatal("credential not loaded")
			}
		})
	}
}

func TestSecretIsRedactedInFormatting(t *testing.T) {
	cfg := UploadConfig{Enabled: true, BaseURL: "https://api.example.test", APIKey: Secret("super-secret")}
	for _, out := range []string{
		fmt.Sprint(cfg.APIKey), fmt.Sprintf("%v", cfg), fmt.Sprintf("%+v", cfg), fmt.Sprintf("%#v", cfg), fmt.Sprintf("%s", cfg.APIKey),
	} {
		if strings.Contains(out, "super-secret") {
			t.Fatalf("formatted config leaks credential: %s", out)
		}
	}
}
