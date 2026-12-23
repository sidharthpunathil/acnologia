package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// reviewedOpen is the gate's open list as last reviewed. A route pattern
// outside it that a locked request reaches fails the test below, so a new
// open route needs a look first (and an entry here).
var reviewedOpen = struct {
	prefixes []string
	exact    map[string]bool
}{
	prefixes: []string{"/proxy/", "/api/v1/", "/api/gate/", "/api/peer/v1/", "/api/claim/v1/"},
	exact: map[string]bool{"/healthz": true, "/robots.txt": true, "/mcp": true, "/api/gate": true, "/api/v1": true,
		"/api/cli/device": true, "/api/cli/device/token": true, "/.well-known/acnologia": true, "/api/public/github": true,
		"/.well-known/oauth-protected-resource": true, "/.well-known/oauth-protected-resource/mcp": true,
		"/.well-known/oauth-authorization-server": true, "/.well-known/oauth-protected-resource/mcp/control": true,
		"/oauth/authorize": true, "/oauth/register": true, "/oauth/token": true, "/oauth/revoke": true, "/oauth/callback": true},
}

// openPattern reports whether a matched route pattern is one the gate
// leaves open, by the reviewed list.
func openPattern(p string) bool {
	if reviewedOpen.exact[p] || reviewedOpen.exact[strings.TrimSuffix(p, "/")] {
		return true
	}
	for _, pre := range reviewedOpen.prefixes {
		if strings.HasPrefix(p, pre) || p+"/" == pre {
			return true
		}
	}
	return false
}

// With an access password set and no credentials, a request either gets
// the lock (401 locked) or the SPA shell, or it reached a route the gate
// lists as open: however the path is written (dot segments, encoded
// slashes and dots, double slashes), gateOpen held for it and the route
// chi picked is an open one.
func TestPropLockedGateOpensOnlyOpenRoutes(t *testing.T) {
	e := newGateEnv(t)
	h := e.api.Router()
	mux := h.(*chi.Mux)
	piece := rapid.SampledFrom([]string{"api", "admin", "v1", "proxy", "serpapi", "users", "keys", "mcp", "control", "gate", "peer", "claim",
		"cli", "device", "token", "lookup", ".", "..", "%2e%2e", "%2E", "%2f", "%2F", "", "healthz", "docs", "x.md", "oauth", "requests", "1", "me", "tokens"})
	rapid.Check(t, func(t *rapid.T) {
		segs := rapid.SliceOfN(piece, 1, 6).Draw(t, "segments")
		p := "/" + strings.Join(segs, "/")
		method := rapid.SampledFrom([]string{"GET", "POST", "PATCH", "DELETE", "HEAD"}).Draw(t, "method")
		r := httptest.NewRequest(method, "http://acn.local"+p, strings.NewReader(`{}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Requested-With", "test")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		locked := w.Code == 401 && body.Error.Code == "locked"
		shell := (method == "GET" || method == "HEAD") && strings.HasPrefix(w.Header().Get("Content-Type"), "text/html")
		if locked || shell {
			return
		}
		probe := httptest.NewRequest(method, "http://acn.local"+p, nil)
		if !gateOpen(probe) {
			t.Fatalf("%s %s passed the locked gate (%d %s) but gateOpen is false", method, p, w.Code, w.Body.String())
		}
		routePath := probe.URL.RawPath
		if routePath == "" {
			routePath = probe.URL.Path
		}
		rctx := chi.NewRouteContext()
		if mux.Match(rctx, method, routePath) && !openPattern(rctx.RoutePattern()) {
			t.Fatalf("%s %s reached route %s through the locked gate (%d)", method, p, rctx.RoutePattern(), w.Code)
		}
	})
}

// fillParams puts a value in every {param} of a route pattern and drops a
// trailing wildcard.
func fillParams(pattern, v string) string {
	var out []string
	for _, s := range strings.Split(pattern, "/") {
		switch {
		case s == "*":
			out = append(out, "x")
		case strings.HasPrefix(s, "{"):
			out = append(out, v)
		default:
			out = append(out, s)
		}
	}
	return strings.Join(out, "/")
}

// The routes a browser's session cookie can drive refuse a cross site
// write: every POST, PUT, PATCH or DELETE sent with the superadmin's
// cookie, a simple content type and no X-Requested-With is refused (400
// csrf or 415), or is a route that does not act on the cookie at all.
func TestPropCookieWritesNeedJSONOnly(t *testing.T) {
	e := newEnv(t)
	mux := e.api.Router().(*chi.Mux)
	type route struct{ method, pattern string }
	var writes []route
	_ = chi.Walk(mux, func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		// chi.Walk also lists CONNECT and TRACE for routes mounted for
		// every method; those are not writes a form can send.
		switch method {
		case "POST", "PUT", "PATCH", "DELETE":
			writes = append(writes, route{method, pattern})
		}
		return nil
	})
	if len(writes) < 50 {
		t.Fatalf("only %d write routes found", len(writes))
	}
	cookie := e.cookieOf(e.super)
	h := e.api.Router()
	rapid.Check(t, func(t *rapid.T) {
		rt := rapid.SampledFrom(writes).Draw(t, "route")
		p := fillParams(rt.pattern, rapid.SampledFrom([]string{"1", "serpapi", "abc"}).Draw(t, "param"))
		ctype := rapid.SampledFrom([]string{"", "text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x"}).Draw(t, "content type")
		body := rapid.SampledFrom([]string{"", "a=b", `{"x":1}`}).Draw(t, "body")
		r := httptest.NewRequest(rt.method, "http://127.0.0.1"+p, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:5555"
		r.Header.Set("Cookie", cookie)
		if ctype != "" {
			r.Header.Set("Content-Type", ctype)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		// A 2xx means the handler ran: only a route that does not read the
		// session cookie may do that.
		if w.Code >= 200 && w.Code < 300 && cookieRoute(rt.pattern) {
			t.Fatalf("%s %s with a session cookie and %q ran without the CSRF guard: %d %s", rt.method, p, ctype, w.Code, w.Body.String())
		}
	})
}

// cookieRoute reports whether a route authenticates with the dashboard
// session cookie.
func cookieRoute(pattern string) bool {
	for _, pre := range []string{"/api/admin/", "/api/admin", "/api/cli/device/approve", "/api/cli/device/deny", "/api/oauth/requests/", "/api/auth/"} {
		if strings.HasPrefix(pattern, pre) {
			return true
		}
	}
	return false
}

// Person credentials are minted and approved only from a dashboard
// session: an admin API token, of any scope, is refused (403
// session_required) on every session only route, whatever ids it names.
func TestPropSessionOnlyRefusesAPITokens(t *testing.T) {
	e := newEnv(t)
	tokens := map[string]string{}
	for _, scope := range []string{store.ScopeRead, store.ScopeWrite, store.ScopeAdmin} {
		var out struct {
			Token string `json:"token"`
		}
		e.do(e.super, "POST", "/api/admin/tokens", map[string]any{"name": "t-" + scope, "scope": scope}, 201, &out)
		tokens[scope] = out.Token
	}
	routes := []struct{ method, path string }{
		{"PATCH", "/api/admin/me"}, {"GET", "/api/admin/tokens"}, {"POST", "/api/admin/tokens"},
		{"GET", "/api/cli/device/lookup?code=ABCD-EFGH"}, {"POST", "/api/cli/device/approve"}, {"POST", "/api/cli/device/deny"},
		{"GET", "/api/oauth/requests/{rid}"}, {"POST", "/api/oauth/requests/{rid}/approve"}, {"POST", "/api/oauth/requests/{rid}/deny"},
	}
	rapid.Check(t, func(t *rapid.T) {
		rt := rapid.SampledFrom(routes).Draw(t, "route")
		scope := rapid.SampledFrom([]string{store.ScopeRead, store.ScopeWrite, store.ScopeAdmin}).Draw(t, "scope")
		p := strings.ReplaceAll(rt.path, "{rid}", rapid.SampledFrom([]string{"req_1", "x", "1"}).Draw(t, "rid"))
		b, _ := json.Marshal(map[string]any{"name": "new", "scope": "admin", "code": "ABCD-EFGH", "password": "supersecret2", "current_password": "supersecret1"})
		r := httptest.NewRequest(rt.method, "http://127.0.0.1"+p, bytes.NewReader(b))
		r.RemoteAddr = "127.0.0.1:5555"
		r.Header.Set("Authorization", "Bearer "+tokens[scope])
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		e.api.Router().ServeHTTP(w, r)
		if w.Code < 400 {
			t.Fatalf("an API token with scope %s ran %s %s: %d %s", scope, rt.method, p, w.Code, w.Body.String())
		}
		if w.Code != 403 && w.Code != 401 {
			t.Fatalf("%s %s with an API token: %d %s", rt.method, p, w.Code, w.Body.String())
		}
	})
}

// The Assistant never builds a request to a credential route, whatever ids
// and slugs the model puts in a tool's input (../ segments, encoded
// slashes, query marks): no chat tool's in-process call goes to the token,
// account, CLI sign in or OAuth approval routes.
func TestPropAssistantNeverMintsCredentials(t *testing.T) {
	e, s := newFeatureEnv(t)
	e.upstream("svc", nil, "assist-key-1")
	// Every in-process call is recorded with the route chi picks for it.
	var calls []string
	inner := s.Router()
	mux := inner.(*chi.Mux)
	s.routerOnce.Do(func() {
		s.routerH = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rp := r.URL.RawPath
			if rp == "" {
				rp = r.URL.Path
			}
			rctx := chi.NewRouteContext()
			pattern := "(none)"
			if mux.Match(rctx, r.Method, rp) {
				pattern = rctx.RoutePattern()
			}
			calls = append(calls, r.Method+" "+pattern)
			inner.ServeHTTP(w, r)
		})
	})
	cs := catalogSession(t, e, s)
	total := 0
	t.Cleanup(func() {
		if total == 0 && !t.Failed() && !t.Skipped() {
			t.Error("no chat tool made a call: the property checked nothing")
		}
	})
	bad := func(call string) bool {
		method, pattern, _ := strings.Cut(call, " ")
		switch {
		case strings.HasPrefix(pattern, "/api/admin/tokens"), strings.HasPrefix(pattern, "/api/cli/device/"),
			strings.HasPrefix(pattern, "/api/oauth/requests/"), pattern == "/api/admin/me" && method != "GET":
			return true
		}
		return false
	}
	evil := []string{"../tokens", "..%2Ftokens", "1/../../tokens", "%2e%2e/%2e%2e/tokens", "1?x=", "me", "../me", "tokens",
		"../../cli/device/approve", "1#frag", "svc", "1"}
	var names []string
	for _, tl := range chatTools {
		switch tl.Name {
		case "ask_user", "wait":
			continue
		}
		names = append(names, tl.Name)
	}
	rapid.Check(t, func(t *rapid.T) {
		tl := chatToolByName(rapid.SampledFrom(names).Draw(t, "tool"))
		in := map[string]any{}
		for k := range tl.Props {
			if rapid.IntRange(0, 2).Draw(t, "set "+k) == 0 {
				continue
			}
			if rapid.Bool().Draw(t, "number "+k) {
				in[k] = float64(rapid.IntRange(0, 3).Draw(t, "n"))
			} else {
				in[k] = rapid.SampledFrom(evil).Draw(t, "v")
			}
		}
		calls = calls[:0]
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() { _ = recover() }()
			tl.Run(cs, in)
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Skipf("%s did not finish", tl.Name)
		}
		total += len(calls)
		for _, c := range calls {
			if bad(c) {
				t.Fatalf("tool %s with %v called %s", tl.Name, in, c)
			}
		}
	})
}

// The role a request acts with is the user's current role for a session,
// and the lower of the owner's current role and the token's scope for an
// API token, however roles change and users are disabled in between; a
// disabled user's session and tokens get 401.
func TestPropEffectiveRoleIsMinOfOwnerAndScope(t *testing.T) {
	e := newEnv(t)
	roles := []store.Role{store.RoleMember, store.RoleAdmin, store.RoleSuperadmin}
	scopes := []string{store.ScopeRead, store.ScopeWrite, store.ScopeAdmin}
	rank := map[store.Role]int{store.RoleMember: 0, store.RoleAdmin: 1, store.RoleSuperadmin: 2}
	type person struct {
		id     int64
		c      *http.Client
		role   store.Role
		off    bool
		tokens map[string]string
		email  string
	}
	people := []*person{}
	for i := range 2 {
		email := fmt.Sprintf("p%d@x.io", i)
		var u store.User
		e.do(e.super, "POST", "/api/admin/users", map[string]any{"email": email, "password": "personpass12", "role": "superadmin"}, 201, &u)
		c := client()
		e.do(c, "POST", "/api/auth/login", map[string]any{"email": email, "password": "personpass12"}, 200, nil)
		p := &person{id: u.ID, c: c, role: store.RoleSuperadmin, tokens: map[string]string{}, email: email}
		for _, sc := range scopes {
			var out struct {
				Token string `json:"token"`
			}
			e.do(c, "POST", "/api/admin/tokens", map[string]any{"name": "t-" + sc, "scope": sc}, 201, &out)
			p.tokens[sc] = out.Token
		}
		people = append(people, p)
	}
	me := func(c *http.Client, tok string) (int, store.Role) {
		req, _ := http.NewRequest("GET", e.srv.URL+"/api/admin/me", nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var u store.User
		_ = json.NewDecoder(resp.Body).Decode(&u)
		return resp.StatusCode, u.Role
	}
	rapid.Check(t, propBudget(40, func(t *rapid.T) {
		p := rapid.SampledFrom(people).Draw(t, "person")
		switch rapid.SampledFrom([]string{"role", "disable", "enable", "probe", "probe"}).Draw(t, "op") {
		case "role":
			r := rapid.SampledFrom(roles).Draw(t, "new role")
			e.do(e.super, "PATCH", fmt.Sprintf("/api/admin/users/%d", p.id), map[string]any{"role": r}, 200, nil)
			p.role = r
		case "disable":
			e.do(e.super, "PATCH", fmt.Sprintf("/api/admin/users/%d", p.id), map[string]any{"disabled": true}, 200, nil)
			p.off = true
		case "enable":
			e.do(e.super, "PATCH", fmt.Sprintf("/api/admin/users/%d", p.id), map[string]any{"disabled": false}, 200, nil)
			p.off = false
		}
		for _, sc := range append([]string{""}, scopes...) {
			code, got := me(p.c, p.tokens[sc])
			if sc != "" {
				code, got = me(http.DefaultClient, p.tokens[sc])
			}
			if p.off {
				if code != 401 {
					t.Fatalf("disabled user, scope %q: %d %s", sc, code, got)
				}
				continue
			}
			if code == 401 && sc == "" {
				// Disabling ended the session for good; sign in again.
				c := client()
				e.do(c, "POST", "/api/auth/login", map[string]any{"email": p.email, "password": "personpass12"}, 200, nil)
				p.c = c
				code, got = me(p.c, "")
			}
			want := p.role
			if sc != "" {
				if sr, _ := store.ScopeRole(sc); rank[sr] < rank[want] {
					want = sr
				}
			}
			if code != 200 || got != want {
				t.Fatalf("role %s, scope %q: %d acting as %q, want %q", p.role, sc, code, got, want)
			}
		}
	}))
}
