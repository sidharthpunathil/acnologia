package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// send runs one request on the test server without failing the test, for
// requests started in a goroutine.
func (e *env) send(c *http.Client, method, path string, body []byte) (int, string) {
	req, _ := http.NewRequest(method, e.srv.URL+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// deleteUser reads its target under userMu: a delete that waited on the
// lock while the target was promoted and the only other superadmin demoted
// must not remove the last active superadmin.
func TestDeleteUserRereadsTargetUnderLock(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	var m store.User
	e.do(e.super, "POST", "/api/admin/users", map[string]any{"email": "m@x.io", "password": "memberpass12", "role": "member"}, 201, &m)
	root, _ := e.st.GetUserByEmail(ctx, "root@x.io")

	e.api.userMu.Lock()
	done := make(chan int)
	go func() {
		code, _ := e.send(e.super, "DELETE", "/api/admin/users/"+itoa(int(m.ID)), nil)
		done <- code
	}()
	time.Sleep(100 * time.Millisecond) // the delete is waiting on userMu
	super, member := store.RoleSuperadmin, store.RoleMember
	if err := e.st.UpdateUser(ctx, m.ID, store.UserPatch{Role: &super}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.UpdateUser(ctx, root.ID, store.UserPatch{Role: &member}); err != nil {
		t.Fatal(err)
	}
	e.api.userMu.Unlock()
	if code := <-done; code != 400 {
		t.Fatalf("delete of the last active superadmin answered %d, want 400", code)
	}
	if n, _ := e.st.CountSuperadmins(ctx); n != 1 {
		t.Fatalf("%d active superadmins left, want 1", n)
	}
}

// leaseHiddenOf reads the app's lease_hidden from the store.
func (e *env) leaseHiddenOf(id int64) bool {
	a, err := e.st.GetApp(context.Background(), id)
	return err == nil && a.LeaseHidden
}

// An app's lease_hidden is on only when a superadmin set it after every
// credential someone below superadmin made on it: interleave a superadmin
// turning it on, app tokens made by an admin and by the superadmin, MCP
// connections approved by either and redeemed later, and an admin's token
// raced against the superadmin's write, against a model.
func TestPropLeaseHiddenOnlyWithSuperadminCredentials(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	admin := e.adminClient()
	f := registerClient(t, e)
	e.api.oauthSt().authorize = newClientLimit(1_000_000, 0, 0, 0)
	appID, _ := e.app(map[string]any{"name": "hidden-app"})
	path := "/api/admin/apps/" + itoa(int(appID))
	n := 0
	fewChecks(t, 15)
	rapid.Check(t, func(rt *rapid.T) {
		off := false
		if err := e.st.PatchApp(ctx, appID, store.AppPatch{LeaseHidden: &off}); err != nil {
			rt.Fatal(err)
		}
		model := false
		type code struct {
			code  string
			super bool
		}
		var codes []code
		mint := func(c *http.Client) (int, string) {
			n++
			b, _ := json.Marshal(map[string]any{"name": "t" + itoa(n)})
			return e.send(c, "POST", path+"/tokens", b)
		}
		approve := func(c *http.Client) string {
			rid := f.requestID(t)
			b, _ := json.Marshal(map[string]any{"app_id": appID})
			st, body := e.send(c, "POST", "/api/oauth/requests/"+rid+"/approve", b)
			var out struct{ Redirect string }
			_ = json.Unmarshal([]byte(body), &out)
			u, err := url.Parse(out.Redirect)
			if st != 200 || err != nil {
				rt.Fatalf("approve: %d %s", st, body)
			}
			return u.Query().Get("code")
		}
		rt.Repeat(map[string]func(*rapid.T){
			"superSets": func(rt *rapid.T) {
				if st, body := e.send(e.super, "PATCH", path, []byte(`{"lease_hidden":true}`)); st != 200 {
					rt.Fatalf("set lease_hidden: %d %s", st, body)
				}
				model = true
			},
			"adminToken": func(rt *rapid.T) {
				if st, body := mint(admin); st != 201 {
					rt.Fatalf("admin token: %d %s", st, body)
				}
				model = false
			},
			"superToken": func(rt *rapid.T) {
				if st, body := mint(e.super); st != 201 {
					rt.Fatalf("super token: %d %s", st, body)
				}
			},
			"adminApproves": func(rt *rapid.T) {
				codes = append(codes, code{code: approve(admin)})
				model = false
			},
			"superApproves": func(rt *rapid.T) {
				codes = append(codes, code{code: approve(e.super), super: true})
			},
			"redeem": func(rt *rapid.T) {
				if len(codes) == 0 {
					rt.Skip("no code waiting")
				}
				i := rapid.IntRange(0, len(codes)-1).Draw(rt, "code")
				c := codes[i]
				codes = append(codes[:i], codes[i+1:]...)
				if st, out := f.exchange(t, c.code, nil); st != 200 {
					rt.Fatalf("redeem: %d %v", st, out)
				}
				if !c.super {
					model = false
				}
			},
			// The superadmin's write takes the writer while the admin's
			// token request runs; whether the token was there when the
			// write ran decides the outcome.
			"adminTokenRaced": func(rt *rapid.T) {
				delay := time.Duration(rapid.IntRange(0, 3000).Draw(rt, "delay_us")) * time.Microsecond
				done := make(chan int)
				name := "t" + itoa(n+1)
				go func() {
					st, _ := mint(admin)
					done <- st
				}()
				time.Sleep(delay)
				tx, err := e.st.DB.BeginTx(ctx, nil)
				if err != nil {
					rt.Fatal(err)
				}
				var before int
				_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM app_tokens WHERE app_id=? AND name=?`, appID, name).Scan(&before)
				if _, err := tx.ExecContext(ctx, `UPDATE apps SET lease_hidden=1 WHERE id=?`, appID); err != nil {
					rt.Fatal(err)
				}
				time.Sleep(2 * time.Millisecond)
				if err := tx.Commit(); err != nil {
					rt.Fatal(err)
				}
				if st := <-done; st != 201 {
					rt.Fatalf("raced admin token: %d", st)
				}
				model = before > 0
			},
			"": func(rt *rapid.T) {
				if got := e.leaseHiddenOf(appID); got != model {
					rt.Fatalf("lease_hidden is %v, want %v", got, model)
				}
			},
		})
	})
}

// A running Assistant turn stops making calls once its user is disabled,
// deleted, signed out or demoted below the tool's role: a fake model asks
// for call_service again and again, the revoking write lands before one of
// its replies, and no call reaches the provider after that write.
func TestPropAssistantStopsWhenAccessEnds(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	var mu sync.Mutex
	var searches int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/search.json" {
			mu.Lock()
			searches++
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"search_metadata":{"status":"Success"},"total_searches_left":42}`))
	}))
	t.Cleanup(up.Close)
	var svc store.Service
	e.do(e.super, "POST", "/api/admin/services", map[string]any{"provider": "serpapi", "slug": "counted", "base_url": up.URL}, 201, &svc)
	e.do(e.super, "POST", "/api/admin/services/"+itoa(int(svc.ID))+"/keys", map[string]any{"keys": []map[string]any{{"secret": "kc1"}}}, 201, nil)
	waitCreationChecks(t, e, svc.ID, 1)

	// The model the server calls; each check sets the script it plays.
	var script func(context.Context, string, []anthropic.BetaMessageParam, []anthropic.BetaToolUnionParam) (*anthropic.BetaMessage, error)
	e.api.chatModel = func(ctx context.Context, sys string, msgs []anthropic.BetaMessageParam, tools []anthropic.BetaToolUnionParam) (*anthropic.BetaMessage, error) {
		mu.Lock()
		f := script
		mu.Unlock()
		return f(ctx, sys, msgs, tools)
	}
	// One call as the superadmin first makes the Assistant app, so every
	// check below reaches the proxy.
	warm := &fakeClaude{replies: []string{toolUse("tu_w", "call_service", `{"service":"counted","path":"/search.json"}`), text("ok")}}
	script = warm.converse
	e.do(e.super, "POST", "/api/admin/chat/threads/"+itoa(int(e.newChat(e.super)))+"/messages", map[string]any{"text": "warm up"}, 200, nil)
	mu.Lock()
	warmed := searches
	mu.Unlock()
	if warmed != 1 {
		t.Fatalf("the warm up call did not reach the provider: %d", warmed)
	}
	round := 0
	fewChecks(t, 20)
	rapid.Check(t, func(rt *rapid.T) {
		round++
		email := "turn" + itoa(round) + "@x.io"
		e.do(e.super, "POST", "/api/admin/users", map[string]any{"email": email, "password": "adminpass12", "role": "admin"}, 201, nil)
		c := client()
		e.do(c, "POST", "/api/auth/login", map[string]any{"email": email, "password": "adminpass12"}, 200, nil)
		u, _ := e.st.GetUserByEmail(ctx, email)
		id := e.newChat(c)

		n := rapid.IntRange(1, 6).Draw(rt, "calls")
		k := rapid.IntRange(0, n).Draw(rt, "revoke_before_reply")
		event := rapid.SampledFrom([]string{"disable", "delete", "sign_out", "demote"}).Draw(rt, "event")
		replies := []string{}
		for i := 0; i < n; i++ {
			replies = append(replies, toolUse("tu_"+itoa(i), "call_service", `{"service":"counted","path":"/search.json","query":{"q":"x`+itoa(i)+`"}}`))
		}
		replies = append(replies, text("done"))
		f := &fakeClaude{replies: replies}
		modelCalls := 0
		var before int
		mu.Lock()
		start := searches
		script = func(ctx context.Context, sys string, msgs []anthropic.BetaMessageParam, tools []anthropic.BetaToolUnionParam) (*anthropic.BetaMessage, error) {
			mu.Lock()
			i := modelCalls
			modelCalls++
			if i == k {
				before = searches - start
			}
			mu.Unlock()
			if i == k {
				var err error
				switch event {
				case "disable":
					yes := true
					err = e.st.UpdateUser(ctx, u.ID, store.UserPatch{Disabled: &yes})
				case "delete":
					err = e.st.DeleteUser(ctx, u.ID)
				case "sign_out":
					err = e.st.DeleteUserSessions(ctx, u.ID, "")
				case "demote":
					member := store.RoleMember
					err = e.st.UpdateUser(ctx, u.ID, store.UserPatch{Role: &member})
				}
				if err != nil {
					return nil, err
				}
			}
			return f.converse(ctx, sys, msgs, tools)
		}
		mu.Unlock()

		if st, body := e.send(c, "POST", "/api/admin/chat/threads/"+itoa(int(id))+"/messages", []byte(`{"text":"search a lot"}`)); st != 200 {
			rt.Fatalf("send: %d %s", st, body)
		}
		mu.Lock()
		after, calls := searches-start, modelCalls
		mu.Unlock()
		if before != k {
			rt.Fatalf("%d searches before the %s, want %d", before, event, k)
		}
		if after != before {
			rt.Fatalf("%d searches ran after the %s", after-before, event)
		}
		// Once the credential stops letting the user in, the model is not
		// called again; a demoted user's turn goes on without the tool.
		if want := n + 1; event == "demote" && calls != want || event != "demote" && k < n && calls != k+1 {
			rt.Fatalf("%d model calls after %s before reply %d of %d", calls, event, k, n)
		}
	})
}

// sendIdem is send with an Idempotency-Key and extra headers; it returns
// the status, the token in the answer and whether it was a replay.
func (e *env) sendIdem(c *http.Client, path, key string, body map[string]any, hdr ...string) (int, string, bool) {
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", e.srv.URL+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, "", false
	}
	defer resp.Body.Close()
	var out struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out.Token, resp.Header.Get("Idempotent-Replayed") == "true"
}

// A minted token is shown once per Idempotency-Key and caller scope: a
// retry with the same key, scope and body gets the same token back (the
// caller lost the first answer), the same key with another body is refused,
// and no other key or scope (another user, an API token, a lower role)
// ever gets a token another one was shown.
func TestPropMintedTokenShownOncePerIdempotencyKey(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	admin := e.adminClient()
	second := client() // a second session of the superadmin: the same scope
	e.do(second, "POST", "/api/auth/login", map[string]any{"email": "root@x.io", "password": "supersecret1"}, 200, nil)
	var at struct {
		Token string `json:"token"`
	}
	e.do(e.super, "POST", "/api/admin/tokens", map[string]any{"name": "ci", "scope": "admin"}, 201, &at)
	appID, _ := e.app(map[string]any{"name": "minted"})
	type caller struct {
		c     *http.Client
		scope string
		hdr   []string
	}
	callers := []caller{
		{e.super, "super-session", nil},
		{second, "super-session", nil},
		{admin, "admin-session", nil},
		{http.DefaultClient, "api-token", []string{"Authorization", "Bearer " + at.Token}},
	}
	routes := []string{"/api/admin/apps/" + itoa(int(appID)) + "/tokens", "/api/admin/tokens"}
	round := 0
	rapid.Check(t, func(rt *rapid.T) {
		round++
		type first struct {
			body   string
			status int
			token  string
		}
		seen := map[string]first{}   // scope|key -> first answer
		owner := map[string]string{} // token -> scope|key
		rt.Repeat(map[string]func(*rapid.T){
			"mint": func(rt *rapid.T) {
				who := rapid.IntRange(0, len(callers)-1).Draw(rt, "caller")
				route := rapid.SampledFrom(routes).Draw(rt, "route")
				key := fmt.Sprintf("r%d-%s", round, rapid.SampledFrom([]string{"a", "b", "c"}).Draw(rt, "key"))
				name := rapid.SampledFrom([]string{"x", "y"}).Draw(rt, "name")
				c := callers[who]
				body := map[string]any{"name": name}
				if route == "/api/admin/tokens" {
					body["scope"] = "read"
				}
				st, tok, replayed := e.sendIdem(c.c, route, key, body, c.hdr...)
				// A key belongs to the scope; another route or body is
				// another request.
				slot, req := c.scope+"|"+key, route+"|"+name
				prev, ok := seen[slot]
				switch {
				case ok && prev.body == req:
					if st != prev.status || tok != prev.token || !replayed {
						rt.Fatalf("retry of %s: %d (first %d) replayed=%v, token changed=%v", slot, st, prev.status, replayed, tok != prev.token)
					}
				case ok:
					if st != 422 || tok != "" {
						rt.Fatalf("same key, other request on %s: %d, token shown=%v", slot, st, tok != "")
					}
				case route == "/api/admin/tokens" && c.scope == "api-token":
					// Only a dashboard session mints an API token.
					if st != 403 || tok != "" {
						rt.Fatalf("an API token minted an API token: %d", st)
					}
					seen[slot] = first{body: req, status: st}
				default:
					if st != 201 || tok == "" || replayed {
						rt.Fatalf("first use of %s: %d replayed=%v", slot, st, replayed)
					}
					seen[slot] = first{body: req, status: st, token: tok}
				}
				if tok == "" {
					return
				}
				if o, ok := owner[tok]; ok && o != slot {
					rt.Fatalf("a token shown to %s was shown to %s", o, slot)
				}
				owner[tok] = slot
			},
		})
	})
}
