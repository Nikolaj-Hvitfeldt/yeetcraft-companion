package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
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

// toUTF16LE encodes s the way Windows PowerShell 5.1 `>` / Out-File does.
func toUTF16LE(s string, bom bool) []byte {
	var out []byte
	if bom {
		out = append(out, 0xFF, 0xFE)
	}
	for _, r := range s {
		out = append(out, byte(r), byte(r>>8))
	}
	return out
}

// Regression (C2-05): a key file with a UTF-8 BOM is accepted; UTF-16 and
// oversized files fail with an error that names the actual problem.
func TestLoadUploadKeyFileEncodings(t *testing.T) {
	const key = "test-companion-key-value-0123456789abcdef"
	files := map[string][]byte{
		"bom.txt":          append([]byte{0xEF, 0xBB, 0xBF}, []byte(key+"\r\n")...),
		"utf16le-bom.txt":  toUTF16LE(key+"\r\n", true),
		"utf16le-bare.txt": toUTF16LE(key+"\r\n", false),
		"utf16be-bom.txt":  {0xFE, 0xFF, 0, 'k'},
		"huge.txt":         []byte(key + "\n" + strings.Repeat("x", MaxAPIKeyFileBytes)),
	}
	read := func(name string) ([]byte, error) {
		if b, ok := files[name]; ok {
			return b, nil
		}
		return nil, errors.New("not found")
	}
	env := func(file string) func(string) (string, bool) {
		return lookupFrom(map[string]string{"YEETCRAFT_API_BASE_URL": "https://api.example.test", "COMPANION_API_KEY_FILE": file})
	}

	cfg, err := LoadUpload(env("bom.txt"), read)
	if err != nil || cfg.APIKey.Reveal() != key {
		t.Fatalf("BOM key file: %v", err)
	}
	for _, name := range []string{"utf16le-bom.txt", "utf16le-bare.txt", "utf16be-bom.txt"} {
		_, err := LoadUpload(env(name), read)
		if !errors.Is(err, ErrUploadCredentialFile) || !strings.Contains(err.Error(), "UTF-16") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := LoadUpload(env("huge.txt"), read); !errors.Is(err, ErrUploadCredentialFile) || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("huge file: err = %v", err)
	}
}

func TestReadKeyFileIsCapped(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.txt")
	if err := os.WriteFile(big, bytes.Repeat([]byte("a"), 10*MaxAPIKeyFileBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := ReadKeyFile(big)
	if err != nil || len(raw) != MaxAPIKeyFileBytes+1 {
		t.Fatalf("ReadKeyFile read %d bytes, %v", len(raw), err)
	}
	if _, err := ReadKeyFile(filepath.Join(dir, "missing.txt")); err == nil {
		t.Fatal("missing file must fail")
	}
}

func TestSecretIsRedactedInSlogAndJSON(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef-secret"
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	logger.Info("x", "key", Secret(key), "cfg", UploadConfig{Enabled: true, APIKey: Secret(key)})
	logger.Info("y", slog.Any("key", Secret(key)))
	b, err := json.Marshal(UploadConfig{APIKey: Secret(key)})
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{buf.String(), string(b)} {
		if strings.Contains(out, key) {
			t.Fatalf("secret leaked: %s", out)
		}
	}
}
