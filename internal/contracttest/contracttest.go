// Package contracttest gives tests read-only access to the canonical companion
// v1 contract owned by Yeetcraft (contracts/companion/v1/). It is imported only
// by _test files.
//
// Nothing here is a copy of the contract. Files are read from a Yeetcraft
// checkout at test time and must match the SHA-256 digests recorded in
// testdata/contract/v1/CANONICAL_CHECKSUMS.sha256; a mismatch fails the test
// (drift strategy in docs/CONTRACT_V1_DERIVED_FIXTURES.md).
//
// Locating the checkout:
//   - YEETCRAFT_CONTRACT_DIR points at .../contracts/companion/v1 (CI), or
//   - a sibling Yeetcraft/ or yeetcraft/ directory found by walking up from
//     the working directory (developer machines, including git worktrees).
//
// Without a checkout the dependent tests skip, unless
// YEETCRAFT_CONTRACT_REQUIRED=1, which makes them fail instead.
package contracttest

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

const (
	envContractDir      = "YEETCRAFT_CONTRACT_DIR"
	envContractRequired = "YEETCRAFT_CONTRACT_REQUIRED"
	recordedChecksums   = "testdata/contract/v1/CANONICAL_CHECKSUMS.sha256"
)

// Contract is a verified canonical contract checkout.
type Contract struct {
	Dir       string
	checksums map[string]string
}

var (
	locateOnce sync.Once
	located    *Contract
	locateErr  string
)

// Open returns the canonical contract, skipping (or failing when required)
// if no checkout is available. The recorded checksum file must equal the
// canonical CHECKSUMS.sha256 byte for byte (line endings normalized).
func Open(t testing.TB) *Contract {
	t.Helper()
	locateOnce.Do(locate)
	if located == nil {
		if os.Getenv(envContractRequired) == "1" {
			t.Fatalf("canonical contract required but unavailable: %s", locateErr)
		}
		t.Skipf("canonical contract unavailable (%s); set %s to run", locateErr, envContractDir)
	}
	return located
}

func locate() {
	root, err := repoRoot()
	if err != nil {
		locateErr = err.Error()
		return
	}
	recorded, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(recordedChecksums)))
	if err != nil {
		locateErr = "recorded checksums missing: " + err.Error()
		return
	}

	dir := strings.TrimSpace(os.Getenv(envContractDir))
	if dir == "" {
		dir = findSibling(root)
	}
	if dir == "" {
		locateErr = "no sibling Yeetcraft checkout found"
		return
	}
	canonical, err := os.ReadFile(filepath.Join(dir, "CHECKSUMS.sha256"))
	if err != nil {
		locateErr = "canonical CHECKSUMS.sha256 missing in " + dir
		return
	}
	if !bytes.Equal(normalizeEOL(recorded), normalizeEOL(canonical)) {
		// Drift is a hard failure, not a skip.
		locateErr = ""
		located = &Contract{Dir: dir, checksums: nil}
		return
	}
	located = &Contract{Dir: dir, checksums: parseChecksums(recorded)}
}

func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", os.ErrNotExist
		}
		dir = parent
	}
}

func findSibling(start string) string {
	dir := start
	for {
		for _, name := range []string{"Yeetcraft", "yeetcraft"} {
			candidate := filepath.Join(dir, name, "contracts", "companion", "v1")
			if _, err := os.Stat(filepath.Join(candidate, "CHECKSUMS.sha256")); err == nil {
				return candidate
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func normalizeEOL(b []byte) []byte {
	return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
}

func parseChecksums(raw []byte) map[string]string {
	out := map[string]string{}
	scanner := bufio.NewScanner(bytes.NewReader(normalizeEOL(raw)))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		digest, path, ok := strings.Cut(line, "  ")
		if ok {
			out[path] = digest
		}
	}
	return out
}

// Read returns a canonical file (path relative to contracts/companion/v1,
// slash-separated) after verifying its recorded SHA-256.
func (c *Contract) Read(t testing.TB, rel string) []byte {
	t.Helper()
	if c.checksums == nil {
		t.Fatalf("testdata/contract/v1/CANONICAL_CHECKSUMS.sha256 differs from %s/CHECKSUMS.sha256; "+
			"copy the canonical file after Yeetcraft Validate (do not hand-edit hashes)", c.Dir)
	}
	want, ok := c.checksums[rel]
	if !ok {
		t.Fatalf("%s is not in the recorded canonical checksum set", rel)
	}
	raw, err := os.ReadFile(filepath.Join(c.Dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read canonical %s: %v", rel, err)
	}
	if !matchesDigest(raw, want) {
		sum := sha256.Sum256(raw)
		t.Fatalf("checksum drift for %s: recorded %s, disk %s", rel, want, hex.EncodeToString(sum[:]))
	}
	return raw
}

// matchesDigest compares raw bytes against the recorded digest, tolerating a
// line-ending-only difference. Known upstream issue: Yeetcraft's
// CHECKSUMS.sha256 records examples/error/invalid-json.txt as hashed from a
// Windows CRLF working tree, while the committed blob (and every Linux
// checkout) is LF, because .gitattributes has no eol=lf rule for *.txt. Any
// change beyond line endings still fails.
func matchesDigest(raw []byte, want string) bool {
	lf := normalizeEOL(raw)
	crlf := bytes.ReplaceAll(lf, []byte("\n"), []byte("\r\n"))
	for _, candidate := range [][]byte{raw, lf, crlf} {
		sum := sha256.Sum256(candidate)
		if hex.EncodeToString(sum[:]) == want {
			return true
		}
	}
	return false
}

// Files lists recorded canonical paths with the given prefix, sorted.
func (c *Contract) Files(t testing.TB, prefix string) []string {
	t.Helper()
	if c.checksums == nil {
		c.Read(t, prefix) // reports the drift failure
	}
	var out []string
	for path := range c.checksums {
		if strings.HasPrefix(path, prefix) {
			out = append(out, path)
		}
	}
	sort.Strings(out)
	return out
}

// Schema loads and compiles a canonical schema, e.g. "schema/error.schema.json".
func (c *Contract) Schema(t testing.TB, rel string) *Schema {
	t.Helper()
	s, err := CompileSchema(c.Read(t, rel))
	if err != nil {
		t.Fatalf("compile %s: %v", rel, err)
	}
	return s
}

// Lookup is Open without the skip: it returns nil when no checkout is
// available (and fails when YEETCRAFT_CONTRACT_REQUIRED=1), so a test can use
// the canonical schemas as an extra check while still running without them.
func Lookup(t testing.TB) *Contract {
	t.Helper()
	locateOnce.Do(locate)
	if located == nil {
		if os.Getenv(envContractRequired) == "1" {
			t.Fatalf("canonical contract required but unavailable: %s", locateErr)
		}
		return nil
	}
	return located
}
