package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// TestPropHiddenKeyEventsGoWithKey: whichever way a hidden key goes (a
// delete, its service's cascade, a wipe, a purge from the trash, a bulk
// delete), none of its events remain, and none written for it later are
// kept. Events of visible keys are untouched, and the counts admins see
// (includeHidden off) cover exactly the events of keys that are not hidden.
func TestPropHiddenKeyEventsGoWithKey(t *testing.T) {
	tmpl := templateDir(t)
	rapid.Check(t, func(rt *rapid.T) {
		s, err := Open(freshCopy(t, rt, tmpl))
		if err != nil {
			rt.Fatal(err)
		}
		defer s.Close()
		ctx := context.Background()
		type mkey struct {
			service int64
			hidden  bool
			live    bool // not deleted for good (it may be in the trash)
			trash   string
		}
		keys := map[int64]*mkey{}
		events := map[int64]int{} // key id (0 for none) -> stored events
		var services []int64
		n := 0
		for i := range rapid.IntRange(1, 3).Draw(rt, "services") {
			sv, err := s.CreateService(ctx, &Service{Slug: fmt.Sprintf("hid-%d", i), Name: "S", Provider: "generic", BaseURL: "https://x.example",
				AuthType: "header", AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 1, MaxAttempts: 1})
			if err != nil {
				rt.Fatal(err)
			}
			services = append(services, sv.ID)
		}
		liveKeys := func(rt *rapid.T, label string, trashed bool) (int64, bool) {
			var ids []int64
			for id, k := range keys {
				if k.live && (trashed || k.trash == "") {
					ids = append(ids, id)
				}
			}
			if len(ids) == 0 {
				return 0, false
			}
			slices.Sort(ids)
			return rapid.SampledFrom(ids).Draw(rt, label), true
		}
		gone := func(id int64) {
			k := keys[id]
			k.live = false
			if k.hidden {
				events[id] = 0
			}
		}
		rt.Repeat(map[string]func(*rapid.T){
			"add key": func(rt *rapid.T) {
				n++
				sid := rapid.SampledFrom(services).Draw(rt, "service")
				hidden := rapid.Bool().Draw(rt, "hidden")
				fp := fmt.Sprint("k", n)
				k, err := s.CreateKey(ctx, NewKey{ServiceID: sid, Label: fp, SecretEnc: []byte(fp), SecretFP: fp, Tier: "primary", Weight: 1, Hidden: hidden})
				if err != nil {
					rt.Fatal(err)
				}
				keys[k.ID] = &mkey{service: sid, hidden: hidden, live: true}
			},
			"add event": func(rt *rapid.T) {
				var kid int64
				if len(keys) > 0 && rapid.IntRange(0, 4).Draw(rt, "noKey") > 0 {
					ids := make([]int64, 0, len(keys))
					for id := range keys {
						ids = append(ids, id)
					}
					slices.Sort(ids)
					kid = rapid.SampledFrom(ids).Draw(rt, "eventKey") // a gone key too: a late event
				}
				kind := rapid.SampledFrom([]string{"proxy", "lease", "error", "rate_limited"}).Draw(rt, "kind")
				s.AddEvent(ctx, NewEvent{Kind: kind, ServiceID: services[0], KeyID: kid, StatusCode: 200})
				if k := keys[kid]; kid == 0 || k.live || !k.hidden {
					events[kid]++
				}
			},
			"delete key": func(rt *rapid.T) {
				id, ok := liveKeys(rt, "delete", true)
				if !ok {
					return
				}
				var err error
				switch rapid.IntRange(0, 2).Draw(rt, "how") {
				case 0:
					err = s.DeleteKey(ctx, id)
				case 1: // a wipe takes every event of the key, hidden or not
					_, err = s.WipeKeys(ctx, []int64{id})
					events[id] = 0
				case 2:
					_, err = s.DB.Exec(`DELETE FROM keys WHERE id IN (?, -1)`, id)
				}
				if err != nil {
					rt.Fatal(err)
				}
				gone(id)
			},
			"trash and purge key": func(rt *rapid.T) {
				id, ok := liveKeys(rt, "trash", false)
				if !ok {
					return
				}
				it, err := s.TrashKeyByID(ctx, id, nil)
				if err != nil {
					rt.Fatal(err)
				}
				keys[id].trash = it.ID
				if rapid.Bool().Draw(rt, "purge") {
					if _, err := s.PurgeTrash(ctx, it.ID); err != nil {
						rt.Fatal(err)
					}
					gone(id)
				}
			},
			"delete service": func(rt *rapid.T) {
				if len(services) < 2 {
					return
				}
				i := rapid.IntRange(1, len(services)-1).Draw(rt, "service")
				sid := services[i]
				if err := s.DeleteService(ctx, sid); err != nil {
					rt.Fatal(err)
				}
				services = append(services[:i:i], services[i+1:]...)
				for id, k := range keys {
					if k.service == sid && k.live {
						gone(id)
					}
				}
			},
			"": func(rt *rapid.T) {
				got := map[int64]int{}
				rows, err := s.DB.Query(`SELECT COALESCE(key_id,0), COUNT(*) FROM events GROUP BY 1`)
				if err != nil {
					rt.Fatal(err)
				}
				for rows.Next() {
					var id int64
					var c int
					if err := rows.Scan(&id, &c); err != nil {
						rt.Fatal(err)
					}
					got[id] = c
				}
				rows.Close()
				all, visible := 0, 0
				for id, want := range events {
					if got[id] != want {
						rt.Fatalf("key %d (%+v): %d events stored, want %d", id, keys[id], got[id], want)
					}
					all += want
					if k := keys[id]; id == 0 || !k.hidden {
						visible += want
					}
				}
				since := time.Unix(0, 0)
				if c, err := s.CountEvents(ctx, since, false); err != nil || c != visible {
					rt.Fatalf("admin count %d (%v), want %d", c, err, visible)
				}
				if c, err := s.CountEvents(ctx, since, true); err != nil || c != all {
					rt.Fatalf("superadmin count %d (%v), want %d", c, err, all)
				}
				svcs, err := s.ListServices(ctx)
				if err != nil {
					rt.Fatal(err)
				}
				if err := s.FillStats(ctx, svcs, false, nil); err != nil {
					rt.Fatal(err)
				}
				for _, sv := range svcs {
					want := 0
					for _, k := range keys {
						if k.service == sv.ID && k.live && k.trash == "" && !k.hidden {
							want++
						}
					}
					if sv.KeyCounts.Total != want {
						rt.Fatalf("service %d shows admins %d keys, want %d visible", sv.ID, sv.KeyCounts.Total, want)
					}
				}
			},
		})
	})
}
