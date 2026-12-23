package api

import (
	"context"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// resetKeys puts every key back in rotation between cases.
func resetKeys(rt *rapid.T, e *env) {
	if _, err := e.st.DB.Exec(`UPDATE keys SET status='active', cooldown_until=NULL, consecutive_fails=0, quota_remaining=NULL, quota_reset_at=NULL`); err != nil {
		rt.Fatal(err)
	}
}

// keyRow is everything a report could move on a key.
func reportKeyRow(rt *rapid.T, e *env, id int64) string {
	var s string
	if err := e.st.DB.QueryRow(`SELECT status||'|'||COALESCE(cooldown_until,0)||'|'||consecutive_fails||'|'||COALESCE(quota_remaining,-1)||'|'||last_error FROM keys WHERE id=?`, id).Scan(&s); err != nil {
		rt.Fatal(err)
	}
	return s
}

// TestPropLeaseReportAppliesOnce: of any number of reports racing on one
// lease, with any outcomes, exactly one is taken (200) and the rest get
// 409; the lease records the taken one's outcome and the key gets one
// event for it. A report later than ten minutes after expiry gets 410 and
// leaves the key as it was. Run with -race.
func TestPropLeaseReportAppliesOnce(t *testing.T) {
	e := newEnv(t)
	e.addKeys(map[string]any{"secret": "onceonly01"}, map[string]any{"secret": "onceonly02"}, map[string]any{"secret": "onceonly03"})
	appID, _ := e.app(map[string]any{"name": "racer", "mode": "both"})
	ctx := context.Background()
	sv, err := e.st.GetServiceBySlug(ctx, "serpapi")
	if err != nil {
		t.Fatal(err)
	}
	outcomes := []string{"ok", "rate_limited", "quota_exhausted", "invalid", "error", "busy"}
	rapid.Check(t, func(rt *rapid.T) {
		defer endOpenLeases(e)
		resetKeys(rt, e)
		a, err := e.st.GetApp(ctx, appID)
		if err != nil {
			rt.Fatal(err)
		}
		l, err := e.api.issueLeaseOpts(ctx, a, sv, nil, 10*time.Minute, 0, rapid.Bool().Draw(rt, "exclusive"))
		if err != nil {
			rt.Fatal(err)
		}
		var events0 int
		countEvents := func() int {
			var n int
			if err := e.st.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE key_id=? AND kind IN ('rate_limited','quota_exhausted','invalid','error','busy')`, l.KeyID).Scan(&n); err != nil {
				rt.Fatal(err)
			}
			return n
		}
		events0 = countEvents()
		if rapid.IntRange(0, 3).Draw(rt, "late") == 0 {
			// Past the grace by a little, or just inside it.
			over := rapid.SampledFrom([]time.Duration{-30 * time.Second, 5 * time.Second, time.Hour}).Draw(rt, "over")
			if _, err := e.st.DB.Exec(`UPDATE leases SET expires_at=? WHERE id=?`, time.Now().Add(-leaseReportGrace-over).Unix(), l.LeaseID); err != nil {
				rt.Fatal(err)
			}
			if over > 0 {
				before := reportKeyRow(rt, e, l.KeyID)
				_, code, _ := e.api.report(ctx, a, l.LeaseID, reportInput{Outcome: rapid.SampledFrom(outcomes).Draw(rt, "lateOutcome"), Rotate: true})
				if code != 410 {
					rt.Fatalf("a report %v past the grace got %d, want 410", over, code)
				}
				if after := reportKeyRow(rt, e, l.KeyID); after != before || countEvents() != events0 {
					rt.Fatalf("a late report changed the key: %s -> %s", before, after)
				}
				return
			}
		}
		n := rapid.IntRange(2, 12).Draw(rt, "reports")
		ins := make([]reportInput, n)
		for i := range ins {
			ins[i] = reportInput{Outcome: rapid.SampledFrom(outcomes).Draw(rt, "outcome"), Rotate: rapid.Bool().Draw(rt, "rotate"), RetryAfterSec: 1}
		}
		codes := make([]int, n)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range n {
			wg.Go(func() {
				<-start
				_, codes[i], _ = e.api.report(ctx, a, l.LeaseID, ins[i])
			})
		}
		close(start)
		wg.Wait()
		won := -1
		for i, c := range codes {
			switch c {
			case 200:
				if won >= 0 {
					rt.Fatalf("reports %d and %d both taken: %v", won, i, codes)
				}
				won = i
			case 409:
			default:
				rt.Fatalf("report %d got %d: %v", i, c, codes)
			}
		}
		if won < 0 {
			rt.Fatalf("no report taken: %v", codes)
		}
		got, err := e.st.GetLease(ctx, l.LeaseID)
		if err != nil {
			rt.Fatal(err)
		}
		if got.Outcome != ins[won].Outcome {
			rt.Fatalf("lease outcome %q, the taken report said %q", got.Outcome, ins[won].Outcome)
		}
		want := events0
		if ins[won].Outcome != "ok" {
			want++
		}
		if c := countEvents(); c != want {
			rt.Fatalf("%d outcome events on the key, want %d (%v won)", c-events0, want-events0, ins[won])
		}
	})
}

// TestPropRotatedExclusiveStaysExclusive: along any chain of rotating
// reports that starts from an exclusive lease, every next lease is
// exclusive, and while one is open no other lease (from this app or
// another) gets its key.
func TestPropRotatedExclusiveStaysExclusive(t *testing.T) {
	e := newEnv(t)
	e.addKeys(map[string]any{"secret": "exclrot001"}, map[string]any{"secret": "exclrot002"}, map[string]any{"secret": "exclrot003"},
		map[string]any{"secret": "exclrot004"}, map[string]any{"secret": "exclrot005"})
	ownerID, _ := e.app(map[string]any{"name": "owner", "mode": "both"})
	otherID, _ := e.app(map[string]any{"name": "other", "mode": "both"})
	ctx := context.Background()
	sv, err := e.st.GetServiceBySlug(ctx, "serpapi")
	if err != nil {
		t.Fatal(err)
	}
	app := func(rt *rapid.T, id int64) *store.App {
		a, err := e.st.GetApp(ctx, id)
		if err != nil {
			rt.Fatal(err)
		}
		return a
	}
	rapid.Check(t, func(rt *rapid.T) {
		defer endOpenLeases(e)
		resetKeys(rt, e)
		cur, err := e.api.issueLeaseOpts(ctx, app(rt, ownerID), sv, nil, 10*time.Minute, 0, true)
		if err != nil {
			rt.Fatal(err)
		}
		for i := range rapid.IntRange(1, 4).Draw(rt, "rotations") {
			if !cur.Exclusive {
				rt.Fatalf("step %d: lease %s on key %d is not exclusive", i, cur.LeaseID, cur.KeyID)
			}
			if ex, err := e.st.IsLeaseExclusive(ctx, cur.LeaseID); err != nil || !ex {
				rt.Fatalf("step %d: stored lease not exclusive (%v)", i, err)
			}
			// Other leases while it is open never get its key.
			for j := range rapid.IntRange(0, 3).Draw(rt, "others") {
				id := rapid.SampledFrom([]int64{ownerID, otherID}).Draw(rt, "who")
				l, err := e.api.issueLeaseOpts(ctx, app(rt, id), sv, nil, time.Minute, 0, false)
				if err != nil {
					continue // every free key is taken
				}
				if l.KeyID == cur.KeyID {
					rt.Fatalf("step %d.%d: app %d got the exclusive key %d", i, j, id, cur.KeyID)
				}
				if _, _, err := e.api.report(ctx, app(rt, id), l.LeaseID, reportInput{Outcome: "ok"}); err != nil {
					rt.Fatal(err)
				}
			}
			out := rapid.SampledFrom([]string{"rate_limited", "quota_exhausted", "invalid"}).Draw(rt, "outcome")
			next, code, err := e.api.report(ctx, app(rt, ownerID), cur.LeaseID, reportInput{Outcome: out, Rotate: true, RetryAfterSec: 60})
			if code != 200 {
				rt.Fatalf("step %d: rotate report %d %v", i, code, err)
			}
			if next == nil {
				return // no other key was free
			}
			cur = next
		}
	})
}
