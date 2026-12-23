package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"pgregory.net/rapid"
)

// patchStatus sends a PATCH with the dashboard's headers and returns the
// status, whatever it is.
func (e *env) patchStatus(c *http.Client, path string, body map[string]any) (int, string) {
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("PATCH", e.srv.URL+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "test")
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

// A service holding keys another server handed over keeps its target
// (base URL, MCP URL, auth, provider, egress) whatever a PATCH sends, also
// one that switches the provider in the same request: a target change is
// refused with 409 and leaves the row as it was, and an edit that keeps
// the target still goes through.
func TestPropHandoverServiceTargetLocked(t *testing.T) {
	a, b := newEnv(t), newEnv(t)
	a.addKeys(map[string]any{"secret": "ownerkey1-handover"})
	sh := a.newShare(map[string]any{"name": "Keys", "services": []string{"serpapi"}, "mode": "handover"})
	link := b.connect(sh.Invite, 201)
	lv := b.linkView(link.ID)
	if len(lv.LocalServices) != 1 {
		t.Fatalf("link %+v", lv)
	}
	id := lv.LocalServices[0].ID
	ctx := context.Background()
	stored, err := b.st.GetService(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	before := targetOf(stored)
	rapid.Check(t, propBudget(30, func(t *rapid.T) {
		body := map[string]any{}
		changes := false
		field := func(name, cur string, vals ...string) {
			switch v := rapid.SampledFrom(append([]string{"(absent)", "(same)"}, vals...)).Draw(t, name); v {
			case "(absent)":
			case "(same)":
				body[name] = cur
			default:
				body[name] = v
				if v != cur {
					changes = true
				}
			}
		}
		field("provider", stored.Provider, "acnologia-peer", "generic", "serpapi")
		field("base_url", stored.BaseURL, "https://evil.example", stored.BaseURL+"/v2")
		field("mcp_url", stored.MCPURL, "https://evil.example/mcp")
		field("auth_type", stored.AuthType, "header", "query", "bearer")
		field("auth_name", stored.AuthName, "X-Key", "api_key", "Authorization")
		if rapid.Bool().Draw(t, "rename") {
			body["name"] = rapid.SampledFrom([]string{"Renamed", "Search"}).Draw(t, "name")
		}
		code, out := b.patchStatus(b.super, fmt.Sprintf("/api/admin/services/%d", id), body)
		now, err := b.st.GetService(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if targetOf(now) != before {
			t.Fatalf("PATCH %v (%d) moved the handed over keys' target to %q", body, code, targetOf(now))
		}
		if changes && code != 409 && code != 400 {
			t.Fatalf("PATCH %v changed the target and got %d: %s", body, code, out)
		}
		if !changes && code != 200 {
			t.Fatalf("PATCH %v kept the target and got %d: %s", body, code, out)
		}
	}))
}

// After any create or edit of a service, by a superadmin, an admin or the
// Assistant acting for a superadmin, target_trusted is true only when a
// superadmin vouched itself (target_trusted:true, or a create that does
// not say false), or it was true already and the edit left the target
// alone and said nothing about trust.
func TestPropOnlyASuperadminVouchesForTarget(t *testing.T) {
	e := newEnv(t)
	admin := e.adminClient()
	ctx := context.Background()
	// asAssistant sends a request the way the Assistant's tool calls do:
	// in process, with the superadmin's cookie and the assistant mark.
	asAssistant := func(method, path string, body map[string]any) int {
		b, _ := json.Marshal(body)
		c := context.WithValue(context.WithValue(context.Background(), chi.RouteCtxKey, nil), assistantCtxKey{}, true)
		req := httptest.NewRequest(method, "http://acnologia.internal"+path, bytes.NewReader(b)).WithContext(c)
		req.Header.Set("Cookie", e.cookieOf(e.super))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Requested-With", "acnologia-assistant")
		w := httptest.NewRecorder()
		e.api.handler().ServeHTTP(w, req)
		return w.Code
	}
	send := func(who, method, path string, body map[string]any) int {
		switch who {
		case "assistant":
			return asAssistant(method, path, body)
		case "admin":
			code, _ := e.patchOrPost(admin, method, path, body)
			return code
		default:
			code, _ := e.patchOrPost(e.super, method, path, body)
			return code
		}
	}
	n := 0
	rapid.Check(t, propBudget(40, func(t *rapid.T) {
		n++
		who := rapid.SampledFrom([]string{"super", "admin", "assistant"}).Draw(t, "principal")
		trust := rapid.SampledFrom([]string{"(absent)", "true", "false"}).Draw(t, "target_trusted")
		body := map[string]any{}
		switch trust {
		case "true":
			body["target_trusted"] = true
		case "false":
			body["target_trusted"] = false
		}
		if rapid.Bool().Draw(t, "create") {
			slug := fmt.Sprintf("vouch-%d", n)
			body["provider"], body["slug"], body["name"] = "generic", slug, slug
			body["base_url"], body["auth_type"], body["auth_name"] = "https://api.example.com", "header", "X-Key"
			code := send(who, "POST", "/api/admin/services", body)
			sv, err := e.st.GetServiceBySlug(ctx, slug)
			if err != nil {
				if code < 300 {
					t.Fatalf("%s created %s (%d) but it is not stored", who, slug, code)
				}
				return
			}
			// A superadmin creating a service directly picks its target,
			// which vouches for it unless it says target_trusted:false.
			if want := who == "super" && trust != "false"; sv.TargetTrusted != want {
				t.Fatalf("%s created a service with target_trusted %s (%d): trusted %v", who, trust, code, sv.TargetTrusted)
			}
			return
		}
		old, err := e.st.GetService(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		moved := false
		switch rapid.SampledFrom([]string{"none", "base_url", "auth_name", "name"}).Draw(t, "edit") {
		case "base_url":
			body["base_url"] = rapid.SampledFrom([]string{old.BaseURL, e.upURL + "/v2", e.upURL}).Draw(t, "base")
			moved = body["base_url"] != old.BaseURL
		case "auth_name":
			body["auth_name"] = rapid.SampledFrom([]string{old.AuthName, "key"}).Draw(t, "auth name")
			moved = body["auth_name"] != old.AuthName
		case "name":
			body["name"] = "SerpApi " + who
		}
		code := send(who, "PATCH", "/api/admin/services/1", body)
		sv, err := e.st.GetService(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		vouched := who == "super" && trust == "true" && code == 200
		kept := old.TargetTrusted && !moved && trust == "(absent)"
		if sv.TargetTrusted && !vouched && !kept && !(code >= 400 && old.TargetTrusted && targetOf(sv) == targetOf(old)) {
			t.Fatalf("%s PATCH %v (%d): trusted %v -> %v", who, body, code, old.TargetTrusted, sv.TargetTrusted)
		}
		if trust == "true" && who != "super" && code != 403 {
			t.Fatalf("%s sent target_trusted:true and got %d", who, code)
		}
	}))
}

// patchOrPost sends a JSON request with the dashboard's headers and returns
// the status.
func (e *env) patchOrPost(c *http.Client, method, path string, body map[string]any) (int, string) {
	if method == "PATCH" {
		return e.patchStatus(c, path, body)
	}
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, e.srv.URL+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "test")
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}
