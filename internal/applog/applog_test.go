package applog

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRotatingFileKeepsABoundedNumberOfFiles(t *testing.T) {
	dir := t.TempDir()
	r, err := OpenRotating(dir, 100, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for i := 0; i < 50; i++ {
		if _, err := fmt.Fprintf(r, "line %02d %s\n", i, strings.Repeat("x", 20)); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 3 {
		t.Fatalf("files = %d, want current + 2 rotated", len(entries))
	}
	var total int64
	for _, e := range entries {
		info, _ := e.Info()
		if info.Size() > 100 {
			t.Fatalf("%s is %d bytes, over the limit", e.Name(), info.Size())
		}
		total += info.Size()
	}
	lines, err := r.Tail(3)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 3 || !strings.HasPrefix(lines[2], "line 49") {
		t.Fatalf("tail = %q", lines)
	}

	if err := r.Clear(); err != nil {
		t.Fatal(err)
	}
	entries, _ = os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("after clear: %d files", len(entries))
	}
	if info, _ := os.Stat(filepath.Join(dir, FileName)); info.Size() != 0 {
		t.Fatal("current file not truncated")
	}
	if _, err := r.Write([]byte("after clear\n")); err != nil {
		t.Fatal(err)
	}
}

func TestRedact(t *testing.T) {
	const key = "short/key.with.dots+and/slashes-0123456789"
	RegisterSecret(key)
	tests := []struct{ in, want string }{
		{"guid Player-1234-0ABCDEF9 died", "guid Player-[redacted] died"},
		{"key " + key + " sent", "key [redacted] sent"},
		{"token abcdefghijklmnopqrstuvwxyz0123456789ABCD", "token [redacted]"},
		{"batch d4000004-0004-4000-8000-000000000001 ok", "batch d4000004-0004-4000-8000-000000000001 ok"},
		{"id sha256:" + strings.Repeat("ab", 32), "id sha256:" + strings.Repeat("ab", 32)},
		{`path C:\Users\someone\AppData\Local\YeetcraftCompanion\companion.db`, `path C:\Users\someone\AppData\Local\YeetcraftCompanion\companion.db`},
		{"endpoint http://127.0.0.1:18080/api/companion/v1/deaths/batch", "endpoint http://127.0.0.1:18080/api/companion/v1/deaths/batch"},
	}
	for _, tt := range tests {
		if got := Redact(tt.in); got != tt.want {
			t.Errorf("Redact(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestLoggerRedactsAttributes(t *testing.T) {
	var buf bytes.Buffer
	NewLogger(&buf).Info("death for Player-1-00AA", "guid", "Player-1-00AA", "n", 3)
	if strings.Contains(buf.String(), "Player-1-00AA") {
		t.Fatalf("guid leaked: %s", buf.String())
	}
}
