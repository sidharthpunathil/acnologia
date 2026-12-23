package store

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// ListShares orders by creation time, newest first, and within one second
// by insertion, newest first, never by the random share id; and every call
// gives the same order.
func TestPropListSharesStableOrder(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		if _, err := s.DB.Exec(`DELETE FROM apps WHERE id IN (SELECT app_id FROM shares); DELETE FROM shares`); err != nil {
			t.Fatal(err)
		}
		ids := rapid.SliceOfNDistinct(rapid.StringMatching(`shr_[a-z0-9]{3,8}`), 1, 10, rapid.ID[string]).Draw(t, "ids")
		base := time.Now().Unix()
		created := map[string]int64{}
		for _, id := range ids {
			if _, err := s.CreateShare(ctx, &Share{ID: id, Name: id, Services: []string{"svc"}}, "", 0); err != nil {
				t.Fatal(err)
			}
			// A few seconds only, so most shares tie.
			created[id] = base - int64(rapid.IntRange(0, 2).Draw(t, "age"))
			if _, err := s.DB.Exec(`UPDATE shares SET created_at=? WHERE id=?`, created[id], id); err != nil {
				t.Fatal(err)
			}
		}
		order := map[string]int{}
		for i, id := range ids {
			order[id] = i
		}
		want := slices.Clone(ids)
		sort.SliceStable(want, func(i, j int) bool {
			a, b := want[i], want[j]
			if created[a] != created[b] {
				return created[a] > created[b]
			}
			return order[a] > order[b]
		})
		for range 2 {
			got, err := s.ListShares(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var gotIDs []string
			for _, sh := range got {
				gotIDs = append(gotIDs, sh.ID)
			}
			if !slices.Equal(gotIDs, want) {
				t.Fatalf("ListShares %v, want %v", gotIDs, want)
			}
		}
	})
}

// PatchApp writes exactly the fields its patch sets: a field another
// writer changed in the meantime (a token rotation clearing lease_hidden,
// an admin elsewhere) keeps that writer's value when a later patch leaves
// it out.
func TestPropPatchAppWritesOnlySetFields(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		app, err := s.CreateApp(ctx, &App{Name: "a", Mode: "both", Active: true, AllowedServices: []string{"x"}}, fmt.Sprint("patch-", n))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`UPDATE apps SET lease_hidden=1 WHERE id=?`, app.ID); err != nil {
			t.Fatal(err)
		}
		want := App{Name: "a", Description: "", AllowedServices: []string{"x"}, Mode: "both", Active: true, LeaseHidden: true}
		names := rapid.SampledFrom([]string{"a", "b", "c"})
		modes := rapid.SampledFrom([]string{"both", "lease", "proxy"})
		svcs := rapid.SampledFrom([][]string{{}, {"x"}, {"x", "y"}})
		for i := range rapid.IntRange(1, 12).Draw(t, "steps") {
			if rapid.Bool().Draw(t, fmt.Sprint("other", i)) {
				// Another writer, between this edit's read and its write.
				switch rapid.IntRange(0, 2).Draw(t, fmt.Sprint("which", i)) {
				case 0:
					if _, err := s.RotateAppToken(ctx, app.ID, "r", "p", fmt.Sprint("rot-", n, "-", i), 0, false); err != nil {
						t.Fatal(err)
					}
					want.LeaseHidden = false
				case 1:
					d := fmt.Sprint("desc ", i)
					if _, err := s.DB.Exec(`UPDATE apps SET description=? WHERE id=?`, d, app.ID); err != nil {
						t.Fatal(err)
					}
					want.Description = d
				case 2:
					if _, err := s.DB.Exec(`UPDATE apps SET active=1-active WHERE id=?`, app.ID); err != nil {
						t.Fatal(err)
					}
					want.Active = !want.Active
				}
			}
			var p AppPatch
			if rapid.Bool().Draw(t, "setName") {
				v := names.Draw(t, "name")
				p.Name, want.Name = &v, v
			}
			if rapid.Bool().Draw(t, "setDesc") {
				v := names.Draw(t, "desc")
				p.Description, want.Description = &v, v
			}
			if rapid.Bool().Draw(t, "setServices") {
				v := svcs.Draw(t, "services")
				p.AllowedServices, want.AllowedServices = &v, v
			}
			if rapid.Bool().Draw(t, "setMode") {
				v := modes.Draw(t, "mode")
				p.Mode, want.Mode = &v, v
			}
			if rapid.Bool().Draw(t, "setActive") {
				v := rapid.Bool().Draw(t, "active")
				p.Active, want.Active = &v, v
			}
			if rapid.Bool().Draw(t, "setHidden") {
				v := rapid.Bool().Draw(t, "leaseHidden")
				p.LeaseHidden, want.LeaseHidden = &v, v
			}
			if err := s.PatchApp(ctx, app.ID, p); err != nil {
				t.Fatal(err)
			}
			got, err := s.GetApp(ctx, app.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Name != want.Name || got.Description != want.Description || !slices.Equal(nonNil(got.AllowedServices), nonNil(want.AllowedServices)) ||
				got.Mode != want.Mode || got.Active != want.Active || got.LeaseHidden != want.LeaseHidden {
				t.Fatalf("step %d: app %+v, want %+v", i, *got, want)
			}
		}
	})
}

// Every RecordAppUsage that returns nil is counted, and every AddEvent is
// stored, whatever the context: background, cancelled before the call, or
// cancelled while it waits for the writer. Cache hits count apart and cost
// nothing.
func TestPropRecordAppUsageCountsCancelledCallers(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		app, err := s.CreateApp(ctx, &App{Name: "u", Mode: "both", Active: true}, fmt.Sprint("usage-", n))
		if err != nil {
			t.Fatal(err)
		}
		type call struct {
			cost   float64
			hit    bool
			cancel int // 0 none, 1 before, 2 during
			delay  time.Duration
		}
		calls := rapid.SliceOfN(rapid.Custom(func(t *rapid.T) call {
			return call{
				cost:   rapid.SampledFrom([]float64{0, 0.001, 0.1, 0.25, 1}).Draw(t, "cost"),
				hit:    rapid.IntRange(0, 4).Draw(t, "hit") == 0,
				cancel: rapid.IntRange(0, 2).Draw(t, "cancel"),
				delay:  time.Duration(rapid.IntRange(0, 300).Draw(t, "delayUs")) * time.Microsecond,
			}
		}), 1, 60).Draw(t, "calls")
		var mu sync.Mutex
		var reqs, hits int64
		var cost float64
		var wg sync.WaitGroup
		for _, c := range calls {
			wg.Add(1)
			go func() {
				defer wg.Done()
				cctx, cancel := context.WithCancel(ctx)
				defer cancel()
				switch c.cancel {
				case 1:
					cancel()
				case 2:
					go func() { time.Sleep(c.delay); cancel() }()
				}
				// The request's event is kept whatever the context, too.
				s.AddEvent(cctx, NewEvent{Kind: "proxy", AppID: app.ID, StatusCode: 200})
				if err := s.RecordAppUsage(cctx, app.ID, c.cost, c.hit); err != nil {
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if c.hit {
					hits++
				} else {
					reqs++
					cost += c.cost
				}
			}()
		}
		wg.Wait()
		u, err := s.GetAppUsage(ctx, app.ID, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if u.TodayRequests != reqs || u.TodayHits != hits || math.Abs(u.TodayCost-cost) > 1e-9 {
			t.Fatalf("usage %+v, want %d requests, %d hits, cost %v", u, reqs, hits, cost)
		}
		var events int
		if err := s.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE app_id=?`, app.ID).Scan(&events); err != nil {
			t.Fatal(err)
		}
		if events != len(calls) {
			t.Fatalf("%d of %d events stored", events, len(calls))
		}
		if reqs+hits != int64(len(calls)) {
			t.Fatalf("%d of %d usage writes failed", int64(len(calls))-reqs-hits, len(calls))
		}
	})
}

// An admin's per tool access override is never lost to an upstream sync,
// however stale the snapshot the sync started from: after any sequence of
// overrides and syncs, each stored tool has the last override set for it,
// or, if it is new to the service, the access the sync passed in.
func TestPropServiceMCPOverridesSurviveSyncs(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	id := mcpTestService(t, s)
	access := rapid.SampledFrom([]string{MCPToolAccessUpstream, MCPToolAccessRead, MCPToolAccessWrite})
	names := []string{"a", "b", "c", "d", "e"}
	rapid.Check(t, func(t *rapid.T) {
		if err := s.DeleteServiceMCP(ctx, id); err != nil {
			t.Fatal(err)
		}
		model := map[string]string{} // stored tool -> access
		var snaps []*ServiceMCP
		snap := func() {
			m, err := s.GetServiceMCP(ctx, id)
			if err == nil {
				snaps = append(snaps, m)
			}
		}
		sync := func(t *rapid.T) {
			// A sync answers with a set of tools; tools it read in an
			// earlier snapshot carry that snapshot's access.
			var from *ServiceMCP
			if len(snaps) > 0 && rapid.Bool().Draw(t, "stale") {
				from = rapid.SampledFrom(snaps).Draw(t, "snapshot")
			}
			old := map[string]string{}
			if from != nil {
				for _, tl := range from.Tools {
					old[tl.Name] = tl.Access
				}
			}
			keep := rapid.SliceOfDistinct(rapid.SampledFrom(names), rapid.ID[string]).Draw(t, "tools")
			var tools []ServiceMCPTool
			next := map[string]string{}
			for _, nm := range keep {
				a, ok := old[nm]
				if !ok {
					a = access.Draw(t, "newAccess")
				}
				tools = append(tools, ServiceMCPTool{Name: nm, Access: a})
				if cur, stored := model[nm]; stored {
					next[nm] = cur
				} else {
					next[nm] = a
				}
			}
			if err := s.SaveServiceMCP(ctx, &ServiceMCP{ServiceID: id, ServerName: "up", Tools: tools}); err != nil {
				t.Fatal(err)
			}
			model = next
		}
		sync(t)
		for range rapid.IntRange(1, 15).Draw(t, "steps") {
			switch rapid.IntRange(0, 2).Draw(t, "op") {
			case 0:
				snap()
			case 1:
				sync(t)
			case 2:
				nm := rapid.SampledFrom(names).Draw(t, "override")
				a := access.Draw(t, "access")
				err := s.SetServiceMCPToolAccess(ctx, id, nm, a)
				if _, stored := model[nm]; stored != (err == nil) {
					t.Fatalf("override of %q: %v, stored %v", nm, err, stored)
				}
				if err == nil {
					model[nm] = a
				}
			}
			m, err := s.GetServiceMCP(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for _, tl := range m.Tools {
				got[tl.Name] = tl.Access
			}
			if fmt.Sprint(got) != fmt.Sprint(model) {
				t.Fatalf("stored tools %v, want %v", got, model)
			}
		}
	})
}

// The same under concurrency: overrides from several admins (each on its
// own tools, in order) race syncs saving stale snapshots, and every tool
// ends with its admin's last override.
func TestPropServiceMCPOverridesSurviveConcurrentSyncs(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	id := mcpTestService(t, s)
	names := []string{"t0", "t1", "t2", "t3", "t4", "t5"}
	rapid.Check(t, func(t *rapid.T) {
		base := make([]ServiceMCPTool, len(names))
		for i, nm := range names {
			base[i] = ServiceMCPTool{Name: nm}
		}
		if err := s.DeleteServiceMCP(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveServiceMCP(ctx, &ServiceMCP{ServiceID: id, Tools: base}); err != nil {
			t.Fatal(err)
		}
		admins := rapid.IntRange(1, 3).Draw(t, "admins")
		plans := make([][]string, admins)
		for a := range plans {
			plans[a] = rapid.SliceOfN(rapid.SampledFrom([]string{MCPToolAccessUpstream, MCPToolAccessRead, MCPToolAccessWrite}), 1, 5).Draw(t, fmt.Sprint("plan", a))
		}
		syncs := rapid.IntRange(1, 4).Draw(t, "syncs")
		var wg sync.WaitGroup
		errs := make(chan error, 64)
		for a, plan := range plans {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for _, acc := range plan {
					for _, nm := range names[a*2 : a*2+2] {
						if err := s.SetServiceMCPToolAccess(ctx, id, nm, acc); err != nil {
							errs <- err
						}
					}
				}
			}()
		}
		for range syncs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				prev, err := s.GetServiceMCP(ctx, id)
				if err != nil {
					errs <- err
					return
				}
				time.Sleep(200 * time.Microsecond)
				if err := s.SaveServiceMCP(ctx, &ServiceMCP{ServiceID: id, Tools: prev.Tools}); err != nil {
					errs <- err
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		m, err := s.GetServiceMCP(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, tl := range m.Tools {
			var i int
			fmt.Sscanf(tl.Name, "t%d", &i)
			want := MCPToolAccessUpstream
			if a := i / 2; a < admins {
				want = plans[a][len(plans[a])-1]
			}
			if tl.Access != want {
				t.Fatalf("tool %s has access %q, want its admin's last %q", tl.Name, tl.Access, want)
			}
		}
	})
}
