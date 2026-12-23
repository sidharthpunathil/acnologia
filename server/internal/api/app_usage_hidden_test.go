package api

import (
	"net/http"
	"testing"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// Below superadmin, an app's usage leaves out what hidden keys served, as
// the usage report does, so nobody works hidden key spend out of the
// difference. The limits still count everything.
func TestAppUsageExcludesHiddenForNonSuper(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var keys struct{ Keys []store.Key }
	e.do(e.super, "GET", "/api/admin/services/1/keys", nil, 200, &keys)
	for _, k := range keys.Keys {
		e.do(e.super, "PATCH", "/api/admin/keys/"+itoa(int(k.ID)), map[string]any{"status": "disabled"}, 200, nil)
	}
	e.addKeys(map[string]any{"secret": "hiddenusage01", "hidden": true})
	e.do(e.super, "PATCH", "/api/admin/services/1", map[string]any{"cost_per_request": 0.5}, 200, nil)
	appID, tok := e.app(map[string]any{"name": "site", "lease_hidden": true, "limits": map[string]any{"daily_requests": 1}})
	e.do(http.DefaultClient, "GET", "/proxy/serpapi/search.json?q=a", nil, 200, nil, "Authorization", "Bearer "+tok)

	type usageView struct {
		Usage    store.AppUsage   `json:"usage"`
		LimitHit *store.LimitHit  `json:"limit_hit"`
		History  []store.UsageDay `json:"history"`
	}
	get := func(c *http.Client) usageView {
		var v usageView
		e.do(c, "GET", "/api/admin/apps/"+itoa(int(appID))+"/usage", nil, 200, &v)
		return v
	}
	super := get(e.super)
	if super.Usage.MonthRequests != 1 || super.Usage.MonthCost != 0.5 || super.LimitHit == nil {
		t.Fatalf("superadmin: %+v", super)
	}
	member, _ := signedIn(e, "m@x.io", store.RoleMember)
	admin, _ := signedIn(e, "a@x.io", store.RoleAdmin)
	for _, c := range []*http.Client{member, admin} {
		v := get(c)
		if v.Usage.MonthRequests != 0 || v.Usage.MonthCost != 0 || v.Usage.TodayRequests != 0 || v.Usage.TodayCost != 0 {
			t.Fatalf("hidden traffic shows: %+v", v.Usage)
		}
		for _, d := range v.History {
			if d.Requests != 0 || d.Cost != 0 {
				t.Fatalf("hidden traffic in history: %+v", d)
			}
		}
		if v.LimitHit == nil {
			t.Fatal("the limit is checked on everything the app used")
		}
	}
}
