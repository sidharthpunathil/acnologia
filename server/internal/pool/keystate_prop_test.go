package pool

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
	"pgregory.net/rapid"
)

var propKeySeq atomic.Int64

func newPropKey(t *rapid.T, p *Pool, sv *store.Service, hidden bool) *store.Key {
	n := propKeySeq.Add(1)
	enc, err := p.Box.Encrypt(fmt.Sprint("PROPSECRET-", n))
	if err != nil {
		t.Fatal(err)
	}
	k, err := p.Store.CreateKey(context.Background(), store.NewKey{ServiceID: sv.ID, Label: fmt.Sprint("prop", n), SecretEnc: enc,
		SecretFP: fmt.Sprint("propfp", n), Hint: "x", Tier: "primary", Weight: 1, Priority: 100, Hidden: hidden})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// Rate limits that arrive together on one key all count, though every
// request read the key at the same pick: the backoff climbs under load.
func TestPropConcurrentRateLimitsAllCount(t *testing.T) {
	t.Parallel()
	p, st, sv, _ := leastUsedPool(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		k := newPropKey(t, p, sv, false)
		start := rapid.IntRange(0, 4).Draw(t, "start")
		if _, err := st.DB.ExecContext(ctx, `UPDATE keys SET consecutive_fails=? WHERE id=?`, start, k.ID); err != nil {
			t.Fatal(err)
		}
		snap, err := st.GetKey(ctx, k.ID)
		if err != nil {
			t.Fatal(err)
		}
		n := rapid.IntRange(1, 20).Draw(t, "n")
		var wg sync.WaitGroup
		for range n {
			wg.Go(func() {
				c := *snap
				if err := p.Apply(ctx, sv, &c, providers.Result{Outcome: providers.RateLimited, Message: "429"}); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		got, err := st.GetKey(ctx, k.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.ConsecutiveFails != start+n {
			t.Fatalf("%d rate limits from %d fails left %d", n, start, got.ConsecutiveFails)
		}
		// The cooldown is the backoff for the final count, not the first.
		want := time.Duration(sv.CooldownSec) * time.Second << min(start+n-1, 10)
		want = min(want, maxCooldown)
		if got.CooldownUntil == nil || time.Until(*got.CooldownUntil) < want-2*time.Second {
			t.Fatalf("cooldown %v, want about %s from now", got.CooldownUntil, want)
		}
	})
}

// A proxied answer whose quota header says nothing is left only exhausts
// the key when a second app agrees (two share apps do not count as two),
// as other lasting verdicts do. A success with quota left clears what was
// suspected.
func TestPropProxiedZeroQuotaNeedsCorroboration(t *testing.T) {
	t.Parallel()
	p, st, sv, _ := leastUsedPool(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		k := newPropKey(t, p, sv, false)
		witnesses := map[int64]bool{} // app -> share, since the last clear
		exhausted := false
		steps := rapid.IntRange(1, 12).Draw(t, "steps")
		for i := range steps {
			app := rapid.Int64Range(1, 4).Draw(t, fmt.Sprint("app", i))
			share := app >= 3 // apps 3 and 4 are share apps
			outcome := rapid.SampledFrom([]providers.Outcome{providers.OK, providers.OK, providers.RateLimited, providers.Busy}).Draw(t, fmt.Sprint("outcome", i))
			r := providers.Result{Outcome: outcome, Message: "m"}
			rem := rapid.Int64Range(-1, 3).Draw(t, fmt.Sprint("rem", i))
			if rem >= 0 {
				r.Quota.Remaining = &rem
			}
			spent := rem == 0
			if spent {
				for id, s := range witnesses {
					if id != app && (!share || !s) {
						exhausted = true
					}
				}
				witnesses[app] = share
			} else if outcome == providers.OK {
				witnesses = map[int64]bool{}
			}
			cur, err := st.GetKey(ctx, k.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.ApplyProxied(ctx, sv, cur, app, share, r); err != nil {
				t.Fatal(err)
			}
			got, err := st.GetKey(ctx, k.ID)
			if err != nil {
				t.Fatal(err)
			}
			if (got.Status == store.StatusExhausted) != exhausted {
				t.Fatalf("step %d: status %s, corroborated %v", i, got.Status, exhausted)
			}
			if !exhausted && got.QuotaRemaining != nil && *got.QuotaRemaining <= 0 {
				t.Fatalf("step %d: an unconfirmed reading of %d left was stored", i, *got.QuotaRemaining)
			}
		}
	})
}

// A health check never sends a hidden key once its service's trust was
// revoked, even when the caller holds a snapshot of the service taken
// while it was still trusted.
func TestPropHiddenKeyNotSentAfterUntrust(t *testing.T) {
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer up.Close()
	const slug = "prop-untrust"
	providers.Set(slug, &providers.Spec{BaseURL: up.URL, Auth: providers.Auth{Type: "header", Name: "X-Key"},
		Health: &providers.Health{Method: "GET", Path: "/check"}})
	defer providers.Remove(slug)

	p, st, _, _ := leastUsedPool(t)
	ctx := context.Background()
	sv, err := st.CreateService(ctx, &store.Service{Slug: "untrust", Name: "U", Provider: slug, BaseURL: up.URL, AuthType: "header",
		AuthName: "X-Key", Strategy: "round_robin", CooldownSec: 1, MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	rapid.Check(t, func(t *rapid.T) {
		if err := st.SetServiceTrusted(ctx, sv.ID); err != nil {
			t.Fatal(err)
		}
		trusted := true
		snap, err := st.GetService(ctx, sv.ID)
		if err != nil {
			t.Fatal(err)
		}
		k := newPropKey(t, p, sv, true)
		steps := rapid.IntRange(1, 8).Draw(t, "steps")
		for i := range steps {
			switch rapid.SampledFrom([]string{"snapshot", "untrust", "trust", "check", "check"}).Draw(t, fmt.Sprint("op", i)) {
			case "snapshot":
				if snap, err = st.GetService(ctx, sv.ID); err != nil {
					t.Fatal(err)
				}
			case "untrust":
				if _, err := st.UntrustProviderServices(ctx, slug); err != nil {
					t.Fatal(err)
				}
				trusted = false
			case "trust":
				if err := st.SetServiceTrusted(ctx, sv.ID); err != nil {
					t.Fatal(err)
				}
				trusted = true
			case "check":
				before := hits.Load()
				err := p.Check(ctx, snap, k)
				sent := hits.Load() > before
				if !trusted && sent {
					t.Fatalf("step %d: hidden key sent to an untrusted service from a stale snapshot", i)
				}
				if trusted && snap.TargetTrusted && !sent {
					t.Fatalf("step %d: trusted service not checked: %v", i, err)
				}
			}
		}
	})
}
