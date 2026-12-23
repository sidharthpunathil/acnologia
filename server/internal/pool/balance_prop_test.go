package pool

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// propHold is the model of one taken slot: a pick not yet released, or the
// lease it became.
type propHold struct {
	pk      *Picked
	key     int64
	app     int64
	lease   string
	expired bool // the lease's expiry was moved into the past
}

// Every slot taken is given back exactly once: in flight per key and per
// app always equal the picks not yet released plus the leases still held,
// whatever mix of picks (exclusive or not, some failing after the slot was
// taken because the token could not be resolved), repeated releases,
// leases, renewals, early and repeated lease ends and sweeps runs. A pick
// returns only once its usage is stored, and a pick that fails is not
// counted.
func TestPropSlotsBalance(t *testing.T) {
	p, st, base, ids := leastUsedPool(t)
	ctx := context.Background()
	sv := *base
	sv.AuthType = providers.AuthOAuth2
	sv.MaxConcurrency = 2
	rapid.Check(t, func(t *rapid.T) {
		p.slots = newSlots()
		failing := map[int64]bool{}
		for _, id := range ids {
			failing[id] = rapid.IntRange(0, 3).Draw(t, fmt.Sprint("fails", id)) == 0
		}
		p.Resolver = func(_ context.Context, _ *store.Service, k *store.Key, stored string) (string, error) {
			if failing[k.ID] {
				return "", errors.New("token endpoint down")
			}
			return stored, nil
		}
		usage := func() map[int64]int64 {
			out := map[int64]int64{}
			for _, id := range ids {
				out[id] = getKey(t, st, id).UsageTotal
			}
			return out
		}
		var holds []*propHold
		sweepModel := func() {
			kept := holds[:0]
			for _, h := range holds {
				if !h.expired {
					kept = append(kept, h)
				}
			}
			holds = kept
		}
		check := func(step int, op string) {
			wantKey := map[int64]int{}
			wantApp := map[int64]int{}
			for _, h := range holds {
				wantKey[h.key]++
				wantApp[h.app]++
			}
			p.slots.mu.Lock()
			defer p.slots.mu.Unlock()
			for k, n := range p.slots.inflight {
				if n <= 0 || n != wantKey[k] {
					t.Fatalf("step %d (%s): key %d has %d in flight, the model %d", step, op, k, n, wantKey[k])
				}
			}
			for k, n := range wantKey {
				if p.slots.inflight[k] != n {
					t.Fatalf("step %d (%s): key %d has %d in flight, the model %d", step, op, k, p.slots.inflight[k], n)
				}
			}
			for sa, n := range p.slots.appFlight {
				if sa.svc != sv.ID || n <= 0 || n != wantApp[sa.app] {
					t.Fatalf("step %d (%s): app %d holds %d slots on service %d, the model %d", step, op, sa.app, n, sa.svc, wantApp[sa.app])
				}
			}
			for app, n := range wantApp {
				if p.slots.appFlight[svcApp{sv.ID, app}] != n {
					t.Fatalf("step %d (%s): app %d holds %d slots, the model %d", step, op, app, p.slots.appFlight[svcApp{sv.ID, app}], n)
				}
			}
			if len(p.slots.pending) != 0 {
				t.Fatalf("step %d (%s): usage writes pending with no pick running: %v", step, op, p.slots.pending)
			}
		}
		leases := 0
		steps := rapid.IntRange(1, 20).Draw(t, "steps")
		for i := range steps {
			op := rapid.SampledFrom([]string{"pick", "pick", "release", "lease", "end", "renew", "expire", "sweep"}).Draw(t, fmt.Sprint("op", i))
			var shared []*propHold
			var leased []*propHold
			for _, h := range holds {
				if h.lease == "" {
					shared = append(shared, h)
				} else {
					leased = append(leased, h)
				}
			}
			switch op {
			case "pick":
				app := rapid.Int64Range(1, 3).Draw(t, fmt.Sprint("app", i))
				before := usage()
				pk, err := p.PickWaitOpts(ctx, &sv, app, false, nil, 0, rapid.IntRange(0, 3).Draw(t, fmt.Sprint("excl", i)) == 0)
				sweepModel() // the pick swept expired leases
				after := usage()
				var got int64
				if err == nil {
					got = pk.Key.ID
					if failing[got] {
						t.Fatalf("step %d: a key whose token could not be resolved was handed out", i)
					}
					holds = append(holds, &propHold{pk: pk, key: got, app: app})
				}
				for _, id := range ids {
					want := before[id]
					if id == got {
						want++
					}
					if after[id] != want {
						t.Fatalf("step %d: key %d usage went from %d to %d, handed out: %d (%v)", i, id, before[id], after[id], got, err)
					}
				}
			case "release":
				if len(holds) == 0 {
					continue
				}
				// Any hold: releasing a pick its lease took over does nothing.
				h := rapid.SampledFrom(holds).Draw(t, fmt.Sprint("rel", i))
				h.pk.Release()
				if rapid.Bool().Draw(t, fmt.Sprint("twice", i)) {
					h.pk.Release()
				}
				if h.lease == "" {
					for j, x := range holds {
						if x == h {
							holds = append(holds[:j], holds[j+1:]...)
							break
						}
					}
				}
			case "lease":
				if len(shared) == 0 {
					continue
				}
				h := rapid.SampledFrom(shared).Draw(t, fmt.Sprint("lease", i))
				leases++
				id := fmt.Sprint("lse_", leases)
				past := rapid.IntRange(0, 4).Draw(t, fmt.Sprint("past", i)) == 0
				exp := time.Now().Add(time.Hour)
				if past {
					exp = time.Now().Add(-time.Millisecond)
				}
				held := p.HoldLease(h.pk, id, exp)
				if held == past {
					t.Fatalf("step %d: HoldLease with expiry in the past=%v reported held=%v", i, past, held)
				}
				h.lease = id
				if past {
					// Its slot is freed at once; other expired leases wait for a sweep.
					for j, x := range holds {
						if x == h {
							holds = append(holds[:j], holds[j+1:]...)
							break
						}
					}
				}
			case "end":
				if len(leased) == 0 {
					continue
				}
				h := rapid.SampledFrom(leased).Draw(t, fmt.Sprint("end", i))
				p.ReleaseLease(h.lease)
				if rapid.Bool().Draw(t, fmt.Sprint("again", i)) {
					p.ReleaseLease(h.lease)
				}
				for j, x := range holds {
					if x == h {
						holds = append(holds[:j], holds[j+1:]...)
						break
					}
				}
			case "renew":
				if len(leased) == 0 {
					continue
				}
				h := rapid.SampledFrom(leased).Draw(t, fmt.Sprint("renew", i))
				if !p.RenewLease(h.lease, time.Now().Add(time.Hour)) {
					t.Fatalf("step %d: renewing held lease %s failed", i, h.lease)
				}
				h.expired = false
			case "expire":
				if len(leased) == 0 {
					continue
				}
				h := rapid.SampledFrom(leased).Draw(t, fmt.Sprint("expire", i))
				p.RenewLease(h.lease, time.Now().Add(-time.Millisecond))
				h.expired = true
			case "sweep":
				p.SweepLeases()
				sweepModel()
			}
			check(i, op)
		}
		for _, h := range holds {
			if h.lease != "" {
				p.ReleaseLease(h.lease)
			} else {
				h.pk.Release()
			}
		}
	})
}
