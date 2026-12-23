package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// rawCall sends a JSON request with an app token and returns the status and body.
func rawCall(e *env, method, path, tok string, body any) (int, string) {
	b := propJSON(body)
	if body == nil {
		b = nil
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return resp.StatusCode, sb.String()
}

type leaseState struct {
	outcome string
	expires time.Time
	held    bool
}

func readLease(t *rapid.T, e *env, id string) leaseState {
	l, err := e.st.GetLease(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	_, held := e.api.Pool.LeaseHeld(id)
	return leaseState{l.Outcome, l.ExpiresAt, held}
}

// A read-only app token never writes: whatever it sends, it gets no lease,
// cannot renew, report or rotate a lease a sibling token holds (the lease,
// its slot and the key stay as they were, and no secret comes back), sends
// only GET, HEAD and OPTIONS through /proxy (the rest never reach the
// provider), sees only read-only MCP tools and cannot call a write tool, and
// gets no forward proxy passthrough.
func TestPropReadOnlyTokenNeverWrites(t *testing.T) {
	e := newEnv(t)
	secrets := []string{"rokey-0001", "rokey-0002", "rokey-0003"}
	e.addKeys(map[string]any{"secret": secrets[0]}, map[string]any{"secret": secrets[1]}, map[string]any{"secret": secrets[2]})
	waitCreationChecks(t, e, 1, 3)
	e.api.Cfg.ForwardPassthrough = true
	appID, full := e.app(map[string]any{"name": "site", "mode": "both"})
	ro := e.newAppToken(appID, map[string]any{"name": "viewer", "read_only": true}).Token
	ctx := context.Background()
	m := &mcpClient{e: e, tok: ro}
	for _, x := range m.call("tools/list", nil)["result"].(map[string]any)["tools"].([]any) {
		tool := x.(map[string]any)
		ann, _ := tool["annotations"].(map[string]any)
		// call_tool runs a tool by name; in read-only mode its target is
		// held to the same rule (checked below).
		if ann["readOnlyHint"] != true && tool["name"] != "acnologia_call_tool" {
			t.Fatalf("a read-only token sees the write tool %v", tool["name"])
		}
	}
	noSecret := func(t *rapid.T, what, body string) {
		for _, s := range secrets {
			if strings.Contains(body, s) {
				t.Fatalf("%s handed a read-only token a secret: %s", what, body)
			}
		}
	}
	n := 0
	rapid.Check(t, propBudget(40, func(t *rapid.T) {
		n++
		defer endOpenLeases(e)
		var l leaseDTO
		e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi", "exclusive": rapid.Bool().Draw(t, "exclusive")}, 200, &l, "Authorization", "Bearer "+full)
		before := readLease(t, e, l.LeaseID)
		keyBefore, _ := e.st.GetKey(ctx, l.KeyID)
		var leases int
		_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM leases WHERE app_id=?`, appID).Scan(&leases)
		e.up.mu.Lock()
		hits := 0
		for _, s := range secrets {
			hits += e.up.hits[s]
		}
		e.up.mu.Unlock()
		wrote := false // a write that must not reach the provider
		switch action := rapid.SampledFrom([]string{"renew", "report", "lease", "mcp", "proxy", "connect"}).Draw(t, "action"); action {
		case "renew":
			code, body := rawCall(e, "POST", "/api/v1/leases/"+l.LeaseID+"/renew", ro, map[string]any{"ttl_sec": rapid.IntRange(-10, 100000).Draw(t, "ttl")})
			if code != 403 || !strings.Contains(body, "read_only_token") {
				t.Fatalf("renew: %d %s", code, body)
			}
		case "report":
			in := map[string]any{"outcome": rapid.SampledFrom([]string{"ok", "rate_limited", "busy", "quota_exhausted", "invalid", "banned", "error"}).Draw(t, "outcome"),
				"rotate": rapid.Bool().Draw(t, "rotate"), "retry_after_sec": rapid.IntRange(0, 3600).Draw(t, "retry")}
			code, body := rawCall(e, "POST", "/api/v1/leases/"+l.LeaseID+"/report", ro, in)
			if code != 403 || !strings.Contains(body, "read_only_token") {
				t.Fatalf("report %v: %d %s", in, code, body)
			}
			noSecret(t, "report", body)
		case "lease":
			code, body := rawCall(e, "POST", "/api/v1/lease", ro, map[string]any{"service": "serpapi", "exclusive": rapid.Bool().Draw(t, "ro exclusive")})
			if code != 403 || !strings.Contains(body, "read_only_token") {
				t.Fatalf("lease: %d %s", code, body)
			}
			noSecret(t, "lease", body)
		case "mcp":
			name := rapid.SampledFrom([]string{"acnologia_get_key", "acnologia_renew_key", "acnologia_report_key", "get_key", "report_key"}).Draw(t, "tool")
			args := map[string]any{"service": "serpapi", "lease_id": l.LeaseID, "outcome": "rate_limited", "rotate": true, "ttl_sec": 600}
			params := map[string]any{"name": name, "arguments": args}
			if rapid.Bool().Draw(t, "through call_tool") {
				params = map[string]any{"name": "acnologia_call_tool", "arguments": map[string]any{"name": name, "arguments": args}}
			}
			res := m.call("tools/call", params)
			r, _ := res["result"].(map[string]any)
			if res["error"] == nil && (r == nil || r["isError"] != true) {
				t.Fatalf("a read-only token called %s: %v", name, res)
			}
			noSecret(t, name, fmt.Sprint(res))
		case "proxy":
			method := rapid.SampledFrom([]string{"GET", "HEAD", "OPTIONS", "POST", "PUT", "PATCH", "DELETE"}).Draw(t, "method")
			code, body := rawCall(e, method, fmt.Sprintf("/proxy/serpapi/search.json?q=ro%d", n), ro, nil)
			safe := method == "GET" || method == "HEAD" || method == "OPTIONS"
			if !safe {
				wrote = true
				if code != 403 {
					t.Fatalf("a read-only %s through /proxy: %d %s", method, code, body)
				}
			}
		case "connect":
			host := rapid.SampledFrom([]string{"example.com:443", "1.1.1.1:443", "203.0.113.5:8443", "127.0.0.1:443"}).Draw(t, "host")
			if got := e.connectStatus(ro, host); got != "403" {
				t.Fatalf("a read-only CONNECT to %s: %s", host, got)
			}
		}
		if wrote {
			e.up.mu.Lock()
			after := 0
			for _, s := range secrets {
				after += e.up.hits[s]
			}
			e.up.mu.Unlock()
			if after != hits {
				t.Fatalf("a refused write reached the provider %d times", after-hits)
			}
		}
		if got := readLease(t, e, l.LeaseID); got != before {
			t.Fatalf("the sibling's lease changed: %+v -> %+v", before, got)
		}
		keyAfter, _ := e.st.GetKey(ctx, l.KeyID)
		if keyAfter.Status != keyBefore.Status || (keyAfter.CooldownUntil == nil) != (keyBefore.CooldownUntil == nil) {
			t.Fatalf("the key changed: %s -> %s", keyBefore.Status, keyAfter.Status)
		}
		var now int
		_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM leases WHERE app_id=?`, appID).Scan(&now)
		if now != leases {
			t.Fatalf("a read-only call made %d leases", now-leases)
		}
	}))
}

// A lease's outcome is set once: of any number of concurrent reports (and
// renewals racing them), exactly one is applied (200), the rest get 409 or
// 404, the key gets one verdict event, and at most one next lease exists.
func TestPropLeaseOutcomeOnce(t *testing.T) {
	e := newEnv(t)
	var secrets []map[string]any
	for i := range 6 {
		secrets = append(secrets, map[string]any{"secret": fmt.Sprintf("once-key-%02d", i)})
	}
	e.addKeys(secrets...)
	waitCreationChecks(t, e, 1, len(secrets))
	ctx := context.Background()
	n := 0
	rapid.Check(t, propBudget(15, func(t *rapid.T) {
		n++
		appID, tok := e.app(map[string]any{"name": fmt.Sprint("once", n), "mode": "both"})
		defer endOpenLeases(e)
		// Keys back in rotation: the verdicts of earlier checks are not the point.
		if _, err := e.st.DB.ExecContext(ctx, `UPDATE keys SET status='active', cooldown_until=NULL, last_error=''`); err != nil {
			t.Fatal(err)
		}
		var l leaseDTO
		e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi"}, 200, &l, "Authorization", "Bearer "+tok)
		evs, _ := e.st.ListEvents(ctx, store.EventFilter{Limit: 1})
		after := int64(-1)
		if len(evs) > 0 {
			after = evs[0].ID
		}
		reports := rapid.IntRange(2, 16).Draw(t, "reports")
		renews := rapid.IntRange(0, 4).Draw(t, "renews")
		type rep struct {
			code int
			body string
		}
		out := make([]rep, reports)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range reports {
			in := map[string]any{"outcome": rapid.SampledFrom([]string{"ok", "rate_limited", "busy", "error", "invalid"}).Draw(t, fmt.Sprint("outcome", i)),
				"rotate": rapid.Bool().Draw(t, fmt.Sprint("rotate", i))}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				c, b := rawCall(e, "POST", "/api/v1/leases/"+l.LeaseID+"/report", tok, in)
				out[i] = rep{c, b}
			}()
		}
		for range renews {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				rawCall(e, "POST", "/api/v1/leases/"+l.LeaseID+"/renew", tok, map[string]any{"ttl_sec": 120})
			}()
		}
		close(start)
		wg.Wait()
		ok := 0
		for i, r := range out {
			switch r.code {
			case 200:
				ok++
			case 409, 404:
			default:
				t.Fatalf("report %d: %d %s", i, r.code, r.body)
			}
		}
		if ok != 1 {
			t.Fatalf("%d of %d concurrent reports were applied", ok, reports)
		}
		var outcome string
		_ = e.st.DB.QueryRow(`SELECT outcome FROM leases WHERE id=?`, l.LeaseID).Scan(&outcome)
		verdicts := 0
		got, _ := e.st.ListEvents(ctx, store.EventFilter{KeyID: l.KeyID, AfterID: after, Limit: 100})
		for _, ev := range got {
			if ev.Kind != "lease" {
				verdicts++
			}
		}
		if want := map[bool]int{true: 0, false: 1}[outcome == "ok"]; verdicts != want {
			t.Fatalf("outcome %s left %d verdict events on the key", outcome, verdicts)
		}
		var next int
		_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM leases WHERE app_id=? AND id<>?`, appID, l.LeaseID).Scan(&next)
		if next > 1 {
			t.Fatalf("one lease rotated into %d new ones", next)
		}
	}))
}

// Every lease expiry is in (now, now+24h], whatever ttl_sec a lease or a
// renewal asks for (the int's whole range, overflow included); a renewal
// moves only an open, unexpired lease of the same app; a report later than
// 10 minutes after expiry is refused with 410.
func TestPropLeaseTTLBounded(t *testing.T) {
	e := newEnv(t)
	e.addKeys(map[string]any{"secret": "ttl-key-01"}, map[string]any{"secret": "ttl-key-02"})
	waitCreationChecks(t, e, 1, 2)
	_, tok := e.app(map[string]any{"name": "ttl", "mode": "both"})
	_, other := e.app(map[string]any{"name": "other", "mode": "both"})
	ctx := context.Background()
	ttlGen := rapid.OneOf(
		rapid.SampledFrom([]int{math.MinInt, -1, 0, 1, 86399, 86400, 86401, math.MaxInt, 9223372036, 9223372037, 18446744074}),
		rapid.Int(),
		rapid.IntRange(-100, 200000),
	)
	inBounds := func(t *rapid.T, what string, exp time.Time, want ...time.Duration) {
		left := time.Until(exp)
		if left <= -time.Second || left > 24*time.Hour+time.Second {
			t.Fatalf("%s expires in %v", what, left)
		}
		for _, w := range want {
			if d := left - w; d > -2*time.Second && d < 2*time.Second {
				return
			}
		}
		t.Fatalf("%s expires in %v, want one of %v", what, left, want)
	}
	rapid.Check(t, propBudget(40, func(t *rapid.T) {
		defer endOpenLeases(e)
		var l leaseDTO
		ttl := ttlGen.Draw(t, "lease ttl")
		e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi", "ttl_sec": ttl}, 200, &l, "Authorization", "Bearer "+tok)
		row, err := e.st.GetLease(ctx, l.LeaseID)
		if err != nil {
			t.Fatal(err)
		}
		// Within a day as asked, else the default (shorter on a key with a
		// concurrency limit).
		want := []time.Duration{5 * time.Minute, 2 * time.Minute}
		if ttl >= 1 && ttl <= 86400 {
			want = []time.Duration{time.Duration(ttl) * time.Second}
		}
		inBounds(t, fmt.Sprintf("a new lease asked for %ds", ttl), row.ExpiresAt, want...)
		if _, held := e.api.Pool.LeaseHeld(l.LeaseID); !held {
			t.Fatal("a new lease holds no slot")
		}
		switch rapid.SampledFrom([]string{"renew", "other app", "expired", "late report"}).Draw(t, "then") {
		case "renew":
			rttl := ttlGen.Draw(t, "renew ttl")
			code, body := rawCall(e, "POST", "/api/v1/leases/"+l.LeaseID+"/renew", tok, map[string]any{"ttl_sec": rttl})
			if code != 200 {
				t.Fatalf("renew: %d %s", code, body)
			}
			row, _ = e.st.GetLease(ctx, l.LeaseID)
			want := time.Duration(rttl) * time.Second
			switch {
			case rttl <= 0:
				want = 2 * time.Minute
			case rttl > 86400:
				want = 24 * time.Hour
			}
			inBounds(t, fmt.Sprintf("a lease renewed for %ds", rttl), row.ExpiresAt, want)
			if _, held := e.api.Pool.LeaseHeld(l.LeaseID); !held {
				t.Fatal("a renewed lease holds no slot")
			}
		case "other app":
			code, _ := rawCall(e, "POST", "/api/v1/leases/"+l.LeaseID+"/renew", other, map[string]any{"ttl_sec": 600})
			if after, _ := e.st.GetLease(ctx, l.LeaseID); code != 404 || !after.ExpiresAt.Equal(row.ExpiresAt) || after.Outcome != "" {
				t.Fatalf("another app's renewal: %d, lease %+v", code, after)
			}
		case "expired":
			past := time.Now().Add(-time.Duration(rapid.IntRange(1, 3600).Draw(t, "ago")) * time.Second)
			if _, err := e.st.DB.ExecContext(ctx, `UPDATE leases SET expires_at=? WHERE id=?`, past.Unix(), l.LeaseID); err != nil {
				t.Fatal(err)
			}
			code, _ := rawCall(e, "POST", "/api/v1/leases/"+l.LeaseID+"/renew", tok, map[string]any{"ttl_sec": 600})
			if after, _ := e.st.GetLease(ctx, l.LeaseID); code != 404 || after.ExpiresAt.After(time.Now()) {
				t.Fatalf("renewal of an expired lease: %d, now expires %v", code, after.ExpiresAt)
			}
		case "late report":
			past := time.Now().Add(-leaseReportGrace - time.Duration(rapid.IntRange(1, 3600).Draw(t, "late"))*time.Second)
			if _, err := e.st.DB.ExecContext(ctx, `UPDATE leases SET expires_at=? WHERE id=?`, past.Unix(), l.LeaseID); err != nil {
				t.Fatal(err)
			}
			if code, body := rawCall(e, "POST", "/api/v1/leases/"+l.LeaseID+"/report", tok, map[string]any{"outcome": "rate_limited"}); code != 410 {
				t.Fatalf("a report past the grace: %d %s", code, body)
			}
		}
	}))
}

// Keys another server handed over, and peer share tokens, are proxy only,
// and so is every key an app may not lease: whatever the mix of a
// read-only token, a proxy only app, a service the app may not use, a peer
// service, a handover service, a handed over key in a plain service, and a
// hidden key without its grant or trusted target, no lease, get_key or
// rotating report hands a secret out, and no lease row is made for it.
func TestPropLeaseGateNoSecret(t *testing.T) {
	a, b := newEnv(t), newEnv(t)
	a.addKeys(map[string]any{"secret": "ownerkey1-gate-proxyonly"})
	proxy := a.newShare(map[string]any{"name": "Proxy", "services": []string{"serpapi"}})
	hand := a.newShare(map[string]any{"name": "Keys", "services": []string{"serpapi"}, "mode": "handover", "private_network": true})
	pl := b.connect(proxy.Invite, 201)
	var hl linkResp
	b.do(b.super, "POST", "/api/admin/peers", map[string]any{"invite": hand.Invite, "prefix": "h", "trusted": true}, 201, &hl)
	ctx := context.Background()
	slugOf := func(linkID int64) string {
		l, err := b.st.GetPeerLink(ctx, linkID)
		if err != nil {
			t.Fatal(err)
		}
		for _, sid := range l.Services {
			sv, _ := b.st.GetService(ctx, sid)
			return sv.Slug
		}
		t.Fatal("link has no service")
		return ""
	}
	peerSlug, handSlug := slugOf(pl.ID), slugOf(hl.ID)
	// Plain services on b: one with a handed over key (marked in SQL), one
	// with a hidden key, one ordinary.
	plain := func(slug, secret string, hidden bool) int64 {
		var sv store.Service
		b.do(b.super, "POST", "/api/admin/services", map[string]any{"provider": "serpapi", "slug": slug, "base_url": b.upURL}, 201, &sv)
		b.do(b.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", sv.ID), map[string]any{"keys": []map[string]any{{"secret": secret, "hidden": hidden}}}, 201, nil)
		waitCreationChecks(t, b, sv.ID, 1)
		return sv.ID
	}
	plain("handed", "handed-secret-0001", false)
	if _, err := b.st.DB.ExecContext(ctx, `UPDATE keys SET peer_link_id=? WHERE service_id=(SELECT id FROM services WHERE slug='handed')`, hl.ID); err != nil {
		t.Fatal(err)
	}
	hiddenID := plain("hiddensvc", "hidden-secret-0001", true)
	plain("open", "open-secret-0001", false)
	n := 0
	rapid.Check(t, propBudget(25, func(t *rapid.T) {
		n++
		defer endOpenLeases(b)
		target := rapid.SampledFrom([]string{peerSlug, handSlug, "handed", "hiddensvc", "open"}).Draw(t, "service")
		mode := rapid.SampledFrom([]string{"both", "lease", "proxy"}).Draw(t, "mode")
		readOnly := rapid.Bool().Draw(t, "read only")
		allowed := rapid.Bool().Draw(t, "service allowed")
		leaseHidden := rapid.Bool().Draw(t, "lease_hidden")
		trusted := rapid.Bool().Draw(t, "target trusted")
		if _, err := b.st.DB.ExecContext(ctx, `UPDATE services SET target_trusted=? WHERE id=?`, trusted, hiddenID); err != nil {
			t.Fatal(err)
		}
		body := map[string]any{"name": fmt.Sprint("gate", n), "mode": mode}
		if !allowed {
			body["allowed_services"] = []string{"serpapi"}
		}
		appID, full := b.app(body)
		if leaseHidden {
			b.do(b.super, "PATCH", fmt.Sprintf("/api/admin/apps/%d", appID), map[string]any{"lease_hidden": true}, 200, nil)
		}
		tok := full
		if readOnly {
			tok = b.newAppToken(appID, map[string]any{"name": "ro", "read_only": true}).Token
		}
		// The only ways a secret may come back: an ordinary key, or a hidden
		// key to an app a superadmin cleared behind a trusted target, to a
		// token and app that may lease.
		canLease := mode != "proxy" && !readOnly && allowed
		mayLease := canLease && target == "open"
		hiddenOK := canLease && target == "hiddensvc" && leaseHidden && trusted
		check := func(what string, code int, resp string) {
			for _, s := range []string{"ownerkey1-gate-proxyonly", "handed-secret-0001"} {
				if strings.Contains(resp, s) {
					t.Fatalf("%s on %s handed out a proxy only secret: %d %s", what, target, code, resp)
				}
			}
			if !hiddenOK && strings.Contains(resp, "hidden-secret-0001") {
				t.Fatalf("%s on %s handed out a hidden secret without its grant: %d %s", what, target, code, resp)
			}
			if !mayLease && strings.Contains(resp, "open-secret-0001") {
				t.Fatalf("%s handed out a secret it may not: %d %s", what, code, resp)
			}
		}
		code, resp := rawCall(b, "POST", "/api/v1/lease", tok, map[string]any{"service": target})
		check("lease", code, resp)
		m := &mcpClient{e: b, tok: tok}
		res := m.call("tools/call", map[string]any{"name": "acnologia_get_key", "arguments": map[string]any{"service": target}})
		check("get_key", 0, fmt.Sprint(res))
		var leases int
		_ = b.st.DB.QueryRow(`SELECT COUNT(*) FROM leases WHERE app_id=? AND service_id NOT IN (SELECT id FROM services WHERE slug='open' OR (slug='hiddensvc' AND ?))`, appID, hiddenOK).Scan(&leases)
		if leases != 0 {
			t.Fatalf("%d leases on a service the app may not lease from", leases)
		}
		// A rotating report on an ordinary lease never rotates into a
		// proxy only or hidden key.
		if mayLease {
			var l leaseDTO
			if code, resp := rawCall(b, "POST", "/api/v1/lease", tok, map[string]any{"service": "open"}); code == 200 {
				_ = json.Unmarshal([]byte(resp), &l)
				code, resp := rawCall(b, "POST", "/api/v1/leases/"+l.LeaseID+"/report", tok, map[string]any{"outcome": "rate_limited", "rotate": true})
				check("report", code, resp)
			}
		}
	}))
}
