package api

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// A burst of concurrent requests on an app with a daily request limit L
// and U requests already recorded gets at most max(0, L-U) admitted, and
// once every one is released, served or failed, nothing stays reserved:
// the app's pending count and cost are 0 and its token, grant and tag
// tables are empty. A second burst then counts what the first recorded.
func TestPropAdmitConcurrentWithinLimit(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		appID, _ := e.app(map[string]any{"name": fmt.Sprint("burst", n)})
		limit := rapid.Int64Range(0, 10).Draw(t, "limit")
		budget := rapid.SampledFrom([]float64{0, 0.05, 1}).Draw(t, "daily budget")
		lim := store.AppLimits{DailyRequests: &limit}
		if budget > 0 {
			lim.DailyBudget = &budget
		}
		if err := e.st.SetAppLimits(ctx, appID, lim); err != nil {
			t.Fatal(err)
		}
		prior := rapid.Int64Range(0, 12).Draw(t, "prior usage")
		for range prior {
			if err := e.st.RecordAppUsage(ctx, appID, 0, false); err != nil {
				t.Fatal(err)
			}
		}
		a, err := e.st.GetApp(ctx, appID)
		if err != nil {
			t.Fatal(err)
		}
		est := rapid.SampledFrom([]float64{0, 0.01, 0.02}).Draw(t, "cost each")
		room := max(0, limit-prior)
		if budget > 0 && est > 0 {
			room = min(room, int64(math.Floor(budget/est+1e-9)))
		}
		// held and rec are what this test knows is reserved and recorded:
		// a request is counted held after admit returns and moved to
		// recorded (or dropped) before it is released, so they never
		// count more than the server does.
		var mu sync.Mutex
		var held, rec int64
		burst := func(label string) {
			k := rapid.IntRange(1, 40).Draw(t, label)
			serve := rapid.SliceOfN(rapid.Bool(), k, k).Draw(t, label+" served")
			var wg sync.WaitGroup
			var over atomic.Value
			for i := range k {
				wg.Add(1)
				go func(served bool) {
					defer wg.Done()
					hit, release, err := e.api.admit(ctx, a, est)
					if err != nil || hit != nil {
						return
					}
					mu.Lock()
					held++
					if held+rec > room {
						over.Store(fmt.Sprintf("%d held and %d recorded with room for %d", held, rec, room))
					}
					mu.Unlock()
					recorded := served && e.st.RecordAppUsage(ctx, appID, est, false) == nil
					mu.Lock()
					held--
					if recorded {
						rec++
					}
					mu.Unlock()
					release()
					release() // a second release does nothing
				}(serve[i])
			}
			wg.Wait()
			if msg := over.Load(); msg != nil {
				t.Fatalf("limit %d, prior %d, budget %v at %v each: %s", limit, prior, budget, est, msg)
			}
		}
		burst("first")
		v, ok := e.api.admitted.Load(appID)
		if ok {
			ad := v.(*admission)
			ad.mu.Lock()
			reqs, cost, toks, grants, tags := ad.reqs, ad.cost, len(ad.tok), len(ad.grant), len(ad.tag)
			ad.mu.Unlock()
			if reqs != 0 || math.Abs(cost) > 1e-9 || toks+grants+tags != 0 {
				t.Fatalf("after every release: reqs %d cost %v, %d tokens %d grants %d tags held", reqs, cost, toks, grants, tags)
			}
		}
		// A second burst counts what the first recorded.
		burst("second")
	})
}

// A lease report that asks to rotate issues its next lease only within the
// app's request limit, however many reports run at once: the leases an
// app holds in a day, first ones and rotated ones, never pass the limit.
func TestPropReportRotateWithinLimit(t *testing.T) {
	e := newEnv(t)
	e.addKeys(map[string]any{"secret": "rot00001"}, map[string]any{"secret": "rot00002"}, map[string]any{"secret": "rot00003"})
	n := 0
	rapid.Check(t, propBudget(8, func(t *rapid.T) {
		defer endOpenLeases(e)
		n++
		appID, tok := e.app(map[string]any{"name": fmt.Sprint("rot", n), "mode": "lease"})
		limit := rapid.IntRange(1, 4).Draw(t, "limit")
		e.patchApp(appID, map[string]any{"limits": map[string]any{"daily_requests": limit}})
		auth := []string{"Authorization", "Bearer " + tok}
		var leases []leaseDTO
		for range rapid.IntRange(1, limit).Draw(t, "first leases") {
			var l leaseDTO
			e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi"}, 200, &l, auth...)
			leases = append(leases, l)
		}
		var wg sync.WaitGroup
		var next atomic.Int64
		for _, l := range leases {
			wg.Add(1)
			go func(id string) {
				defer wg.Done()
				var rep reportResp
				e.do(http.DefaultClient, "POST", "/api/v1/leases/"+id+"/report", map[string]any{"outcome": "error", "rotate": true}, 200, &rep, auth...)
				if rep.Next != nil {
					next.Add(1)
				}
			}(l.LeaseID)
		}
		wg.Wait()
		if total := len(leases) + int(next.Load()); total > limit {
			t.Fatalf("limit %d: %d leases and %d rotated ones", limit, len(leases), next.Load())
		}
		u, _ := e.st.GetAppUsage(context.Background(), appID, time.Now())
		if u.TodayRequests > int64(limit) {
			t.Fatalf("limit %d: %d requests recorded", limit, u.TodayRequests)
		}
	}))
}
