// Package applog writes the desktop companion's local diagnostic log: JSON
// lines (log/slog) in size-rotated files under the app-data directory.
//
// Privacy: the log carries codes, counts, batch IDs, and file paths. It never
// carries the companion key (config.Secret redacts itself in slog), request
// bodies, or raw combat-log lines. As a second line of defence every string
// attribute and message passes through Redact, which masks Player GUIDs and
// anything that looks like a long credential.
package applog

import (
	"bufio"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

const (
	// DefaultMaxBytes is the size at which the current file rotates.
	DefaultMaxBytes = 1 << 20
	// DefaultKeep is how many rotated files are kept besides the current one,
	// so the log never uses more than (DefaultKeep+1) × DefaultMaxBytes.
	DefaultKeep = 4
	// FileName is the current log file inside the log directory.
	FileName = "companion.log"
)

// RotatingFile is an io.Writer that appends to dir/companion.log and rotates
// it to companion.1.log … companion.<keep>.log when it would exceed maxBytes.
type RotatingFile struct {
	mu       sync.Mutex
	dir      string
	maxBytes int64
	keep     int
	f        *os.File
	size     int64
}

// OpenRotating opens (creating) the log directory and current file.
func OpenRotating(dir string, maxBytes int64, keep int) (*RotatingFile, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if keep < 1 {
		keep = 1
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create log directory: %w", err)
	}
	r := &RotatingFile{dir: dir, maxBytes: maxBytes, keep: keep}
	if err := r.open(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *RotatingFile) path(n int) string {
	if n == 0 {
		return filepath.Join(r.dir, FileName)
	}
	return filepath.Join(r.dir, fmt.Sprintf("companion.%d.log", n))
}

func (r *RotatingFile) open() error {
	f, err := os.OpenFile(r.path(0), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open log file: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return fmt.Errorf("stat log file: %w", err)
	}
	r.f, r.size = f, info.Size()
	return nil
}

// Write appends p, rotating first when p would not fit. A single write larger
// than maxBytes still goes to a fresh file.
func (r *RotatingFile) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		if err := r.open(); err != nil {
			return 0, err
		}
	}
	if r.size > 0 && r.size+int64(len(p)) > r.maxBytes {
		if err := r.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := r.f.Write(p)
	r.size += int64(n)
	return n, err
}

func (r *RotatingFile) rotate() error {
	if err := r.f.Close(); err != nil {
		return fmt.Errorf("close log file: %w", err)
	}
	r.f = nil
	_ = os.Remove(r.path(r.keep))
	for n := r.keep - 1; n >= 0; n-- {
		if _, err := os.Stat(r.path(n)); err == nil {
			if err := os.Rename(r.path(n), r.path(n+1)); err != nil {
				return fmt.Errorf("rotate log file: %w", err)
			}
		}
	}
	return r.open()
}

// Clear deletes every rotated file and truncates the current one.
func (r *RotatingFile) Clear() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f != nil {
		r.f.Close()
		r.f = nil
	}
	for n := 1; n <= r.keep; n++ {
		if err := os.Remove(r.path(n)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove log file: %w", err)
		}
	}
	if err := os.WriteFile(r.path(0), nil, 0o600); err != nil {
		return fmt.Errorf("truncate log file: %w", err)
	}
	return r.open()
}

// Close closes the current file.
func (r *RotatingFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}

// Tail returns up to n of the most recent lines across the current and
// rotated files, oldest first, each passed through Redact.
func (r *RotatingFile) Tail(n int) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var lines []string
	for i := r.keep; i >= 0 && n > 0; i-- {
		chunk, err := readLines(r.path(i))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		lines = append(lines, chunk...)
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for i := range lines {
		lines[i] = Redact(lines[i])
	}
	return lines, nil
}

func readLines(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		out = append(out, sc.Text())
	}
	return out, sc.Err()
}

var (
	playerGUID = regexp.MustCompile(`Player-[0-9]+-[0-9A-Fa-f]+`)
	// longToken matches credential-like runs: 32+ characters of a key
	// alphabet with no spaces, slashes, or dots (so paths and hostnames stay
	// readable). Content-hashed IDs and UUIDs are kept: they are not secrets
	// and diagnostics need them.
	longToken = regexp.MustCompile(`[A-Za-z0-9_+=~-]{32,}`)
	keepToken = regexp.MustCompile(`^([0-9a-f]{64}|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`)

	secretsMu sync.RWMutex
	secrets   []string
)

// RegisterSecret makes Redact mask every occurrence of s (for example the
// stored companion key), whatever its shape. Short values are ignored.
func RegisterSecret(s string) {
	if len(s) < 8 {
		return
	}
	secretsMu.Lock()
	defer secretsMu.Unlock()
	for _, existing := range secrets {
		if existing == s {
			return
		}
	}
	secrets = append(secrets, s)
}

// Redact masks registered secrets, Player GUIDs, and credential-like tokens.
func Redact(s string) string {
	secretsMu.RLock()
	for _, secret := range secrets {
		s = strings.ReplaceAll(s, secret, "[redacted]")
	}
	secretsMu.RUnlock()
	s = playerGUID.ReplaceAllString(s, "Player-[redacted]")
	return longToken.ReplaceAllStringFunc(s, func(tok string) string {
		if keepToken.MatchString(tok) {
			return tok
		}
		return "[redacted]"
	})
}

// NewLogger returns a JSON slog logger writing to w that redacts every string
// attribute and the message.
func NewLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: slog.LevelInfo,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Value.Kind() == slog.KindString {
				a.Value = slog.StringValue(Redact(a.Value.String()))
			}
			return a
		},
	}))
}
