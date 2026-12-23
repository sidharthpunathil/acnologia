package api

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// TestPropAdmittedEstimatesFitTheBudget: for any daily budget B, any spend
// already recorded and any burst of concurrent requests with estimates
// (zero, tiny, exactly the room left, a bit over), what was spent plus
// what the admitted requests may cost never exceeds B, so the request that
// would cross the budget is refused rather than let through.
func TestPropAdmittedEstimatesFitTheBudget(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	n := 0
	rapid.Check(t, func(rt *rapid.T) {
		n++
		appID, _ := e.app(map[string]any{"name": fmt.Sprint("budget", n)})
		budget := rapid.SampledFrom([]float64{0.3, 1, 2.5}).Draw(rt, "budget")
		if err := e.st.SetAppLimits(ctx, appID, store.AppLimits{DailyBudget: &budget}); err != nil {
			rt.Fatal(err)
		}
		spent := rapid.SampledFrom([]float64{0, 0.1, 0.2, budget - 0.1, budget}).Draw(rt, "spent")
		if spent > 0 {
			if err := e.st.RecordAppUsage(ctx, appID, spent, false); err != nil {
				rt.Fatal(err)
			}
		}
		a, err := e.st.GetApp(ctx, appID)
		if err != nil {
			rt.Fatal(err)
		}
		ests := rapid.SliceOfN(rapid.SampledFrom([]float64{0, 1e-6, 0.1, 0.2, 0.25, budget - spent, budget - spent + 0.01}), 1, 16).Draw(rt, "estimates")
		var mu sync.Mutex
		var admitted float64
		var releases []func()
		var wg sync.WaitGroup
		start := make(chan struct{})
		for _, est := range ests {
			wg.Go(func() {
				<-start
				hit, release, err := e.api.admit(ctx, a, max(est, 0))
				if err != nil || hit != nil {
					return
				}
				mu.Lock()
				admitted += max(est, 0)
				releases = append(releases, release)
				mu.Unlock()
			})
		}
		close(start)
		wg.Wait()
		if spent+admitted > budget+1e-9 {
			rt.Fatalf("budget %v, spent %v: admitted %v more over estimates %v", budget, spent, admitted, ests)
		}
		for _, r := range releases {
			r()
		}
	})
}
