package api

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// TestPropOAuthGrantCapIsPerGrant: with a per-token default of M daily
// requests, each OAuth grant of the app (an MCP client signed in with
// OAuth, which has no app token) reaches the upstream at most M times
// however many calls it makes at once, each grant counts on its own, an
// app token next to them has its own M, an app without a per-token
// default caps nobody, and once the calls are done nothing stays
// reserved.
func TestPropOAuthGrantCapIsPerGrant(t *testing.T) {
	e, s := newFeatureEnv(t)
	up, _ := e.upstream("capped", nil, "k1")
	up.answer = func(string, *http.Request) (int, map[string]string, string) { return 200, nil, `{"ok":true}` }
	// One real sign in; more grants are copies of it for other apps, as
	// the sign in limit allows only a few at a time.
	f := registerClient(t, e)
	seedApp, _ := e.app(map[string]any{"name": "seed"})
	f.connect(t, map[string]any{"app_id": seedApp})
	var seedGrant string
	if err := e.st.DB.QueryRow(`SELECT id FROM oauth_grants WHERE app_id=?`, seedApp).Scan(&seedGrant); err != nil {
		t.Fatal(err)
	}
	grantN := 0
	signIn := func(rt *rapid.T, appID int64) string {
		grantN++
		id, tok := fmt.Sprint("grant-prop-", grantN), fmt.Sprintf("%sprop%024d", oauthAccessPrefix, grantN)
		if _, err := e.st.DB.Exec(`INSERT INTO oauth_grants(id,client_id,client_name,app_id,user_id,read_only,access,scope,resource,created_at)
			SELECT ?,client_id,client_name,?,user_id,read_only,access,scope,resource,created_at FROM oauth_grants WHERE id=?`, id, appID, seedGrant); err != nil {
			rt.Fatal(err)
		}
		if _, err := e.st.DB.Exec(`INSERT INTO oauth_tokens(hash,kind,grant_id,created_at,expires_at) VALUES(?,?,?,?,?)`,
			crypto.SHA256(tok), store.OAuthAccess, id, time.Now().Unix(), time.Now().Add(time.Hour).Unix()); err != nil {
			rt.Fatal(err)
		}
		return tok
	}
	n := 0
	rapid.Check(t, func(rt *rapid.T) {
		n++
		appID, appTok := e.app(map[string]any{"name": fmt.Sprint("oauth", n)})
		m := rapid.IntRange(1, 3).Draw(rt, "m")
		capped := rapid.IntRange(0, 4).Draw(rt, "noDefault") > 0
		if capped {
			e.do(e.super, "PUT", fmt.Sprintf("/api/admin/apps/%d/token-limits", appID), map[string]any{"limits": map[string]any{"daily_requests": m}}, 200, nil)
		}
		grants := rapid.IntRange(1, 3).Draw(rt, "grants")
		type caller struct {
			tok   string
			calls int
		}
		var callers []caller
		for range grants {
			tok := signIn(rt, appID)
			callers = append(callers, caller{tok, rapid.IntRange(m, 3*m).Draw(rt, "calls")})
		}
		if rapid.Bool().Draw(rt, "appToken") {
			callers = append(callers, caller{appTok, rapid.IntRange(m, 3*m).Draw(rt, "tokenCalls")})
		}
		want := 0
		for _, c := range callers {
			if capped {
				want += min(c.calls, m)
			} else {
				want += c.calls
			}
		}
		before := int(up.total.Load())
		var wg sync.WaitGroup
		start := make(chan struct{})
		for _, c := range callers {
			for range c.calls {
				wg.Go(func() {
					<-start
					mcpProxyCall(e, c.tok, "capped", "q")
				})
			}
		}
		close(start)
		wg.Wait()
		if got := int(up.total.Load()) - before; got != want {
			rt.Fatalf("cap %d (set %v), callers %+v: %d upstream calls, want %d", m, capped, callers, got, want)
		}
		if msg := admissionsHeld(s, appID); msg != "" {
			rt.Fatal(msg)
		}
	})
}
