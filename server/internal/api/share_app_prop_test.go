package api

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// The app behind a share keeps the shape of one: through any mix of share
// updates (services emptied too), pauses, resumes, revocations and claims
// it stays a proxy only app with services, never changes through the app
// routes (409 share_app), and a person's token from it never reaches the
// peer API, never leases and never gets passthrough.
func TestPropShareAppShape(t *testing.T) {
	e := newEnv(t)
	e.addKeys(map[string]any{"secret": "sharekey-0001"})
	var sv store.Service
	e.do(e.super, "POST", "/api/admin/services", map[string]any{"provider": "serpapi", "slug": "serp2", "base_url": e.upURL}, 201, &sv)
	e.api.Cfg.ForwardPassthrough = true
	ctx := context.Background()
	n := 0
	rapid.Check(t, propBudget(15, func(t *rapid.T) {
		n++
		person := rapid.Bool().Draw(t, "person")
		body := map[string]any{"name": fmt.Sprint("sh", n), "services": rapid.SliceOfNDistinct(rapid.SampledFrom([]string{"serpapi", "serp2"}), 1, 2, rapid.ID[string]).Draw(t, "services")}
		var id, code string
		if person {
			out, c := e.newPersonShare(body)
			id, code = out.Share.ID, c
		} else {
			id = e.newShare(body).Share.ID
		}
		sh, err := e.st.GetShare(ctx, id)
		if err != nil || sh.AppID == nil {
			t.Fatalf("share %s: %+v %v", id, sh, err)
		}
		appID := *sh.AppID
		shape := func(step string) {
			a, err := e.st.GetApp(ctx, appID)
			if err != nil {
				return // the share's end removed its app
			}
			if a.Mode != "proxy" || len(a.AllowedServices) == 0 || a.ShareID == nil {
				t.Fatalf("%s: the share's app is mode %q with services %v", step, a.Mode, a.AllowedServices)
			}
		}
		shape("created")
		var tok string
		for step := range rapid.IntRange(1, 6).Draw(t, "steps") {
			op := rapid.SampledFrom([]string{"update", "empty", "pause", "resume", "revoke", "app route", "claim", "person token"}).Draw(t, fmt.Sprint("op", step))
			switch op {
			case "update":
				e.send(e.super, "PATCH", "/api/admin/shares/"+id, propJSON(map[string]any{"services": []string{rapid.SampledFrom([]string{"serpapi", "serp2"}).Draw(t, fmt.Sprint("svc", step))}}))
			case "empty":
				e.send(e.super, "PATCH", "/api/admin/shares/"+id, propJSON(map[string]any{"services": []string{}}))
			case "pause", "resume", "revoke":
				e.send(e.super, "POST", "/api/admin/shares/"+id+"/"+op, nil)
			case "app route":
				route := rapid.SampledFrom([]struct{ method, path string }{
					{"PATCH", fmt.Sprintf("/api/admin/apps/%d", appID)},
					{"DELETE", fmt.Sprintf("/api/admin/apps/%d", appID)},
					{"POST", fmt.Sprintf("/api/admin/apps/%d/rotate-token", appID)},
					{"POST", fmt.Sprintf("/api/admin/apps/%d/tokens", appID)},
					{"PUT", fmt.Sprintf("/api/admin/apps/%d/mcp", appID)},
				}).Draw(t, fmt.Sprint("route", step))
				c, b := e.send(e.super, route.method, route.path, propJSON(map[string]any{"name": "x", "mode": "both", "allowed_services": []string{}, "core": true}))
				if _, err := e.st.GetApp(ctx, appID); err == nil && (c != 409 || !strings.Contains(b, "share_app")) {
					t.Fatalf("%s %s on a share's app: %d %s", route.method, route.path, c, b)
				}
			case "claim":
				if person && tok == "" {
					if st, out, _ := e.claim("redeem", code); st == 200 {
						tok, _ = out["token"].(string)
					}
				}
			case "person token":
				if tok == "" {
					break
				}
				for _, p := range []string{"/api/peer/v1/manifest", "/api/peer/v1/keys"} {
					if c, b := rawCall(e, "GET", p, tok, nil); c < 400 {
						t.Fatalf("a person's token reached %s: %d %s", p, c, b)
					}
				}
				if c, b := rawCall(e, "POST", "/api/v1/lease", tok, map[string]any{"service": "serpapi"}); c < 400 || strings.Contains(b, "sharekey-0001") {
					t.Fatalf("a person's token leased: %d %s", c, b)
				}
				if got := e.connectStatus(tok, "203.0.113.7:443"); got == "200" {
					t.Fatal("a person's token got passthrough")
				}
			}
			shape(fmt.Sprintf("after %s", op))
		}
	}))
}
