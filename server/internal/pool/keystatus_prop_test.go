package pool

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
	"pgregory.net/rapid"
)

// drawResult draws what a call or a lease report can say about a key:
// any outcome, a Retry-After from negative to years, a reset time missing,
// past or far out, and quota header readings including zero and below.
func drawResult(t *rapid.T) providers.Result {
	r := providers.Result{
		Outcome:    rapid.SampledFrom([]providers.Outcome{providers.OK, providers.Busy, providers.Banned, providers.RateLimited, providers.QuotaExhausted, providers.Invalid, providers.Error}).Draw(t, "outcome"),
		RetryAfter: time.Duration(rapid.SampledFrom([]int64{-5, 0, 1, 30, 3600, 86400, 86410, 30 * 86400, 1 << 32}).Draw(t, "retryAfterSec")) * time.Second,
		Message:    "m",
	}
	at := func(label string) *time.Time {
		if !rapid.Bool().Draw(t, label) {
			return nil
		}
		v := time.Now().Add(time.Duration(rapid.Int64Range(-48, 24*400).Draw(t, label+"Hours")) * time.Hour)
		return &v
	}
	r.ResetAt = at("reset")
	if rapid.Bool().Draw(t, "quota") {
		if rapid.Bool().Draw(t, "hasRemaining") {
			v := rapid.Int64Range(-3, 5).Draw(t, "remaining")
			r.Quota.Remaining = &v
		}
		if rapid.Bool().Draw(t, "hasLimit") {
			v := rapid.Int64Range(0, 10).Draw(t, "limit")
			r.Quota.Limit = &v
		}
		r.Quota.ResetAt = at("quotaReset")
	}
	return r
}

// TestPropKeyStatusStaysInDomain: whatever outcomes, health results, person
// edits (active or disabled, all the API allows), peer pauses and resumes
// and reactivation sweeps a key goes through, its stored status is one of
// active, disabled, exhausted, invalid and banned (cooling is never
// stored), and an exhausted key always has a reset time to come back at.
func TestPropKeyStatusStaysInDomain(t *testing.T) {
	p, st, sv, _ := leastUsedPool(t)
	ctx := context.Background()
	domain := map[string]bool{store.StatusActive: true, store.StatusDisabled: true, store.StatusExhausted: true, store.StatusInvalid: true, store.StatusBanned: true}
	rapid.Check(t, func(t *rapid.T) {
		k := newPropKey(t, p, sv, false)
		for i := range rapid.IntRange(1, 15).Draw(t, "steps") {
			cur, err := st.GetKey(ctx, k.ID)
			if err != nil {
				t.Fatal(err)
			}
			switch rapid.IntRange(0, 4).Draw(t, fmt.Sprint("op", i)) {
			case 0, 1:
				if err := p.Apply(ctx, sv, cur, drawResult(t)); err != nil {
					t.Fatal(err)
				}
			case 2:
				s := rapid.SampledFrom([]string{store.StatusActive, store.StatusDisabled}).Draw(t, "person")
				if err := st.UpdateKey(ctx, k.ID, store.KeyPatch{Status: &s}); err != nil {
					t.Fatal(err)
				}
			case 3:
				s := rapid.SampledFrom([]string{store.StatusActive, store.StatusDisabled}).Draw(t, "peer")
				if err := st.SetServiceKeysStatus(ctx, sv.ID, s, "share paused"); err != nil {
					t.Fatal(err)
				}
			case 4:
				if _, err := st.DB.ExecContext(ctx, `UPDATE keys SET quota_reset_at=? WHERE id=? AND quota_reset_at IS NOT NULL`, time.Now().Add(-time.Second).Unix(), k.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := st.ReactivateExhausted(ctx); err != nil {
					t.Fatal(err)
				}
			}
			var status string
			var reset *int64
			if err := st.DB.QueryRowContext(ctx, `SELECT status, quota_reset_at FROM keys WHERE id=?`, k.ID).Scan(&status, &reset); err != nil {
				t.Fatal(err)
			}
			if !domain[status] {
				t.Fatalf("step %d: stored status %q", i, status)
			}
			if status == store.StatusExhausted && reset == nil {
				t.Fatalf("step %d: exhausted without a reset time", i)
			}
		}
	})
}

// TestPropCooldownWithinADay: no single automatic outcome parks a key for
// more than a day, whatever Retry-After the upstream sent (seconds, an
// HTTP date, huge, negative or garbage) and whatever the service's
// cooldown: neither the effect nor what is stored.
func TestPropCooldownWithinADay(t *testing.T) {
	p, st, sv, _ := leastUsedPool(t)
	ctx := context.Background()
	spec := providers.Get("generic")
	rapid.Check(t, func(t *rapid.T) {
		k := newPropKey(t, p, sv, false)
		h := http.Header{}
		switch rapid.IntRange(0, 3).Draw(t, "retryAfter") {
		case 0:
			h.Set("Retry-After", fmt.Sprint(rapid.SampledFrom([]int64{-1, 0, 5, 86399, 86400, 86401, 1 << 31, 1 << 62}).Draw(t, "seconds")))
		case 1:
			d := time.Duration(rapid.Int64Range(-48, 24*3650).Draw(t, "dateHours")) * time.Hour
			h.Set("Retry-After", time.Now().Add(d).UTC().Format(http.TimeFormat))
		case 2:
			h.Set("Retry-After", rapid.SampledFrom([]string{"NaN", "1e400", "-0", " 30 ", "soon", "99999999999999999999"}).Draw(t, "garbage"))
		}
		status := rapid.SampledFrom([]int{429, 503, 402, 500}).Draw(t, "status")
		svc := *sv
		svc.CooldownSec = rapid.SampledFrom([]int{0, 1, 60, 86400, 1 << 30}).Draw(t, "cooldownSec")
		if _, err := st.DB.ExecContext(ctx, `UPDATE keys SET consecutive_fails=? WHERE id=?`, rapid.IntRange(0, 64).Draw(t, "fails"), k.ID); err != nil {
			t.Fatal(err)
		}
		cur, err := st.GetKey(ctx, k.ID)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		limit := now.Add(24*time.Hour + 2*time.Second)
		r := spec.Classify(status, h, []byte(strings.Repeat("x", 3)))
		if rapid.Bool().Draw(t, "reported") {
			// A lease report or other caller hands the wait over directly.
			r = drawResult(t)
			if rapid.Bool().Draw(t, "rateLimited") {
				r.Outcome = providers.RateLimited
			}
		}
		e := effect(&svc, cur, r, now)
		if e.CooldownUntil != nil && e.CooldownUntil.After(limit) {
			t.Fatalf("%d with Retry-After %q: cooldown until %v", status, h.Get("Retry-After"), e.CooldownUntil)
		}
		if err := p.Apply(ctx, &svc, cur, r); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetKey(ctx, k.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.CooldownUntil != nil && got.CooldownUntil.After(limit) {
			t.Fatalf("%d with Retry-After %q, cooldown %ds, stored cooldown until %v", status, h.Get("Retry-After"), svc.CooldownSec, got.CooldownUntil)
		}
	})
}
