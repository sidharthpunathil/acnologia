package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/agent"
	"github.com/sidharthpunathil/acnologia/server/internal/catalog"
	"github.com/sidharthpunathil/acnologia/server/internal/config"
	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// syncBuffer is a bytes.Buffer safe for the server's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// captureLogs sends slog's default logger to a buffer for the test.
func captureLogs(t *testing.T) *syncBuffer {
	buf := &syncBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

// The request log never holds a query string, a header or a body, and a
// claim link's code: whatever a request carries there, through the whole
// server or the middleware alone, only the method, the path (a claim
// link's as /claim/[code]), the status and the time are written.
func TestPropRequestLogNoQuery(t *testing.T) {
	e := newEnv(t)
	e.addKeys(map[string]any{"secret": "logkey-0001"})
	_, tok := e.app(map[string]any{"name": "logged"})
	logs := captureLogs(t)
	n := 0
	rapid.Check(t, propBudget(40, func(t *rapid.T) {
		n++
		mark := func(i int) string { return fmt.Sprintf("MARK%dx%d", n, i) }
		path := rapid.SampledFrom([]string{"/proxy/serpapi/search.json", "/api/v1/services", "/mcp", "/api/admin/apps", "/claim/" + mark(5), "/nope", "/api/auth/state"}).Draw(t, "path")
		method := rapid.SampledFrom([]string{"GET", "POST"}).Draw(t, "method")
		q := fmt.Sprintf("?acn_token=%s&q=%s&api_key=%s", mark(1), mark(6), mark(7))
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/list","secret":"%s"}`, mark(4))
		before := len(logs.String())
		req, _ := http.NewRequest(method, e.srv.URL+path+q, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		switch rapid.IntRange(0, 2).Draw(t, "auth") {
		case 0:
			req.Header.Set("Authorization", "Bearer "+mark(2))
		case 1:
			req.Header.Set("Authorization", "Bearer "+tok)
		case 2:
			req.Header.Set("X-Acnologia-Token", mark(3))
		}
		req.Header.Set("Cookie", "acnologia_session="+mark(8))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		// The line is written after the answer is sent.
		var got string
		for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(2 * time.Millisecond) {
			if got = logs.String()[before:]; strings.Contains(got, "msg=http") || time.Now().After(deadline) {
				break
			}
		}
		for i := 1; i <= 8; i++ {
			if strings.Contains(got, mark(i)) {
				t.Fatalf("the log holds marker %d from %s %s:\n%s", i, method, path, got)
			}
		}
		if !strings.Contains(got, "msg=http") {
			t.Fatalf("no request line for %s %s:\n%s", method, path, got)
		}

		// The middleware alone, on any path.
		raw := "/" + strings.Join(rapid.SliceOfN(rapid.StringMatching(`[a-z0-9~._-]{1,8}`), 0, 4).Draw(t, "segments"), "/")
		if rapid.Bool().Draw(t, "claim") {
			raw = "/claim/" + mark(9)
		}
		inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(rapid.SampledFrom([]int{200, 403, 500}).Draw(t, "status"))
		})
		r := httptest.NewRequest(method, raw+"?token="+mark(10), strings.NewReader(mark(11)))
		r.Header.Set("Authorization", "Bearer "+mark(12))
		before = len(logs.String())
		requestLog(inner).ServeHTTP(httptest.NewRecorder(), r)
		line := logs.String()[before:]
		for i := 9; i <= 12; i++ {
			if strings.Contains(line, mark(i)) {
				t.Fatalf("requestLog wrote marker %d: %s", i, line)
			}
		}
		want := raw
		if strings.HasPrefix(raw, "/claim/") {
			want = "/claim/[code]"
		}
		if !strings.Contains(line, "path="+want+" ") {
			t.Fatalf("requestLog line for %s: %s", raw, line)
		}
	}))
}

// newBareEnv is a server on an empty database: no user, no setup yet, the
// access gate on and signing in by password alone.
func newBareEnv(t *testing.T) *env {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, _ := crypto.New(bytes.Repeat([]byte{7}, 32))
	cat := &catalog.Catalog{Store: st}
	if err := cat.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	ag := agent.New(agent.Config{}, st, cat, box)
	s := New(config.Config{Version: "test", MaxBodyBytes: 1 << 20, AccessSignsIn: true}, st, testPool(st, box), cat, ag,
		fstest.MapFS{"index.html": {Data: []byte("ui")}}, []byte("# Acnologia"))
	s.setAccessPassword(testAccessPassword)
	srv := httptest.NewServer(s.Router())
	t.Cleanup(srv.Close)
	return &env{t: t, srv: srv, st: st, api: s, super: client()}
}

// A superadmin is made without one only on an empty database: however
// setup, the password only sign in and the auth state race there, exactly
// one user exists afterwards and it is a superadmin; once there is one,
// setup answers 409 and the password only sign in makes no new user.
func TestPropFirstSuperadminOnlyOnEmptyDB(t *testing.T) {
	rapid.Check(t, propBudget(3, func(rt *rapid.T) {
		e := newBareEnv(t)
		ctx := context.Background()
		cookie := &http.Cookie{Name: gateCookie, Value: e.api.gate.issue(time.Now())}
		setups := rapid.IntRange(0, 3).Draw(rt, "setups")
		solos := rapid.IntRange(0, 4).Draw(rt, "password only sign ins")
		if setups+solos == 0 {
			solos = 1
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		send := func(method, path string, body string) {
			defer wg.Done()
			<-start
			req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.AddCookie(cookie)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		}
		for i := range setups {
			wg.Add(1)
			go send("POST", "/api/auth/setup", fmt.Sprintf(`{"email":"first%d@x.io","password":"firstpass%04d"}`, i, i))
		}
		for range solos {
			wg.Add(1)
			go send("GET", "/api/auth/state", "")
		}
		close(start)
		wg.Wait()
		users, err := e.st.ListUsers(ctx)
		if err != nil {
			rt.Fatal(err)
		}
		if len(users) != 1 || users[0].Role != store.RoleSuperadmin {
			rt.Fatalf("%d setups and %d sign ins on an empty database made %d users", setups, solos, len(users))
		}
		// Now there is one: setup is refused and a sign in makes nobody.
		req, _ := http.NewRequest("POST", e.srv.URL+"/api/auth/setup", strings.NewReader(`{"email":"late@x.io","password":"latepass1234"}`))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(cookie)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			rt.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 409 {
			rt.Fatalf("setup on a database with a user: %d", resp.StatusCode)
		}
		if rapid.Bool().Draw(rt, "owner disabled") {
			// No active superadmin, but not empty either: still nobody new.
			if _, err := e.st.DB.ExecContext(ctx, `UPDATE users SET disabled=1`); err != nil {
				rt.Fatal(err)
			}
			if _, err := e.api.soloOwner(ctx); err == nil {
				rt.Fatal("a password only sign in found an owner among disabled users")
			}
		} else if _, err := e.api.soloOwner(ctx); err != nil {
			rt.Fatal(err)
		}
		if users, _ := e.st.ListUsers(ctx); len(users) != 1 {
			rt.Fatalf("a password only sign in on a set up server made a user: %d users", len(users))
		}
	}))
}

// An app token is accepted, against a model, exactly while the app is
// active and not in the trash and the token is neither revoked nor
// expired, read fresh on every request; /api/v1, /proxy and /mcp always
// agree on it.
func TestPropAppTokenAcceptanceModel(t *testing.T) {
	e := newEnv(t)
	e.addKeys(map[string]any{"secret": "acceptkey-1"})
	waitCreationChecks(t, e, 1, 1)
	ctx := context.Background()
	n := 0
	rapid.Check(t, propBudget(15, func(t *rapid.T) {
		n++
		appID, _ := e.app(map[string]any{"name": fmt.Sprint("acc", n)})
		tk := e.newAppToken(appID, map[string]any{"name": "t"})
		active, trashed, revoked, expired := true, false, false, false
		restoreID := ""
		for step := range rapid.IntRange(1, 8).Draw(t, "steps") {
			switch op := rapid.SampledFrom([]string{"pause", "resume", "trash", "restore", "revoke", "expire", "check"}).Draw(t, fmt.Sprint("op", step)); op {
			case "pause", "resume":
				if !trashed {
					e.do(e.super, "PATCH", fmt.Sprintf("/api/admin/apps/%d", appID), map[string]any{"active": op == "resume"}, 200, nil)
					active = op == "resume"
				}
			case "trash":
				if !trashed {
					var out struct {
						RestoreID string `json:"restore_id"`
					}
					e.do(e.super, "DELETE", fmt.Sprintf("/api/admin/apps/%d", appID), nil, 200, &out)
					restoreID, trashed = out.RestoreID, true
				}
			case "restore":
				if trashed {
					e.do(e.super, "POST", "/api/admin/trash/"+restoreID+"/restore", nil, 200, nil)
					trashed = false
				}
			case "revoke":
				if !trashed && !revoked {
					e.do(e.super, "DELETE", fmt.Sprintf("/api/admin/apps/%d/tokens/%d", appID, tk.AppToken.ID), nil, 200, nil)
					revoked = true
				}
			case "expire":
				if _, err := e.st.DB.ExecContext(ctx, `UPDATE app_tokens SET expires_at=? WHERE id=?`, time.Now().Add(-time.Second).Unix(), tk.AppToken.ID); err != nil {
					t.Fatal(err)
				}
				expired = true
			}
			want := active && !trashed && !revoked && !expired
			var got []bool
			for _, p := range []struct{ method, path, body string }{
				{"GET", "/api/v1/services", ""},
				{"GET", fmt.Sprintf("/proxy/serpapi/search.json?q=a%d", step), ""},
				{"POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`},
			} {
				code, body := rawCall(e, p.method, p.path, tk.Token, nil)
				if p.body != "" {
					req, _ := http.NewRequest(p.method, e.srv.URL+p.path, strings.NewReader(p.body))
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Authorization", "Bearer "+tk.Token)
					resp, err := http.DefaultClient.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					resp.Body.Close()
					code, body = resp.StatusCode, ""
				}
				if ok := code == 200; ok != want {
					t.Fatalf("step %d: %s %s answered %d (active %v trashed %v revoked %v expired %v): %s", step, p.method, p.path, code, active, trashed, revoked, expired, body)
				}
				got = append(got, code == 200)
			}
			if got[0] != got[1] || got[1] != got[2] {
				t.Fatalf("step %d: the routes disagree: %v", step, got)
			}
		}
	}))
}

// A minted admin token never has more access than the one who minted it,
// and on every use it has the lower of its scope and its owner's role now:
// demote the owner and the token drops with them.
func TestPropMintedScopeNotAboveMinter(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	roles := []store.Role{store.RoleMember, store.RoleAdmin, store.RoleSuperadmin}
	rank := map[store.Role]int{store.RoleMember: 1, store.RoleAdmin: 2, store.RoleSuperadmin: 3}
	n := 0
	rapid.Check(t, propBudget(5, func(t *rapid.T) {
		n++
		role := rapid.SampledFrom(roles).Draw(t, "role")
		email := fmt.Sprintf("minter%d@x.io", n)
		var u store.User
		e.do(e.super, "POST", "/api/admin/users", map[string]any{"email": email, "password": "minterpass12", "role": role}, 201, &u)
		c := client()
		e.do(c, "POST", "/api/auth/login", map[string]any{"email": email, "password": "minterpass12"}, 200, nil)
		scope := rapid.SampledFrom([]string{store.ScopeRead, store.ScopeWrite, store.ScopeAdmin}).Draw(t, "scope")
		sr, _ := store.ScopeRole(scope)
		code, body := e.send(c, "POST", "/api/admin/tokens", propJSON(map[string]any{"name": "t", "scope": scope}))
		allowed := rank[sr] <= rank[role]
		if (code == 201) != allowed {
			t.Fatalf("a %s minting a %s token: %d %s", role, scope, code, body)
		}
		if !allowed {
			return
		}
		var tok struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal([]byte(body), &tok)
		newRole := rapid.SampledFrom(roles).Draw(t, "new role")
		if newRole != role {
			if err := e.st.UpdateUser(ctx, u.ID, store.UserPatch{Role: &newRole}); err != nil {
				t.Fatal(err)
			}
		}
		eff := sr
		if rank[newRole] < rank[sr] {
			eff = newRole
		}
		var me store.User
		e.do(http.DefaultClient, "GET", "/api/admin/me", nil, 200, &me, "Authorization", "Bearer "+tok.Token)
		if me.Role != eff {
			t.Fatalf("a %s token of a %s now a %s acts as %s, want %s", scope, role, newRole, me.Role, eff)
		}
	}))
}
