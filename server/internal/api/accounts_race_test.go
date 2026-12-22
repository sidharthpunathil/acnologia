package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"testing"
	"time"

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
