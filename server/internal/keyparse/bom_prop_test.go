package keyparse

import (
	"reflect"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// keyAtoms build pasted key text: secrets, labels, CSV headers, env lines,
// JSON pieces, separators, comments and both line ends.
var keyAtoms = []string{
	"sk-proj-abc123def456ghi789", "AIzaSyD-1234567890abcdefghijk", "0123456789abcdef0123", "tok_live_ABCDEFGHIJKLMNOPQRSTUVWX",
	"main", "acct-2", "label", "name", "key", "secret", "api_key", "OPENAI_API_KEY",
	",", "\t", ";", "|", " ", `"`, "'", "[", "]", "{", "}", ":", ": ", "=", "#", "// note", "export ",
	`{"key":"sk-proj-abc123def456ghi789","label":"x"}`, `"0123456789abcdef0123"`,
	"\n", "\r\n",
}

// TestPropParseIgnoresBOM: text that starts with a byte order mark parses
// exactly as the text without it, JSON and CSV headers included, and no
// label or secret ever carries U+FEFF.
func TestPropParseIgnoresBOM(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		start := rapid.SampledFrom([]string{"", "[", "[\"", "{", "label,key\n", "name\tsecret\r\n", "KEY=", "# keys\n", "main, ", " "}).Draw(t, "start")
		text := start + strings.Join(rapid.SliceOfN(rapid.SampledFrom(keyAtoms), 0, 16).Draw(t, "atoms"), "")
		if rapid.IntRange(0, 3).Draw(t, "json_array") == 0 {
			text = `["sk-proj-abc123def456ghi789", {"secret":"` + text + `","name":"n"}]`
		}
		plain, marked := Parse(text), Parse("\ufeff"+text)
		if !reflect.DeepEqual(plain, marked) {
			t.Fatalf("Parse(%q) = %+v, with a byte order mark %+v", text, plain, marked)
		}
		for _, k := range marked.Keys {
			if strings.ContainsRune(k.Label, '\ufeff') || strings.ContainsRune(k.Secret, '\ufeff') {
				t.Fatalf("Parse(BOM+%q) kept the mark in %+v", text, k)
			}
		}
	})
}
