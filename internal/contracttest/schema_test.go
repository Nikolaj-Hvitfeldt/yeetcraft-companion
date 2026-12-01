package contracttest

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"strings"
	"testing"
)

// schemaInvalidRequests are the fixtures the canonical invalid/README.md lists
// as failing JSON Schema; the rest of invalid/ is schema-valid but
// semantically invalid. The mini validator must agree with ajv on both sets.
var schemaInvalidRequests = map[string]bool{
	"category-yeet.json":             true,
	"extra-envelope-field.json":      true,
	"spell-without-spell-id.json":    true,
	"invalid-instant-precision.json": true,
	"empty-events.json":              true,
	"invalid-batch-id.json":          true,
	"invalid-character-guid.json":    true,
	"invalid-ordinal.json":           true,
	"invalid-encounter.json":         true,
	"too-many-causes.json":           true,
	"extra-cause-field.json":         true,
	"schema-version-mismatch.json":   true,
}

func TestValidatorAgreesWithCanonicalFixtures(t *testing.T) {
	c := Open(t)
	request := c.Schema(t, "schema/ingest-batch-request.schema.json")
	response := c.Schema(t, "schema/ingest-batch-response.schema.json")
	errorSchema := c.Schema(t, "schema/error.schema.json")

	for _, rel := range c.Files(t, "examples/request/") {
		if !strings.HasSuffix(rel, ".json") {
			continue
		}
		err := request.ValidateJSON(c.Read(t, rel))
		base := path.Base(rel)
		wantInvalid := strings.Contains(rel, "/invalid/") && schemaInvalidRequests[base]
		if wantInvalid && err == nil {
			t.Errorf("%s: schema accepted a schema-invalid fixture", rel)
		}
		if !wantInvalid && err != nil {
			t.Errorf("%s: schema rejected a schema-valid fixture: %v", rel, err)
		}
	}
	for _, rel := range c.Files(t, "examples/response/") {
		if !strings.HasSuffix(rel, ".json") {
			continue
		}
		schema := response
		if path.Base(rel) == "unsupported-version.json" {
			schema = errorSchema // documented 422 error envelope
		}
		if err := schema.ValidateJSON(c.Read(t, rel)); err != nil {
			t.Errorf("%s: %v", rel, err)
		}
	}
	for _, rel := range c.Files(t, "examples/error/") {
		if !strings.HasSuffix(rel, ".json") {
			continue
		}
		if err := errorSchema.ValidateJSON(c.Read(t, rel)); err != nil {
			t.Errorf("%s: %v", rel, err)
		}
	}
}

func TestValidatorRejectsResponseRuleViolations(t *testing.T) {
	c := Open(t)
	response := c.Schema(t, "schema/ingest-batch-response.schema.json")
	digest := "sha256:" + strings.Repeat("a", 64)
	cases := map[string]string{
		"accepted without serverEventId":  `{"schemaVersion":1,"batchId":"a1000001-0001-4000-8000-000000000001","results":[{"clientEventId":"` + digest + `","outcome":"accepted","code":"accepted"}]}`,
		"needs_review with serverEventId": `{"schemaVersion":1,"batchId":"a1000001-0001-4000-8000-000000000001","results":[{"clientEventId":"` + digest + `","outcome":"needs_review","code":"unknown_character","serverEventId":"d4000004-0004-4000-8000-000000000001"}]}`,
		"duplicate with wrong code":       `{"schemaVersion":1,"batchId":"a1000001-0001-4000-8000-000000000001","results":[{"clientEventId":"` + digest + `","outcome":"duplicate","code":"accepted","serverEventId":"d4000004-0004-4000-8000-000000000001"}]}`,
		"empty results":                   `{"schemaVersion":1,"batchId":"a1000001-0001-4000-8000-000000000001","results":[]}`,
	}
	for name, doc := range cases {
		if err := response.ValidateJSON([]byte(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCompileRejectsUnsupportedKeyword(t *testing.T) {
	if _, err := CompileSchema([]byte(`{"type":"object","patternProperties":{}}`)); err == nil {
		t.Fatal("unsupported keyword compiled")
	}
}

func TestDigestToleratesOnlyLineEndingDifferences(t *testing.T) {
	lf := []byte("{\"a\":1}\n")
	crlf := []byte("{\"a\":1}\r\n")
	sum := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	if !matchesDigest(lf, sum(crlf)) || !matchesDigest(crlf, sum(lf)) || !matchesDigest(lf, sum(lf)) {
		t.Fatal("line-ending-only difference rejected")
	}
	if matchesDigest([]byte("{\"a\":2}\n"), sum(lf)) {
		t.Fatal("content change accepted")
	}
}
