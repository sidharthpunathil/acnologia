package keyparse

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"pgregory.net/rapid"
)

// checkBounds is KP1's shape of every result.
func checkBounds(t *rapid.T, res Result) {
	if res.Keys == nil || res.Ignored == nil {
		t.Fatal("nil slice in the result")
	}
	if len(res.Keys) > MaxKeys || len(res.Ignored) > MaxIgnored || res.Overflow < 0 {
		t.Fatalf("%d keys, %d ignored, overflow %d", len(res.Keys), len(res.Ignored), res.Overflow)
	}
	if res.Overflow > 0 && len(res.Keys) != MaxKeys {
		t.Fatalf("overflow %d with only %d keys", res.Overflow, len(res.Keys))
	}
	seen := map[string]bool{}
	for _, k := range res.Keys {
		if seen[k.Secret] {
			t.Fatalf("secret %q twice", k.Secret)
		}
		seen[k.Secret] = true
		if k.Secret == "" || len(k.Secret) > MaxSecret || strings.ContainsFunc(k.Secret, unicode.IsSpace) {
			t.Fatalf("secret %q", k.Secret)
		}
		if utf8.RuneCountInString(k.Label) > MaxLabel {
			t.Fatalf("label %q longer than %d", k.Label, MaxLabel)
		}
	}
}

// TestPropParseBounded (KP1): whatever text is pasted (JSON, CSV, env
// lines, lists, a byte order mark, anything at all), the result has
// non-nil lists, at most MaxKeys unique secrets of 1 to 512 bytes without
// whitespace, labels of at most 64 characters, and at most MaxIgnored
// ignored entries.
func TestPropParseBounded(t *testing.T) {
	piece := rapid.OneOf(
		rapid.String(),
		rapid.StringMatching(`[A-Za-z0-9_\-.:+/=]{10,40}`),
		rapid.SampledFrom([]string{"\ufeff", "[", "]", "{", "}", ",", "\n", "\t", `"key":`, `"label":`, "label,key\n", "name\tsecret\n", "export ", "=", ": ", "# c\n", "//x\n", "https://x.test/abc0123456789abcdef", strings.Repeat("a", 600), strings.Repeat("é", 70) + " k0123456789abcdef\n"}),
	)
	rapid.Check(t, func(t *rapid.T) {
		var b strings.Builder
		for _, p := range rapid.SliceOfN(piece, 0, 30).Draw(t, "pieces") {
			b.WriteString(p)
		}
		if rapid.IntRange(0, 9).Draw(t, "many") == 0 {
			for i := range 1200 {
				fmt.Fprintf(&b, "junk%d ", i)
			}
		}
		checkBounds(t, Parse(b.String()))
	})
}

// TestPropParseKeepsFirstSeenOrder (KP1): keys given as a JSON array, a CSV
// with a header, env lines or a list come back once each in the order they
// first appear, at most MaxKeys of them, with Overflow counting the rest
// (inputs of up to 6,200 distinct keys).
func TestPropParseKeepsFirstSeenOrder(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		distinct := rapid.SampledFrom([]int{0, 1, 2, 7, 40, MaxKeys - 1, MaxKeys, MaxKeys + 1, 6200}).Draw(t, "distinct")
		tag := rapid.StringMatching(`[A-Za-z]{4}`).Draw(t, "tag")
		secret := func(i int) string { return fmt.Sprintf("sk-%s-%06d-abcdef", tag, i) }
		var order []int
		for i := range distinct {
			order = append(order, i)
			if i > 0 && rapid.IntRange(0, 2000).Draw(t, "repeat") == 0 {
				order = append(order, rapid.IntRange(0, i-1).Draw(t, "again"))
			}
		}
		format := rapid.SampledFrom([]string{"json", "csv", "env", "list"}).Draw(t, "format")
		var b strings.Builder
		if rapid.Bool().Draw(t, "bom") {
			b.WriteString("\ufeff")
		}
		switch format {
		case "json":
			arr := make([]any, len(order))
			for j, i := range order {
				if j%2 == 0 {
					arr[j] = secret(i)
				} else {
					arr[j] = map[string]string{"label": fmt.Sprintf("acct %d", i), "key": secret(i)}
				}
			}
			raw, _ := json.Marshal(arr)
			b.Write(raw)
		case "csv":
			b.WriteString("name,api_key\n")
			for _, i := range order {
				fmt.Fprintf(&b, "acct%d,%s\n", i, secret(i))
			}
		case "env":
			for _, i := range order {
				fmt.Fprintf(&b, "export KEY_%d=\"%s\"\n# note\n", i, secret(i))
			}
		case "list":
			for j, i := range order {
				b.WriteString(secret(i))
				b.WriteString([]string{", ", "\n", "; ", " | "}[j%4])
			}
		}
		res := Parse(b.String())
		checkBounds(t, res)
		if res.Overflow != max(distinct-MaxKeys, 0) || len(res.Keys) != min(distinct, MaxKeys) {
			t.Fatalf("%s: %d distinct keys gave %d keys and overflow %d", format, distinct, len(res.Keys), res.Overflow)
		}
		for i, k := range res.Keys {
			if k.Secret != secret(i) {
				t.Fatalf("%s: key %d is %q, want %q", format, i, k.Secret, secret(i))
			}
		}
	})
}
