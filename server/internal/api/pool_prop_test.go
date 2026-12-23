package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// A lease renewal succeeds exactly while the app could still be handed the
// key: it may lease (active, lease mode), the service is still among its
// services, a hidden key still has its grant on a trusted target, a
// restricted key still lists the app, and no person disabled the key nor
// the provider banned it. Any other renewal ends the lease and frees its
// slot, after any mix of those changes.
func TestPropRenewMatchesLeaseAccess(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	ks := e.addKeys(map[string]any{"secret": "renewaccess-key1"})
	appID, _ := e.app(map[string]any{"name": "renewer", "mode": "both"})
	otherApp, _ := e.app(map[string]any{"name": "other", "mode": "both"})
	sv, err := e.st.GetServiceBySlug(ctx, "serpapi")
	if err != nil {
		t.Fatal(err)
	}
	key := ks[0].ID
	exec := func(t *rapid.T, q string, args ...any) {
		if _, err := e.st.DB.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	rapid.Check(t, func(t *rapid.T) {
		defer endOpenLeases(e)
		// Full access first, so the lease can be issued.
		both, yes, none := "both", true, []string{}
		if err := e.st.PatchApp(ctx, appID, store.AppPatch{Mode: &both, LeaseHidden: &yes, Active: &yes, AllowedServices: &none}); err != nil {
			t.Fatal(err)
		}
		hidden := rapid.Bool().Draw(t, "hidden")
		exec(t, `UPDATE services SET target_trusted=1 WHERE id=?`, sv.ID)
		exec(t, `UPDATE keys SET status='active', cooldown_until=NULL, quota_remaining=NULL, hidden=?, restricted=0 WHERE id=?`, hidden, key)
		exec(t, `DELETE FROM key_apps WHERE key_id=?`, key)
		a, _ := e.st.GetApp(ctx, appID)
		fresh, _ := e.st.GetService(ctx, sv.ID)
		l, err := e.api.issueLeaseOpts(ctx, a, fresh, nil, 10*time.Minute, 0, rapid.Bool().Draw(t, "exclusive"))
		if err != nil {
			t.Fatalf("lease with full access: %v", err)
		}

		mode := rapid.SampledFrom([]string{"both", "lease", "proxy"}).Draw(t, "mode")
		active := rapid.IntRange(0, 5).Draw(t, "inactive") != 0
		leaseHidden := rapid.Bool().Draw(t, "leaseHidden")
		services := rapid.SampledFrom([][]string{{}, {"serpapi"}, {"tavily"}, {"tavily", "serpapi"}}).Draw(t, "services")
		trusted := rapid.Bool().Draw(t, "trusted")
		status := rapid.SampledFrom([]string{store.StatusActive, store.StatusActive, store.StatusDisabled, store.StatusBanned, store.StatusInvalid}).Draw(t, "status")
		restricted := rapid.IntRange(0, 2).Draw(t, "restricted") == 0
		listed := rapid.Bool().Draw(t, "listed")
		if err := e.st.PatchApp(ctx, appID, store.AppPatch{Mode: &mode, LeaseHidden: &leaseHidden, Active: &active, AllowedServices: &services}); err != nil {
			t.Fatal(err)
		}
		exec(t, `UPDATE services SET target_trusted=? WHERE id=?`, trusted, sv.ID)
		exec(t, `UPDATE keys SET status=?, restricted=? WHERE id=?`, status, restricted, key)
		if restricted {
			exec(t, `INSERT INTO key_apps(key_id, app_id) VALUES(?,?)`, key, otherApp)
			if listed {
				exec(t, `INSERT INTO key_apps(key_id, app_id) VALUES(?,?)`, key, appID)
			}
		}
		allowed := len(services) == 0
		for _, s := range services {
			allowed = allowed || s == "serpapi"
		}
		access := active && mode != "proxy" && allowed && (!hidden || leaseHidden && trusted) &&
			status != store.StatusDisabled && status != store.StatusBanned && (!restricted || listed)

		a, _ = e.st.GetApp(ctx, appID)
		_, err = e.api.renewLease(ctx, a, l.LeaseID, time.Minute)
		if (err == nil) != access {
			t.Fatalf("renew err=%v, want success=%v (mode %s active %v services %v hidden %v grant %v trusted %v status %s restricted %v listed %v)",
				err, access, mode, active, services, hidden, leaseHidden, trusted, status, restricted, listed)
		}
		_, held := e.api.Pool.LeaseHeld(l.LeaseID)
		row, _ := e.st.GetLease(ctx, l.LeaseID)
		if access != held || access != (row.Outcome == "") {
			t.Fatalf("after renew (allowed %v): slot held %v, lease outcome %q", access, held, row.Outcome)
		}
	})
}

// A failure of a key's own egress proxy never opens the service's circuit
// breaker: for any service whose keys partly go through a dead proxy, and
// any burst of GET and POST requests, each request moves on to a key that
// works (when there is one), the breaker stays closed with no failure
// counted, and only the keys behind the dead proxy are stepped aside.
func TestPropKeyEgressFailureSparesBreaker(t *testing.T) {
	e, s := newFeatureEnv(t)
	s.Breakers.Spacing = 0
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadProxy := "http://" + ln.Addr().String()
	ln.Close()
	var px store.EgressProxy
	e.do(e.super, "POST", "/api/admin/egress", map[string]any{"name": "dead", "url": deadProxy}, 201, &px)
	_, tok := e.app(map[string]any{"name": "caller"})
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		slug := fmt.Sprint("egr", n)
		keys := rapid.IntRange(2, 4).Draw(t, "keys")
		var secrets []string
		for i := range keys {
			secrets = append(secrets, fmt.Sprintf("egress-%d-%d", n, i))
		}
		up, sv := e.upstream(slug, map[string]any{"strategy": rapid.SampledFrom([]string{"round_robin", "fill_first", "least_used"}).Draw(t, "strategy")}, secrets...)
		ks, err := e.st.ListKeys(context.Background(), sv.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		broken := map[string]bool{}
		working := 0
		for _, k := range ks {
			if rapid.Bool().Draw(t, fmt.Sprint("broken", k.ID)) {
				e.do(e.super, "PATCH", fmt.Sprintf("/api/admin/keys/%d", k.ID), map[string]any{"egress_id": px.ID}, 200, nil)
				broken[k.Label] = true
			} else {
				working++
			}
		}
		brokenSecret := map[string]bool{}
		for _, k := range ks {
			if broken[k.Label] {
				var enc []byte
				if err := e.st.DB.QueryRow(`SELECT secret_enc FROM keys WHERE id=?`, k.ID).Scan(&enc); err != nil {
					t.Fatal(err)
				}
				sec, err := s.Pool.Box.Decrypt(enc)
				if err != nil {
					t.Fatal(err)
				}
				brokenSecret[sec] = true
			}
		}
		for i := range rapid.IntRange(1, 6).Draw(t, "requests") {
			method := rapid.SampledFrom([]string{http.MethodGet, http.MethodPost}).Draw(t, fmt.Sprint("method", i))
			r, body := propCall(t, e, method, "/proxy/"+slug+"/send", tok)
			if working > 0 && r.StatusCode != 200 {
				t.Fatalf("request %d (%s): %d %s with %d working keys", i, method, r.StatusCode, body, working)
			}
			var st map[string]any
			e.do(e.super, "GET", fmt.Sprintf("/api/admin/services/%d/breaker", sv.ID), nil, 200, &st)
			if bs := st["status"].(map[string]any); bs["state"] != "closed" || bs["failures"].(float64) != 0 {
				t.Fatalf("request %d: the service breaker blamed for a key's proxy: %v", i, bs)
			}
		}
		up.mu.Lock()
		defer up.mu.Unlock()
		for sec, hits := range up.hits {
			if brokenSecret[sec] && hits > 0 {
				t.Fatalf("key %s behind the dead proxy reached the upstream directly %d times", sec, hits)
			}
		}
		for _, k := range ks {
			got, _ := e.st.GetKey(context.Background(), k.ID)
			if strings.Contains(got.LastError, "egress proxy failed") && (got.CooldownUntil == nil || !got.CooldownUntil.After(time.Now())) {
				t.Fatalf("key %s behind the dead proxy was not stepped aside: %v", k.Label, got.CooldownUntil)
			}
			if !broken[k.Label] && got.LastError != "" {
				t.Fatalf("a working key got an error: %q", got.LastError)
			}
		}
	})
}

// propCall is call for a property check.
func propCall(t interface{ Fatal(...any) }, e *env, method, path, tok string) (*http.Response, string) {
	req, _ := http.NewRequest(method, e.srv.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// A read-only token never gets a raw secret and never changes a lease: any
// mix of lease, renew, report (with rotation), MCP get_key, renew_key and
// report_key, and writes through /proxy, made with it, answers without a
// pool secret in the body, opens no lease, leaves the app's other lease
// as it was, and holds no slot afterwards.
func TestPropReadOnlyTokenNeverGetsSecret(t *testing.T) {
	e := newEnv(t)
	secrets := []string{"readonly-secret-one", "readonly-secret-two"}
	e.addKeys(map[string]any{"secret": secrets[0]}, map[string]any{"secret": secrets[1]})
	id, full := e.app(map[string]any{"name": "site", "mode": "both"})
	ro := e.newAppToken(id, map[string]any{"name": "viewer", "read_only": true}).Token
	if ro == "" {
		t.Fatal("no read-only token")
	}
	roH := []string{"Authorization", "Bearer " + ro}
	var l leaseDTO
	e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi"}, 200, &l, "Authorization", "Bearer "+full)
	leaseState := func(t *rapid.T) (int, string, int64) {
		var n int
		var outcome string
		var exp int64
		if err := e.st.DB.QueryRow(`SELECT COUNT(*) FROM leases`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if err := e.st.DB.QueryRow(`SELECT COALESCE(outcome,''), expires_at FROM leases WHERE id=?`, l.LeaseID).Scan(&outcome, &exp); err != nil {
			t.Fatal(err)
		}
		return n, outcome, exp
	}
	inFlight := func() int {
		n := 0
		for _, c := range e.api.Pool.InFlight() {
			n += c
		}
		return n
	}
	var status int
	send := func(t *rapid.T, method, path string, body any) string {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, e.srv.URL+path, rdr)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(roH[0], roH[1])
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		status = resp.StatusCode
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	tool := func(name string, args map[string]any) map[string]any {
		return map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}
	}
	rapid.Check(t, func(t *rapid.T) {
		n0, out0, exp0 := leaseState(t)
		flight0 := inFlight()
		for i := range rapid.IntRange(1, 6).Draw(t, "calls") {
			call := rapid.SampledFrom([]string{"lease", "renew", "report", "mcp_get_key", "mcp_renew", "mcp_report", "proxy_write", "proxy_read"}).Draw(t, fmt.Sprint("call", i))
			outcome := rapid.SampledFrom([]string{"ok", "rate_limited", "invalid", "error"}).Draw(t, fmt.Sprint("outcome", i))
			rotate := rapid.Bool().Draw(t, fmt.Sprint("rotate", i))
			var body string
			switch call {
			case "lease":
				body = send(t, "POST", "/api/v1/lease", map[string]any{"service": "serpapi", "exclusive": rotate})
			case "renew":
				body = send(t, "POST", "/api/v1/leases/"+l.LeaseID+"/renew", map[string]any{"ttl_sec": 600})
			case "report":
				body = send(t, "POST", "/api/v1/leases/"+l.LeaseID+"/report", map[string]any{"outcome": outcome, "rotate": rotate})
			case "mcp_get_key":
				body = send(t, "POST", "/mcp", tool("get_key", map[string]any{"service": "serpapi", "exclusive": rotate}))
			case "mcp_renew":
				body = send(t, "POST", "/mcp", tool("renew_key", map[string]any{"lease_id": l.LeaseID, "ttl_sec": 600}))
			case "mcp_report":
				body = send(t, "POST", "/mcp", tool("report_key", map[string]any{"lease_id": l.LeaseID, "outcome": outcome, "rotate": rotate}))
			case "proxy_write":
				body = send(t, rapid.SampledFrom([]string{"POST", "PUT", "PATCH", "DELETE"}).Draw(t, fmt.Sprint("method", i)), "/proxy/serpapi/search.json?q=x", map[string]any{"q": "x"})
				if status != http.StatusForbidden {
					t.Fatalf("call %d: a write through /proxy with a read-only token answered %d: %s", i, status, body)
				}
			case "proxy_read":
				body = send(t, "GET", "/proxy/serpapi/search.json?q=x", nil)
			}
			for _, sec := range secrets {
				if strings.Contains(body, sec) {
					t.Fatalf("call %d (%s) with a read-only token answered with a raw secret: %s", i, call, body)
				}
			}
			n, out, exp := leaseState(t)
			if n != n0 || out != out0 || exp != exp0 {
				t.Fatalf("call %d (%s) with a read-only token changed leases: %d rows (was %d), outcome %q (was %q), expiry %d (was %d)",
					i, call, n, n0, out, out0, exp, exp0)
			}
			if f := inFlight(); f != flight0 {
				t.Fatalf("call %d (%s) with a read-only token left %d slots taken, was %d", i, call, f, flight0)
			}
		}
	})
}

// Keys another server owns (a share token, or a key it handed over) are
// proxy only on the receiver: whatever the receiver's superadmin and apps
// do (lease, renew, report and rotate, MCP get_key, reveal, change the
// service's provider, point a local service's key source at it), no answer
// ever carries one of their secrets.
func TestPropProxyOnlyKeysNeverHandedOut(t *testing.T) {
	a, b := newEnv(t), newEnv(t)
	a.addKeys(map[string]any{"secret": "ownerkey2-neverout"})
	proxy := a.newShare(map[string]any{"name": "Proxy", "services": []string{"serpapi"}})
	hand := a.newShare(map[string]any{"name": "Keys", "services": []string{"serpapi"}, "mode": "handover", "private_network": true})
	pl := b.connect(proxy.Invite, 201)
	var hl linkResp
	b.do(b.super, "POST", "/api/admin/peers", map[string]any{"invite": hand.Invite, "prefix": "h", "trusted": true}, 201, &hl)
	b.addKeys(map[string]any{"secret": "localkey-receiver1"}, map[string]any{"secret": "localkey-receiver2"})
	ctx := context.Background()
	var lockedIDs, lockedSvcs []int64
	var plain []string
	for _, id := range []int64{pl.ID, hl.ID} {
		l, err := b.st.GetPeerLink(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, sid := range l.Services {
			lockedSvcs = append(lockedSvcs, sid)
			ks, _ := b.st.ListKeys(ctx, sid, true)
			for _, k := range ks {
				lockedIDs = append(lockedIDs, k.ID)
				var enc []byte
				if err := b.st.DB.QueryRow(`SELECT secret_enc FROM keys WHERE id=?`, k.ID).Scan(&enc); err != nil {
					t.Fatal(err)
				}
				sec, err := b.api.Pool.Box.Decrypt(enc)
				if err != nil {
					t.Fatal(err)
				}
				plain = append(plain, sec)
			}
		}
	}
	if len(lockedIDs) != 2 {
		t.Fatalf("want a share token key and a handed over key, got %v", lockedIDs)
	}
	var slugs []string
	for _, sid := range lockedSvcs {
		sv, err := b.st.GetService(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		slugs = append(slugs, sv.Slug)
		b.do(b.super, "PATCH", fmt.Sprintf("/api/admin/services/%d", sid), map[string]any{"target_trusted": true}, 200, nil)
	}
	slugs = append(slugs, "serpapi")
	local, err := b.st.GetServiceBySlug(ctx, "serpapi")
	if err != nil {
		t.Fatal(err)
	}
	_, tok := b.app(map[string]any{"name": "taker", "mode": "both", "lease_hidden": true})
	var status int
	send := func(t *rapid.T, who, method, path string, body any) string {
		var rdr io.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rdr = bytes.NewReader(raw)
		}
		req, _ := http.NewRequest(method, b.srv.URL+path, rdr)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Requested-With", "test")
		c := http.DefaultClient
		if who == "admin" {
			c = b.super
		} else {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		status = resp.StatusCode
		raw, _ := io.ReadAll(resp.Body)
		return string(raw)
	}
	var leases []string
	rapid.Check(t, func(t *rapid.T) {
		defer endOpenLeases(b)
		leases = leases[:0]
		for i := range rapid.IntRange(1, 6).Draw(t, "ops") {
			op := rapid.SampledFrom([]string{"lease", "lease", "get_key", "renew", "report", "reveal", "provider", "key_source"}).Draw(t, fmt.Sprint("op", i))
			slug := rapid.SampledFrom(slugs).Draw(t, fmt.Sprint("slug", i))
			var body string
			switch op {
			case "lease":
				body = send(t, "app", "POST", "/api/v1/lease", map[string]any{"service": slug, "exclusive": rapid.Bool().Draw(t, fmt.Sprint("excl", i))})
				var l leaseDTO
				if status == 200 && json.Unmarshal([]byte(body), &l) == nil && l.LeaseID != "" {
					leases = append(leases, l.LeaseID)
				}
			case "get_key":
				body = send(t, "app", "POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
					"params": map[string]any{"name": "get_key", "arguments": map[string]any{"service": slug}}})
			case "renew", "report":
				if len(leases) == 0 {
					continue
				}
				id := rapid.SampledFrom(leases).Draw(t, fmt.Sprint("lease", i))
				if op == "renew" {
					body = send(t, "app", "POST", "/api/v1/leases/"+id+"/renew", map[string]any{"ttl_sec": 600})
				} else {
					body = send(t, "app", "POST", "/api/v1/leases/"+id+"/report", map[string]any{
						"outcome": rapid.SampledFrom([]string{"ok", "rate_limited", "invalid"}).Draw(t, fmt.Sprint("outcome", i)), "rotate": true})
					var next struct {
						Next *leaseDTO `json:"next"`
					}
					if json.Unmarshal([]byte(body), &next) == nil && next.Next != nil && next.Next.LeaseID != "" {
						leases = append(leases, next.Next.LeaseID)
					}
				}
			case "reveal":
				id := rapid.SampledFrom(lockedIDs).Draw(t, fmt.Sprint("key", i))
				body = send(t, "admin", "POST", fmt.Sprintf("/api/admin/keys/%d/reveal", id), map[string]any{})
			case "provider":
				sid := rapid.SampledFrom(lockedSvcs).Draw(t, fmt.Sprint("svc", i))
				body = send(t, "admin", "PATCH", fmt.Sprintf("/api/admin/services/%d", sid), map[string]any{
					"provider": rapid.SampledFrom([]string{"generic", "serpapi", "openai"}).Draw(t, fmt.Sprint("provider", i))})
			case "key_source":
				src := rapid.SampledFrom(append([]string{""}, slugs[:len(slugs)-1]...)).Draw(t, fmt.Sprint("source", i))
				body = send(t, "admin", "PUT", fmt.Sprintf("/api/admin/services/%d/key-source", local.ID), map[string]any{"source": src})
			}
			for _, sec := range plain {
				if strings.Contains(body, sec) {
					t.Fatalf("op %d (%s on %s) answered %d with another server's key: %s", i, op, slug, status, body)
				}
			}
		}
	})
	_ = b.st.SetKeySource(ctx, local.ID, nil)
}
