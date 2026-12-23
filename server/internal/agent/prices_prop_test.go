package agent

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"pgregory.net/rapid"
)

var propModels = []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5", "claude-fable-5-1"}

func cancelledCtx() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// TestPropPriceOverridesSurvive: saved overrides survive any sequence of
// failed reads, restarts and price checks; only SetPrice, ApplyPrices and
// ResetPrice change them, and a read that fails is never cached.
func TestPropPriceOverridesSurvive(t *testing.T) {
	a := newTestAgent(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		if _, err := a.Store.DB.Exec(`DELETE FROM meta WHERE k=?`, metaPrices); err != nil {
			t.Fatal(err)
		}
		a.prices.s = nil
		want := map[string]float64{}
		model := rapid.SampledFrom(propModels)
		price := rapid.Float64Range(0.01, 100)
		for range rapid.IntRange(1, 25).Draw(t, "steps") {
			switch rapid.IntRange(0, 6).Draw(t, "op") {
			case 0:
				m, p := model.Draw(t, "model"), price.Draw(t, "price")
				if _, err := a.SetPrice(ctx, m, PriceOverride{Input: p, Output: p * 5}, "t"); err != nil {
					t.Fatal(err)
				}
				want[m] = p
			case 1:
				m := model.Draw(t, "model")
				if _, err := a.ResetPrice(ctx, m); err != nil {
					t.Fatal(err)
				}
				delete(want, m)
			case 2:
				m, p := model.Draw(t, "model"), price.Draw(t, "price")
				if err := a.ApplyPrices(ctx, nil, []ModelPrice{{Model: m, Input: p, Output: p * 5}}, "refresh"); err != nil {
					t.Fatal(err)
				}
				want[m] = p
			case 3:
				if err := a.MarkPricesChecked(ctx, ""); err != nil {
					t.Fatal(err)
				}
			case 4: // a read that fails, as on a cancelled request
				a.Prices(cancelledCtx())
				_ = a.MarkPricesChecked(cancelledCtx(), "")
			case 5: // restart
				a.prices.s = nil
			case 6:
				a.PricesCheckedAt(ctx)
			}
		}
		got := a.Prices(ctx).Models
		if len(got) != len(want) {
			t.Fatalf("overrides %v, want %v", got, want)
		}
		for m, p := range want {
			if got[m].Input != p {
				t.Fatalf("%s input %g, want %g", m, got[m].Input, p)
			}
		}
	})
}

// TestPropPriceWritersSerialize: writers running at once each keep their
// change, as in some serial order (run with -race).
func TestPropPriceWritersSerialize(t *testing.T) {
	t.Parallel()
	a := newTestAgent(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		if _, err := a.Store.DB.Exec(`DELETE FROM meta WHERE k=?`, metaPrices); err != nil {
			t.Fatal(err)
		}
		a.prices.s = nil
		ops := rapid.SliceOfN(rapid.IntRange(0, 2), len(propModels), len(propModels)).Draw(t, "ops")
		var wg sync.WaitGroup
		errs := make(chan error, len(ops)+1)
		for i, op := range ops {
			wg.Add(1)
			go func() {
				defer wg.Done()
				m, p := propModels[i], float64(i+1)
				var err error
				switch op {
				case 0:
					_, err = a.SetPrice(ctx, m, PriceOverride{Input: p, Output: p}, "t")
				case 1:
					err = a.ApplyPrices(ctx, nil, []ModelPrice{{Model: m, Input: p, Output: p}}, "r")
				case 2:
					if _, err = a.SetPrice(ctx, m, PriceOverride{Input: p + 50, Output: p}, "t"); err == nil {
						_, err = a.SetPrice(ctx, m, PriceOverride{Input: p, Output: p}, "t")
					}
				}
				errs <- err
			}()
		}
		wg.Add(1)
		go func() { defer wg.Done(); errs <- a.MarkPricesChecked(ctx, "") }()
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		a.prices.s = nil
		got := a.Prices(ctx)
		for i, m := range propModels {
			if got.Models[m].Input != float64(i+1) {
				t.Fatalf("%s lost its update: %v", m, fmt.Sprint(got.Models))
			}
		}
		if got.CheckedAt == "" {
			t.Fatal("the price check was lost")
		}
	})
}
