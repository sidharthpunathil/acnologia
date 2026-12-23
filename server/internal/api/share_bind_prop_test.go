package api

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"pgregory.net/rapid"
)

// TestPropShareFollowsTheSharedService: whatever renames, slug hand-offs to
// new services or groups, and share edits happen after a share is made, a
// share's token reaching slug X (by /proxy or by the MCP proxy tool) only
// ever reaches the service X was bound to when it was added to the share,
// and never a group.
func TestPropShareFollowsTheSharedService(t *testing.T) {
	e, _ := newFeatureEnv(t)
	n := 0
	rapid.Check(t, func(rt *rapid.T) {
		n++
		if n > 25 { // each case starts upstream servers
			return
		}
		type holder struct {
			svc   int64 // 0 for a group
			up    *scripted
			group bool
		}
		holders := map[string]*holder{} // slug -> what answers at /proxy/{slug}
		hits := func() map[int64]int32 {
			out := map[int64]int32{}
			for _, h := range holders {
				if !h.group {
					out[h.svc] = h.up.total.Load()
				}
			}
			return out
		}
		var slugs []string // every slug seen, for access attempts
		addService := func(slug string) {
			up, sv := e.upstream(slug, nil, fmt.Sprint("key-", slug))
			holders[slug] = &holder{svc: sv.ID, up: up}
			if !slices.Contains(slugs, slug) {
				slugs = append(slugs, slug)
			}
		}
		for _, s := range []string{"a", "b", "c"} {
			addService(fmt.Sprintf("%s%d", s, n))
		}
		shared := []string{slugs[0], slugs[1]}
		created, code := e.newPersonShare(map[string]any{"name": fmt.Sprint("share", n), "services": shared})
		tok, _ := e.redeemProxy(code)
		bound := map[string]int64{shared[0]: holders[shared[0]].svc, shared[1]: holders[shared[1]].svc}
		renames := 0
		for i := range rapid.IntRange(1, 8).Draw(rt, "steps") {
			switch rapid.IntRange(0, 4).Draw(rt, "op") {
			case 0: // rename a service, freeing its slug
				var svcSlugs []string
				for s, h := range holders {
					if !h.group {
						svcSlugs = append(svcSlugs, s)
					}
				}
				slices.Sort(svcSlugs)
				old := rapid.SampledFrom(svcSlugs).Draw(rt, "rename")
				renames++
				next := fmt.Sprintf("%s-old%d", old, renames)
				h := holders[old]
				e.do(e.super, "PATCH", fmt.Sprintf("/api/admin/services/%d", h.svc), map[string]any{"slug": next}, 200, nil)
				delete(holders, old)
				holders[next] = h
				slugs = append(slugs, next)
			case 1, 2: // a new service or a group takes a free slug
				var free []string
				for _, s := range slugs {
					if holders[s] == nil {
						free = append(free, s)
					}
				}
				if len(free) == 0 {
					continue
				}
				s := rapid.SampledFrom(free).Draw(rt, "freed")
				if rapid.Bool().Draw(rt, "group") {
					var members []string
					for m, h := range holders {
						if !h.group {
							members = append(members, m)
						}
					}
					slices.Sort(members)
					if len(members) < 2 {
						continue
					}
					e.do(e.super, "POST", "/api/admin/groups", map[string]any{"slug": s, "name": s, "members": members[:2]}, 201, nil)
					holders[s] = &holder{group: true}
				} else {
					addService(s)
				}
			case 3: // edit the share's services
				list := rapid.SliceOfDistinct(rapid.SampledFrom(slugs), rapid.ID[string]).Draw(rt, "edit")
				if len(list) == 0 {
					continue
				}
				b, _ := json.Marshal(map[string]any{"services": list})
				status, body := e.send(e.super, "PATCH", "/api/admin/shares/"+created.Share.ID, b)
				if status != 200 {
					rt.Logf("edit %v refused: %d %.120s", list, status, body)
					continue
				}
				next := map[string]int64{}
				for _, s := range list {
					if id, ok := bound[s]; ok {
						next[s] = id
					} else if h := holders[s]; h != nil && !h.group {
						next[s] = h.svc
					}
				}
				bound = next
			case 4: // reach a slug
				s := rapid.SampledFrom(slugs).Draw(rt, "reach")
				h := holders[s]
				allowed := h != nil && !h.group && bound[s] == h.svc && bound[s] != 0
				before := hits()
				var ok bool
				if rapid.Bool().Draw(rt, "mcp") {
					res := mcpProxyCall(e, tok, s, "x")
					sc, _ := res["structuredContent"].(map[string]any)
					ok = sc["status"] == float64(200)
				} else {
					resp, _ := call(t, e, "GET", "/proxy/"+s+"/x", tok)
					ok = resp.StatusCode == 200
				}
				after := hits()
				if ok != allowed {
					rt.Fatalf("step %d: reaching %q (holder %+v, bound %v) answered ok=%v, want %v", i, s, h, bound, ok, allowed)
				}
				for id, c := range after {
					grew := c - before[id]
					if grew != 0 && !(allowed && id == h.svc && grew == 1) {
						rt.Fatalf("step %d: reaching %q made %d calls to service %d (bound %v)", i, s, grew, id, bound)
					}
				}
			}
		}
	})
}
