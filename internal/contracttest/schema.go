package contracttest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Schema is a minimal JSON Schema (draft 2020-12) validator covering exactly
// the keywords the canonical companion v1 schemas use. Any other keyword is a
// compile error, so a contract change that needs more support fails loudly
// instead of being silently ignored. It exists to avoid a third-party
// validator dependency; the Yeetcraft repository validates the same schemas
// with ajv.
type Schema struct {
	root map[string]any
}

var supportedKeywords = map[string]bool{
	"$schema": true, "$id": true, "$comment": true, "title": true, "description": true, "$defs": true,
	"$ref": true, "type": true, "const": true, "enum": true, "pattern": true,
	"properties": true, "required": true, "additionalProperties": true,
	"items": true, "minItems": true, "maxItems": true,
	"minimum": true, "maximum": true, "minLength": true, "maxLength": true,
	"allOf": true, "oneOf": true, "anyOf": true, "if": true, "then": true, "else": true,
}

// CompileSchema parses a schema document and checks every keyword is supported.
func CompileSchema(raw []byte) (*Schema, error) {
	doc, err := decodeJSON(raw)
	if err != nil {
		return nil, err
	}
	root, ok := doc.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("schema root is not an object")
	}
	if err := checkKeywords(root, "#"); err != nil {
		return nil, err
	}
	return &Schema{root: root}, nil
}

func checkKeywords(node any, path string) error {
	switch n := node.(type) {
	case bool:
		return nil
	case map[string]any:
		for k, v := range n {
			if !supportedKeywords[k] {
				return fmt.Errorf("unsupported schema keyword %q at %s", k, path)
			}
			switch k {
			case "$defs", "properties":
				for name, sub := range v.(map[string]any) {
					if err := checkKeywords(sub, path+"/"+k+"/"+name); err != nil {
						return err
					}
				}
			case "items", "additionalProperties", "if", "then", "else":
				if err := checkKeywords(v, path+"/"+k); err != nil {
					return err
				}
			case "allOf", "oneOf", "anyOf":
				for i, sub := range v.([]any) {
					if err := checkKeywords(sub, fmt.Sprintf("%s/%s/%d", path, k, i)); err != nil {
						return err
					}
				}
			}
		}
		return nil
	default:
		return fmt.Errorf("schema node at %s is neither object nor boolean", path)
	}
}

func decodeJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("trailing data after JSON document")
	}
	return doc, nil
}

// ValidateJSON validates a raw JSON document.
func (s *Schema) ValidateJSON(raw []byte) error {
	doc, err := decodeJSON(raw)
	if err != nil {
		return fmt.Errorf("decode instance: %w", err)
	}
	return s.validate(s.root, doc, "$")
}

func (s *Schema) resolve(ref string) (any, error) {
	if !strings.HasPrefix(ref, "#/") {
		return nil, fmt.Errorf("unsupported $ref %q", ref)
	}
	var node any = s.root
	for _, part := range strings.Split(ref[2:], "/") {
		obj, ok := node.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("unresolvable $ref %q", ref)
		}
		node, ok = obj[part]
		if !ok {
			return nil, fmt.Errorf("unresolvable $ref %q", ref)
		}
	}
	return node, nil
}

func (s *Schema) validate(schema any, inst any, path string) error {
	if b, ok := schema.(bool); ok {
		if !b {
			return fmt.Errorf("%s: not allowed", path)
		}
		return nil
	}
	sch := schema.(map[string]any)

	if ref, ok := sch["$ref"].(string); ok {
		target, err := s.resolve(ref)
		if err != nil {
			return err
		}
		if err := s.validate(target, inst, path); err != nil {
			return err
		}
	}
	if t, ok := sch["type"].(string); ok && !hasType(inst, t) {
		return fmt.Errorf("%s: expected %s", path, t)
	}
	if c, ok := sch["const"]; ok && !jsonEqual(c, inst) {
		return fmt.Errorf("%s: const mismatch", path)
	}
	if e, ok := sch["enum"].([]any); ok {
		found := false
		for _, v := range e {
			if jsonEqual(v, inst) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%s: not in enum", path)
		}
	}
	if str, ok := inst.(string); ok {
		if p, ok := sch["pattern"].(string); ok {
			re, err := regexp.Compile(p)
			if err != nil {
				return fmt.Errorf("%s: bad pattern: %w", path, err)
			}
			if !re.MatchString(str) {
				return fmt.Errorf("%s: does not match pattern", path)
			}
		}
		n := utf8.RuneCountInString(str)
		if min, ok := intKeyword(sch, "minLength"); ok && n < min {
			return fmt.Errorf("%s: shorter than %d", path, min)
		}
		if max, ok := intKeyword(sch, "maxLength"); ok && n > max {
			return fmt.Errorf("%s: longer than %d", path, max)
		}
	}
	if num, ok := inst.(json.Number); ok {
		v, _ := new(big.Float).SetString(num.String())
		if min, ok := sch["minimum"].(json.Number); ok {
			m, _ := new(big.Float).SetString(min.String())
			if v.Cmp(m) < 0 {
				return fmt.Errorf("%s: below minimum", path)
			}
		}
		if max, ok := sch["maximum"].(json.Number); ok {
			m, _ := new(big.Float).SetString(max.String())
			if v.Cmp(m) > 0 {
				return fmt.Errorf("%s: above maximum", path)
			}
		}
	}
	if arr, ok := inst.([]any); ok {
		if min, ok := intKeyword(sch, "minItems"); ok && len(arr) < min {
			return fmt.Errorf("%s: fewer than %d items", path, min)
		}
		if max, ok := intKeyword(sch, "maxItems"); ok && len(arr) > max {
			return fmt.Errorf("%s: more than %d items", path, max)
		}
		if items, ok := sch["items"]; ok {
			for i, item := range arr {
				if err := s.validate(items, item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
	}
	if obj, ok := inst.(map[string]any); ok {
		if req, ok := sch["required"].([]any); ok {
			for _, r := range req {
				if _, ok := obj[r.(string)]; !ok {
					return fmt.Errorf("%s: missing required %q", path, r)
				}
			}
		}
		props, _ := sch["properties"].(map[string]any)
		for k, v := range obj {
			if sub, ok := props[k]; ok {
				if err := s.validate(sub, v, path+"."+k); err != nil {
					return err
				}
				continue
			}
			if ap, ok := sch["additionalProperties"]; ok {
				if err := s.validate(ap, v, path+"."+k); err != nil {
					return fmt.Errorf("%s: additional property %q not allowed", path, k)
				}
			}
		}
	}
	if all, ok := sch["allOf"].([]any); ok {
		for _, sub := range all {
			if err := s.validate(sub, inst, path); err != nil {
				return err
			}
		}
	}
	if any_, ok := sch["anyOf"].([]any); ok {
		matched := false
		for _, sub := range any_ {
			if s.validate(sub, inst, path) == nil {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s: matches no anyOf branch", path)
		}
	}
	if one, ok := sch["oneOf"].([]any); ok {
		matches := 0
		for _, sub := range one {
			if s.validate(sub, inst, path) == nil {
				matches++
			}
		}
		if matches != 1 {
			return fmt.Errorf("%s: matches %d oneOf branches, want 1", path, matches)
		}
	}
	if cond, ok := sch["if"]; ok {
		if s.validate(cond, inst, path) == nil {
			if then, ok := sch["then"]; ok {
				if err := s.validate(then, inst, path); err != nil {
					return err
				}
			}
		} else if els, ok := sch["else"]; ok {
			if err := s.validate(els, inst, path); err != nil {
				return err
			}
		}
	}
	return nil
}

func intKeyword(sch map[string]any, key string) (int, bool) {
	n, ok := sch[key].(json.Number)
	if !ok {
		return 0, false
	}
	v, err := n.Int64()
	if err != nil {
		return 0, false
	}
	return int(v), true
}

func hasType(inst any, t string) bool {
	switch t {
	case "object":
		_, ok := inst.(map[string]any)
		return ok
	case "array":
		_, ok := inst.([]any)
		return ok
	case "string":
		_, ok := inst.(string)
		return ok
	case "boolean":
		_, ok := inst.(bool)
		return ok
	case "null":
		return inst == nil
	case "number":
		_, ok := inst.(json.Number)
		return ok
	case "integer":
		n, ok := inst.(json.Number)
		if !ok {
			return false
		}
		f, ok := new(big.Float).SetString(n.String())
		return ok && f.IsInt()
	}
	return false
}

func jsonEqual(a, b any) bool {
	na, aNum := a.(json.Number)
	nb, bNum := b.(json.Number)
	if aNum && bNum {
		fa, _ := new(big.Float).SetString(na.String())
		fb, _ := new(big.Float).SetString(nb.String())
		return fa != nil && fb != nil && fa.Cmp(fb) == 0
	}
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}
