package pool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// sharedSetup is an owner service with keys and a borrower that uses them
// through its key source: one site, one auth placement.
type sharedSetup struct {
	st              *store.Store
	box             *crypto.Box
	owner, borrower *store.Service
	ids             []int64
}

func newSharedSetup(t *testing.T, nKeys int, ownerProv, borrowerProv string) *sharedSetup {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, _ := crypto.New(bytes.Repeat([]byte{7}, 32))
	ctx := context.Background()
	mk := func(slug, prov, base string) *store.Service {
		sv, err := st.CreateService(ctx, &store.Service{Slug: slug, Name: slug, Provider: prov, BaseURL: base, AuthType: "header",
			AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 1, MaxAttempts: 1})
		if err != nil {
			t.Fatal(err)
		}
		return sv
	}
	owner := mk("owner", ownerProv, "https://a.share.example")
	borrower := mk("borrower", borrowerProv, "https://b.share.example")
	if err := st.SetKeySource(ctx, borrower.ID, &owner.ID); err != nil {
		t.Fatal(err)
	}
	borrower.KeySourceID = &owner.ID
	var ids []int64
	for i := range nKeys {
		enc, _ := box.Encrypt(fmt.Sprint("shared-secret-", i))
		k, err := st.CreateKey(ctx, store.NewKey{ServiceID: owner.ID, Label: fmt.Sprint("k", i), SecretEnc: enc, SecretFP: fmt.Sprint("sfp", i), Hint: "x", Tier: "primary", Weight: 1, Priority: 100})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, k.ID)
	}
	return &sharedSetup{st: st, box: box, owner: owner, borrower: borrower, ids: ids}
}

// minCap is the stricter of two caps, 0 being none.
func minCap(a, b int) int {
	switch {
	case a == 0:
		return b
	case b == 0:
		return a
	}
	return min(a, b)
}

// A key a linked service borrows never holds more requests than the
// strictest of its own override, its owner's cap and the borrower's cap
// allow, through picks from both services at once; and an exclusive hold
// always means the key has exactly one slot taken.
func TestPropSharedKeyConcurrencyCap(t *testing.T) {
	t.Parallel()
	s := newSharedSetup(t, 2, "generic", "generic")
	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		ownerCap := rapid.IntRange(0, 2).Draw(rt, "ownerCap")
		borrowCap := rapid.IntRange(0, 2).Draw(rt, "borrowCap")
		keyCap := map[int64]int{}
		for _, id := range s.ids {
			c := rapid.IntRange(-1, 2).Draw(rt, fmt.Sprint("keyCap", id))
			keyCap[id] = c
			var v any
			if c >= 0 {
				v = c
			}
			if _, err := s.st.DB.ExecContext(ctx, `UPDATE keys SET max_concurrency=? WHERE id=?`, v, id); err != nil {
				rt.Fatal(err)
			}
		}
		if _, err := s.st.DB.ExecContext(ctx, `UPDATE services SET max_concurrency=? WHERE id=?`, ownerCap, s.owner.ID); err != nil {
			rt.Fatal(err)
		}
		owner, borrower := *s.owner, *s.borrower
		owner.MaxConcurrency, borrower.MaxConcurrency = ownerCap, borrowCap
		// limit is what a pick through the service may fill the key to.
		limit := func(id int64, viaBorrower bool) int {
			if c := keyCap[id]; c >= 0 {
				return c
			}
			if viaBorrower {
				return minCap(ownerCap, borrowCap)
			}
			return ownerCap
		}
		p := New(s.st, s.box)
		check := func(rt *rapid.T) {
			fl := p.InFlight()
			p.slots.mu.Lock()
			defer p.slots.mu.Unlock()
			for _, id := range s.ids {
				if lim := limit(id, false); lim > 0 && fl[id] > lim {
					rt.Fatalf("key %d holds %d requests, owner limit %d", id, fl[id], lim)
				}
				if _, ok := p.slots.excl[id]; ok && fl[id] != 1 {
					rt.Fatalf("key %d is held exclusively with %d slots taken", id, fl[id])
				}
			}
		}
		var held []*Picked
		steps := rapid.IntRange(1, 16).Draw(rt, "steps")
		for i := range steps {
			if len(held) > 0 && rapid.IntRange(0, 2).Draw(rt, fmt.Sprint("op", i)) == 0 {
				j := rapid.IntRange(0, len(held)-1).Draw(rt, fmt.Sprint("rel", i))
				held[j].Release()
				held = append(held[:j], held[j+1:]...)
				check(rt)
				continue
			}
			viaB := rapid.Bool().Draw(rt, fmt.Sprint("viaB", i))
			excl := rapid.IntRange(0, 4).Draw(rt, fmt.Sprint("excl", i)) == 0
			sv := &owner
			if viaB {
				sv = &borrower
			}
			pk, err := p.PickWaitOpts(ctx, sv, int64(i%3+1), false, nil, 0, excl)
			if err != nil {
				var nk *NoKeyError
				if !errors.As(err, &nk) {
					rt.Fatal(err)
				}
				check(rt)
				continue
			}
			held = append(held, pk)
			if lim := limit(pk.Key.ID, viaB); lim > 0 && p.InFlight()[pk.Key.ID] > lim {
				rt.Fatalf("pick via borrower=%v filled key %d to %d, limit %d", viaB, pk.Key.ID, p.InFlight()[pk.Key.ID], lim)
			}
			check(rt)
		}
		for _, pk := range held {
			pk.Release()
		}

		// Picks through both services at once, each under its own lock.
		var wg sync.WaitGroup
		var bad atomic.Value
		for g := range 6 {
			sv := &owner
			if g%2 == 1 {
				sv = &borrower
			}
			wg.Go(func() {
				pk, err := p.PickWaitOpts(ctx, sv, int64(g+1), false, nil, 0, g%3 == 0)
				if err != nil {
					return
				}
				defer pk.Release()
				if lim := limit(pk.Key.ID, false); lim > 0 && p.InFlight()[pk.Key.ID] > lim {
					bad.Store(fmt.Sprintf("key %d over its owner limit %d under concurrent picks", pk.Key.ID, lim))
				}
				if p.ExclusiveHeld(pk.Key.ID) && p.InFlight()[pk.Key.ID] != 1 {
					bad.Store(fmt.Sprintf("key %d held exclusively alongside other requests", pk.Key.ID))
				}
				time.Sleep(time.Millisecond)
			})
		}
		wg.Wait()
		if v := bad.Load(); v != nil {
			rt.Fatal(v)
		}
	})
}

// A key a linked service borrows is paced by the offers of the provider it
// belongs to, whichever service picks it, and an offer both services apply
// counts each request once.
func TestPropBorrowedKeyPacedByOwner(t *testing.T) {
	providers.Set("pace-owner", &providers.Spec{Auth: providers.Auth{Type: "header", Name: "Authorization"},
		Offers: []providers.Offer{{Name: "Free", Limits: []providers.Limit{{Count: 3, Per: "minute"}}}}})
	providers.Set("pace-other", &providers.Spec{Auth: providers.Auth{Type: "header", Name: "Authorization"},
		Offers: []providers.Offer{{Name: "Free", Limits: []providers.Limit{{Count: 5, Per: "minute"}}}}})
	for _, borrowerProv := range []string{"generic", "pace-owner", "pace-other"} {
		t.Run(borrowerProv, func(t *testing.T) {
			s := newSharedSetup(t, 1, "pace-owner", borrowerProv)
			ctx := context.Background()
			rapid.Check(t, func(rt *rapid.T) {
				p := New(s.st, s.box)
				n := rapid.IntRange(1, 8).Draw(rt, "picks")
				got := 0
				for i := range n {
					sv := s.owner
					if rapid.Bool().Draw(rt, fmt.Sprint("viaB", i)) {
						sv = s.borrower
					}
					pk, err := p.Pick(ctx, sv, 1, false, nil)
					if err != nil {
						var nk *NoKeyError
						if !errors.As(err, &nk) {
							rt.Fatal(err)
						}
						continue
					}
					pk.Release()
					got++
				}
				// The owner's offer allows 3 a minute on the key, and the
				// other provider's same named offer (5) is looser.
				if want := min(n, 3); got != want {
					rt.Fatalf("%d of %d picks went through within a minute, want %d", got, n, want)
				}
			})
		})
	}
}

// An exclusive mark always points at a live lease on the same key, or at a
// pick its lease has not taken over yet, whatever runs between a pick, its
// lease, sweeps, renewals and reports. A mark naming a lease that is gone
// (one a lost race left) never keeps the key from a pick.
func TestPropExclusiveMarkPointsAtLiveLease(t *testing.T) {
	t.Parallel()
	p, _, sv, ids := leastUsedPool(t)
	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		p.slots = newSlots()
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					p.SweepLeases()
				}
			}
		})
		// A failed step must still stop the sweeper before the next run.
		stopped := false
		defer func() {
			if !stopped {
				close(stop)
				wg.Wait()
			}
		}()
		var leases []string
		steps := rapid.IntRange(1, 12).Draw(rt, "steps")
		for i := range steps {
			switch rapid.IntRange(0, 4).Draw(rt, fmt.Sprint("op", i)) {
			case 4:
				// The state a sweep between the lease and its mark used to
				// leave: a mark naming a lease that holds nothing.
				k := rapid.SampledFrom(ids).Draw(rt, fmt.Sprint("stale", i))
				p.slots.mu.Lock()
				_, marked := p.slots.excl[k]
				if !marked {
					p.slots.excl[k] = "lse_lost"
				}
				p.slots.mu.Unlock()
				if !marked && p.ExclusiveHeld(k) {
					rt.Fatalf("key %d is kept exclusive by a mark naming no lease", k)
				}
			case 0, 1:
				pk, err := p.PickWaitOpts(ctx, sv, 1, false, nil, 0, true)
				if err != nil {
					continue
				}
				id := fmt.Sprint("lse_", i)
				// Expiries from already past to well ahead.
				ms := rapid.IntRange(-5, 50).Draw(rt, fmt.Sprint("ttl", i))
				p.HoldLease(pk, id, time.Now().Add(time.Duration(ms)*time.Millisecond))
				leases = append(leases, id)
			case 2:
				if len(leases) > 0 {
					p.ReleaseLease(leases[rapid.IntRange(0, len(leases)-1).Draw(rt, fmt.Sprint("end", i))])
				}
			case 3:
				if len(leases) > 0 {
					p.RenewLease(leases[rapid.IntRange(0, len(leases)-1).Draw(rt, fmt.Sprint("renew", i))], time.Now().Add(time.Minute))
				}
			}
		}
		close(stop)
		wg.Wait()
		stopped = true
		p.slots.mu.Lock()
		defer p.slots.mu.Unlock()
		for k, id := range p.slots.excl {
			if strings.HasPrefix(id, "pick:") {
				rt.Fatalf("key %d keeps a pick reservation after every pick was leased", k)
			}
			if l, ok := p.slots.leases[id]; !ok || l.keyID != k {
				rt.Fatalf("key %d is held exclusively by %s, which holds no lease on it", k, id)
			}
		}
	})
}

// A sequential service has at most one key in use at any time, whatever
// affinity, hidden key grant or app the requests come with.
func TestPropSequentialOneKeyInUse(t *testing.T) {
	t.Parallel()
	p, st, base, ids := leastUsedPool(t)
	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		for _, id := range ids {
			hidden := rapid.IntRange(0, 3).Draw(rt, fmt.Sprint("hidden", id)) == 0
			status := rapid.SampledFrom([]string{store.StatusActive, store.StatusActive, store.StatusExhausted}).Draw(rt, fmt.Sprint("status", id))
			if _, err := st.DB.ExecContext(ctx, `UPDATE keys SET hidden=?, status=?, priority=? WHERE id=?`, hidden, status,
				rapid.IntRange(1, 3).Draw(rt, fmt.Sprint("prio", id)), id); err != nil {
				rt.Fatal(err)
			}
		}
		sv := *base
		sv.Strategy = Sequential
		sv.TargetTrusted = rapid.Bool().Draw(rt, "trusted")
		p.slots = newSlots()
		inUse := func() int {
			n := 0
			for _, c := range p.InFlight() {
				if c > 0 {
					n++
				}
			}
			return n
		}
		var held []*Picked
		steps := rapid.IntRange(1, 12).Draw(rt, "steps")
		for i := range steps {
			if len(held) > 0 && rapid.IntRange(0, 2).Draw(rt, fmt.Sprint("op", i)) == 0 {
				j := rapid.IntRange(0, len(held)-1).Draw(rt, fmt.Sprint("rel", i))
				held[j].Release()
				held = append(held[:j], held[j+1:]...)
				continue
			}
			var key int64
			if rapid.Bool().Draw(rt, fmt.Sprint("affinity", i)) {
				key = rapid.SampledFrom(ids).Draw(rt, fmt.Sprint("key", i))
			}
			hiddenOK := rapid.Bool().Draw(rt, fmt.Sprint("hiddenOK", i))
			pk, err := p.PickFor(ctx, &sv, int64(i%3+1), hiddenOK, nil, 0, false, Request{Key: key})
			if err != nil {
				continue
			}
			held = append(held, pk)
			if n := inUse(); n > 1 {
				rt.Fatalf("%d keys in use at once on a sequential service: %v", n, p.InFlight())
			}
		}
		for _, pk := range held {
			pk.Release()
		}
	})
}

// Usage counts only the picks that were handed out: an OAuth key whose
// token cannot be resolved is not counted as used.
func TestPropUsageCountsOnlyReturnedPicks(t *testing.T) {
	t.Parallel()
	p, st, base, ids := leastUsedPool(t)
	ctx := context.Background()
	sv := *base
	sv.AuthType = providers.AuthOAuth2
	rapid.Check(t, func(rt *rapid.T) {
		failing := map[int64]bool{}
		for _, id := range ids {
			failing[id] = rapid.Bool().Draw(rt, fmt.Sprint("fails", id))
		}
		p.Resolver = func(_ context.Context, _ *store.Service, k *store.Key, stored string) (string, error) {
			if failing[k.ID] {
				return "", errors.New("token endpoint down")
			}
			return "wire-" + stored, nil
		}
		total := func() int64 {
			var n int64
			if err := st.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(usage_total),0) FROM keys`).Scan(&n); err != nil {
				rt.Fatal(err)
			}
			return n
		}
		before := total()
		picked := 0
		for range rapid.IntRange(1, 6).Draw(rt, "picks") {
			pk, err := p.Pick(ctx, &sv, 1, false, nil)
			if err != nil {
				continue
			}
			if !strings.HasPrefix(pk.Secret, "wire-") {
				rt.Fatalf("pick handed out %q, not the resolved token", pk.Secret)
			}
			picked++
			pk.Release()
		}
		if got := total() - before; got != int64(picked) {
			rt.Fatalf("usage went up by %d for %d picks handed out", got, picked)
		}
	})
}
