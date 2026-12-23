package pool

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

var allOutcomes = []providers.Outcome{providers.OK, providers.RateLimited, providers.Busy, providers.QuotaExhausted,
	providers.Invalid, providers.Banned, providers.Error}

// propDuration draws a Retry-After as a caller might pass it: none,
// negative, small, around the caps, and up to the largest duration.
var propDuration = rapid.Map(rapid.OneOf(
	rapid.Just(int64(0)),
	rapid.Int64Range(math.MinInt64, 0),
	rapid.Int64Range(1, int64(48*time.Hour)),
	rapid.Int64Range(int64(48*time.Hour), math.MaxInt64),
	rapid.SampledFrom([]int64{int64(time.Second), int64(5 * time.Minute), int64(5*time.Minute + 1), int64(time.Hour), int64(24 * time.Hour),
		int64(24*time.Hour + 1), math.MaxInt64}),
), func(n int64) time.Duration { return time.Duration(n) })

// An automated cooldown never parks a key for more than a day, whatever
// Retry-After, failure count or service cooldown comes with the outcome:
// a busy key steps aside for at most five minutes, and a rate limit with
// no Retry-After backs off for at most an hour.
func TestPropApplyCooldownBounded(t *testing.T) {
	p, st, base, _ := leastUsedPool(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		k := newPropKey(t, p, base, false)
		fails := rapid.OneOf(rapid.IntRange(0, 12), rapid.IntRange(0, 1_000_000)).Draw(t, "fails")
		if _, err := st.DB.ExecContext(ctx, `UPDATE keys SET consecutive_fails=? WHERE id=?`, fails, k.ID); err != nil {
			t.Fatal(err)
		}
		sv := *base
		sv.CooldownSec = rapid.OneOf(rapid.IntRange(1, 120), rapid.IntRange(1, 86400)).Draw(t, "cooldownSec")
		r := providers.Result{Outcome: rapid.SampledFrom(allOutcomes).Draw(t, "outcome"), RetryAfter: propDuration.Draw(t, "retryAfter"), Message: "m"}
		cur := getKey(t, st, k.ID)
		start := time.Now()
		if err := p.Apply(ctx, &sv, cur, r); err != nil {
			t.Fatal(err)
		}
		got := getKey(t, st, k.ID)
		if got.CooldownUntil == nil {
			return
		}
		d := got.CooldownUntil.Sub(start)
		bound := maxRetryAfter
		switch {
		case r.Outcome == providers.Busy:
			bound = maxBusyCooldown
		case r.Outcome == providers.RateLimited && r.RetryAfter <= 0:
			bound = maxCooldown
		}
		if d > bound+time.Second {
			t.Fatalf("%s with Retry-After %v after %d failures set a cooldown %v ahead, over %v", r.Outcome, r.RetryAfter, fails, d, bound)
		}
	})
}

// A key a person disabled, or one the provider banned, stays that way
// whatever late results arrive: proxied answers, lease reports and health
// checks with any outcome leave its status alone, while the bookkeeping
// (failure count, last error) still updates.
func TestPropOperatorStatusSurvivesEffects(t *testing.T) {
	var mu sync.Mutex
	healthCode := 200
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		c := healthCode
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(c)
		_, _ = w.Write([]byte(`{"remaining":0}`))
	}))
	defer up.Close()
	const slug = "prop-operator"
	providers.Set(slug, &providers.Spec{BaseURL: up.URL, Auth: providers.Auth{Type: "header", Name: "X-Key"},
		Health: &providers.Health{Method: "GET", Path: "/me", Quota: &providers.QuotaPaths{Remaining: []string{"remaining"}}}})
	defer providers.Remove(slug)
	p, st, _, _ := leastUsedPool(t)
	ctx := context.Background()
	sv := checkedService(t, p, slug, up.URL, "header", "X-Key")
	rapid.Check(t, func(t *rapid.T) {
		k := newPropKey(t, p, sv, false)
		steps := rapid.IntRange(1, 12).Draw(t, "steps")
		for i := range steps {
			before := getKey(t, st, k.ID)
			op := rapid.SampledFrom([]string{"disable", "ban", "activate", "apply", "apply", "proxied", "check"}).Draw(t, fmt.Sprint("op", i))
			switch op {
			case "disable":
				disabled := store.StatusDisabled
				if err := st.UpdateKey(ctx, k.ID, store.KeyPatch{Status: &disabled}); err != nil {
					t.Fatal(err)
				}
				continue
			case "ban":
				if err := p.Apply(ctx, sv, before, providers.Result{Outcome: providers.Banned, Message: "suspended"}); err != nil {
					t.Fatal(err)
				}
				continue
			case "activate":
				active := store.StatusActive
				if err := st.UpdateKey(ctx, k.ID, store.KeyPatch{Status: &active}); err != nil {
					t.Fatal(err)
				}
				continue
			}
			o := rapid.SampledFrom(allOutcomes).Draw(t, fmt.Sprint("outcome", i))
			r := providers.Result{Outcome: o, Message: fmt.Sprint("late ", i), RetryAfter: time.Duration(rapid.IntRange(0, 120).Draw(t, fmt.Sprint("retry", i))) * time.Second}
			if rapid.Bool().Draw(t, fmt.Sprint("quota", i)) {
				rem := rapid.Int64Range(0, 3).Draw(t, fmt.Sprint("remaining", i))
				r.Quota.Remaining = &rem
			}
			switch op {
			case "apply":
				if err := p.Apply(ctx, sv, before, r); err != nil {
					t.Fatal(err)
				}
			case "proxied":
				if err := p.ApplyProxied(ctx, sv, before, rapid.Int64Range(1, 3).Draw(t, fmt.Sprint("app", i)), false, r); err != nil {
					t.Fatal(err)
				}
			case "check":
				code := rapid.SampledFrom([]int{200, 401}).Draw(t, fmt.Sprint("health", i))
				mu.Lock()
				healthCode = code
				mu.Unlock()
				_ = p.Check(ctx, sv, before)
			}
			after := getKey(t, st, k.ID)
			if (before.Status == store.StatusDisabled || before.Status == store.StatusBanned) && after.Status != before.Status {
				t.Fatalf("step %d: %s (%s) moved a %s key to %s", i, op, o, before.Status, after.Status)
			}
			if op == "apply" && o == providers.RateLimited && after.ConsecutiveFails != before.ConsecutiveFails+1 {
				t.Fatalf("step %d: a rate limit on a %s key left the failure count at %d (was %d)", i, before.Status, after.ConsecutiveFails, before.ConsecutiveFails)
			}
		}
	})
}

// witnessModel is the model of one outcome's suspicion on a key.
type witnessModel struct {
	at    time.Duration // model time the app last saw it
	share bool
}

// A lasting verdict (invalid, banned, exhausted) from proxied answers lands
// only when corroborated: another app saw the same verdict on the key
// within ten minutes (two share apps never count as two), or the
// provider's own health check agrees. One app, however often it asks,
// cannot retire a shared key, and a success clears what was suspected.
func TestPropLastingVerdictNeedsSecondApp(t *testing.T) {
	var mu sync.Mutex
	healthCode := 200
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		c := healthCode
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(c)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer up.Close()
	const slug = "prop-corroborate"
	providers.Set(slug, &providers.Spec{BaseURL: up.URL, Auth: providers.Auth{Type: "header", Name: "X-Key"},
		Health: &providers.Health{Method: "GET", Path: "/me"}})
	defer providers.Remove(slug)
	p, st, generic, _ := leastUsedPool(t)
	ctx := context.Background()
	checked := checkedService(t, p, slug, up.URL, "header", "X-Key")
	lastingStatus := map[providers.Outcome]string{providers.Invalid: store.StatusInvalid, providers.Banned: store.StatusBanned,
		providers.QuotaExhausted: store.StatusExhausted}
	rapid.Check(t, func(t *rapid.T) {
		withHealth := rapid.Bool().Draw(t, "withHealth")
		sv := generic
		if withHealth {
			sv = checked
		}
		code := rapid.SampledFrom([]int{200, 401}).Draw(t, "health")
		mu.Lock()
		healthCode = code
		mu.Unlock()
		k := newPropKey(t, p, sv, false)
		// Model time: shifting every stored witness and check time back is
		// time passing.
		var now time.Duration
		advance := func(d time.Duration) {
			p.suspects.mu.Lock()
			defer p.suspects.mu.Unlock()
			for _, byO := range p.suspects.byKey {
				for _, sp := range byO {
					for id, w := range sp.apps {
						w.at = w.at.Add(-d)
						sp.apps[id] = w
					}
				}
			}
			for id, at := range p.suspects.checked {
				p.suspects.checked[id] = at.Add(-d)
			}
			now += d
		}
		model := map[providers.Outcome]map[int64]witnessModel{}
		lastCheck := time.Duration(-1)
		steps := rapid.IntRange(1, 14).Draw(t, "steps")
		for i := range steps {
			if rapid.IntRange(0, 3).Draw(t, fmt.Sprint("wait", i)) == 0 {
				// Multiples of 7s: no sum of them lands within a second of the
				// window or the check spacing, where real time would decide.
				advance(7 * time.Second * time.Duration(rapid.SampledFrom([]int{1, 6, 9, 79, 86, 515}).Draw(t, fmt.Sprint("by", i))))
			}
			app := rapid.Int64Range(1, 4).Draw(t, fmt.Sprint("app", i))
			share := app >= 3 // apps 3 and 4 are share apps
			o := rapid.SampledFrom(allOutcomes).Draw(t, fmt.Sprint("outcome", i))
			want := ""
			if o == providers.OK {
				model = map[providers.Outcome]map[int64]witnessModel{}
			} else if lasting(o) {
				m := model[o]
				if m == nil {
					m = map[int64]witnessModel{}
					model[o] = m
				}
				other := false
				for id, w := range m {
					if now-w.at > suspectWindow {
						delete(m, id)
						continue
					}
					if id != app && (!share || !w.share) {
						other = true
					}
				}
				m[app] = witnessModel{at: now, share: share}
				switch {
				case other:
					want = lastingStatus[o]
				case withHealth && (lastCheck < 0 || now-lastCheck >= checkSpacing):
					lastCheck = now
					if code == 401 {
						// The check itself finds the key invalid; the verdict then lands.
						want = lastingStatus[o]
					}
				}
			}
			cur := getKey(t, st, k.ID)
			if err := p.ApplyProxied(ctx, sv, cur, app, share, providers.Result{Outcome: o, Message: "echo"}); err != nil {
				t.Fatal(err)
			}
			got := getKey(t, st, k.ID)
			if want != "" {
				if got.Status != want {
					t.Fatalf("step %d: a corroborated %s left the key %s", i, o, got.Status)
				}
				return
			}
			if got.Status != store.StatusActive {
				t.Fatalf("step %d: app %d's uncorroborated %s took the key to %s", i, app, o, got.Status)
			}
		}
	})
}

// An exhausted key always has a reset time, so the reactivation sweep can
// bring it back; and the sweep brings back every exhausted key whose reset
// passed, with its count started again from its limit. Whatever mix of
// outcomes, quota readings, health checks, resets and sweeps runs.
func TestPropExhaustedAlwaysHasReset(t *testing.T) {
	var mu sync.Mutex
	healthBody := `{}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		b := healthBody
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(b))
	}))
	defer up.Close()
	const slug = "prop-reset"
	providers.Set(slug, &providers.Spec{BaseURL: up.URL, Auth: providers.Auth{Type: "header", Name: "X-Key"},
		Health: &providers.Health{Method: "GET", Path: "/me", Quota: &providers.QuotaPaths{Limit: []string{"limit"}, Remaining: []string{"remaining"},
			ResetAt: "reset", ResetFormat: "unix"}}})
	defer providers.Remove(slug)
	p, st, _, _ := leastUsedPool(t)
	ctx := context.Background()
	sv := checkedService(t, p, slug, up.URL, "header", "X-Key")
	optInt := func(t *rapid.T, label string) *int64 {
		if rapid.Bool().Draw(t, label+"?") {
			return nil
		}
		v := rapid.Int64Range(-2, 5).Draw(t, label)
		return &v
	}
	optTime := func(t *rapid.T, label string) *time.Time {
		if rapid.Bool().Draw(t, label+"?") {
			return nil
		}
		v := time.Now().Add(time.Duration(rapid.Int64Range(-7200, 7200).Draw(t, label)) * time.Second)
		return &v
	}
	rapid.Check(t, func(t *rapid.T) {
		k := newPropKey(t, p, sv, false)
		steps := rapid.IntRange(1, 12).Draw(t, "steps")
		for i := range steps {
			label := func(s string) string { return fmt.Sprint(s, i) }
			op := rapid.SampledFrom([]string{"apply", "apply", "proxied", "check", "reset", "sweep", "time"}).Draw(t, label("op"))
			cur := getKey(t, st, k.ID)
			switch op {
			case "apply", "proxied":
				r := providers.Result{Outcome: rapid.SampledFrom(allOutcomes).Draw(t, label("outcome")), Message: "m",
					ResetAt: optTime(t, label("resetAt"))}
				r.Quota = providers.QuotaReading{Limit: optInt(t, label("limit")), Remaining: optInt(t, label("remaining")), ResetAt: optTime(t, label("qreset"))}
				var err error
				if op == "apply" {
					err = p.Apply(ctx, sv, cur, r)
				} else {
					err = p.ApplyProxied(ctx, sv, cur, rapid.Int64Range(1, 3).Draw(t, label("app")), false, r)
				}
				if err != nil {
					t.Fatal(err)
				}
			case "check":
				body := map[string]any{}
				if v := optInt(t, label("hlimit")); v != nil {
					body["limit"] = *v
				}
				if v := optInt(t, label("hremaining")); v != nil {
					body["remaining"] = *v
				}
				if v := optTime(t, label("hreset")); v != nil {
					body["reset"] = v.Unix()
				}
				b := fmt.Sprintf(`{"limit":%v,"remaining":%v,"reset":%v}`, jsonOrNull(body["limit"]), jsonOrNull(body["remaining"]), jsonOrNull(body["reset"]))
				mu.Lock()
				healthBody = b
				mu.Unlock()
				_ = p.Check(ctx, sv, cur)
			case "reset":
				// What the admin reset does.
				active := store.StatusActive
				if err := st.UpdateKey(ctx, k.ID, store.KeyPatch{Status: &active}); err != nil {
					t.Fatal(err)
				}
				var nilq *int64
				e := store.KeyEffect{LastError: new(string)}
				if cur.QuotaRemaining != nil && *cur.QuotaRemaining <= 0 {
					e.QuotaRemaining = &nilq
				}
				if err := st.ApplyEffect(ctx, k.ID, e); err != nil {
					t.Fatal(err)
				}
			case "time":
				if _, err := st.DB.ExecContext(ctx, `UPDATE keys SET quota_reset_at=quota_reset_at-? WHERE id=?`,
					rapid.Int64Range(1, 2*86400).Draw(t, label("by")), k.ID); err != nil {
					t.Fatal(err)
				}
			case "sweep":
				due := cur.Status == store.StatusExhausted && cur.QuotaResetAt != nil && !cur.QuotaResetAt.After(time.Now())
				if _, err := st.ReactivateExhausted(ctx); err != nil {
					t.Fatal(err)
				}
				if due {
					got := getKey(t, st, k.ID)
					var want *int64
					if cur.QuotaLimit != nil && *cur.QuotaLimit > 0 {
						want = cur.QuotaLimit
					}
					if got.Status != store.StatusActive || got.QuotaResetAt != nil || fmt.Sprint(deref(got.QuotaRemaining)) != fmt.Sprint(deref(want)) {
						t.Fatalf("step %d: a due exhausted key came back as %s, reset %v, remaining %v (limit %v)", i, got.Status, got.QuotaResetAt,
							deref(got.QuotaRemaining), deref(cur.QuotaLimit))
					}
				}
			}
			var n int
			if err := st.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM keys WHERE status='exhausted' AND quota_reset_at IS NULL`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 0 {
				t.Fatalf("step %d (%s): %d exhausted keys have no reset time", i, op, n)
			}
			got := getKey(t, st, k.ID)
			if got.Status == store.StatusActive && got.QuotaRemaining != nil && *got.QuotaRemaining <= 0 {
				t.Fatalf("step %d (%s): an active key has %d left, so it is never picked nor reactivated", i, op, *got.QuotaRemaining)
			}
		}
	})
}

func jsonOrNull(v any) string {
	if v == nil {
		return "null"
	}
	return fmt.Sprint(v)
}

func deref(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

// A failure of a key's own egress proxy only steps that key aside, briefly:
// a cooldown of at most egressCooldown that never shortens a longer one,
// with its status and failure count untouched.
func TestPropEgressFailureOnlyCoolsKey(t *testing.T) {
	p, st, _, _ := leastUsedPool(t)
	ctx := context.Background()
	sv := newPropService(t, p, "round_robin", false)
	rapid.Check(t, func(t *rapid.T) {
		k := newPropKey(t, p, sv, false)
		var prior any
		if rapid.Bool().Draw(t, "cooling") {
			prior = time.Now().Add(time.Duration(rapid.Int64Range(-3600, 3600).Draw(t, "prior")) * time.Second).Unix()
		}
		status := rapid.SampledFrom([]string{store.StatusActive, store.StatusDisabled, store.StatusInvalid}).Draw(t, "status")
		fails := rapid.IntRange(0, 9).Draw(t, "fails")
		if _, err := st.DB.ExecContext(ctx, `UPDATE keys SET cooldown_until=?, status=?, consecutive_fails=? WHERE id=?`, prior, status, fails, k.ID); err != nil {
			t.Fatal(err)
		}
		before := getKey(t, st, k.ID)
		start := time.Now()
		for range rapid.IntRange(1, 4).Draw(t, "failures") {
			if err := p.EgressFailed(ctx, before, "dial tcp: connection refused"); err != nil {
				t.Fatal(err)
			}
		}
		got := getKey(t, st, k.ID)
		if got.Status != before.Status || got.ConsecutiveFails != before.ConsecutiveFails {
			t.Fatalf("an egress failure changed the key: status %s -> %s, fails %d -> %d", before.Status, got.Status, before.ConsecutiveFails, got.ConsecutiveFails)
		}
		if got.CooldownUntil == nil {
			t.Fatal("an egress failure did not step the key aside")
		}
		if before.CooldownUntil != nil && got.CooldownUntil.Before(*before.CooldownUntil) {
			t.Fatalf("an egress failure shortened a cooldown from %v to %v", before.CooldownUntil, got.CooldownUntil)
		}
		if limit := start.Add(egressCooldown + time.Second); got.CooldownUntil.After(limit) && (before.CooldownUntil == nil || !got.CooldownUntil.Equal(*before.CooldownUntil)) {
			t.Fatalf("an egress failure parked the key until %v, past %v", got.CooldownUntil, limit)
		}
	})
}
