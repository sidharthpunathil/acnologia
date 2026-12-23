package redact

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// Redacting a JSON document, as text or by its values, leaves valid JSON,
// and no decoded string (value or object key) still holds a known secret,
// however its characters were escaped.
func TestPropJSONRedactionValid(t *testing.T) {
	// Secret characters include the ones encoding/json escapes.
	secretGen := rapid.StringMatching(`[A-Za-z0-9<>&"/\\=+-]{8,20}`)
	textGen := rapid.StringMatching(`[A-Za-z0-9<>&"/\\ =:_+.-]{0,40}`)
	rapid.Check(t, func(t *rapid.T) {
		secret := secretGen.Draw(t, "secret")
		r := withKnownT(t, secret)
		str := rapid.Custom(func(t *rapid.T) string {
			s := textGen.Draw(t, "text")
			if rapid.Bool().Draw(t, "has_secret") {
				s += secret + textGen.Draw(t, "after")
			}
			if rapid.Bool().Draw(t, "token") {
				s += rapid.StringMatching(`(sk-ant-|ghp_|key=|Bearer )?[A-Za-z0-9]{24,40}`).Draw(t, "token")
			}
			return s
		})
		var value func(depth int) any
		value = func(depth int) any {
			kind := rapid.IntRange(0, 4).Draw(t, "kind")
			if depth > 2 {
				kind = 0
			}
			switch kind {
			case 1:
				m := map[string]any{}
				for range rapid.IntRange(0, 3).Draw(t, "len") {
					m[str.Draw(t, "key")] = value(depth + 1)
				}
				return m
			case 2:
				var a []any
				for range rapid.IntRange(0, 3).Draw(t, "len") {
					a = append(a, value(depth+1))
				}
				return a
			case 3:
				return rapid.IntRange(-1000, 1000).Draw(t, "num")
			}
			return str.Draw(t, "str")
		}
		doc := map[string]any{"data": value(0)}
		b, err := json.Marshal(doc)
		if err != nil {
			t.Skip("not encodable")
		}
		// A document whose "/" is escaped too, as some encoders write it.
		slashed := bytes.ReplaceAll(b, []byte("/"), []byte(`\/`))
		for _, in := range [][]byte{b, slashed} {
			// Patterns over the text must not break an escape.
			if txt := Patterns(string(in)); !json.Valid([]byte(txt)) {
				t.Fatalf("Patterns broke JSON:\n in %s\nout %s", in, txt)
			}
			out := r.JSON(context.Background(), in)
			if !json.Valid(out) {
				t.Fatalf("JSON gave invalid JSON:\n in %s\nout %s", in, out)
			}
			var back any
			_ = json.Unmarshal(out, &back)
			if s, ok := findString(back, secret); ok {
				t.Fatalf("secret %q survives in %q (stored %s)", secret, s, out)
			}
		}
	})
}

func withKnownT(t *rapid.T, secrets ...string) *Redactor {
	r := New(func(context.Context) ([]string, error) { return secrets, nil })
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r
}

// findString returns a decoded string, value or key, that holds secret.
func findString(v any, secret string) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, strings.Contains(x, strings.TrimSpace(secret))
	case []any:
		for _, c := range x {
			if s, ok := findString(c, secret); ok {
				return s, true
			}
		}
	case map[string]any:
		for k, c := range x {
			if strings.Contains(k, strings.TrimSpace(secret)) {
				return k, true
			}
			if s, ok := findString(c, secret); ok {
				return s, true
			}
		}
	}
	return "", false
}
