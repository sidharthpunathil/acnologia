package store

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"testing"

	"pgregory.net/rapid"
)

// drawScopeKeys draws a service's keys: priorities, statuses, hidden and
// restricted keys with their app lists.
func drawScopeKeys(t *rapid.T) []*Key {
	var keys []*Key
	for i := range rapid.IntRange(0, 8).Draw(t, "keys") {
		k := &Key{
			ID:         int64(i + 1),
			Priority:   rapid.IntRange(0, 2).Draw(t, "priority"),
			Status:     rapid.SampledFrom([]string{StatusActive, StatusActive, StatusExhausted, StatusDisabled, StatusInvalid, StatusBanned}).Draw(t, "status"),
			Hidden:     rapid.IntRange(0, 3).Draw(t, "hidden") == 0,
			Restricted: rapid.IntRange(0, 3).Draw(t, "restricted") == 0,
		}
		if k.Restricted {
			k.AppIDs = rapid.SliceOfDistinct(rapid.Int64Range(1, 3), rapid.ID[int64]).Draw(t, "apps")
		}
		keys = append(keys, k)
	}
	return keys
}

// TestPropResolveScope: a share app's usable keys are within what the app
// may use at all (AllowsApp and the hidden rule); pick mode gives the
// listed keys among those, count mode the first N in rotation by priority
// then id, and all mode every one. A handover never holds more than N keys
// and gets a new one only while it holds fewer than N.
func TestPropResolveScope(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		keys := drawScopeKeys(t)
		app := rapid.Int64Range(1, 3).Draw(t, "app")
		includeHidden := rapid.Bool().Draw(t, "includeHidden")
		var usable []*Key
		for _, k := range keys {
			if k.AllowsApp(app) && (!k.Hidden || includeHidden) {
				usable = append(usable, k)
			}
		}
		var sc *KeyScope
		switch rapid.IntRange(0, 3).Draw(t, "mode") {
		case 1:
			sc = &KeyScope{Mode: ScopeAll}
		case 2:
			sc = &KeyScope{Mode: ScopePick, KeyIDs: rapid.SliceOfDistinct(rapid.Int64Range(1, 10), rapid.ID[int64]).Draw(t, "pick")}
		case 3:
			sc = &KeyScope{Mode: ScopeCount, Count: rapid.IntRange(0, 5).Draw(t, "count")}
		}
		want := map[int64]bool{}
		switch {
		case sc.IsAll():
			for _, k := range usable {
				want[k.ID] = true
			}
		case sc.Mode == ScopePick:
			for _, k := range usable {
				if slices.Contains(sc.KeyIDs, k.ID) {
					want[k.ID] = true
				}
			}
		default:
			var in []*Key
			for _, k := range usable {
				if k.Status != StatusInvalid && k.Status != StatusBanned && k.Status != StatusDisabled {
					in = append(in, k)
				}
			}
			sort.SliceStable(in, func(i, j int) bool {
				return in[i].Priority < in[j].Priority || in[i].Priority == in[j].Priority && in[i].ID < in[j].ID
			})
			for _, k := range in[:min(len(in), sc.Count)] {
				want[k.ID] = true
			}
		}
		res := ResolveScope(sc, keys, app, includeHidden)
		if fmt.Sprint(res.IDs) != fmt.Sprint(want) || res.Total != len(usable) {
			t.Fatalf("scope %+v: got %v of %d, want %v of %d", sc, res.IDs, res.Total, want, len(usable))
		}
		if sc == nil || sc.Mode != ScopeCount {
			return
		}
		given := map[int64]bool{}
		for _, k := range keys {
			if rapid.IntRange(0, 2).Draw(t, "given") == 0 {
				given[k.ID] = true
			}
		}
		var trashed []int64
		for id := int64(20); id < 20+int64(rapid.IntRange(0, 2).Draw(t, "trashed")); id++ {
			trashed = append(trashed, id)
			if rapid.Bool().Draw(t, "trashedGiven") {
				given[id] = true
			}
		}
		held := 0
		for _, k := range keys {
			if given[k.ID] {
				held++
			}
		}
		for _, id := range trashed {
			if given[id] {
				held++
			}
		}
		ho := ResolveHandoverScope(sc, keys, app, includeHidden, given, trashed)
		fresh := 0
		for id := range ho.IDs {
			if !slices.ContainsFunc(usable, func(k *Key) bool { return k.ID == id }) {
				t.Fatalf("handover gives key %d the app may not use", id)
			}
			if !given[id] {
				fresh++
			}
		}
		if len(ho.IDs) > sc.Count || fresh > max(sc.Count-held, 0) {
			t.Fatalf("count %d, holding %d: handover %v gives %d new keys", sc.Count, held, ho.IDs, fresh)
		}
	})
}

// TestPropAppKeyScopeNeverStale: a scope read that starts after a share
// edit returned sees that edit or a later one, never an older scope from
// the cache, while edits and reads race. Run with -race.
func TestPropAppKeyScopeNeverStale(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		sh, err := s.CreateShare(ctx, &Share{ID: fmt.Sprint("shr_scope_", n), Name: "s", Services: []string{"svc"}}, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		if sh.AppID == nil {
			t.Fatal("share without an app")
		}
		app := *sh.AppID
		edits := rapid.IntRange(1, 8).Draw(t, "edits")
		readers := rapid.IntRange(1, 4).Draw(t, "readers")
		var done atomic.Int64 // the last version an edit returned
		var wg sync.WaitGroup
		errs := make(chan string, 64)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for v := 1; v <= edits; v++ {
				sh.KeyScopes = map[string]KeyScope{"svc": {Mode: ScopeCount, Count: v}}
				if err := s.UpdateShare(ctx, sh); err != nil {
					errs <- err.Error()
					return
				}
				done.Store(int64(v))
			}
		}()
		for range readers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 2 * edits {
					floor := done.Load()
					sc, err := s.AppKeyScope(ctx, app, "svc")
					if err != nil {
						errs <- err.Error()
						return
					}
					got := int64(0)
					if sc != nil {
						got = int64(sc.Count)
					}
					if got < floor {
						errs <- fmt.Sprintf("read scope version %d after version %d was saved", got, floor)
						return
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for e := range errs {
			t.Fatal(e)
		}
	})
}
