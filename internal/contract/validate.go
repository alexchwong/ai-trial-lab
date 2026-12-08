package contract

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ValidationError lists every problem found in a document, each with a
// JSON-pointer-like path. The installer receives these for its one correction.
type ValidationError struct {
	Problems []string
}

func (e *ValidationError) Error() string {
	return "invalid document: " + strings.Join(e.Problems, "; ")
}

func (e *ValidationError) add(path, format string, a ...any) {
	if path == "" {
		path = "/"
	}
	e.Problems = append(e.Problems, path+": "+fmt.Sprintf(format, a...))
}

// DecodeJSON decodes a typed JSON document, including the common duplicate-key,
// encoding, trailing-data and unknown-field checks.
func DecodeJSON(raw []byte, out any) error {
	if err := checkSyntax(raw); err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(out)
}

// checkSyntax rejects invalid UTF-8, trailing data and duplicate object keys
// at any depth (encoding/json silently keeps the last duplicate).
func checkSyntax(b []byte) error {
	if !utf8.Valid(b) {
		return errors.New("document is not valid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := walkDup(dec, ""); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected data after the JSON document")
	}
	return nil
}

func walkDup(dec *json.Decoder, path string) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("malformed JSON at %s: %w", orRoot(path), err)
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch d {
	case '{':
		seen := map[string]bool{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return fmt.Errorf("malformed JSON at %s: %w", orRoot(path), err)
			}
			k := kt.(string)
			if seen[k] {
				return fmt.Errorf("duplicate key %q at %s", k, orRoot(path))
			}
			seen[k] = true
			if err := walkDup(dec, path+"/"+k); err != nil {
				return err
			}
		}
	case '[':
		for i := 0; dec.More(); i++ {
			if err := walkDup(dec, fmt.Sprintf("%s/%d", path, i)); err != nil {
				return err
			}
		}
	}
	_, err = dec.Token() // closing delimiter
	return err
}

func orRoot(p string) string {
	if p == "" {
		return "/"
	}
	return p
}

var reCache sync.Map

func re(p string) *regexp.Regexp {
	if r, ok := reCache.Load(p); ok {
		return r.(*regexp.Regexp)
	}
	r := regexp.MustCompile(p)
	reCache.Store(p, r)
	return r
}

// validate checks v (decoded with UseNumber) against the subset of JSON
// Schema used by ATL's v1 schemas: type, properties, required,
// additionalProperties:false, enum, const, minLength, maxLength, pattern,
// minimum, maximum, items, minItems, oneOf and format date-time.
func validate(s map[string]any, v any, path string, e *ValidationError) {
	if one, ok := s["oneOf"].([]any); ok {
		n := 0
		var firstErr *ValidationError
		for _, alt := range one {
			sub := &ValidationError{}
			validate(alt.(map[string]any), v, path, sub)
			if len(sub.Problems) == 0 {
				n++
			} else if firstErr == nil || len(sub.Problems) < len(firstErr.Problems) {
				firstErr = sub
			}
		}
		if n != 1 {
			if n == 0 && firstErr != nil {
				e.Problems = append(e.Problems, firstErr.Problems...)
			} else {
				e.add(path, "matches %d alternatives, expected exactly one", n)
			}
		}
		return
	}
	if c, ok := s["const"]; ok {
		if fmt.Sprint(c) != fmt.Sprint(v) {
			e.add(path, "must be %v", c)
			return
		}
	}
	if en, ok := s["enum"].([]any); ok {
		found := false
		for _, x := range en {
			if fmt.Sprint(x) == fmt.Sprint(v) {
				if _, isStr := v.(string); isStr {
					found = true
					break
				}
			}
		}
		if !found {
			e.add(path, "unsupported value %s (allowed: %s)", short(v), joinAny(en))
			return
		}
	}
	if t, ok := s["type"]; ok && !typeOK(t, v) {
		e.add(path, "must be %s, got %s", typeName(t), kind(v))
		return
	}
	switch x := v.(type) {
	case string:
		if n, ok := s["minLength"].(float64); ok && utf8.RuneCountInString(x) < int(n) {
			e.add(path, "must have at least %d characters", int(n))
		}
		if n, ok := s["maxLength"].(float64); ok && utf8.RuneCountInString(x) > int(n) {
			e.add(path, "must have at most %d characters", int(n))
		}
		if p, ok := s["pattern"].(string); ok && !re(p).MatchString(x) {
			e.add(path, "does not match %s", p)
		}
		if f, _ := s["format"].(string); f == "date-time" {
			if _, err := time.Parse(time.RFC3339, x); err != nil || !strings.HasSuffix(x, "Z") {
				e.add(path, "must be a UTC RFC 3339 timestamp")
			}
		}
	case json.Number:
		if mn, ok := s["minimum"].(float64); ok {
			if f, _ := x.Float64(); f < mn {
				e.add(path, "must be >= %v", mn)
			}
		}
		if mx, ok := s["maximum"].(float64); ok {
			if f, _ := x.Float64(); f > mx {
				e.add(path, "must be <= %v", mx)
			}
		}
	case []any:
		if n, ok := s["minItems"].(float64); ok && len(x) < int(n) {
			e.add(path, "must have at least %d items", int(n))
		}
		if it, ok := s["items"].(map[string]any); ok {
			for i, el := range x {
				validate(it, el, fmt.Sprintf("%s/%d", path, i), e)
			}
		}
	case map[string]any:
		props, _ := s["properties"].(map[string]any)
		if req, ok := s["required"].([]any); ok {
			for _, r := range req {
				if _, has := x[r.(string)]; !has {
					e.add(path, "missing required field %q", r)
				}
			}
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			ps, known := props[k].(map[string]any)
			if !known {
				if ap, ok := s["additionalProperties"].(bool); ok && !ap {
					e.add(path+"/"+k, "unknown field")
				}
				continue
			}
			validate(ps, x[k], path+"/"+k, e)
		}
	}
}

func typeOK(t any, v any) bool {
	switch tt := t.(type) {
	case string:
		return oneType(tt, v)
	case []any:
		for _, x := range tt {
			if oneType(x.(string), v) {
				return true
			}
		}
	}
	return false
}

func oneType(t string, v any) bool {
	switch t {
	case "null":
		return v == nil
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		_, err := n.Int64()
		return err == nil
	case "number":
		_, ok := v.(json.Number)
		return ok
	}
	return false
}

func typeName(t any) string {
	if l, ok := t.([]any); ok {
		return joinAny(l)
	}
	return fmt.Sprint(t)
}

func kind(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "boolean"
	case json.Number:
		if _, err := x.Int64(); err == nil {
			return "integer"
		}
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return fmt.Sprintf("%T", v)
}

func joinAny(l []any) string {
	s := make([]string, len(l))
	for i, x := range l {
		s[i] = fmt.Sprint(x)
	}
	return strings.Join(s, "|")
}

func short(v any) string {
	s := fmt.Sprint(v)
	if len(s) > 40 {
		s = s[:40] + "…"
	}
	return fmt.Sprintf("%q", s)
}
