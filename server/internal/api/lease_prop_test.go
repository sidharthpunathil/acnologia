package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// endOpenLeases ends every open lease, so the next check starts clean.
func endOpenLeases(e *env) {
	ctx := context.Background()
	ls, _ := e.st.OpenLeases(ctx)
	for _, l := range ls {
		e.api.revokeLease(ctx, l.ID)
	}
}

// A lease row is open (no outcome, not expired) exactly while the pool
// holds its slot, whatever mix of leases, renewals, reports, access
// changes that skip the admin handlers, sweeps and prunes runs.
func TestPropLeaseRowsMatchSlots(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addKeys(map[string]any{"secret": "sync0001"}, map[string]any{"secret": "sync0002"}, map[string]any{"secret": "sync0003"})
	appID, _ := e.app(map[string]any{"name": "site", "mode": "both"})
	ctx := context.Background()
	sv, err := e.st.GetServiceBySlug(ctx, "serpapi")
	if err != nil {
		t.Fatal(err)
	}
	rapid.Check(t, func(rt *rapid.T) {
		defer endOpenLeases(e)
		both := "both"
		if err := e.st.PatchApp(ctx, appID, store.AppPatch{Mode: &both}); err != nil {
			rt.Fatal(err)
		}
		app := func() *store.App {
			a, err := e.st.GetApp(ctx, appID)
			if err != nil {
				rt.Fatal(err)
			}
			return a
		}
		var ids []string
		pickID := func(label string) string { return rapid.SampledFrom(ids).Draw(rt, label) }
		check := func(step int) {
			e.api.Pool.SweepLeases()
			now := time.Now()
			for _, id := range ids {
				l, err := e.st.GetLease(ctx, id)
				open := err == nil && l.Outcome == "" && l.ExpiresAt.After(now)
				if _, held := e.api.Pool.LeaseHeld(id); open != held {
					rt.Fatalf("step %d: lease %s open in the database=%v, slot held=%v", step, id, open, held)
				}
			}
		}
		steps := rapid.IntRange(1, 10).Draw(rt, "steps")
		for i := range steps {
			op := rapid.IntRange(0, 5).Draw(rt, fmt.Sprint("op", i))
			if op > 0 && len(ids) == 0 {
				op = 0
			}
			switch op {
			case 0:
				l, err := e.api.issueLeaseOpts(ctx, app(), sv, nil, 10*time.Minute, 0, rapid.Bool().Draw(rt, fmt.Sprint("excl", i)))
				if err == nil {
					ids = append(ids, l.LeaseID)
				}
			case 1:
				_, _ = e.api.renewLease(ctx, app(), pickID(fmt.Sprint("renew", i)), 10*time.Minute)
			case 2:
				in := reportInput{Outcome: rapid.SampledFrom([]string{"ok", "error"}).Draw(rt, fmt.Sprint("outcome", i)), Rotate: rapid.Bool().Draw(rt, fmt.Sprint("rotate", i))}
				if next, _, _ := e.api.report(ctx, app(), pickID(fmt.Sprint("report", i)), in); next != nil {
					ids = append(ids, next.LeaseID)
				}
			case 3:
				// An access change that does not go through the admin
				// handlers, which end lost leases themselves.
				m := rapid.SampledFrom([]string{"both", "proxy"}).Draw(rt, fmt.Sprint("mode", i))
				if err := e.st.PatchApp(ctx, appID, store.AppPatch{Mode: &m}); err != nil {
					rt.Fatal(err)
				}
			case 4:
				// A lease renewed for over a week, then the daily prune.
				if _, err := e.st.DB.ExecContext(ctx, `UPDATE leases SET created_at=created_at-8*86400 WHERE id=?`, pickID(fmt.Sprint("age", i))); err != nil {
					rt.Fatal(err)
				}
				if err := e.st.Prune(ctx, 0); err != nil {
					rt.Fatal(err)
				}
			case 5:
				e.api.Pool.SweepLeases()
			}
			check(i)
		}
	})
}

// A renewal or a report succeeds only while the app could lease the key
// now: a report on a hidden key after the app lost its hidden key grant
// (or the lease mode, or the service's trusted target) is refused and ends
// the lease, and a renewal also needs the key not to be disabled.
func TestPropLeaseReportNeedsLeaseAccess(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	e.do(e.super, "PATCH", "/api/admin/services/1", map[string]any{"target_trusted": true}, 200, nil)
	ks := e.addKeys(map[string]any{"secret": "hiddenrecheck1", "hidden": true})
	appID, _ := e.app(map[string]any{"name": "vip", "mode": "both", "lease_hidden": true})
	sv, err := e.st.GetServiceBySlug(ctx, "serpapi")
	if err != nil {
		t.Fatal(err)
	}
	rapid.Check(t, func(rt *rapid.T) {
		defer endOpenLeases(e)
		both, yes := "both", true
		if err := e.st.PatchApp(ctx, appID, store.AppPatch{Mode: &both, LeaseHidden: &yes}); err != nil {
			rt.Fatal(err)
		}
		if _, err := e.st.DB.ExecContext(ctx, `UPDATE services SET target_trusted=1 WHERE id=?`, sv.ID); err != nil {
			rt.Fatal(err)
		}
		if _, err := e.st.DB.ExecContext(ctx, `UPDATE keys SET status='active', cooldown_until=NULL WHERE id=?`, ks[0].ID); err != nil {
			rt.Fatal(err)
		}
		a, _ := e.st.GetApp(ctx, appID)
		sv.TargetTrusted = true
		l, err := e.api.issueLeaseOpts(ctx, a, sv, nil, 10*time.Minute, 0, false)
		if err != nil {
			rt.Fatalf("lease on the hidden key: %v", err)
		}
		mode := rapid.SampledFrom([]string{"both", "lease", "proxy"}).Draw(rt, "mode")
		hidden := rapid.Bool().Draw(rt, "leaseHidden")
		trusted := rapid.Bool().Draw(rt, "trusted")
		disabled := rapid.Bool().Draw(rt, "disabled")
		if err := e.st.PatchApp(ctx, appID, store.AppPatch{Mode: &mode, LeaseHidden: &hidden}); err != nil {
			rt.Fatal(err)
		}
		if _, err := e.st.DB.ExecContext(ctx, `UPDATE services SET target_trusted=? WHERE id=?`, trusted, sv.ID); err != nil {
			rt.Fatal(err)
		}
		if disabled {
			if _, err := e.st.DB.ExecContext(ctx, `UPDATE keys SET status='disabled' WHERE id=?`, ks[0].ID); err != nil {
				rt.Fatal(err)
			}
		}
		a, _ = e.st.GetApp(ctx, appID)
		access := mode != "proxy" && hidden && trusted
		if rapid.Bool().Draw(rt, "renew") {
			_, err := e.api.renewLease(ctx, a, l.LeaseID, time.Minute)
			if want := access && !disabled; (err == nil) != want {
				rt.Fatalf("renew err=%v, want success=%v", err, want)
			}
			return
		}
		_, code, err := e.api.report(ctx, a, l.LeaseID, reportInput{Outcome: rapid.SampledFrom([]string{"ok", "error", "banned"}).Draw(rt, "outcome")})
		if (code == 200) != access {
			rt.Fatalf("report answered %d (%v), want success=%v", code, err, access)
		}
		if !access {
			if _, held := e.api.Pool.LeaseHeld(l.LeaseID); held {
				rt.Fatal("a refused report left the lease's slot held")
			}
			if got, _ := e.st.GetLease(ctx, l.LeaseID); got.Outcome == "" {
				rt.Fatal("a refused report left the lease open")
			}
		}
	})
}

// A daily request limit an admin sets while requests are in flight counts
// them: what the app records never goes past the limit, or past what was
// already recorded and in flight when the limit came.
func TestPropAdmissionCountsInFlight(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	n := 0
	rapid.Check(t, func(rt *rapid.T) {
		n++
		appID, _ := e.app(map[string]any{"name": fmt.Sprint("adm", n)})
		a, err := e.st.GetApp(ctx, appID)
		if err != nil {
			rt.Fatal(err)
		}
		recorded := func() int64 {
			u, err := e.st.GetAppUsage(ctx, appID, time.Now())
			if err != nil {
				rt.Fatal(err)
			}
			return u.TodayRequests
		}
		var held []func()
		finish := func(j int) {
			if err := e.st.RecordAppUsage(ctx, appID, 0, false); err != nil {
				rt.Fatal(err)
			}
			held[j]()
			held = append(held[:j], held[j+1:]...)
		}
		limitSet, bound := false, int64(0)
		steps := rapid.IntRange(1, 14).Draw(rt, "steps")
		for i := range steps {
			switch op := rapid.IntRange(0, 3).Draw(rt, fmt.Sprint("op", i)); {
			case op == 3 && !limitSet:
				limit := rapid.Int64Range(1, 3).Draw(rt, "limit")
				if err := e.st.SetAppLimits(ctx, appID, store.AppLimits{DailyRequests: &limit}); err != nil {
					rt.Fatal(err)
				}
				limitSet, bound = true, max(limit, recorded()+int64(len(held)))
			case op == 2 && len(held) > 0:
				finish(rapid.IntRange(0, len(held)-1).Draw(rt, fmt.Sprint("done", i)))
			default:
				hit, release, err := e.api.admit(ctx, a, 0)
				if err != nil {
					rt.Fatal(err)
				}
				if hit == nil {
					held = append(held, release)
				}
			}
		}
		for len(held) > 0 {
			finish(0)
		}
		if got := recorded(); limitSet && got > bound {
			rt.Fatalf("the app recorded %d requests, past the bound %d", got, bound)
		}
	})
}

// Every lease handed out is charged exactly once, and a lease whose charge
// cannot be recorded is not handed out and holds nothing.
func TestPropLeaseChargedOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addKeys(map[string]any{"secret": "charge001"}, map[string]any{"secret": "charge002"})
	appID, _ := e.app(map[string]any{"name": "site", "mode": "both"})
	ctx := context.Background()
	sv, err := e.st.GetServiceBySlug(ctx, "serpapi")
	if err != nil {
		t.Fatal(err)
	}
	failUsage := func(on bool) {
		stmts := []string{`DROP TRIGGER IF EXISTS fail_usage_ins`, `DROP TRIGGER IF EXISTS fail_usage_upd`}
		if on {
			stmts = []string{
				`CREATE TRIGGER fail_usage_ins BEFORE INSERT ON app_usage BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`,
				`CREATE TRIGGER fail_usage_upd BEFORE UPDATE ON app_usage BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`,
			}
		}
		for _, q := range stmts {
			if _, err := e.st.DB.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
	}
	rapid.Check(t, func(rt *rapid.T) {
		defer endOpenLeases(e)
		a, _ := e.st.GetApp(ctx, appID)
		before, _ := e.st.GetAppUsage(ctx, appID, time.Now())
		handed := 0
		for i := range rapid.IntRange(1, 4).Draw(rt, "leases") {
			fail := rapid.Bool().Draw(rt, fmt.Sprint("fail", i))
			failUsage(fail)
			l, err := e.api.issueLeaseOpts(ctx, a, sv, nil, 10*time.Minute, 0, false)
			failUsage(false)
			if err == nil {
				if fail {
					rt.Fatalf("lease %s handed out though its charge failed", l.LeaseID)
				}
				handed++
			}
		}
		after, _ := e.st.GetAppUsage(ctx, appID, time.Now())
		if got := after.TodayRequests - before.TodayRequests; got != int64(handed) {
			rt.Fatalf("%d leases handed out, %d charged", handed, got)
		}
		open, _ := e.st.OpenLeases(ctx)
		inflight := 0
		for _, c := range e.api.Pool.InFlight() {
			inflight += c
		}
		if len(open) != handed || inflight != handed {
			rt.Fatalf("%d leases handed out, %d open rows, %d slots held", handed, len(open), inflight)
		}
	})
}

// The message of a lease report is stored without any form of the secret
// the lease handed out: an OAuth access token a refresh has replaced since,
// or a login:password key's Basic value, raw or escaped.
func TestPropLeaseReportScrubsWireSecret(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	osv, err := e.st.CreateService(ctx, &store.Service{Slug: "oauthsvc", Name: "OAuth", Provider: "generic", BaseURL: e.upURL, AuthType: providers.AuthOAuth2,
		AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 1, MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	enc, _ := e.api.Pool.Box.Encrypt(`{"connection":"conn-1"}`)
	if _, err := e.st.CreateKey(ctx, store.NewKey{ServiceID: osv.ID, Label: "acct", SecretEnc: enc, SecretFP: "oauthfp", Hint: "x", Tier: "primary", Weight: 1, Priority: 100}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	token := ""
	e.api.Pool.Resolver = func(context.Context, *store.Service, *store.Key, string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		return token, nil
	}
	e.addKeys(map[string]any{"secret": "alice:basicpass99"})
	sv, _ := e.st.GetServiceBySlug(ctx, "serpapi")
	appID, _ := e.app(map[string]any{"name": "site", "mode": "both"})
	forms := func(s string) []string {
		js, _ := json.Marshal(s)
		out := []string{s, url.QueryEscape(s), url.PathEscape(s), string(js[1 : len(js)-1])}
		if login, pass, ok := strings.Cut(s, ":"); ok && login != "" {
			out = append(out, base64.StdEncoding.EncodeToString([]byte(s)), pass)
		}
		return out
	}
	rapid.Check(t, func(rt *rapid.T) {
		defer endOpenLeases(e)
		a, _ := e.st.GetApp(ctx, appID)
		var leased string
		var l *leaseDTO
		if rapid.Bool().Draw(rt, "oauth") {
			tok := rapid.StringMatching(`tok[A-Za-z0-9/+=&?% ]{12,24}`).Draw(rt, "token")
			mu.Lock()
			token = tok
			mu.Unlock()
			if l, err = e.api.issueLeaseOpts(ctx, a, osv, nil, 10*time.Minute, 0, false); err != nil {
				rt.Fatal(err)
			}
			leased = l.Secret
			mu.Lock()
			token = "rotated-" + token // a refresh replaced it since
			mu.Unlock()
		} else {
			if l, err = e.api.issueLeaseOpts(ctx, a, sv, nil, 10*time.Minute, 0, false); err != nil {
				rt.Fatal(err)
			}
			leased = l.Secret
		}
		fs := forms(leased)
		form := rapid.SampledFrom(fs).Draw(rt, "form")
		msg := rapid.SampledFrom([]string{"401 for Bearer ", "GET /x?key=", `{"auth":"`, "Authorization: Basic "}).Draw(rt, "prefix") + form + " failed"
		if _, code, err := e.api.report(ctx, a, l.LeaseID, reportInput{Outcome: "error", StatusCode: 401, Message: msg}); code != 200 {
			rt.Fatalf("report: %d %v", code, err)
		}
		var detail string
		if err := e.st.DB.QueryRowContext(ctx, `SELECT detail FROM events WHERE app_id=? ORDER BY id DESC LIMIT 1`, appID).Scan(&detail); err != nil {
			rt.Fatal(err)
		}
		k, _ := e.st.GetKey(ctx, l.KeyID)
		for _, f := range fs {
			if len(f) >= 8 && (strings.Contains(detail, f) || strings.Contains(k.LastError, f)) {
				rt.Fatalf("stored report keeps %q of the leased secret: detail %q, last_error %q", f, detail, k.LastError)
			}
		}
	})
}
