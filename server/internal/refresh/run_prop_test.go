package refresh

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/agent"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// gateAI is fakeAI whose research calls wait for a token from gate and
// count how many run at once.
type gateAI struct {
	*fakeAI
	gate             chan struct{}
	inFlight, maxSim atomic.Int32
}

func (g *gateAI) enter() func() {
	n := g.inFlight.Add(1)
	for {
		m := g.maxSim.Load()
		if n <= m || g.maxSim.CompareAndSwap(m, n) {
			break
		}
	}
	return func() { g.inFlight.Add(-1) }
}

func (g *gateAI) ResearchOffers(ctx context.Context, req agent.OffersRequest) (*agent.OffersResult, error) {
	defer g.enter()()
	<-g.gate
	spec, _ := providers.DecodeSpec(req.Provider.Spec)
	return &agent.OffersResult{Verified: true, Offers: stamp(spec.Offers), CostUSD: 0.001}, nil
}

func (g *gateAI) ResearchPrices(ctx context.Context, req agent.PricesRequest) (*agent.PricesResult, error) {
	defer g.enter()()
	<-g.gate
	return &agent.PricesResult{Verified: true, Prices: g.prices, CostUSD: 0.001}, nil
}

func runningRuns(t *rapid.T, st *store.Store) int {
	var n int
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM refresh_runs WHERE status=?`, store.RefreshRunning).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// drain lets every waiting call through until r's runs end.
func drain(r *Refresher, g *gateAI) {
	done := make(chan struct{})
	go func() { r.Wait(); close(done) }()
	for {
		select {
		case <-done:
			return
		case g.gate <- struct{}{}:
		}
	}
}

// TestPropOneRefreshRunAtATime: through any interleaving of runs started
// by hand, single provider checks, ticks (which resume a run a restart cut
// off), calls finishing, restarts and all of these at once, at most one
// run is marked running and at most one provider check executes.
func TestPropOneRefreshRunAtATime(t *testing.T) {
	checks(t, 30)
	e := newTEnv(t)
	ctx := context.Background()
	e.save(func(s *Settings) {
		s.Scope, s.MaxProviders, s.StaleDays, s.ClaudePrices, s.MaxMonthUSD = ScopeAll, 2, 0, true, 1000
	})
	slugs := []string{"serpapi", "tavily", "exa", "brave-search"}
	rapid.Check(t, func(t *rapid.T) {
		g := &gateAI{fakeAI: e.ai, gate: make(chan struct{})}
		r := &Refresher{Store: e.st, Catalog: e.r.Catalog, AI: g, Now: e.r.Now}
		defer func() { drain(r, g) }()
		check := func(step string) {
			time.Sleep(2 * time.Millisecond) // let a run just started reach its first call
			if n := runningRuns(t, e.st); n > 1 {
				t.Fatalf("after %s: %d runs are running", step, n)
			}
			if m := g.maxSim.Load(); m > 1 {
				t.Fatalf("after %s: %d provider checks ran at once", step, m)
			}
		}
		for range rapid.IntRange(1, 12).Draw(t, "steps") {
			switch op := rapid.IntRange(0, 5).Draw(t, "op"); op {
			case 0:
				_, _ = r.Start(ctx, store.RefreshByHand, "root@x.io")
				check("start")
			case 1:
				_, _ = r.CheckOne(ctx, rapid.SampledFrom(slugs).Draw(t, "slug"), "root@x.io")
				check("check one")
			case 2:
				r.Tick(ctx)
				check("tick")
			case 3: // one call finishes
				select {
				case g.gate <- struct{}{}:
				case <-time.After(20 * time.Millisecond):
				}
				check("a call finished")
			case 4: // the server stops mid run and comes back
				drain(r, g)
				var id int64
				_ = e.st.DB.QueryRow(`SELECT COALESCE(MAX(id),0) FROM refresh_runs`).Scan(&id)
				if id > 0 && rapid.Bool().Draw(t, "cutOff") {
					if _, err := e.st.DB.Exec(`UPDATE refresh_runs SET status=?, finished_at=NULL WHERE id=?`, store.RefreshRunning, id); err != nil {
						t.Fatal(err)
					}
					_, _ = e.st.DB.Exec(`UPDATE refresh_items SET status='running' WHERE id=(SELECT MIN(id) FROM refresh_items WHERE run_id=?)`, id)
				}
				r = &Refresher{Store: e.st, Catalog: e.r.Catalog, AI: g, Now: e.r.Now}
				check("restart")
			case 5: // everything at once
				var wg sync.WaitGroup
				wg.Go(func() { _, _ = r.Start(ctx, store.RefreshByHand, "root@x.io") })
				wg.Go(func() { _, _ = r.CheckOne(ctx, "serpapi", "root@x.io") })
				wg.Go(func() { r.Tick(ctx) })
				wg.Wait()
				check("concurrent starts")
			}
		}
		drain(r, g)
		check("the end")
	})
}

// TestPropPlanBounds: whatever providers exist (built in, copied from
// another server, made by AI, disabled), whatever was checked when and
// whatever the settings say, a run plans at most MaxProviders providers
// plus at most one Claude prices item, never the peer placeholder, never
// an excluded provider, and a copied or disabled one only when included.
// CheckOne checks the one provider asked for whatever the scope says, and
// never the placeholder.
func TestPropPlanBounds(t *testing.T) {
	e := newTEnv(t)
	ctx := context.Background()
	all, err := e.st.ListProviders(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var slugs []string
	for _, p := range all {
		slugs = append(slugs, p.Slug)
	}
	slugs = append(slugs, providers.PeerSlug, "no-such-provider")
	e.service("serpapi", store.StatusActive)
	e.service("exa")
	rapid.Check(t, func(t *rapid.T) {
		// Some providers change source, status and when they were checked.
		for range rapid.IntRange(0, 6).Draw(t, "edits") {
			slug := rapid.SampledFrom(slugs).Draw(t, "edit")
			src := rapid.SampledFrom([]string{"builtin", "peer:acn_srv_x", "ai", "manual"}).Draw(t, "source")
			status := rapid.SampledFrom([]string{"active", "disabled"}).Draw(t, "status")
			if _, err := e.st.DB.Exec(`UPDATE providers SET source=?, status=? WHERE slug=?`, src, status, slug); err != nil {
				t.Fatal(err)
			}
			if rapid.Bool().Draw(t, "checked") {
				_ = e.st.MarkProviderChecked(ctx, slug, store.RefreshByHand, store.ItemUnchanged, 0, 0)
			}
		}
		s := Defaults()
		s.Scope = rapid.SampledFrom([]string{ScopeAll, ScopeWithKeys, ScopeWithServices}).Draw(t, "scope")
		s.MaxProviders = rapid.IntRange(1, 6).Draw(t, "max")
		s.StaleDays = rapid.SampledFrom([]int{0, 1, 25}).Draw(t, "stale")
		s.ClaudePrices = rapid.Bool().Draw(t, "prices")
		s.IncludePeer = rapid.Bool().Draw(t, "includePeer")
		s.Include = rapid.SliceOfNDistinct(rapid.SampledFrom(slugs), 0, 4, func(s string) string { return s }).Draw(t, "include")
		s.Exclude = rapid.SliceOfNDistinct(rapid.SampledFrom(slugs), 0, 4, func(s string) string { return s }).Draw(t, "exclude")
		e.ai.pricesAt = rapid.SampledFrom([]time.Time{{}, testNow.Add(-time.Hour), testNow.Add(-60 * 24 * time.Hour)}).Draw(t, "pricesAt")
		out, _, err := e.r.Plan(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		include, exclude := set(s.Include), set(s.Exclude)
		seen := map[string]bool{}
		n, prices := 0, 0
		for _, slug := range out {
			if seen[slug] {
				t.Fatalf("%s planned twice: %v", slug, out)
			}
			seen[slug] = true
			if slug == PricesTarget {
				prices++
				continue
			}
			n++
			if slug == providers.PeerSlug {
				t.Fatalf("planned the peer placeholder: %v", out)
			}
			if exclude[slug] {
				t.Fatalf("planned excluded %s", slug)
			}
			p, err := e.st.GetProvider(ctx, slug)
			if err != nil {
				t.Fatalf("planned %s, which does not exist", slug)
			}
			if len(p.Source) > 5 && p.Source[:5] == "peer:" && !s.IncludePeer && !include[slug] {
				t.Fatalf("planned %s, copied from another server and not included", slug)
			}
			if p.Status == "disabled" && !include[slug] {
				t.Fatalf("planned disabled %s, not included", slug)
			}
		}
		if n > s.MaxProviders || prices > 1 || (prices == 1 && !s.ClaudePrices) {
			t.Fatalf("planned %d providers (max %d) and %d price items (prices %v): %v", n, s.MaxProviders, prices, s.ClaudePrices, out)
		}

		// CheckOne ignores the scope but never takes the placeholder.
		slug := rapid.SampledFrom(slugs).Draw(t, "one")
		run, err := e.r.CheckOne(ctx, slug, "root@x.io")
		e.r.Wait()
		switch {
		case slug == providers.PeerSlug || slug == "no-such-provider":
			if err == nil {
				t.Fatalf("CheckOne(%s) started run %d", slug, run.ID)
			}
		case err != nil:
			t.Fatalf("CheckOne(%s): %v", slug, err)
		default:
			items, _ := e.st.RefreshItems(ctx, run.ID)
			if len(items) != 1 || items[0].Slug != slug {
				t.Fatalf("CheckOne(%s) planned %+v", slug, items)
			}
		}
	})
}
