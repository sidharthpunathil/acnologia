package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sidharthpunathil/acnologia/server/internal/pool"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

type reportResp struct {
	Next *leaseDTO `json:"next"`
}

// An app's report on its lease must not move a key an admin disabled back
// into rotation, through the API or MCP.
func TestReportKeepsAdminDisabledKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, outcome := range []string{"quota_exhausted", "invalid", "banned"} {
		t.Run(outcome, func(t *testing.T) {
			e := newEnv(t)
			e.addKeys(map[string]any{"secret": "only0001"})
			appID, tok := e.app(map[string]any{"name": "site", "mode": "lease"})
			e.do(e.super, "PUT", "/api/admin/apps/"+itoa(int(appID))+"/mcp", map[string]any{"core": true}, 200, nil)
			auth := []string{"Authorization", "Bearer " + tok}
			m := &mcpClient{e: e, tok: tok}
			for _, via := range []string{"api", "mcp"} {
				var l leaseDTO
				e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi"}, 200, &l, auth...)
				e.do(e.super, "PATCH", "/api/admin/keys/"+itoa(int(l.KeyID)), map[string]any{"status": "disabled"}, 200, nil)
				if via == "api" {
					e.do(http.DefaultClient, "POST", "/api/v1/leases/"+l.LeaseID+"/report", map[string]any{"outcome": outcome}, 200, nil, auth...)
				} else if out, isErr := m.tool("report_key", map[string]any{"lease_id": l.LeaseID, "outcome": outcome}); isErr {
					t.Fatalf("report_key: %v", out)
				}
				// Even once the reset time a report sets has passed.
				_, _ = e.st.DB.ExecContext(ctx, `UPDATE keys SET quota_reset_at=1 WHERE id=?`, l.KeyID)
				_, _ = e.st.ReactivateExhausted(ctx)
				if k, _ := e.st.GetKey(ctx, l.KeyID); k.Status != store.StatusDisabled {
					t.Fatalf("%s report moved a disabled key to %s", via, k.Status)
				}
				if k, _ := e.st.GetKey(ctx, l.KeyID); k.LastError != "" {
					t.Fatalf("%s report changed a disabled key: %q", via, k.LastError)
				}
				e.do(e.super, "PATCH", "/api/admin/keys/"+itoa(int(l.KeyID)), map[string]any{"status": "active"}, 200, nil)
			}
		})
	}
}

func TestApplyEffectKeepsDisabledAndBanned(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	ks := e.addKeys(map[string]any{"secret": "kdis0001"}, map[string]any{"secret": "kban0001"}, map[string]any{"secret": "kact0001"})
	for i, st := range []string{store.StatusDisabled, store.StatusBanned} {
		s := st
		if err := e.st.UpdateKey(ctx, ks[i].ID, store.KeyPatch{Status: &s}); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range ks {
		ex := store.StatusExhausted
		past := time.Now().Add(-time.Hour)
		pp := &past
		if err := e.st.ApplyEffect(ctx, k.ID, store.KeyEffect{Status: &ex, QuotaResetAt: &pp}); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = e.st.ReactivateExhausted(ctx)
	want := []string{store.StatusDisabled, store.StatusBanned, store.StatusActive}
	for i, k := range ks {
		got, _ := e.st.GetKey(ctx, k.ID)
		if got.Status != want[i] {
			t.Fatalf("key %d: want %s, got %s", i, want[i], got.Status)
		}
	}
}

// Rotating through report issues a new lease, so it obeys the app's request
// and budget limits like /lease and get_key.
func TestReportRotateObeysAppLimits(t *testing.T) {
	e := newEnv(t)
	e.addKeys(map[string]any{"secret": "lim00001"}, map[string]any{"secret": "lim00002"})
	appID, tok := e.app(map[string]any{"name": "site", "mode": "lease"})
	e.do(e.super, "PATCH", "/api/admin/apps/"+itoa(int(appID)), map[string]any{"limits": map[string]any{"daily_requests": 1}}, 200, nil)
	e.do(e.super, "PUT", "/api/admin/apps/"+itoa(int(appID))+"/mcp", map[string]any{"core": true}, 200, nil)
	auth := []string{"Authorization", "Bearer " + tok}
	var l leaseDTO
	e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi"}, 200, &l, auth...)
	e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi"}, 429, nil, auth...)
	var rep reportResp
	e.do(http.DefaultClient, "POST", "/api/v1/leases/"+l.LeaseID+"/report", map[string]any{"outcome": "error", "rotate": true}, 200, &rep, auth...)
	if rep.Next != nil {
		t.Fatalf("rotation past the limit issued a lease: %+v", rep.Next)
	}
	// The same through MCP: raise the limit for one lease, then rotate it.
	e.do(e.super, "PATCH", "/api/admin/apps/"+itoa(int(appID)), map[string]any{"limits": map[string]any{"daily_requests": 2}}, 200, nil)
	e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi"}, 200, &l, auth...)
	m := &mcpClient{e: e, tok: tok}
	out, isErr := m.tool("report_key", map[string]any{"lease_id": l.LeaseID, "outcome": "error", "rotate": true})
	if isErr || out["next"] != nil {
		t.Fatalf("MCP rotation past the limit: %v", out)
	}
}

// An admin who takes lease mode or the service from an app, turns it off or
// deletes it gets the key back at once: the app's leases end then, with any
// exclusive hold, rather than when they expire up to a day later.
func TestAppChangeEndsLeases(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	changes := map[string]func(e *env, appID int64){
		"mode":     func(e *env, id int64) { e.patchApp(id, map[string]any{"mode": "proxy"}) },
		"services": func(e *env, id int64) { e.patchApp(id, map[string]any{"allowed_services": []string{"nothing-here"}}) },
		"inactive": func(e *env, id int64) { e.patchApp(id, map[string]any{"active": false}) },
		"deleted": func(e *env, id int64) {
			e.do(e.super, "DELETE", "/api/admin/apps/"+itoa(int(id)), nil, 200, nil)
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.addKeys(map[string]any{"secret": "end00001"})
			appID, tok := e.app(map[string]any{"name": "site", "mode": "both", "allowed_services": []string{"serpapi"}})
			_, tok2 := e.app(map[string]any{"name": "other", "mode": "both"})
			var l leaseDTO
			e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi", "exclusive": true, "ttl_sec": 86400}, 200, &l, "Authorization", "Bearer "+tok)
			change(e, appID)
			if e.api.Pool.ExclusiveHeld(l.KeyID) {
				t.Fatal("the app still holds the key exclusively")
			}
			if ls, _ := e.st.GetLease(ctx, l.LeaseID); ls.Outcome != "revoked" {
				t.Fatalf("the lease is still open (outcome %q)", ls.Outcome)
			}
			e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi"}, 200, nil, "Authorization", "Bearer "+tok2)
		})
	}
	t.Run("unrelated change", func(t *testing.T) {
		e := newEnv(t)
		e.addKeys(map[string]any{"secret": "keep0001"})
		appID, tok := e.app(map[string]any{"name": "site", "mode": "both"})
		var l leaseDTO
		e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi", "exclusive": true}, 200, &l, "Authorization", "Bearer "+tok)
		e.patchApp(appID, map[string]any{"description": "renamed"})
		if !e.api.Pool.ExclusiveHeld(l.KeyID) {
			t.Fatal("a change that keeps access ended the lease")
		}
	})
}

func (e *env) patchApp(id int64, patch map[string]any) {
	e.t.Helper()
	e.do(e.super, "PATCH", "/api/admin/apps/"+itoa(int(id)), patch, 200, nil)
}

// Renewing a lease checks access again: an app that lost lease mode or the
// service, or its grant to hidden keys, cannot keep the key by renewing.
func TestRenewRechecksAccess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	revoke := map[string]map[string]any{
		"mode":     {"mode": "proxy"},
		"services": {"allowed_services": []string{"nothing-here"}},
	}
	for name, patch := range revoke {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.addKeys(map[string]any{"secret": "ren00001"})
			appID, tok := e.app(map[string]any{"name": "site", "mode": "both", "allowed_services": []string{"serpapi"}})
			_, tok2 := e.app(map[string]any{"name": "other", "mode": "both"})
			auth := []string{"Authorization", "Bearer " + tok}
			var l leaseDTO
			e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi", "exclusive": true}, 200, &l, auth...)
			e.do(http.DefaultClient, "POST", "/api/v1/leases/"+l.LeaseID+"/renew", map[string]any{"ttl_sec": 600}, 200, nil, auth...)
			e.do(e.super, "PATCH", "/api/admin/apps/"+itoa(int(appID)), patch, 200, nil)
			e.do(http.DefaultClient, "POST", "/api/v1/leases/"+l.LeaseID+"/renew", map[string]any{"ttl_sec": 86400}, 403, nil, auth...)
			if e.api.Pool.ExclusiveHeld(l.KeyID) {
				t.Fatal("the revoked app still holds the key exclusively")
			}
			var l2 leaseDTO
			e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi"}, 200, &l2, "Authorization", "Bearer "+tok2)
			if ls, _ := e.st.GetLease(ctx, l.LeaseID); ls.Outcome == "" {
				t.Fatal("the revoked lease is still open")
			}
		})
	}
	t.Run("hidden", func(t *testing.T) {
		e := newEnv(t)
		admin := e.adminClient()
		e.addKeys(map[string]any{"secret": "hid00001", "hidden": true})
		appID, tok := e.app(map[string]any{"name": "vip", "mode": "lease", "lease_hidden": true})
		auth := []string{"Authorization", "Bearer " + tok}
		var l leaseDTO
		e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi"}, 200, &l, auth...)
		// An admin adds a token: the app loses its hidden key grant.
		e.do(admin, "POST", "/api/admin/apps/"+itoa(int(appID))+"/tokens", map[string]any{"name": "mine"}, 201, nil)
		e.do(http.DefaultClient, "POST", "/api/v1/leases/"+l.LeaseID+"/renew", map[string]any{"ttl_sec": 600}, 403, nil, auth...)
	})
	t.Run("disabled key", func(t *testing.T) {
		e := newEnv(t)
		e.addKeys(map[string]any{"secret": "dis00001"})
		_, tok := e.app(map[string]any{"name": "site", "mode": "lease"})
		auth := []string{"Authorization", "Bearer " + tok}
		var l leaseDTO
		e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi"}, 200, &l, auth...)
		e.do(e.super, "PATCH", "/api/admin/keys/"+itoa(int(l.KeyID)), map[string]any{"status": "disabled"}, 200, nil)
		e.do(http.DefaultClient, "POST", "/api/v1/leases/"+l.LeaseID+"/renew", map[string]any{"ttl_sec": 600}, 403, nil, auth...)
	})
}

// A lease report is the app's word, like a proxied answer it shaped: one app
// alone cannot retire a key every app shares. A lasting verdict lands once a
// second app reports the same, through the API or MCP.
func TestReportNeedsCorroboration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, outcome := range []string{"quota_exhausted", "invalid", "banned"} {
		t.Run(outcome, func(t *testing.T) {
			e := newEnv(t)
			e.addKeys(map[string]any{"secret": "shared01"})
			waitCreationChecks(t, e, 1, 1)
			_, tokA := e.app(map[string]any{"name": "a", "mode": "lease"})
			appB, tokB := e.app(map[string]any{"name": "b", "mode": "lease"})
			e.do(e.super, "PUT", "/api/admin/apps/"+itoa(int(appB))+"/mcp", map[string]any{"core": true}, 200, nil)

			var l leaseDTO
			e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi"}, 200, &l, "Authorization", "Bearer "+tokA)
			e.do(http.DefaultClient, "POST", "/api/v1/leases/"+l.LeaseID+"/report", map[string]any{"outcome": outcome, "rotate": true}, 200, nil, "Authorization", "Bearer "+tokA)
			k, _ := e.st.GetKey(ctx, l.KeyID)
			if k.Status != store.StatusActive || !strings.HasPrefix(k.LastError, "unconfirmed "+outcome) {
				t.Fatalf("one app's %s report retired the key: status %s, last error %q", outcome, k.Status, k.LastError)
			}

			// Another app still gets the key, and its report confirms the verdict.
			m := &mcpClient{e: e, tok: tokB}
			e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi"}, 200, &l, "Authorization", "Bearer "+tokB)
			if out, isErr := m.tool("report_key", map[string]any{"lease_id": l.LeaseID, "outcome": outcome}); isErr {
				t.Fatalf("report_key: %v", out)
			}
			if k, _ := e.st.GetKey(ctx, l.KeyID); k.Status == store.StatusActive {
				t.Fatalf("two apps reported %s and the key is still %s", outcome, k.Status)
			}
		})
	}
}

// On a sequential service every caller waits on one key, so one app's lease
// must not hold the whole service for long: an exclusive lease is refused
// (an MCP app's exclusive default does not apply there), and a lease runs
// at most pool.SequentialLeaseMax at a time, new or renewed.
func TestSequentialLeasesCannotHoldTheService(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addKeys(map[string]any{"secret": "seqkey01"}, map[string]any{"secret": "seqkey02"})
	e.do(e.super, "PATCH", "/api/admin/services/1", map[string]any{"strategy": "sequential"}, 200, nil)
	appID, tok := e.app(map[string]any{"name": "site", "mode": "both"})
	e.do(e.super, "PUT", "/api/admin/apps/"+itoa(int(appID))+"/mcp", map[string]any{"core": true, "exclusive_default": true}, 200, nil)
	auth := []string{"Authorization", "Bearer " + tok}
	limit := time.Now().Add(pool.SequentialLeaseMax + 10*time.Second)

	e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi", "exclusive": true}, 409, nil, auth...)
	m := &mcpClient{e: e, tok: tok}
	if out, isErr := m.tool("get_key", map[string]any{"service": "serpapi", "exclusive": true}); !isErr {
		t.Fatalf("get_key handed out an exclusive lease on a sequential service: %v", out)
	}
	out, isErr := m.tool("get_key", map[string]any{"service": "serpapi", "ttl_sec": 86400})
	if isErr || out["exclusive"] == true {
		t.Fatalf("get_key with the exclusive default: %v", out)
	}
	if exp, _ := time.Parse(time.RFC3339Nano, out["expires_at"].(string)); exp.After(limit) {
		t.Fatalf("an MCP lease runs until %s, past the sequential cap", exp)
	}

	var l leaseDTO
	e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi", "ttl_sec": 86400}, 200, &l, auth...)
	if l.ExpiresAt.After(limit) {
		t.Fatalf("a lease runs until %s, past the sequential cap", l.ExpiresAt)
	}
	var renewed struct {
		ExpiresAt time.Time `json:"expires_at"`
	}
	e.do(http.DefaultClient, "POST", "/api/v1/leases/"+l.LeaseID+"/renew", map[string]any{"ttl_sec": 86400}, 200, &renewed, auth...)
	if renewed.ExpiresAt.IsZero() || renewed.ExpiresAt.After(limit) {
		t.Fatalf("a renewal runs until %s, past the sequential cap", renewed.ExpiresAt)
	}
	if got, _ := e.st.GetLease(context.Background(), l.LeaseID); got.ExpiresAt.After(limit) {
		t.Fatalf("the stored lease runs until %s", got.ExpiresAt)
	}
}
