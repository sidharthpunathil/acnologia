package pool

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// waitModel is the model of one waiter in a service's queue.
type waitModel struct {
	w          *waiter
	app        int64
	seq        int
	woke       uint64 // a wake sent and not taken
	tried, cur uint64
}

// The wait queue hands each freed slot to one waiter, chosen fairly: the
// app with the fewest slots in flight on the service (a wake not taken yet
// counts as one), then the app woken longest ago, then the earliest
// arrival; within an app, first in first out. A waiter that gets no key,
// or leaves holding a wake, passes it on by the same rule to one that has
// not tried since. Checked step by step against a model, over joins,
// requests that take a slot without waiting, releases, waiters that take
// their wake, fail with it, or leave.
func TestPropWaitQueueWakesFairly(t *testing.T) {
	const svc, key = int64(1), int64(7)
	rapid.Check(t, func(t *rapid.T) {
		s := newSlots()
		var ws []*waitModel
		flight := map[int64]int{}  // app -> slots held
		woken := map[int64]int{}   // app -> wakes sent, not taken
		last := map[int64]uint64{} // app -> grant number of its last wake
		var holders []int64
		var gen, grant uint64
		seq := 0
		appWaiting := func(app int64) bool {
			for _, m := range ws {
				if m.app == app {
					return true
				}
			}
			return false
		}
		// wake is the model of wakeLocked.
		wake := func(g uint64) {
			var best *waitModel
			bestF := 0
			firstOf := map[int64]*waitModel{}
			for _, m := range ws {
				if m.woke == 0 && m.tried < g && firstOf[m.app] == nil {
					firstOf[m.app] = m
				}
			}
			for app, c := range firstOf {
				f := flight[app] + woken[app]
				if best == nil || f < bestF || f == bestF && (last[app] < last[best.app] || last[app] == last[best.app] && c.seq < best.seq) {
					best, bestF = c, f
				}
			}
			if best == nil {
				return
			}
			grant++
			last[best.app] = grant
			woken[best.app]++
			best.woke = g
		}
		remove := func(m *waitModel) {
			for i, x := range ws {
				if x == m {
					ws = append(ws[:i], ws[i+1:]...)
					break
				}
			}
			if !appWaiting(m.app) {
				// The app leaves the queue: its turn history goes with it.
				delete(last, m.app)
				delete(woken, m.app)
			}
		}
		withWake := func() []*waitModel {
			var out []*waitModel
			for _, m := range ws {
				if m.woke != 0 {
					out = append(out, m)
				}
			}
			return out
		}
		check := func(step int, op string) {
			s.mu.Lock()
			defer s.mu.Unlock()
			pending := 0
			for _, m := range ws {
				if (len(m.w.ch) == 1) != (m.woke != 0) || m.w.woke != m.woke {
					t.Fatalf("step %d (%s): waiter %d of app %d holds wake %d (queued %d), the model says %d",
						step, op, m.seq, m.app, m.w.woke, len(m.w.ch), m.woke)
				}
				if m.woke != 0 {
					pending++
				}
			}
			if q := s.queues[svc]; q != nil && q.woken != pending {
				t.Fatalf("step %d (%s): %d wakes outstanding, the model has %d", step, op, q.woken, pending)
			}
			for app, n := range flight {
				if got := s.appFlight[svcApp{svc, app}]; got != n {
					t.Fatalf("step %d (%s): app %d holds %d slots, the model %d", step, op, app, got, n)
				}
			}
		}
		steps := rapid.IntRange(1, 40).Draw(t, "steps")
		for i := range steps {
			op := rapid.SampledFrom([]string{"join", "join", "hold", "release", "release", "take", "fail", "leave"}).Draw(t, fmt.Sprint("op", i))
			switch op {
			case "join":
				app := rapid.Int64Range(1, 3).Draw(t, fmt.Sprint("app", i))
				w, _ := s.join(svc, app, 0, false)
				seq++
				ws = append(ws, &waitModel{w: w, app: app, seq: seq})
			case "hold":
				app := rapid.Int64Range(1, 3).Draw(t, fmt.Sprint("app", i))
				s.acquire(key, svc, app)
				flight[app]++
				holders = append(holders, app)
			case "release":
				if len(holders) == 0 {
					continue
				}
				j := rapid.IntRange(0, len(holders)-1).Draw(t, fmt.Sprint("holder", i))
				app := holders[j]
				holders = append(holders[:j], holders[j+1:]...)
				s.release(key, svc, app)
				if flight[app]--; flight[app] == 0 {
					delete(flight, app)
				}
				if _, ok := s.queues[svc]; ok {
					gen++
					wake(gen)
				}
			case "take", "fail":
				cands := withWake()
				if len(cands) == 0 {
					continue
				}
				m := rapid.SampledFrom(cands).Draw(t, fmt.Sprint("waiter", i))
				g := <-m.w.ch
				if g != m.woke {
					t.Fatalf("step %d: waiter received wake %d, the model sent %d", i, g, m.woke)
				}
				obs, _ := s.observe(svc)
				s.took(svc, m.w, g)
				m.woke = 0
				woken[m.app]--
				if op == "take" {
					// It gets a key: the slot is its app's, and it leaves the queue.
					s.acquire(key, svc, m.app)
					flight[m.app]++
					holders = append(holders, m.app)
					m.w.cur = 0
					s.leave(svc, m.w)
					remove(m)
				} else {
					// No key for it after all: the wake goes on.
					s.failed(svc, m.w, obs)
					m.tried = max(m.tried, obs, g)
					wake(g)
				}
			case "leave":
				if len(ws) == 0 {
					continue
				}
				m := rapid.SampledFrom(ws).Draw(t, fmt.Sprint("leaver", i))
				held := m.woke
				if held != 0 {
					<-m.w.ch // a wake it never took
				}
				s.leave(svc, m.w)
				if held != 0 {
					woken[m.app]--
				}
				remove(m)
				if held != 0 {
					wake(held)
				}
			}
			check(i, op)
		}
	})
}

// Through PickFor itself: on a service whose one key takes one request at a
// time, waiters from a busy app and a quiet one, arriving in any order
// (some while others already wait), are served alternately between the
// apps and first in first out within each; nobody arriving later gets the
// slot ahead of an earlier waiter of the same app.
func TestPropWaitQueueServesAppsInTurn(t *testing.T) {
	p, _, sv, _ := slotPool(t, 1)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		p.slots = newSlots()
		holder, err := p.PickFor(ctx, sv, 9, false, nil, time.Second, false, Request{})
		if err != nil {
			t.Fatal(err)
		}
		a := rapid.IntRange(2, 5).Draw(t, "busy")
		b := rapid.IntRange(1, 2).Draw(t, "quiet")
		var order []int64
		for range a {
			order = append(order, 1)
		}
		for range b {
			order = append(order, 2)
		}
		order = rapid.Permutation(order).Draw(t, "arrivals")
		type grant struct {
			app int64
			n   int
			pk  *Picked
		}
		grants := make(chan grant, len(order))
		var wg sync.WaitGroup
		queued := func() int {
			p.slots.mu.Lock()
			defer p.slots.mu.Unlock()
			n := 0
			if q := p.slots.queues[sv.ID]; q != nil {
				for _, aw := range q.apps {
					n += len(aw.ws)
				}
			}
			return n
		}
		for i, app := range order {
			wg.Go(func() {
				pk, err := p.PickFor(ctx, sv, app, false, nil, 10*time.Second, false, Request{})
				if err != nil {
					t.Error(err)
					return
				}
				grants <- grant{app, i, pk}
			})
			deadline := time.Now().Add(5 * time.Second)
			for queued() < i+1 {
				if time.Now().After(deadline) {
					t.Fatalf("waiter %d never queued", i)
				}
				time.Sleep(100 * time.Microsecond)
			}
		}
		// The model: alternate between apps, the app woken longest ago (or
		// never) first, then the earliest arrival; FIFO within an app.
		var want []int
		left := map[int64][]int{}
		for i, app := range order {
			left[app] = append(left[app], i)
		}
		lastWoken := map[int64]int{1: 0, 2: 0}
		for turn := 1; len(want) < len(order); turn++ {
			var apps []int64
			for app, l := range left {
				if len(l) > 0 {
					apps = append(apps, app)
				}
			}
			sort.Slice(apps, func(x, y int) bool {
				if lastWoken[apps[x]] != lastWoken[apps[y]] {
					return lastWoken[apps[x]] < lastWoken[apps[y]]
				}
				return left[apps[x]][0] < left[apps[y]][0]
			})
			app := apps[0]
			want = append(want, left[app][0])
			left[app] = left[app][1:]
			lastWoken[app] = turn
		}
		holder.Release()
		var got []int
		for range order {
			select {
			case g := <-grants:
				got = append(got, g.n)
				g.pk.Release()
			case <-time.After(5 * time.Second):
				t.Fatalf("waiters stalled after %v", got)
			}
		}
		wg.Wait()
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("arrivals %v were served in order %v, want %v", order, got, want)
		}
	})
}
