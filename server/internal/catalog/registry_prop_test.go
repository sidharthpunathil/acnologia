package catalog

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

var outcomes = []providers.Outcome{providers.OK, providers.RateLimited, providers.Busy, providers.QuotaExhausted,
	providers.Invalid, providers.Banned, providers.Error}

func knownOutcome(o providers.Outcome) bool {
	_, ok := providers.ParseOutcome(string(o))
	return ok
}

// TestPropRegistrySpecsValidated: whatever spec sits in the database, after
// LoadAll the registry holds only specs that pass Validate (or the standard
// rules), every outcome it classifies is in the closed set and no cost is
// negative.
func TestPropRegistrySpecsValidated(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	c := &Catalog{Store: st}
	ctx := context.Background()
	if err := c.Boot(ctx); err != nil {
		t.Fatal(err)
	}
	const slug = "serpapi"
	orig, _ := st.GetProvider(ctx, slug)
	rapid.Check(t, func(t *rapid.T) {
		spec, err := providers.DecodeSpec(orig.Spec)
		if err != nil {
			t.Fatal(err)
		}
		outcome := rapid.SampledFrom(append([]providers.Outcome{"meltdown", ""}, outcomes...))
		for i := range spec.Rules {
			if rapid.Bool().Draw(t, "touch") {
				spec.Rules[i].Outcome = outcome.Draw(t, "outcome")
			}
		}
		spec.Rules = append(spec.Rules, providers.Rule{Name: "any 4xx", Match: providers.Match{Status: []int{418}}, Outcome: outcome.Draw(t, "outcome")})
		for i := range spec.Offers {
			if spec.Offers[i].Price != nil && rapid.Bool().Draw(t, "price") {
				p := *spec.Offers[i].Price
				p.Amount = rapid.Float64Range(-10, 10).Draw(t, "amount")
				spec.Offers[i].Price = &p
			}
		}
		spec.Quota.CostPerRequest = rapid.Float64Range(-1, 1).Draw(t, "costPerRequest")
		p := *orig
		p.Spec, _ = json.Marshal(spec)
		// Stored directly, as a bad migration, a restore or a hand edit would.
		if _, err := st.SaveProvider(ctx, &p, "x", "direct"); err != nil {
			t.Fatal(err)
		}
		if err := c.LoadAll(ctx); err != nil {
			t.Fatal(err)
		}
		got := providers.Get(slug)
		if _, ok := providers.Lookup(slug); ok {
			if errs := got.Validate(); len(errs) > 0 {
				t.Fatalf("installed an invalid spec: %v", errs)
			}
		}
		for _, status := range []int{200, 401, 402, 418, 429, 500, 503} {
			if r := got.Classify(status, http.Header{}, []byte(`{"error":"x"}`)); !knownOutcome(r.Outcome) {
				t.Fatalf("status %d classified as %q", status, r.Outcome)
			}
		}
		for _, o := range got.Offers {
			path := "/search"
			if o.Match != nil && o.Match.Path != "" {
				path = o.Match.Path
			}
			for _, m := range []string{"GET", "POST"} {
				if cost := got.CostFor(m, path); cost < 0 {
					t.Fatalf("cost %g", cost)
				}
			}
		}
	})
}

// TestPropUnvalidatedSpecClamped: a spec that never went through Validate
// still classifies only into the closed set of outcomes and never costs
// less than 0.
func TestPropUnvalidatedSpecClamped(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := &providers.Spec{
			Rules: []providers.Rule{{Name: "r", Match: providers.Match{Status: []int{rapid.IntRange(400, 599).Draw(t, "status")}},
				Outcome: providers.Outcome(rapid.StringMatching(`[a-z_]{0,12}`).Draw(t, "outcome"))}},
			Offers: []providers.Offer{{Name: "o", Price: &providers.Price{Amount: rapid.Float64Range(-5, 5).Draw(t, "amount"), Unit: "request"}}},
		}
		s.Quota.CostPerRequest = rapid.Float64Range(-5, 5).Draw(t, "perRequest")
		for _, status := range []int{400, 404, 429, 500, 503, 599} {
			if r := s.Classify(status, nil, nil); !knownOutcome(r.Outcome) {
				t.Fatalf("status %d classified as %q", status, r.Outcome)
			}
		}
		if c := s.CostFor("GET", "/x"); c < 0 {
			t.Fatalf("cost %g", c)
		}
	})
}
