package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/mcpclient"
)

// initialize answers a version both sides speak: the client's when this
// server speaks it, else one of this server's own, whatever the params are.
func TestPropNegotiateVersion(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var params json.RawMessage
		asked, valid := "", false
		switch rapid.IntRange(0, 5).Draw(t, "shape") {
		case 0: // a version this server speaks
			asked, valid = rapid.SampledFrom(mcpVersions).Draw(t, "version"), true
		case 1: // a near miss of one
			v := []rune(rapid.SampledFrom(mcpVersions).Draw(t, "base"))
			i := rapid.IntRange(0, len(v)-1).Draw(t, "at")
			v[i] = rapid.RuneFrom([]rune("0123456789-x é")).Draw(t, "rune")
			asked = string(v)
		case 2: // anything at all
			asked = rapid.String().Draw(t, "any")
		case 3: // not a string
			params = json.RawMessage(rapid.SampledFrom([]string{`{"protocolVersion":20250618}`, `{"protocolVersion":null}`, `{"protocolVersion":["2025-06-18"]}`, `{"protocolVersion":{}}`}).Draw(t, "typed"))
		case 4: // no params, or no JSON
			params = json.RawMessage(rapid.SampledFrom([]string{"", "null", "{", "[]", `"2025-06-18"`, "{}"}).Draw(t, "raw"))
		case 5: // a long version
			asked = strings.Repeat(rapid.SampledFrom(mcpVersions).Draw(t, "rep"), rapid.IntRange(2, 50).Draw(t, "times"))
		}
		if params == nil {
			params, _ = json.Marshal(map[string]any{"protocolVersion": asked})
		}
		got := negotiateVersion(params)
		in := false
		for _, v := range mcpVersions {
			in = in || v == got
		}
		if !in {
			t.Fatalf("negotiateVersion(%s) = %q, not a version this server speaks", params, got)
		}
		for _, v := range mcpVersions {
			if valid && v == asked && got != asked {
				t.Fatalf("asked for %q, which this server speaks, got %q", asked, got)
			}
		}
	})
}

// checkSchemaRequired walks a JSON schema: every object's required is
// absent or an array of strings (never null), and each one names a property.
func checkSchemaRequired(t *rapid.T, where string, s any) {
	m, ok := s.(map[string]any)
	if !ok {
		return
	}
	props, _ := m["properties"].(map[string]any)
	if req, has := m["required"]; has {
		list, ok := req.([]any)
		if !ok {
			t.Fatalf("%s: required is %#v, not an array", where, req)
		}
		for _, r := range list {
			name, ok := r.(string)
			if !ok {
				t.Fatalf("%s: required holds %#v", where, r)
			}
			if _, ok := props[name]; !ok {
				t.Fatalf("%s: required names %q, which is no property", where, name)
			}
		}
	}
	for name, p := range props {
		checkSchemaRequired(t, where+"."+name, p)
	}
	for _, k := range []string{"items", "additionalProperties"} {
		checkSchemaRequired(t, where+"."+k, m[k])
	}
	for _, k := range []string{"anyOf", "oneOf", "allOf"} {
		l, _ := m[k].([]any)
		for i, x := range l {
			checkSchemaRequired(t, fmt.Sprintf("%s.%s[%d]", where, k, i), x)
		}
	}
}

// Every tool schema either MCP server lists has required as an array (a
// nil list once went out as null, and clients rejected tools/list), naming
// only its own properties, whatever the app's tool sets, tool mode and
// disabled tools, or the control server's groups and options are.
func TestPropToolSchemasRequiredArray(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		props := map[string]any{}
		for _, n := range rapid.SliceOfNDistinct(rapid.StringMatching(`[a-z]{1,6}`), 0, 4, rapid.ID[string]).Draw(t, "props") {
			props[n] = str(n)
		}
		var req []string
		if rapid.Bool().Draw(t, "some required") {
			for n := range props {
				if rapid.Bool().Draw(t, "req "+n) {
					req = append(req, n)
				}
			}
		}
		b, _ := json.Marshal(obj(props, req...))
		var back any
		_ = json.Unmarshal(b, &back)
		checkSchemaRequired(t, "obj", back)
	})

	e := newEnv(t)
	e.addKeys(map[string]any{"secret": "schemakey01"})
	appID, tok := e.app(map[string]any{"name": "schemas", "mode": "both"})
	m := &mcpClient{e: e, tok: tok}
	ctl := adminToken(e, "admin")
	var all []string
	for _, x := range m.call("tools/list", nil)["result"].(map[string]any)["tools"].([]any) {
		all = append(all, x.(map[string]any)["name"].(string))
	}
	rapid.Check(t, propBudget(25, func(t *rapid.T) {
		settings := map[string]any{
			"core": rapid.Bool().Draw(t, "core"), "service_tools": rapid.Bool().Draw(t, "service_tools"),
			"insights": rapid.Bool().Draw(t, "insights"), "manage": rapid.Bool().Draw(t, "manage"),
			"read_only": rapid.Bool().Draw(t, "read_only"), "resources": rapid.Bool().Draw(t, "resources"),
			"tool_mode":      rapid.SampledFrom([]string{"auto", "all", "search"}).Draw(t, "mode"),
			"disabled_tools": rapid.SliceOfN(rapid.SampledFrom(all), 0, 4).Draw(t, "disabled"),
		}
		e.do(e.super, "PUT", fmt.Sprintf("/api/admin/apps/%d/mcp", appID), settings, 200, nil)
		res := m.call("tools/list", nil)["result"].(map[string]any)
		for _, x := range res["tools"].([]any) {
			tool := x.(map[string]any)
			if tool["inputSchema"] == nil {
				t.Fatalf("app tool %v has no inputSchema", tool["name"])
			}
			checkSchemaRequired(t, "app "+tool["name"].(string), tool["inputSchema"])
		}
		path := "/mcp/control?groups=" + strings.Join(rapid.SliceOfN(rapid.SampledFrom([]string{"all", "keys", "apps", "services", "agent", "people", "sharing", "x"}), 0, 3).Draw(t, "groups"), ",")
		if rapid.Bool().Draw(t, "ctl read only") {
			path += "&read_only=1"
		}
		if rapid.Bool().Draw(t, "confirm off") {
			path += "&confirm=off"
		}
		c := &ctlClient{e: e, tok: ctl, path: path}
		for _, x := range c.call("tools/list", nil)["result"].(map[string]any)["tools"].([]any) {
			tool := x.(map[string]any)
			checkSchemaRequired(t, "control "+tool["name"].(string), tool["inputSchema"])
		}
	}))
}

// propProxyBody calls proxy_request and decodes the result with UseNumber,
// so numbers keep their text.
func propProxyBody(t *rapid.T, e *env, tok, path string) map[string]any {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "proxy_request", "arguments": map[string]any{"service": "pbody", "path": path}}})
	req, _ := http.NewRequest("POST", e.srv.URL+"/mcp", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var res struct {
		Result map[string]any `json:"result"`
	}
	d := json.NewDecoder(resp.Body)
	d.UseNumber()
	if err := d.Decode(&res); err != nil {
		t.Fatal(err)
	}
	sc, ok := res.Result["structuredContent"].(map[string]any)
	if !ok {
		t.Fatalf("no structured content: %v", res.Result)
	}
	return sc
}

// jsonNumberGen draws number literals that a float64 round trip changes:
// past 2^53 and 2^64, long fractions, exponents, -0.
func jsonNumberGen() *rapid.Generator[string] {
	return rapid.OneOf(
		rapid.SampledFrom([]string{"12345678901234567890", "9007199254740993", "-9007199254740993", "18446744073709551617",
			"0.1000000000000000055511151231257827", "1e400", "-0", "1.0", "1E+2", "3.14159265358979323846264338327950288", "0"}),
		rapid.StringMatching(`-?[1-9][0-9]{15,30}`),
		rapid.StringMatching(`-?[0-9]\.[0-9]{17,30}(e[+-]?[0-9]{1,3})?`),
	)
}

func jsonTreeGen(depth int) *rapid.Generator[string] {
	leaf := rapid.OneOf(jsonNumberGen(),
		rapid.Map(rapid.StringOf(rapid.RuneFrom([]rune(`ab<>&"\é€😀`))), func(s string) string { b, _ := json.Marshal(s); return string(b) }),
		rapid.SampledFrom([]string{"true", "false", "null"}))
	if depth == 0 {
		return leaf
	}
	sub := jsonTreeGen(depth - 1)
	return rapid.OneOf(leaf,
		rapid.Map(rapid.SliceOfN(sub, 0, 4), func(xs []string) string { return "[" + strings.Join(xs, ",") + "]" }),
		rapid.Map(rapid.SliceOfN(sub, 0, 4), func(xs []string) string {
			parts := make([]string, len(xs))
			for i, x := range xs {
				parts[i] = fmt.Sprintf(`"k%d":%s`, i, x)
			}
			return "{" + strings.Join(parts, ",") + "}"
		}))
}

func decodeNumbers(b []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	err := d.Decode(&v)
	return v, err
}

// proxy_request gives the upstream's body back faithfully: a JSON body
// within the limit keeps every number's text (no float64 round trip), and a
// text or JSON body past the limit comes back cut on whole characters, as a
// prefix of the original, marked truncated with its full size.
func TestPropMCPProxyBodyFaithful(t *testing.T) {
	e, _ := newFeatureEnv(t)
	up, _ := e.upstream("pbody", nil, "sk-prop-body-key-77")
	var ct, body string
	up.answer = func(_ string, _ *http.Request) (int, map[string]string, string) {
		return 200, map[string]string{"Content-Type": ct}, body
	}
	appID, tok := e.app(map[string]any{"name": "bodies"})
	const kb = 1
	const limit = kb << 10
	e.do(e.super, "PUT", fmt.Sprintf("/api/admin/apps/%d/mcp", appID), map[string]any{"core": true, "max_result_kb": kb}, 200, nil)
	n := 0
	rapid.Check(t, propBudget(80, func(t *rapid.T) {
		n++
		path := fmt.Sprintf("/b/%d", n) // a fresh path: no cached answer
		switch rapid.IntRange(0, 2).Draw(t, "kind") {
		case 0: // JSON within the limit
			ct = rapid.SampledFrom([]string{"application/json", "application/json; charset=utf-8", "application/problem+json"}).Draw(t, "ct")
			body = jsonTreeGen(3).Draw(t, "json")
			if len(body) > limit {
				body = jsonNumberGen().Draw(t, "small")
			}
			out := propProxyBody(t, e, tok, path)
			if out["truncated"] != nil {
				t.Fatalf("a body within the limit came back truncated: %v", out)
			}
			want, _ := decodeNumbers([]byte(body))
			gotRaw, _ := json.Marshal(out["body"])
			got, _ := decodeNumbers(gotRaw)
			if !reflect.DeepEqual(want, got) {
				t.Fatalf("body changed:\nsent %s\ngot  %s", body, gotRaw)
			}
		default: // text or JSON text around the limit, cut inside a rune or not
			ct = rapid.SampledFrom([]string{"text/plain; charset=utf-8", "application/json", "text/csv"}).Draw(t, "ct")
			size := limit + rapid.IntRange(-6, 6).Draw(t, "delta")
			var sb strings.Builder
			if strings.Contains(ct, "json") {
				sb.WriteString(`{"s":"`)
			}
			runes := []string{"a", "é", "€", "😀"}
			for sb.Len() < size {
				sb.WriteString(rapid.SampledFrom(runes).Draw(t, "rune"))
			}
			if strings.Contains(ct, "json") {
				sb.WriteString(`"}`)
			}
			body = sb.String()
			out := propProxyBody(t, e, tok, path)
			got, isStr := out["body"].(string)
			if len(body) <= limit {
				if out["truncated"] != nil {
					t.Fatalf("a %d byte body within %d came back truncated", len(body), limit)
				}
				if strings.Contains(ct, "json") {
					gotRaw, _ := json.Marshal(out["body"])
					a, _ := decodeNumbers(gotRaw)
					b, _ := decodeNumbers([]byte(body))
					if !reflect.DeepEqual(a, b) {
						t.Fatalf("json body changed: %s", gotRaw)
					}
				} else if got != body {
					t.Fatalf("text body changed: %d bytes back of %d", len(got), len(body))
				}
				return
			}
			if out["truncated"] != true || out["bytes_total"] != json.Number(fmt.Sprint(len(body))) {
				t.Fatalf("a %d byte body over %d: truncated=%v bytes_total=%v", len(body), limit, out["truncated"], out["bytes_total"])
			}
			if !isStr || !utf8.ValidString(got) || !strings.HasPrefix(body, got) || len(got) <= limit-4 || len(got) > limit {
				t.Fatalf("cut body (%d bytes, string=%v, valid=%v, prefix=%v) is not a whole-rune prefix of the %d byte body", len(got), isStr, utf8.ValidString(got), strings.HasPrefix(body, got), len(body))
			}
		}
	}))
}

// wholeRunes keeps the longest prefix of whole characters: valid UTF-8, a
// prefix of its input, and at most a cut rune shorter.
func TestPropWholeRunes(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := rapid.StringOf(rapid.RuneFrom([]rune("aé€😀\u0800\U0010FFFF"))).Draw(t, "s")
		p := []byte(s)[:rapid.IntRange(0, len(s)).Draw(t, "cut")]
		w := wholeRunes(p)
		if !utf8.Valid(w) || !bytes.HasPrefix(p, w) || len(p)-len(w) >= utf8.UTFMax {
			t.Fatalf("wholeRunes(%q) = %q", p, w)
		}
		if utf8.Valid(p) && !bytes.Equal(w, p) {
			t.Fatalf("wholeRunes cut the valid %q to %q", p, w)
		}
	})
}

// An upstream MCP answer refuses the credential exactly when it is a
// JSON-RPC error (wrapped or not) whose message, in any case, holds an
// auth marker and no permission word; nothing else does. A call is
// unauthorized on a 401, or on a 2xx or 3xx that carries such an error.
func TestPropMCPAuthRPCError(t *testing.T) {
	denials := []string{"permission", "forbidden", "scope", "not allowed"}
	rapid.Check(t, func(t *rapid.T) {
		pad := rapid.StringOf(rapid.RuneFrom([]rune("abc .:-_é"))).Draw(t, "pad")
		msg := pad
		marker := rapid.Bool().Draw(t, "has marker")
		if marker {
			w := rapid.SampledFrom(mcpAuthMarkers).Draw(t, "marker")
			if rapid.Bool().Draw(t, "upper") {
				w = strings.ToUpper(w)
			}
			msg += w + rapid.StringOf(rapid.RuneFrom([]rune("xyz "))).Draw(t, "tail")
		}
		denied := rapid.Bool().Draw(t, "has denial")
		if denied {
			msg += " " + strings.ToUpper(rapid.SampledFrom(denials).Draw(t, "denial"))
		}
		lower := strings.ToLower(msg)
		want := false
		for _, w := range mcpAuthMarkers {
			want = want || strings.Contains(lower, w)
		}
		for _, w := range denials {
			want = want && !strings.Contains(lower, w)
		}
		var err error
		switch rapid.IntRange(0, 3).Draw(t, "shape") {
		case 0:
			err = &mcpclient.RPCError{Code: rapid.IntRange(-32768, 0).Draw(t, "code"), Message: msg}
		case 1:
			err = fmt.Errorf("call: %w", &mcpclient.RPCError{Code: -32001, Message: msg})
		case 2:
			err, want = errors.New(msg), false
		case 3:
			err, want = nil, false
		}
		if got := mcpAuthRPCError(err); got != want {
			t.Fatalf("mcpAuthRPCError(%v) = %v, want %v", err, got, want)
		}
		status := rapid.SampledFrom([]int{0, 200, 204, 302, 399, 400, 401, 403, 500}).Draw(t, "status")
		if got, want := mcpUnauthorized(status, err), status == 401 || (status > 0 && status < 400 && want); got != want {
			t.Fatalf("mcpUnauthorized(%d, %v) = %v, want %v", status, err, got, want)
		}
	})
}
