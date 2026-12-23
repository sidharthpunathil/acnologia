package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// propMCPUp is an upstream MCP server with two tools, echo (read only)
// and write. answer, when set, shapes a tools/call answer: the HTTP status,
// headers and body to send for the request with the given JSON-RPC id.
type propMCPUp struct {
	mu     sync.Mutex
	answer func(id json.RawMessage, name string) (int, map[string]string, []byte)
	calls  atomic.Int32
}

func rpcResult(id json.RawMessage, result any) []byte {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	return b
}

func (u *propMCPUp) set(f func(id json.RawMessage, name string) (int, map[string]string, []byte)) {
	u.mu.Lock()
	u.answer = f
	u.mu.Unlock()
}

func (u *propMCPUp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(400)
		return
	}
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch req.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "prop-sess")
		_, _ = w.Write(rpcResult(req.ID, map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": "prop", "version": "1"}}))
	case "tools/list":
		schema := map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}, "required": []string{}}
		_, _ = w.Write(rpcResult(req.ID, map[string]any{"tools": []map[string]any{
			{"name": "echo", "description": "Echo.", "inputSchema": schema, "annotations": map[string]any{"readOnlyHint": true}},
			{"name": "write", "description": "Write.", "inputSchema": schema, "annotations": map[string]any{"readOnlyHint": false}},
		}}))
	case "tools/call":
		u.calls.Add(1)
		u.mu.Lock()
		f := u.answer
		u.mu.Unlock()
		code, hdr, body := 200, map[string]string{}, rpcResult(req.ID, map[string]any{"content": []map[string]any{{"type": "text", "text": "ok"}}})
		if f != nil {
			code, hdr, body = f(req.ID, req.Params.Name)
		}
		for k, v := range hdr {
			w.Header().Set(k, v)
		}
		w.WriteHeader(code)
		_, _ = w.Write(body)
	default:
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
	}
}

// newPropMCPService starts a propMCPUp and an mcp service on it with the
// given keys, synced.
func newPropMCPService(e *env, slug string, extra map[string]any, keys ...string) (*propMCPUp, store.Service) {
	e.t.Helper()
	up := &propMCPUp{}
	ts := httptest.NewServer(up)
	e.t.Cleanup(ts.Close)
	body := map[string]any{"provider": "mcp", "slug": slug, "name": slug, "mcp_url": ts.URL + "/mcp"}
	for k, v := range extra {
		body[k] = v
	}
	var sv store.Service
	e.do(e.super, "POST", "/api/admin/services", body, 201, &sv)
	if len(keys) > 0 {
		var ks []map[string]any
		for _, k := range keys {
			ks = append(ks, map[string]any{"secret": k})
		}
		e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", sv.ID), map[string]any{"keys": ks}, 201, nil)
	}
	e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/mcp/sync", sv.ID), map[string]any{}, 200, nil)
	return up, sv
}

// call_tool answers exactly as calling the tool by name does: an upstream
// MCP tool's content, isError and structuredContent come back as the
// upstream gave them, never wrapped a second time.
func TestPropCallToolMatchesDirectCall(t *testing.T) {
	e := newEnv(t)
	up, _ := newPropMCPService(e, "pmcp", nil, "pmcp-token-0001")
	_, tok := e.app(map[string]any{"name": "caller", "mode": "both"})
	m := &mcpClient{e: e, tok: tok}
	rapid.Check(t, propBudget(40, func(t *rapid.T) {
		var parts []map[string]any
		for i := range rapid.IntRange(0, 3).Draw(t, "parts") {
			parts = append(parts, map[string]any{"type": "text", "text": rapid.StringMatching(`[a-z <>&é]{0,12}`).Draw(t, fmt.Sprint("text", i))})
		}
		result := map[string]any{"content": parts}
		if rapid.Bool().Draw(t, "isError") {
			result["isError"] = true
		}
		if rapid.Bool().Draw(t, "structured") {
			result["structuredContent"] = map[string]any{"n": rapid.IntRange(-5, 5).Draw(t, "n"), "s": rapid.StringMatching(`[a-z]{0,5}`).Draw(t, "s")}
		}
		up.set(func(id json.RawMessage, _ string) (int, map[string]string, []byte) {
			return 200, nil, rpcResult(id, result)
		})
		tool := rapid.SampledFrom([]string{"pmcp_echo", "pmcp_write"}).Draw(t, "tool")
		args := map[string]any{"q": rapid.StringMatching(`[a-z]{0,6}`).Draw(t, "q")}
		direct := m.call("tools/call", map[string]any{"name": tool, "arguments": args})
		via := m.call("tools/call", map[string]any{"name": "acnologia_call_tool", "arguments": map[string]any{"name": tool, "arguments": args}})
		if !reflect.DeepEqual(direct["result"], via["result"]) || !reflect.DeepEqual(direct["error"], via["error"]) {
			t.Fatalf("call_tool changed the answer:\n direct %v\n via    %v", direct, via)
		}
		res, _ := via["result"].(map[string]any)
		if res == nil || (res["isError"] == true) != (result["isError"] == true) || (res["structuredContent"] != nil) != (result["structuredContent"] != nil) {
			t.Fatalf("the upstream's result shape was lost: sent %v got %v", result, via)
		}
	}))
}

// An upstream MCP answer longer than the app's max result size (never
// under the client's 64 KB floor) gives the app an error, is logged as an
// error with no cost, and adds no cost to the app's usage; an answer
// within it is billed exactly the service's price.
func TestPropOversizeUpstreamNotBilled(t *testing.T) {
	e := newEnv(t)
	const price = 0.25
	up, sv := newPropMCPService(e, "pbig", map[string]any{"cost_per_request": price}, "pbig-token-0001")
	appID, tok := e.app(map[string]any{"name": "biller", "mode": "both"})
	m := &mcpClient{e: e, tok: tok}
	ctx := context.Background()
	rapid.Check(t, propBudget(25, func(t *rapid.T) {
		kb := rapid.IntRange(1, 80).Draw(t, "max_result_kb")
		e.do(e.super, "PUT", fmt.Sprintf("/api/admin/apps/%d/mcp", appID), map[string]any{"core": true, "service_tools": true, "max_result_kb": kb}, 200, nil)
		limit := max(kb<<10, 64<<10)
		size := limit + rapid.SampledFrom([]int{-200, -1, 0, 1, 2, 500, 40 << 10}).Draw(t, "delta")
		up.set(func(id json.RawMessage, _ string) (int, map[string]string, []byte) {
			b := rpcResult(id, map[string]any{"content": []map[string]any{{"type": "text", "text": ""}}})
			pad := size - len(b)
			if pad < 0 {
				pad = 0
			}
			return 200, nil, rpcResult(id, map[string]any{"content": []map[string]any{{"type": "text", "text": strings.Repeat("x", pad)}}})
		})
		before, err := e.st.GetAppUsage(ctx, appID, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		evs, _ := e.st.ListEvents(ctx, store.EventFilter{AppID: appID, ServiceID: sv.ID, Limit: 1})
		var after0 int64
		if len(evs) > 0 {
			after0 = evs[0].ID
		}
		res := m.call("tools/call", map[string]any{"name": "pbig_echo", "arguments": map[string]any{}})["result"].(map[string]any)
		after, err := e.st.GetAppUsage(ctx, appID, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		rows, err := e.st.DB.QueryContext(ctx, `SELECT kind, cost FROM events WHERE app_id=? AND service_id=? AND id>?`, appID, sv.ID, after0)
		if err != nil {
			t.Fatal(err)
		}
		var kinds []string
		var cost float64
		for rows.Next() {
			var k string
			var c float64
			if err := rows.Scan(&k, &c); err != nil {
				t.Fatal(err)
			}
			kinds = append(kinds, k)
			cost += c
		}
		rows.Close()
		spent := after.TodayCost - before.TodayCost
		if size > limit {
			text, _ := json.Marshal(res["content"])
			if res["isError"] != true || !strings.Contains(string(text), "max result size") {
				t.Fatalf("a %d byte answer over %d: %v", size, limit, res)
			}
			if spent != 0 || cost != 0 || len(kinds) != 1 || kinds[0] != "error" {
				t.Fatalf("a dropped %d byte answer was billed %v (events %v cost %v)", size, spent, kinds, cost)
			}
			return
		}
		if res["isError"] == true {
			t.Fatalf("a %d byte answer within %d failed: %v", size, limit, res)
		}
		if spent < price-1e-9 || spent > price+1e-9 || len(kinds) != 1 || kinds[0] != "proxy" || cost != price {
			t.Fatalf("an answered call was billed %v, want %v (events %v cost %v)", spent, price, kinds, cost)
		}
	}))
}

// hangupRT relays to the real upstream, then, for a request match picks,
// makes the client hang up and hands the answer back only once the
// server's request context is cancelled: the server reads an answer its
// client no longer waits for.
type hangupRT struct {
	match  func(*http.Request) bool
	hangUp atomic.Pointer[context.CancelFunc]
}

func (h *hangupRT) RoundTrip(req *http.Request) (*http.Response, error) {
	cancel := h.hangUp.Load()
	if cancel == nil || !h.match(req) {
		return http.DefaultTransport.RoundTrip(req)
	}
	resp, err := http.DefaultTransport.RoundTrip(req.Clone(context.WithoutCancel(req.Context())))
	if err != nil {
		return nil, err
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(b))
	(*cancel)()
	select {
	case <-req.Context().Done():
	case <-time.After(2 * time.Second):
	}
	return resp, nil
}

// waitCooldown waits for the key to sit out at least min, the verdict a
// 429 asked for.
func waitCooldown(t *rapid.T, st *store.Store, keyID int64, min time.Duration) {
	deadline := time.Now().Add(3 * time.Second)
	for {
		k, err := st.GetKey(context.Background(), keyID)
		if err == nil && k.CooldownUntil != nil && time.Until(*k.CooldownUntil) >= min && !k.Available(time.Now()) {
			return
		}
		if time.Now().After(deadline) {
			var until any = "none"
			if err == nil && k.CooldownUntil != nil {
				until = time.Until(*k.CooldownUntil)
			}
			t.Fatalf("key %d: the 429 never landed (cooldown left %v, want >= %v)", keyID, until, min)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A 429 the upstream answered lands on the key as a cooldown of about its
// Retry-After whether or not the client hung up after the answer came,
// through the HTTP proxy and through an upstream MCP tool alike.
func TestPropRateLimitVerdictOutlivesClient(t *testing.T) {
	e, s := newFeatureEnv(t)
	// The proxied call, or an MCP call in a session (not initialize).
	rt := &hangupRT{match: func(r *http.Request) bool { return r.URL.Path != "/mcp" || r.Header.Get("Mcp-Session-Id") != "" }}
	s.UpClient = &http.Client{Transport: rt}
	httpUp, httpSv := e.upstream("phang", nil)
	mcpUp, mcpSv := newPropMCPService(e, "pmhang", nil)
	_, tok := e.app(map[string]any{"name": "hanger", "mode": "both"})
	ctx := context.Background()
	n := 0
	rapid.Check(t, propBudget(40, func(t *rapid.T) {
		n++
		retry := rapid.IntRange(60, 900).Draw(t, "retry after")
		viaMCP := rapid.Bool().Draw(t, "via mcp")
		hang := rapid.Bool().Draw(t, "client hangs up")
		hdr := map[string]string{"Retry-After": strconv.Itoa(retry)}
		sv := httpSv
		if viaMCP {
			sv = mcpSv
		}
		var keys struct{ Keys []store.Key }
		e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", sv.ID), map[string]any{"keys": []map[string]any{{"secret": fmt.Sprintf("hang-key-%04d", n)}}}, 201, &keys)
		keyID := keys.Keys[0].ID
		httpUp.answer = func(_ string, _ *http.Request) (int, map[string]string, string) {
			return 429, hdr, `{"error":"Too many requests"}`
		}
		mcpUp.set(func(_ json.RawMessage, _ string) (int, map[string]string, []byte) {
			return 429, hdr, []byte(`{"error":"Too many requests"}`)
		})
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		if hang {
			rt.hangUp.Store(&cancel)
			defer rt.hangUp.Store(nil)
		}
		var req *http.Request
		if viaMCP {
			body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "pmhang_echo", "arguments": map[string]any{}}})
			req, _ = http.NewRequestWithContext(cctx, "POST", e.srv.URL+"/mcp", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
		} else {
			req, _ = http.NewRequestWithContext(cctx, "GET", fmt.Sprintf("%s/proxy/phang/thing/%d", e.srv.URL, n), nil)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		} else if !hang {
			t.Fatal(err)
		}
		waitCooldown(t, e.st, keyID, time.Duration(retry)*time.Second/2)
	}))
}

// Syncing an upstream MCP server that has no keys never panics or fails
// with a 5xx other than 502, whatever its egress and reach settings are and
// however its upstream answers; and a nil key picks the same client as a
// key with no egress of its own.
func TestPropUpstreamClientWithoutKey(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var eg struct {
		ID int64 `json:"id"`
	}
	e.do(e.super, "POST", "/api/admin/egress", map[string]any{"name": "eg", "url": "http://127.0.0.1:1"}, 201, &eg)
	up := &propMCPUp{}
	ts := httptest.NewServer(up)
	t.Cleanup(ts.Close)
	n := 0
	rapid.Check(t, propBudget(20, func(t *rapid.T) {
		n++
		sv := &store.Service{ID: int64(n), Provider: "mcp"}
		if rapid.Bool().Draw(t, "service egress") {
			sv.EgressID = &eg.ID
		}
		if rapid.Bool().Draw(t, "public only") {
			link := int64(n)
			sv.PeerLinkID = &link
		}
		c1, err1 := e.api.upstreamClient(ctx, sv, nil)
		c2, err2 := e.api.upstreamClient(ctx, sv, &store.Key{})
		if (err1 == nil) != (err2 == nil) || (err1 == nil && c1 != c2 && c1.Transport != c2.Transport) {
			t.Fatalf("a nil key chose %v/%v, a key with no egress %v/%v", c1, err1, c2, err2)
		}

		mode := rapid.SampledFrom([]string{"ok", "401", "down"}).Draw(t, "upstream")
		url := ts.URL + "/mcp"
		switch mode {
		case "401":
			up.set(nil)
			url = ts.URL + "/unauthorized"
		case "down":
			url = "http://127.0.0.1:1/mcp"
		}
		body := map[string]any{"provider": "mcp", "slug": fmt.Sprintf("open%d", n), "name": "open", "mcp_url": url}
		if sv.EgressID != nil {
			body["egress_id"] = eg.ID
		}
		var created store.Service
		e.do(e.super, "POST", "/api/admin/services", body, 201, &created)
		req, _ := http.NewRequest("POST", fmt.Sprintf("%s/api/admin/services/%d/mcp/sync", e.srv.URL, created.ID), strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		resp, err := e.super.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode >= 500 && resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("sync of a keyless %s server (egress %v): %d %s", mode, sv.EgressID != nil, resp.StatusCode, b)
		}
	}))
}
