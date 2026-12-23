package api

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// TestShareFollowsTheSharedService: a share names services by slug, so when
// an admin renames the shared service and gives its slug to another service
// or a group, the share must not reach what now holds the slug.
func TestShareFollowsTheSharedService(t *testing.T) {
	e, _ := newFeatureEnv(t)
	_, sv := e.upstream("alpha", nil, "shared-key")
	_, code := e.newPersonShare(map[string]any{"name": "For Dana", "services": []string{"alpha"}})
	stok, _ := e.redeemProxy(code)
	if resp, body := call(t, e, "GET", "/proxy/alpha/x", stok); resp.StatusCode != 200 {
		t.Fatalf("before rename: %d %s", resp.StatusCode, body)
	}

	e.do(e.super, "PATCH", fmt.Sprintf("/api/admin/services/%d", sv.ID), map[string]any{"slug": "alpha-old"}, 200, nil)
	other, _ := e.upstream("alpha", nil, "other-key")
	if resp, body := call(t, e, "GET", "/proxy/alpha/x", stok); resp.StatusCode != 403 || other.total.Load() != 0 {
		t.Fatalf("new service under the shared slug: %d %s", resp.StatusCode, body)
	}

	// A group under the freed slug is never what was shared either.
	_, bsv := e.upstream("beta", nil, "beta-key")
	_, code = e.newPersonShare(map[string]any{"name": "For Eli", "services": []string{"beta"}})
	btok, _ := e.redeemProxy(code)
	e.do(e.super, "PATCH", fmt.Sprintf("/api/admin/services/%d", bsv.ID), map[string]any{"slug": "beta-old"}, 200, nil)
	gamma, _ := e.upstream("gamma", nil, "gamma-key")
	e.do(e.super, "POST", "/api/admin/groups", map[string]any{"slug": "beta", "name": "Beta", "members": []string{"gamma", "alpha"}}, 201, nil)
	if resp, body := call(t, e, "GET", "/proxy/beta/x", btok); resp.StatusCode != 403 || gamma.total.Load() != 0 || other.total.Load() != 0 {
		t.Fatalf("group under the shared slug: %d %s", resp.StatusCode, body)
	}
}

// TestHandoverAndRevealFollowTheSharedService: handover delivery and reveal
// claims read a share's slugs when they run. After the shared service is
// renamed and another one takes its slug, neither may hand over or show the
// other service's keys, hidden ones included.
func TestHandoverAndRevealFollowTheSharedService(t *testing.T) {
	t.Parallel()
	a, b := newEnv(t), newEnv(t)
	a.addKeys(map[string]any{"secret": "shared-handover-key"})
	sh := a.newShare(map[string]any{"name": "Keys", "services": []string{"serpapi"}, "mode": "handover", "private_network": true, "include_hidden": true})
	link := b.connect(sh.Invite, 201)
	if held := handedKeys(t, b, link.ID); len(held) != 1 {
		t.Fatalf("handed %+v", held)
	}
	_, rcode := a.newPersonShare(map[string]any{"name": "Raw", "services": []string{"serpapi"}, "mode": "reveal"})

	var other store.Service
	a.do(a.super, "POST", "/api/admin/services", map[string]any{"provider": "serpapi", "slug": "serpapi-two", "base_url": a.upURL, "target_trusted": true}, 201, &other)
	var added struct {
		Keys []store.Key `json:"keys"`
	}
	a.do(a.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", other.ID), map[string]any{"keys": []map[string]any{
		{"secret": "unshared-hidden-key", "hidden": true}, {"secret": "unshared-plain-key"}}}, 201, &added)
	if sv, _ := a.st.GetService(context.Background(), other.ID); !sv.TargetTrusted {
		t.Fatal("the swapped in service must be trusted for this test")
	}
	a.do(a.super, "PATCH", "/api/admin/services/1", map[string]any{"slug": "serpapi-old"}, 200, nil)
	a.do(a.super, "PATCH", fmt.Sprintf("/api/admin/services/%d", other.ID), map[string]any{"slug": "serpapi"}, 200, nil)

	b.syncLink(link.ID)
	for _, k := range handedKeys(t, b, link.ID) {
		for _, ak := range added.Keys {
			if k.PeerRemoteKeyID != nil && *k.PeerRemoteKeyID == ak.ID {
				t.Fatalf("key %d of a service never shared was handed over", ak.ID)
			}
		}
	}
	if v := a.shareView(sh.Share.ID); v.Handover != nil {
		for _, k := range v.Handover.Keys {
			if k.Service == "serpapi" && k.KeyID != 1 {
				t.Fatalf("handover record of an unshared key: %+v", k)
			}
		}
	}

	_, _, raw := a.claim("redeem", rcode)
	if strings.Contains(raw, "unshared-") {
		t.Fatalf("reveal showed a key of a service never shared: %s", raw)
	}
}
