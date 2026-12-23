package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// mcpBurstClient keeps enough idle connections for the bursts of concurrent
// calls the tests send. The default client keeps two and closes the rest,
// and many bursts in a row then run the machine out of ephemeral ports.
var mcpBurstClient = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 64
	return &http.Client{Transport: tr}
}()

// mcpProxyCall runs proxy_request over /mcp with a bearer token and extra
// header pairs, and returns the tools/call result.
func mcpProxyCall(e *env, tok, service, path string, hdr ...string) map[string]any {
	e.t.Helper()
	var res map[string]any
	h := append([]string{"Authorization", "Bearer " + tok}, hdr...)
	e.do(mcpBurstClient, "POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "proxy_request", "arguments": map[string]any{"service": service, "path": path}}}, 200, &res, h...)
	r, _ := res["result"].(map[string]any)
	return r
}

// Each OAuth grant gets the app's per-token default as a cap of its own:
// N concurrent calls on one grant capped at M reach the upstream exactly M
// times, a second grant has its own M, and nothing stays reserved.
func TestOAuthGrantTokenDefaultConcurrency(t *testing.T) {
	t.Parallel()
	e, s := newFeatureEnv(t)
	up, _ := e.upstream("slow", nil, "k1")
	block := make(chan struct{})
	up.answer = func(string, *http.Request) (int, map[string]string, string) {
		<-block
		return 200, nil, `{"ok":true}`
	}
	appID, _ := e.app(map[string]any{"name": "claude"})
	const n, m = 20, 4
	e.do(e.super, "PUT", fmt.Sprintf("/api/admin/apps/%d/token-limits", appID), map[string]any{"limits": map[string]any{"daily_requests": m}}, 200, nil)
	f := registerClient(t, e)
	first := f.connect(t, map[string]any{"app_id": appID})["access_token"].(string)

	done := make(chan struct{}, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mcpProxyCall(e, first, "slow", "q")
			done <- struct{}{}
		}()
	}
	// The refused calls answer while the admitted ones wait on the upstream.
	for i := 0; i < n-m; i++ {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			close(block)
			t.Fatalf("refused calls are waiting, %d upstream calls", up.total.Load())
		}
	}
	close(block)
	wg.Wait()
	if got := int(up.total.Load()); got != m {
		t.Fatalf("upstream calls %d, want exactly %d", got, m)
	}
	res := mcpProxyCall(e, first, "slow", "q")
	sc, _ := res["structuredContent"].(map[string]any)
	if sc["status"] != float64(429) || !strings.Contains(fmt.Sprint(sc["body"]), "token_limit_reached") || int(up.total.Load()) != m {
		t.Fatalf("over the grant's cap: %v, %d upstream calls", res, up.total.Load())
	}
	// Another sign in is another grant, with a cap of its own.
	second := f.connect(t, map[string]any{"app_id": appID})["access_token"].(string)
	mcpProxyCall(e, second, "slow", "q")
	if got := int(up.total.Load()); got != m+1 {
		t.Fatalf("second grant: upstream calls %d, want %d", got, m+1)
	}
	if msg := admissionsHeld(s, appID); msg != "" {
		t.Fatal(msg)
	}
	var grants int
	if err := e.st.DB.QueryRow(`SELECT COUNT(DISTINCT grant_id) FROM oauth_grant_usage WHERE app_id=?`, appID).Scan(&grants); err != nil || grants != 2 {
		t.Fatalf("grant usage rows for %d grants (%v), want 2", grants, err)
	}
}

// A request whose usage is recorded no longer holds its reservation, even
// before its deferred release runs: a check in that gap must not count it
// twice. Capped at 2, the second request fits after the first is recorded.
func TestRecordedRequestIsNotAlsoReserved(t *testing.T) {
	e, s := newFeatureEnv(t)
	ctx := context.Background()
	appID, _ := e.app(map[string]any{"name": "settle"})
	e.do(e.super, "PUT", fmt.Sprintf("/api/admin/apps/%d/token-limits", appID), map[string]any{"limits": map[string]any{"daily_requests": 2}}, 200, nil)
	a, err := e.st.GetApp(ctx, appID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.DB.QueryRow(`SELECT id FROM app_tokens WHERE app_id=?`, appID).Scan(&a.TokenID); err != nil {
		t.Fatal(err)
	}
	call := func() (*store.LimitHit, context.Context, func()) {
		t.Helper()
		rctx := store.WithAppToken(ctx, a.TokenID)
		hit, release, err := s.admit(rctx, a, 0)
		if err != nil {
			t.Fatal(err)
		}
		return hit, rctx, release
	}
	hit, ctx1, release1 := call()
	if hit != nil {
		t.Fatalf("first request refused: %+v", hit)
	}
	if err := e.st.RecordAppUsage(ctx1, appID, 0, false); err != nil {
		t.Fatal(err)
	}
	hit, ctx2, release2 := call()
	if hit != nil {
		t.Fatalf("second request refused with one of two used: %s", hit.Limit)
	}
	release1()
	if err := e.st.RecordAppUsage(ctx2, appID, 0, false); err != nil {
		t.Fatal(err)
	}
	release2()
	if hit, _, _ := call(); hit == nil || hit.Limit != "token_daily_requests" {
		t.Fatalf("third request: %+v, want token_daily_requests", hit)
	}
	if msg := admissionsHeld(s, appID); msg != "" {
		t.Fatal(msg)
	}
}
