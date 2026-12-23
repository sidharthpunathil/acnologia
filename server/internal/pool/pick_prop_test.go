package pool

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

var propSvcSeq atomic.Int64

// newPropService adds a fresh generic service to the pool's store.
func newPropService(t interface{ Fatal(...any) }, p *Pool, strategy string, trusted bool) *store.Service {
	n := propSvcSeq.Add(1)
	ctx := context.Background()
	sv, err := p.Store.CreateService(ctx, &store.Service{Slug: fmt.Sprint("prop-svc-", n), Name: fmt.Sprint("P", n), Provider: "generic",
		BaseURL: "https://x.example", AuthType: "header", AuthName: "Authorization", Strategy: strategy, CooldownSec: 1, MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	if trusted {
		if err := p.Store.SetServiceTrusted(ctx, sv.ID); err != nil {
			t.Fatal(err)
		}
		sv.TargetTrusted = true
	}
	return sv
}

// Round robin hands a burst out evenly: m*N picks in a row over N free keys,
// all inside the stored last use's one second resolution, give every key m
// picks, and each run of N picks reaches every key once.
func TestPropRoundRobinSpreadsBurst(t *testing.T) {
	p, st, _, _ := leastUsedPool(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		sv := newPropService(t, p, "round_robin", false)
		n := rapid.OneOf(rapid.IntRange(2, 3), rapid.IntRange(2, 8)).Draw(t, "keys")
		m := rapid.IntRange(1, 5).Draw(t, "rounds")
		var ids []int64
		for range n {
			ids = append(ids, newPropKey(t, p, sv, false).ID)
		}
		// Keys whose stored last use ties, as a burst inside one second leaves them.
		if rapid.Bool().Draw(t, "sameSecond") {
			if _, err := st.DB.ExecContext(ctx, `UPDATE keys SET last_used_at=? WHERE service_id=?`, time.Now().Unix(), sv.ID); err != nil {
				t.Fatal(err)
			}
		}
		count := map[int64]int{}
		var round map[int64]bool
		for i := range m * n {
			if i%n == 0 {
				round = map[int64]bool{}
			}
			pk, err := p.Pick(ctx, sv, 0, false, nil)
			if err != nil {
				t.Fatalf("pick %d: %v", i, err)
			}
			id := pk.Key.ID
			pk.Release()
			if round[id] {
				t.Fatalf("pick %d: key %d handed out twice in one round of %d (%v)", i, id, n, round)
			}
			round[id] = true
			count[id]++
		}
		for _, id := range ids {
			if count[id] != m {
				t.Fatalf("%d picks over %d keys: %v, want %d each", m*n, n, count, m)
			}
		}
	})
}

// Pick times only move forward: for any clock readings, repeated or
// stepping back, each pick time is above the last and not below its
// reading; and concurrent callers never share one.
func TestPropNextPickNeverTies(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var p Pool
		base := rapid.Int64Range(0, 1<<40).Draw(t, "base")
		reads := rapid.SliceOfN(rapid.Int64Range(-3, 3), 1, 40).Draw(t, "reads")
		last := int64(-1 << 62)
		for i, d := range reads {
			now := base + d
			got := p.nextPick(now)
			if got <= last || got < now {
				t.Fatalf("read %d: clock %d gave %d after %d", i, now, got, last)
			}
			last = got
		}

		g := rapid.IntRange(2, 64).Draw(t, "goroutines")
		per := rapid.IntRange(1, 20).Draw(t, "calls")
		now := p.lastPick.Load() - rapid.Int64Range(0, 5).Draw(t, "behind")
		var mu sync.Mutex
		seen := map[int64]bool{}
		var wg sync.WaitGroup
		for range g {
			wg.Go(func() {
				got := make([]int64, 0, per)
				for range per {
					got = append(got, p.nextPick(now))
				}
				mu.Lock()
				defer mu.Unlock()
				for _, v := range got {
					if seen[v] {
						t.Errorf("pick time %d handed out twice", v)
					}
					seen[v] = true
				}
			})
		}
		wg.Wait()
	})
}

// propKeySpec is a key population entry for the eligibility property.
type propKeySpec struct {
	status     string
	cooling    bool
	quota      int64 // -1 for none
	hidden     bool
	restricted bool
	apps       []int64
	backup     bool
	trashed    bool
}

// A pick hands out only a key the app may use now: its service's, active,
// not cooling, with quota, a hidden one only with a grant on a trusted
// target, a restricted one only to its apps, never a trashed or excluded
// one, and only the requested key when one is named. A primary key wins
// over a backup one. When such a key exists the pick succeeds, and MayUse
// agrees with the same rules for every key.
func TestPropPickReturnsEligibleKey(t *testing.T) {
	p, st, _, _ := leastUsedPool(t)
	ctx := context.Background()
	var apps []int64
	for i := range 3 {
		a, err := st.CreateApp(ctx, &store.App{Name: fmt.Sprint("app", i), Mode: "both"}, fmt.Sprint("hash-eligible-", i))
		if err != nil {
			t.Fatal(err)
		}
		apps = append(apps, a.ID)
	}
	strategies := []string{"round_robin", "fill_first", "least_used", "most_quota", "random"}
	rapid.Check(t, func(t *rapid.T) {
		p.slots = newSlots()
		trusted := rapid.Bool().Draw(t, "trusted")
		sv := newPropService(t, p, rapid.SampledFrom(strategies).Draw(t, "strategy"), trusted)
		other := newPropService(t, p, "round_robin", trusted)
		otherKey := newPropKey(t, p, other, false)
		n := rapid.IntRange(1, 5).Draw(t, "keys")
		specs := map[int64]propKeySpec{}
		var ids []int64
		for i := range n {
			ks := propKeySpec{
				status:     rapid.SampledFrom([]string{store.StatusActive, store.StatusActive, store.StatusDisabled, store.StatusExhausted, store.StatusInvalid, store.StatusBanned}).Draw(t, fmt.Sprint("status", i)),
				cooling:    rapid.IntRange(0, 3).Draw(t, fmt.Sprint("cooling", i)) == 0,
				quota:      rapid.SampledFrom([]int64{-1, -1, 0, 1, 50}).Draw(t, fmt.Sprint("quota", i)),
				hidden:     rapid.Bool().Draw(t, fmt.Sprint("hidden", i)),
				restricted: rapid.IntRange(0, 2).Draw(t, fmt.Sprint("restricted", i)) == 0,
				backup:     rapid.IntRange(0, 3).Draw(t, fmt.Sprint("backup", i)) == 0,
				trashed:    rapid.IntRange(0, 5).Draw(t, fmt.Sprint("trashed", i)) == 0,
			}
			if ks.restricted {
				for _, a := range apps {
					if rapid.Bool().Draw(t, fmt.Sprint("allow", i, "-", a)) {
						ks.apps = append(ks.apps, a)
					}
				}
			}
			k := newPropKey(t, p, sv, ks.hidden)
			var cool, quota any
			if ks.cooling {
				cool = time.Now().Add(time.Hour).Unix()
			}
			if ks.quota >= 0 {
				quota = ks.quota
			}
			tier := "primary"
			if ks.backup {
				tier = "backup"
			}
			// A spent count with no reset would be settled to exhausted by
			// any effect; here it is just what the pick reads.
			if _, err := st.DB.ExecContext(ctx, `UPDATE keys SET status=?, cooldown_until=?, quota_remaining=?, restricted=?, tier=? WHERE id=?`,
				ks.status, cool, quota, ks.restricted, tier, k.ID); err != nil {
				t.Fatal(err)
			}
			for _, a := range ks.apps {
				if _, err := st.DB.ExecContext(ctx, `INSERT INTO key_apps(key_id, app_id) VALUES(?,?)`, k.ID, a); err != nil {
					t.Fatal(err)
				}
			}
			if ks.trashed {
				if _, err := st.TrashKeyByID(ctx, k.ID, nil); err != nil {
					t.Fatal(err)
				}
			}
			specs[k.ID] = ks
			ids = append(ids, k.ID)
		}
		app := rapid.SampledFrom(append([]int64{0}, apps...)).Draw(t, "app")
		allowHidden := rapid.Bool().Draw(t, "allowHidden")
		exclude := map[int64]bool{}
		for _, id := range ids {
			if rapid.IntRange(0, 4).Draw(t, fmt.Sprint("exclude", id)) == 0 {
				exclude[id] = true
			}
		}
		var req Request
		if rapid.IntRange(0, 3).Draw(t, "pinKey") == 0 {
			req.Key = rapid.SampledFrom(append(ids, otherKey.ID)).Draw(t, "reqKey")
		}

		allows := func(ks propKeySpec) bool {
			if !ks.restricted {
				return true
			}
			for _, a := range ks.apps {
				if a == app {
					return true
				}
			}
			return false
		}
		// usable is what MayUse checks: the key's service, apps and hidden grant.
		usable := func(ks propKeySpec) bool {
			return allows(ks) && (!ks.hidden || allowHidden && trusted)
		}
		eligible := func(id int64) bool {
			ks := specs[id]
			return usable(ks) && !ks.trashed && ks.status == store.StatusActive && !ks.cooling && ks.quota != 0 &&
				!exclude[id] && (req.Key == 0 || req.Key == id)
		}
		anyPrimary, anyEligible := false, false
		for _, id := range ids {
			if eligible(id) {
				anyEligible = true
				anyPrimary = anyPrimary || !specs[id].backup
			}
		}

		pk, err := p.pick(ctx, sv, app, allowHidden, exclude, false, req)
		if err != nil {
			var nk *NoKeyError
			if !errors.As(err, &nk) {
				t.Fatalf("pick: %v", err)
			}
			if anyEligible {
				t.Fatalf("no key handed out (%v), though an eligible one exists: %+v", err, specs)
			}
		} else {
			defer pk.Release()
			id := pk.Key.ID
			if _, ours := specs[id]; !ours || !eligible(id) {
				t.Fatalf("pick handed out key %d (%+v), which is not eligible", id, specs[id])
			}
			if anyPrimary && specs[id].backup {
				t.Fatalf("a backup key was handed out while a primary one was eligible")
			}
		}

		for _, id := range ids {
			if specs[id].trashed {
				continue
			}
			k, err := st.GetKey(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := p.MayUse(ctx, sv, app, allowHidden, k), usable(specs[id]); got != want {
				t.Fatalf("MayUse(key %d %+v) = %v, want %v", id, specs[id], got, want)
			}
		}
		if p.MayUse(ctx, sv, app, true, otherKey) {
			t.Fatal("MayUse allowed another service's key")
		}
	})
}

// A pick that finds no key reports a retry time only from a key that comes
// back by itself: one whose cooldown ends and that is usable then. A
// disabled, banned or exhausted key with a cooldown is not coming back, so
// PickFor gives up at once instead of waiting for it, and it does too when
// the returning key's cooldown outlasts the queue timeout.
func TestPropPickWaitsOnlyForReturningCooldown(t *testing.T) {
	p, st, _, _ := leastUsedPool(t)
	ctx := context.Background()
	slow := 0
	rapid.Check(t, func(t *rapid.T) {
		p.slots = newSlots()
		sv := newPropService(t, p, "round_robin", false)
		n := rapid.IntRange(1, 3).Draw(t, "keys")
		now := time.Now()
		var earliest time.Time
		for i := range n {
			k := newPropKey(t, p, sv, false)
			// "spent" is an active key with no quota left: it does not come
			// back when its cooldown ends either.
			status := rapid.SampledFrom([]string{store.StatusActive, "spent", store.StatusDisabled, store.StatusBanned, store.StatusExhausted}).Draw(t, fmt.Sprint("status", i))
			secs := rapid.IntRange(1, 3600).Draw(t, fmt.Sprint("cooldown", i))
			until := now.Add(time.Duration(secs) * time.Second).Truncate(time.Second)
			var reset, quota any
			if status == store.StatusExhausted || status == "spent" {
				// Its reset is after the cooldown: still out when the cooldown ends.
				reset = until.Add(time.Hour).Unix()
				quota = 0
			}
			stored := status
			if status == "spent" {
				stored = store.StatusActive
			}
			if _, err := st.DB.ExecContext(ctx, `UPDATE keys SET status=?, cooldown_until=?, quota_reset_at=?, quota_remaining=? WHERE id=?`,
				stored, until.Unix(), reset, quota, k.ID); err != nil {
				t.Fatal(err)
			}
			if status == store.StatusActive && (earliest.IsZero() || until.Before(earliest)) {
				earliest = until
			}
		}
		_, err := p.pick(ctx, sv, 0, false, nil, false, Request{})
		var nk *NoKeyError
		if !errors.As(err, &nk) {
			t.Fatalf("pick with every key out: %v", err)
		}
		if earliest.IsZero() {
			if nk.RetryAfter != 0 {
				t.Fatalf("retry after %v, though no key comes back by itself", nk.RetryAfter)
			}
		} else if d := time.Until(earliest); nk.RetryAfter > d+time.Second || nk.RetryAfter < d-2*time.Second {
			t.Fatalf("retry after %v, want about %v", nk.RetryAfter, d)
		}
		// A queue timeout shorter than any return, or no return at all: the
		// pick fails at once.
		wait := time.Duration(rapid.IntRange(1, 900).Draw(t, "waitMs")) * time.Millisecond
		if earliest.IsZero() || time.Until(earliest) > wait+time.Second {
			start := time.Now()
			if _, err := p.PickFor(ctx, sv, 0, false, nil, wait, false, Request{}); err == nil {
				t.Fatal("PickFor got a key though none comes back within the wait")
			}
			if took := time.Since(start); took > wait/2+200*time.Millisecond && took > 300*time.Millisecond {
				t.Fatalf("PickFor waited %v for keys that do not come back in time", took)
			}
		}
		// A few slow runs: a usable key coming back within the queue timeout
		// is waited for, not refused, and not handed out before it is back.
		if slow < 2 && rapid.IntRange(0, 20).Draw(t, "slow") == 0 {
			slow++
			k := newPropKey(t, p, sv, false)
			until := time.Now().Add(time.Second)
			if _, err := st.DB.ExecContext(ctx, `UPDATE keys SET cooldown_until=? WHERE id=?`, until.Unix(), k.ID); err != nil {
				t.Fatal(err)
			}
			back := time.Unix(until.Unix(), 0)
			pk, err := p.PickFor(ctx, sv, 0, false, nil, 3*time.Second, false, Request{})
			if err != nil {
				t.Fatalf("PickFor refused a key that returns within the wait: %v", err)
			}
			pk.Release()
			if time.Now().Before(back) {
				t.Fatalf("PickFor handed out a key before its cooldown ended")
			}
		}
	})
}
