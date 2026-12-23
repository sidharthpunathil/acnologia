package redact

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// serverIDBefore and serverIDAfter are text around an id whose characters
// next to it are no token characters.
var (
	serverIDBefore = rapid.SampledFrom([]string{"", " ", "(", "\n", "\r\n", ". ", ", ", "redeemed by ", "[", "!", "\t", `"`, "'", ": ", "server "})
	serverIDAfter  = rapid.SampledFrom([]string{"", " ", ")", "\n", "\r\n", ". ", ", ", " (Partner lab)", "]", "!", "\t", `"`, "'", ": ", " joined"})
)

// TestPropServerIDIsNotASecret (fa6f5f2): the exact public server id shape,
// acn_srv_ and 20 lowercase base32 characters, is never reported as a
// secret, while any longer token that starts like one (or one of 19
// characters, or with characters outside lowercase base32) still is.
func TestPropServerIDIsNotASecret(t *testing.T) {
	base32 := rapid.StringMatching(`[a-z2-7]{20}`)
	tail := rapid.OneOf(rapid.StringMatching(`[A-Za-z0-9_-]{1,12}`), rapid.SampledFrom([]string{"A", "_", "-", "0", "1", "8", "9", "a"}))
	rapid.Check(t, func(t *rapid.T) {
		before, after := serverIDBefore.Draw(t, "before"), serverIDAfter.Draw(t, "after")
		s := base32.Draw(t, "id")
		id := "acn_srv_" + s
		if m := Find(before + id + after); len(m) != 0 {
			t.Fatalf("server id in %q reported as %+v", before+id+after, m)
		}
		var tok string
		switch rapid.IntRange(0, 2).Draw(t, "token form") {
		case 0:
			tok = id + tail.Draw(t, "tail")
		case 1:
			tok = "acn_srv_" + s[:19]
		case 2:
			i := rapid.IntRange(0, 19).Draw(t, "at")
			c := rapid.SampledFrom([]string{"A", "Z", "0", "1", "8", "9", "_", "-"}).Draw(t, "char")
			tok = "acn_srv_" + s[:i] + c + s[i+1:]
		}
		text := before + tok + after
		ms := Find(text)
		if len(ms) != 1 || text[ms[0].Start:ms[0].End] != tok {
			t.Fatalf("token %q in %q found as %+v", tok, text, ms)
		}
		if strings.Contains(Patterns(text), tok) {
			t.Fatalf("token %q survived Patterns", tok)
		}
	})
}

// opaqueKeys are the object keys whose string values MessagesRequest never
// changes. Pinned here: widening the set must be a decision, made in this
// test too.
var opaqueKeys = []string{"cache_control", "data", "encrypted_content", "encrypted_index", "id", "media_type", "model", "name", "role", "signature", "tool_use_id", "type"}

// skipBlock reports whether a content block is kept as it is: thinking,
// and server tool calls and results.
func skipBlock(m map[string]any) bool {
	t, _ := m["type"].(string)
	return t == "thinking" || t == "redacted_thinking" || t == "server_tool_use" || strings.HasSuffix(t, "_tool_result") && t != "tool_result"
}

// leaks walks a redacted Messages value and reports a string that holds
// needle where it may not: anywhere but under an opaque key or inside a
// kept block.
func leaks(v any, key string, needle string) string {
	switch x := v.(type) {
	case string:
		if strings.Contains(x, needle) && !slices.Contains(opaqueKeys, key) {
			return key + ": " + x
		}
	case []any:
		for _, c := range x {
			if s := leaks(c, key, needle); s != "" {
				return s
			}
		}
	case map[string]any:
		if skipBlock(x) {
			return ""
		}
		for k, c := range x {
			if s := leaks(c, k, needle); s != "" {
				return s
			}
		}
	}
	return ""
}

// TestPropMessagesRequestRedaction (RD3): in a Messages request, a known
// secret survives only under the opaque keys or inside thinking and server
// tool blocks, in every turn; a pattern secret survives the same places in
// the system prompt and user turns, and in assistant turns too (they get
// the known secrets only). Tool definitions are untouched, and a body that
// is not JSON or needs no change comes back byte for byte.
func TestPropMessagesRequestRedaction(t *testing.T) {
	if keys := slices.Sorted(maps.Keys(opaque)); !slices.Equal(keys, opaqueKeys) {
		t.Fatalf("opaque keys are %v, pinned %v", keys, opaqueKeys)
	}
	keyGen := rapid.SampledFrom(append([]string{"text", "content", "source", "input", "query", "value", "note", "url", "title"}, opaqueKeys...))
	typeGen := rapid.SampledFrom([]string{"text", "tool_result", "tool_use", "document", "image", "thinking", "redacted_thinking", "server_tool_use", "web_search_tool_result", "web_fetch_tool_result", "search_result"})
	rapid.Check(t, func(t *rapid.T) {
		known := "kn0wn-" + rapid.StringMatching(`[A-Za-z0-9]{10}`).Draw(t, "known")
		pattern := "sk-ant-api03-" + rapid.StringMatching(`[A-Za-z0-9]{24}`).Draw(t, "pattern")
		r := withKnownT(t, known)
		leaf := func(t *rapid.T) string {
			s := rapid.SampledFrom([]string{"", "hello ", "see: "}).Draw(t, "pre")
			switch rapid.IntRange(0, 3).Draw(t, "secret") {
			case 1:
				s += known
			case 2:
				s += pattern
			case 3:
				s += known + " " + pattern
			}
			return s
		}
		var value func(t *rapid.T, depth int) any
		value = func(t *rapid.T, depth int) any {
			kind := rapid.IntRange(0, 3).Draw(t, "kind")
			if depth > 3 {
				kind = 0
			}
			switch kind {
			case 1:
				m := map[string]any{}
				if rapid.Bool().Draw(t, "typed") {
					m["type"] = typeGen.Draw(t, "type")
				}
				for range rapid.IntRange(0, 3).Draw(t, "len") {
					m[keyGen.Draw(t, "key")] = value(t, depth+1)
				}
				return m
			case 2:
				var a []any
				for range rapid.IntRange(0, 3).Draw(t, "len") {
					a = append(a, value(t, depth+1))
				}
				return a
			case 3:
				return json.Number("42")
			}
			return leaf(t)
		}
		var msgs []any
		for range rapid.IntRange(0, 4).Draw(t, "turns") {
			role := rapid.SampledFrom([]string{"user", "assistant"}).Draw(t, "role")
			msgs = append(msgs, map[string]any{"role": role, "content": value(t, 0)})
		}
		// A document whose text source sits under the opaque key "data".
		if rapid.Bool().Draw(t, "document") {
			msgs = append(msgs, map[string]any{"role": "user", "content": []any{map[string]any{"type": "document",
				"source": map[string]any{"type": "text", "media_type": "text/plain", "data": leaf(t)}}}})
		}
		tools := []any{map[string]any{"name": "t", "description": leaf(t)}}
		doc := map[string]any{"model": "m", "messages": msgs, "tools": tools}
		if rapid.Bool().Draw(t, "system") {
			doc["system"] = value(t, 0)
		}
		body, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		out := r.MessagesRequest(context.Background(), body)
		var got map[string]any
		d := json.NewDecoder(bytes.NewReader(out))
		d.UseNumber()
		if err := d.Decode(&got); err != nil {
			t.Fatalf("output is not JSON: %v\n%s", err, out)
		}
		if s := leaks(got["system"], "", known); s != "" {
			t.Fatalf("known secret left in the system prompt at %s", s)
		}
		if s := leaks(got["system"], "", pattern); s != "" {
			t.Fatalf("pattern secret left in the system prompt at %s", s)
		}
		gotMsgs, _ := got["messages"].([]any)
		if len(gotMsgs) != len(msgs) {
			t.Fatalf("%d turns came back, sent %d", len(gotMsgs), len(msgs))
		}
		for i, m := range gotMsgs {
			mm := m.(map[string]any)
			if s := leaks(mm["content"], "", known); s != "" {
				t.Fatalf("known secret left in turn %d (%s) at %s", i, mm["role"], s)
			}
			if mm["role"] != "assistant" {
				if s := leaks(mm["content"], "", pattern); s != "" {
					t.Fatalf("pattern secret left in user turn %d at %s", i, s)
				}
			}
		}
		wantTools, _ := json.Marshal(tools)
		if gotTools, _ := json.Marshal(got["tools"]); !bytes.Equal(gotTools, wantTools) {
			t.Fatalf("tools changed: %s", gotTools)
		}
		if !strings.Contains(string(body), known) && !strings.Contains(string(body), pattern) && !bytes.Equal(out, body) {
			t.Fatalf("a request with no secret was rewritten:\n%s\n%s", body, out)
		}
		// Not JSON: returned unchanged.
		raw := []byte(rapid.SampledFrom([]string{"", "not json " + known, "{", `{"messages":` + known, "[1,2]", "null"}).Draw(t, "raw"))
		if res := r.MessagesRequest(context.Background(), raw); !bytes.Equal(res, raw) {
			t.Fatalf("non JSON body %q came back as %q", raw, res)
		}
	})
}
