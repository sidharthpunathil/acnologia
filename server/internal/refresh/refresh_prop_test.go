package refresh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/agent"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// compactJSON is raw with insignificant space removed.
func compactJSON(raw []byte) string {
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		return string(raw)
	}
	return b.String()
}

// rest is a spec's top level fields other than offers, compacted.
func rest(t *rapid.T, raw json.RawMessage) map[string]string {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for k, v := range m {
		if k != "offers" {
			out[k] = compactJSON(v)
		}
	}
	return out
}

func meta(p *store.Provider) string {
	return fmt.Sprint(p.Name, "|", p.Category, "|", p.Description, "|", p.Website, "|", p.DocsURL, "|", p.Color, "|", p.Status)
}

// TestPropRefreshPublishesOverWhatItRead: a version the refresh publishes
// has the version current at save time as its parent: only the offers
// differ, edits saved during the check are never reverted, and top level
// spec fields the Spec type does not know stay byte for byte.
func TestPropRefreshPublishesOverWhatItRead(t *testing.T) {
	e := newTEnv(t)
	ctx := context.Background()
	const slug = "serpapi"
	orig, err := e.st.GetProvider(ctx, slug)
	if err != nil {
		t.Fatal(err)
	}
	rapid.Check(t, func(t *rapid.T) {
		// A spec with extra top level fields, saved as a person would.
		var m map[string]json.RawMessage
		_ = json.Unmarshal(orig.Spec, &m)
		for k, v := range rapid.MapOfN(rapid.StringMatching(`zz_[a-z]{1,6}`),
			rapid.SampledFrom([]string{`"keep me"`, `42`, `{"a":[1,2,{"b":null}]}`, `true`, `[]`}), 0, 3).Draw(t, "extra") {
			m[k] = json.RawMessage(v)
		}
		p, _ := e.st.GetProvider(ctx, slug)
		p.Spec, _ = json.Marshal(m)
		p.Description, p.Status = orig.Description, "active"
		p, err := e.st.SaveProvider(ctx, p, "root@x.io", "reset")
		if err != nil {
			t.Fatal(err)
		}
		start := p.Version
		// Edits a superadmin saves while the model reads the pages.
		edits := rapid.SliceOfN(rapid.IntRange(0, 2), 0, 2).Draw(t, "edits")
		wantDesc, wantStatus := p.Description, p.Status
		e.ai.answer = func(cur *store.Provider, spec *providers.Spec) (*agent.OffersResult, error) {
			for i, k := range edits {
				q, _ := e.st.GetProvider(ctx, slug)
				switch k {
				case 0:
					q.Description = fmt.Sprintf("edited %d", i)
					wantDesc = q.Description
				case 1:
					q.Status = "disabled"
					wantStatus = q.Status
				case 2:
					s, _ := providers.DecodeSpec(q.Spec)
					s.Offers[0].Notes = fmt.Sprintf("by hand %d", i)
					q.Spec, _ = withOffers(q.Spec, s.Offers)
				}
				if _, err := e.st.SaveProvider(ctx, q, "root@x.io", "edit"); err != nil {
					return nil, err
				}
			}
			return changedPrice(cur, spec, "https://serpapi.com/pricing")
		}
		if _, err := e.r.CheckOne(ctx, slug, "root@x.io"); err != nil {
			t.Fatal(err)
		}
		e.r.Wait()

		vs, _ := e.st.ProviderVersions(ctx, slug)
		for _, v := range vs {
			if v.Version <= start || v.Source != "refresh" {
				continue
			}
			cur, err1 := e.st.ProviderVersionSnapshot(ctx, slug, v.Version)
			parent, err2 := e.st.ProviderVersionSnapshot(ctx, slug, v.Version-1)
			if err1 != nil || err2 != nil {
				t.Fatal(err1, err2)
			}
			if meta(cur) != meta(parent) {
				t.Fatalf("v%d changed the metadata of v%d: %s -> %s", v.Version, v.Version-1, meta(parent), meta(cur))
			}
			a, b := rest(t, parent.Spec), rest(t, cur.Spec)
			if len(a) != len(b) {
				t.Fatalf("v%d spec fields %d, parent %d", v.Version, len(b), len(a))
			}
			for k, x := range a {
				if b[k] != x {
					t.Fatalf("v%d changed spec field %s", v.Version, k)
				}
			}
		}
		now, _ := e.st.GetProvider(ctx, slug)
		if now.Description != wantDesc || now.Status != wantStatus {
			t.Fatalf("an edit was reverted: %q %s, want %q %s", now.Description, now.Status, wantDesc, wantStatus)
		}
	})
}

// TestPropPriceReviewAppliesOnce: a price review applies at most once, only
// from pending, and never over a price changed after it was filed; a slug
// never has two pending reviews.
func TestPropPriceReviewAppliesOnce(t *testing.T) {
	e := newTEnv(t)
	ctx := context.Background()
	models := []string{"claude-haiku-5-5", "claude-opus-5-5"}
	type review struct {
		status        string
		base, propose agent.ModelPrice
	}
	rapid.Check(t, func(t *rapid.T) {
		if _, err := e.st.DB.Exec(`DELETE FROM refresh_reviews`); err != nil {
			t.Fatal(err)
		}
		e.ai.prices = []agent.ModelPrice{
			{Model: models[0], Input: 0.1, Output: 0.5, CacheWrite: 0.125, CacheRead: 0.01},
			{Model: models[1], Input: 4, Output: 20, CacheWrite: 5, CacheRead: 0.2},
		}
		reviews := map[int64]*review{}
		var ids []int64
		// file proposes a new input price for one model against the
		// current prices, as a run does.
		file := func(i int, input float64) {
			cur := append([]agent.ModelPrice{}, e.ai.prices...)
			next := cur[i]
			next.Input = input
			d, changed := DiffPrices(cur, []agent.ModelPrice{next})
			if d.Empty() {
				return
			}
			offers, _ := json.Marshal(changed)
			diff, _ := json.Marshal(d)
			id, err := e.st.CreateRefreshReview(ctx, &store.RefreshReview{Slug: PricesTarget, RunID: 1, Offers: offers, Diff: diff})
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range reviews {
				if r.status == store.ReviewPending {
					r.status = store.ReviewSuperseded
				}
			}
			reviews[id] = &review{store.ReviewPending, cur[i], changed[0]}
			ids = append(ids, id)
		}
		price := rapid.SampledFrom([]float64{0.05, 0.2, 0.3, 1, 3, 7})
		for range rapid.IntRange(1, 15).Draw(t, "steps") {
			switch rapid.IntRange(0, 3).Draw(t, "op") {
			case 0:
				file(rapid.IntRange(0, 1).Draw(t, "model"), price.Draw(t, "price"))
			case 1: // a manual edit in Settings
				i := rapid.IntRange(0, 1).Draw(t, "model")
				e.ai.prices[i].Input = price.Draw(t, "price")
			case 2, 3:
				if len(ids) == 0 {
					continue
				}
				id := rapid.SampledFrom(ids).Draw(t, "review")
				rv := reviews[id]
				was := rv.status
				i := 0
				if rv.base.Model == models[1] {
					i = 1
				}
				before := e.ai.prices[i]
				if rapid.Bool().Draw(t, "raceNewRun") {
					// A run files a newer proposal while this one applies.
					m, in := rapid.IntRange(0, 1).Draw(t, "racingModel"), price.Draw(t, "racingPrice")
					e.ai.beforeApply = func() {
						e.ai.beforeApply = nil
						e.ai.mu.Unlock()
						defer e.ai.mu.Lock()
						file(m, in)
					}
				}
				_, _, err := e.r.ApplyReview(ctx, id, "root@x.io")
				e.ai.beforeApply = nil
				got, _ := e.st.GetRefreshReview(ctx, id)
				switch {
				case was != store.ReviewPending:
					if !errors.Is(err, ErrNotReview) {
						t.Fatalf("apply of a %s review: %v", was, err)
					}
				case before != rv.base:
					if !errors.Is(err, ErrStale) || e.ai.prices[i] != before {
						t.Fatalf("stale apply: %v, prices %+v", err, e.ai.prices[i])
					}
				default:
					if err != nil || got.Status != store.ReviewApplied || e.ai.prices[i] != rv.propose {
						t.Fatalf("apply: %v, status %s, prices %+v want %+v", err, got.Status, e.ai.prices[i], rv.propose)
					}
					rv.status = store.ReviewApplied
				}
				if err != nil && was == store.ReviewPending && rv.status == store.ReviewPending {
					// Back to pending, unless a newer one came in meanwhile.
					for _, other := range reviews {
						if other != rv && other.status == store.ReviewPending {
							rv.status = store.ReviewSuperseded
						}
					}
				}
			}
			pending := 0
			for id, rv := range reviews {
				got, _ := e.st.GetRefreshReview(ctx, id)
				if got.Status != rv.status {
					t.Fatalf("review %d is %s, want %s", id, got.Status, rv.status)
				}
				if got.Status == store.ReviewPending {
					pending++
				}
			}
			if pending > 1 {
				t.Fatalf("%d pending reviews", pending)
			}
		}
	})
}

// ledgerAI records each check's spend in the ledger under the run's ref,
// as the real model calls do.
type ledgerAI struct {
	*fakeAI
	st   *store.Store
	cost func() float64
}

func (l *ledgerAI) ResearchOffers(ctx context.Context, req agent.OffersRequest) (*agent.OffersResult, error) {
	c := l.cost()
	if err := l.st.RecordAICall(ctx, store.AICall{Feature: agent.FeatureRefresh, Model: "claude-haiku-5-5", CostUSD: c, TS: testNow, Ref: req.Ref}); err != nil {
		return nil, err
	}
	spec, _ := providers.DecodeSpec(req.Provider.Spec)
	return &agent.OffersResult{Verified: true, Offers: stamp(spec.Offers), CostUSD: c}, nil
}

// TestPropRefreshRunCapSurvivesRestart: what one run spends, counted in
// the ledger, stays within its cap plus one check, however often a restart
// cuts an item off and the run resumes.
func TestPropRefreshRunCapSurvivesRestart(t *testing.T) {
	e := newTEnv(t)
	ctx := context.Background()
	slugs := []string{"serpapi", "tavily", "exa", "brave-search", "jina", "firecrawl", "linkup"}
	const maxCheck = 0.5
	rapid.Check(t, func(t *rapid.T) {
		// A run an earlier failed example left behind would be resumed first.
		if _, err := e.st.DB.Exec(`DELETE FROM ai_usage; UPDATE refresh_runs SET status='done' WHERE status='running'`); err != nil {
			t.Fatal(err)
		}
		capUSD := rapid.Float64Range(0.1, 2).Draw(t, "cap")
		e.save(func(s *Settings) { s.MaxRunUSD = capUSD; s.MaxMonthUSD = 1000; s.StaleDays = 0 })
		n := rapid.IntRange(1, len(slugs)).Draw(t, "providers")
		run, err := e.st.CreateRefreshRun(ctx, store.RefreshByHand, "x", "m", slugs[:n], nil, testNow)
		if err != nil {
			t.Fatal(err)
		}
		ref := agent.RefreshRef(run.ID)
		its, _ := e.st.RefreshItems(ctx, run.ID)
		// A restart cut item k off after it spent, before its cost was
		// stored: earlier items finished, later ones never started.
		k := rapid.IntRange(0, n-1).Draw(t, "crashAt")
		spent := 0.0
		for i := 0; i <= k; i++ {
			c := rapid.Float64Range(0, capUSD).Draw(t, "spentBefore")
			if spent >= capUSD {
				break
			}
			spent += c
			_ = e.st.RecordAICall(ctx, store.AICall{Feature: agent.FeatureRefresh, CostUSD: c, TS: testNow, Ref: ref})
			if i < k {
				_ = e.st.FinishRefreshItem(ctx, its[i].ID, store.ItemResult{Status: store.ItemUnchanged, CostUSD: c})
			} else {
				_ = e.st.StartRefreshItem(ctx, its[i].ID)
			}
		}
		costs := rapid.SliceOfN(rapid.Float64Range(0, maxCheck), n, n).Draw(t, "checks")
		var mu sync.Mutex
		ai := &ledgerAI{fakeAI: e.ai, st: e.st, cost: func() float64 {
			mu.Lock()
			defer mu.Unlock()
			if len(costs) == 0 {
				return 0
			}
			c := costs[0]
			costs = costs[1:]
			return c
		}}
		r := &Refresher{Store: e.st, Catalog: e.r.Catalog, AI: ai, Now: e.r.Now}
		r.Tick(ctx)
		r.Wait()
		total, err := e.st.AISpendByRef(ctx, agent.FeatureRefresh, ref, testNow)
		if err != nil {
			t.Fatal(err)
		}
		if limit := max(spent, capUSD) + maxCheck; total > limit+1e-9 {
			t.Fatalf("run spent $%.3f, over its $%.2f cap plus one check (before the restart $%.3f)", total, capUSD, spent)
		}
		if got, _ := e.st.GetRefreshRun(ctx, run.ID); got.Status == store.RefreshRunning {
			t.Fatal("the run did not finish")
		}
	})
}

// TestPropPruneKeepsLastRunOfEachTrigger: pruning old runs never removes
// the newest run of a trigger, which the schedule counts from.
func TestPropPruneKeepsLastRunOfEachTrigger(t *testing.T) {
	e := newTEnv(t)
	ctx := context.Background()
	triggers := []string{store.RefreshBySchedule, store.RefreshByHand, store.RefreshOne}
	rapid.Check(t, func(t *rapid.T) {
		if _, err := e.st.DB.Exec(`DELETE FROM refresh_runs`); err != nil {
			t.Fatal(err)
		}
		last := map[string]int64{}
		for range rapid.IntRange(1, 30).Draw(t, "runs") {
			tr := rapid.SampledFrom(triggers).Draw(t, "trigger")
			run, err := e.st.CreateRefreshRun(ctx, tr, "x", "m", []string{"serpapi"}, nil, testNow)
			if err != nil {
				t.Fatal(err)
			}
			_ = e.st.FinishRefreshRun(ctx, run.ID, store.RefreshDone, "")
			last[tr] = run.ID
			if rapid.Bool().Draw(t, "prune") {
				if err := e.st.PruneRefreshRuns(ctx, rapid.IntRange(1, 5).Draw(t, "keep")); err != nil {
					t.Fatal(err)
				}
			}
		}
		for tr, id := range last {
			got, err := e.st.LastRefreshRun(ctx, tr)
			if err != nil || got.ID != id {
				t.Fatalf("last %s run: %v %v, want %d", tr, got, err, id)
			}
		}
	})
}
