package api

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// resetOAuthLimits gives the token endpoint a fresh budget of failed
// guesses, so a property that sends many bad requests is not cut off by it.
func resetOAuthLimits(e *env) {
	o := e.api.oauthSt()
	o.mu.Lock()
	defer o.mu.Unlock()
	o.misses = newClientLimit(1000, 100000, 10000, 1000000)
	o.register = newClientLimit(1000, 100000, 10000, 0)
	o.authorize = newClientLimit(1000, 100000, 0, 0)
	o.pending = map[string]*oauthPending{}
}

// mutateOne changes one character of s.
func mutateOne(t *rapid.T, s, label string) string {
	b := []byte(s)
	i := rapid.IntRange(0, len(b)-1).Draw(t, label+" at")
	c := rapid.ByteRange('!', '~').Filter(func(c byte) bool { return c != b[i] }).Draw(t, label+" to")
	b[i] = c
	return string(b)
}

// An authorization code turns into tokens at most once: of any number of
// concurrent redemptions exactly one gets tokens and the rest invalid_grant,
// and the code is bound to its client, exact redirect URI, PKCE verifier,
// resource and 60 seconds: a change to any one of them is invalid_grant.
func TestPropOAuthCodeSingleUseAndBound(t *testing.T) {
	e := newEnv(t)
	resetOAuthLimits(e)
	appID, _ := e.app(map[string]any{"name": "claude"})
	f := registerClient(t, e)
	other := registerClient(t, e)
	ctx := context.Background()
	rapid.Check(t, propBudget(25, func(t *rapid.T) {
		resetOAuthLimits(e)
		code := f.approve(e.t, map[string]any{"app_id": appID})
		switch change := rapid.SampledFrom([]string{"none", "client_id", "redirect_uri", "code_verifier", "resource", "expired"}).Draw(t, "change"); change {
		case "none":
			n := rapid.IntRange(1, 12).Draw(t, "redemptions")
			type res struct {
				st  int
				out map[string]any
			}
			got := make([]res, n)
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := range n {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					st, out := f.exchange(e.t, code, nil)
					got[i] = res{st, out}
				}()
			}
			close(start)
			wg.Wait()
			var access string
			for _, r := range got {
				switch {
				case r.st == 200 && access == "":
					access = fmt.Sprint(r.out["access_token"])
				case r.st == 400 && r.out["error"] == "invalid_grant":
				default:
					t.Fatalf("redemption: %d %v (%d of them)", r.st, r.out, n)
				}
			}
			ok := 0
			for _, r := range got {
				if r.st == 200 {
					ok++
				}
			}
			if ok != 1 {
				t.Fatalf("%d of %d concurrent redemptions got tokens", ok, n)
			}
			// A second use of the code revokes what the first one made.
			st, _ := mcpStatus(e.t, e, access)
			if n > 1 && st != 401 {
				t.Fatalf("after %d redemptions of one code its tokens still work (%d)", n, st)
			}
			if n == 1 && st != 200 {
				t.Fatalf("the one redemption's token does not work: %d", st)
			}
		case "expired":
			if _, err := e.st.DB.ExecContext(ctx, `UPDATE oauth_codes SET expires_at=?`, time.Now().Add(-time.Second).Unix()); err != nil {
				t.Fatal(err)
			}
			if st, out := f.exchange(e.t, code, nil); st != 400 || out["error"] != "invalid_grant" {
				t.Fatalf("a code past its 60 seconds: %d %v", st, out)
			}
		default:
			form := url.Values{}
			switch change {
			case "client_id":
				form.Set("client_id", rapid.SampledFrom([]string{other.clientID, mutateOne(t, f.clientID, "client")}).Draw(t, "client id"))
			case "redirect_uri":
				form.Set("redirect_uri", rapid.SampledFrom([]string{mutateOne(t, f.redirect, "redirect"), f.redirect + "/", f.redirect + "?x=1", strings.ToUpper(f.redirect)}).Draw(t, "redirect uri"))
			case "code_verifier":
				form.Set("code_verifier", mutateOne(t, f.verifier, "verifier"))
			case "resource":
				form.Set("resource", rapid.SampledFrom([]string{mutateOne(t, e.srv.URL+"/mcp", "resource"), e.srv.URL + "/mcp/control", e.srv.URL + "/"}).Draw(t, "resource value"))
			}
			if st, out := f.exchange(e.t, code, form); st != 400 || out["error"] == nil {
				t.Fatalf("a code redeemed with another %s: %d %v", change, st, out)
			}
		}
	}))
}

// The refresh tokens of one grant, against a model: each is spent at most
// once, a spent one coming back revokes the grant, revocation ends every
// token, and the grant's revoked_at, once set, never changes or clears.
func TestPropOAuthRefreshRotationModel(t *testing.T) {
	e := newEnv(t)
	appID, _ := e.app(map[string]any{"name": "claude"})
	f := registerClient(t, e)
	ctx := context.Background()
	rapid.Check(t, propBudget(15, func(t *rapid.T) {
		resetOAuthLimits(e)
		tok := f.connect(e.t, map[string]any{"app_id": appID})
		var grant string
		if err := e.st.DB.QueryRowContext(ctx, `SELECT id FROM oauth_grants ORDER BY created_at DESC, rowid DESC LIMIT 1`).Scan(&grant); err != nil {
			t.Fatal(err)
		}
		refresh := []string{tok["refresh_token"].(string)}
		access := []string{tok["access_token"].(string)}
		revoked := false
		var revokedAt sql.NullInt64
		for step := range rapid.IntRange(1, 8).Draw(t, "steps") {
			cur := refresh[len(refresh)-1]
			switch op := rapid.SampledFrom([]string{"refresh", "refresh", "replay", "revoke"}).Draw(t, fmt.Sprint("op", step)); {
			case op == "refresh":
				st, out := f.refresh(e.t, cur)
				if revoked {
					if st != 400 {
						t.Fatalf("step %d: refresh after revocation: %d %v", step, st, out)
					}
					break
				}
				if st != 200 {
					t.Fatalf("step %d: refresh: %d %v", step, st, out)
				}
				refresh = append(refresh, out["refresh_token"].(string))
				access = append(access, out["access_token"].(string))
			case op == "replay" && len(refresh) > 1:
				old := refresh[rapid.IntRange(0, len(refresh)-2).Draw(t, fmt.Sprint("old", step))]
				if st, out := f.refresh(e.t, old); st != 400 || out["error"] != "invalid_grant" {
					t.Fatalf("step %d: a spent refresh token: %d %v", step, st, out)
				}
				revoked = true
			case op == "revoke":
				form := url.Values{"token": {rapid.SampledFrom([]string{cur, access[len(access)-1]}).Draw(t, fmt.Sprint("revoke", step))}, "client_id": {f.clientID}}
				if st, _ := postForm(e.t, e, "/oauth/revoke", form); st != 200 {
					t.Fatalf("step %d: revoke: %d", step, st)
				}
				revoked = true
			}
			var now sql.NullInt64
			if err := e.st.DB.QueryRowContext(ctx, `SELECT revoked_at FROM oauth_grants WHERE id=?`, grant).Scan(&now); err != nil {
				t.Fatal(err)
			}
			if revokedAt.Valid && now != revokedAt {
				t.Fatalf("step %d: revoked_at moved from %v to %v", step, revokedAt, now)
			}
			if now.Valid != revoked {
				t.Fatalf("step %d: revoked_at %v, model revoked=%v", step, now, revoked)
			}
			revokedAt = now
			// Only the newest access token works, and only while the grant
			// is live.
			for i, a := range access {
				st, _ := mcpStatus(e.t, e, a)
				if want := !revoked && i == len(access)-1; (st == 200) != want {
					t.Fatalf("step %d: access token %d of %d answers %d, want working=%v", step, i, len(access), st, want)
				}
			}
		}
	}))
}

// An app's OAuth access token works only on its grant's resource (/mcp),
// and only while the grant is live, the token unexpired, the app active and
// the user who approved it enabled and still an admin; it is never an app
// token for /proxy, the v1 API, the admin API or the control server.
func TestPropOAuthTokenBoundToResource(t *testing.T) {
	e := newEnv(t)
	e.do(e.super, "POST", "/api/admin/users", map[string]any{"email": "boss@x.io", "password": "bosspass1234", "role": "superadmin"}, 201, nil)
	boss, err := e.st.GetUserByEmail(context.Background(), "boss@x.io")
	if err != nil {
		t.Fatal(err)
	}
	e2 := *e
	ctx := context.Background()
	n := 0
	rapid.Check(t, propBudget(12, func(t *rapid.T) {
		n++
		resetOAuthLimits(e)
		e.do(e.super, "PATCH", fmt.Sprintf("/api/admin/users/%d", boss.ID), map[string]any{"role": "superadmin", "disabled": false}, 200, nil)
		// The approver signs in afresh: a demotion or a disable ended the
		// last session.
		e2.super = client()
		e.do(e2.super, "POST", "/api/auth/login", map[string]any{"email": "boss@x.io", "password": "bosspass1234"}, 200, nil)
		appID, _ := e.app(map[string]any{"name": fmt.Sprint("bound", n)})
		f := registerClient(e.t, &e2)
		tok := f.connect(e.t, map[string]any{"app_id": appID})
		access := tok["access_token"].(string)
		state := rapid.SampledFrom([]string{"live", "revoked", "expired", "app inactive", "approver member", "approver disabled"}).Draw(t, "state")
		switch state {
		case "revoked":
			postForm(e.t, e, "/oauth/revoke", url.Values{"token": {tok["refresh_token"].(string)}, "client_id": {f.clientID}})
		case "expired":
			if _, err := e.st.DB.ExecContext(ctx, `UPDATE oauth_tokens SET expires_at=? WHERE kind='access'`, time.Now().Add(-time.Second).Unix()); err != nil {
				t.Fatal(err)
			}
		case "app inactive":
			e.do(e.super, "PATCH", fmt.Sprintf("/api/admin/apps/%d", appID), map[string]any{"active": false}, 200, nil)
		case "approver member":
			e.do(e.super, "PATCH", fmt.Sprintf("/api/admin/users/%d", boss.ID), map[string]any{"role": "member"}, 200, nil)
		case "approver disabled":
			e.do(e.super, "PATCH", fmt.Sprintf("/api/admin/users/%d", boss.ID), map[string]any{"disabled": true}, 200, nil)
		}
		path := rapid.SampledFrom([]string{"/mcp", "/mcp/control", "/proxy/serpapi/search.json?q=x", "/api/v1/services", "/api/admin/me", "/api/admin/apps"}).Draw(t, "path")
		method := "GET"
		var body *strings.Reader
		if strings.HasPrefix(path, "/mcp") {
			method = "POST"
			body = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		} else {
			body = strings.NewReader("")
		}
		req, _ := http.NewRequest(method, e.srv.URL+path, body)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+access)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		accepted := resp.StatusCode >= 200 && resp.StatusCode < 300
		if want := state == "live" && path == "/mcp"; accepted != want {
			t.Fatalf("an app OAuth token (%s) on %s %s: %d, want accepted=%v", state, method, path, resp.StatusCode, want)
		}
	}))
}
