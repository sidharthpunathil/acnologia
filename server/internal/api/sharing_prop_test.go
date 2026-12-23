package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"pgregory.net/rapid"
)

// TestPropProxyOnlyKeysStayLocked: whatever a superadmin patches on a key
// another server owns (a share token, or a key it handed over), the key
// stays hidden and keeps its secret and egress: hidden is what keeps it
// from admins, and the owner alone may change the secret.
func TestPropProxyOnlyKeysStayLocked(t *testing.T) {
	t.Parallel()
	a, b := newEnv(t), newEnv(t)
	a.addKeys(map[string]any{"secret": "ownerkey1-proxyonly"})
	proxy := a.newShare(map[string]any{"name": "Proxy", "services": []string{"serpapi"}})
	hand := a.newShare(map[string]any{"name": "Keys", "services": []string{"serpapi"}, "mode": "handover", "private_network": true})
	pl := b.connect(proxy.Invite, 201)
	var hl linkResp
	b.do(b.super, "POST", "/api/admin/peers", map[string]any{"invite": hand.Invite, "prefix": "h", "trusted": true}, 201, &hl)
	ctx := context.Background()
	var locked []int64
	for _, id := range []int64{pl.ID, hl.ID} {
		l, err := b.st.GetPeerLink(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, sid := range l.Services {
			ks, _ := b.st.ListKeys(ctx, sid, true)
			for _, k := range ks {
				locked = append(locked, k.ID)
			}
		}
	}
	if len(locked) != 2 {
		t.Fatalf("want a share token key and a handed over key, got %v", locked)
	}
	plink, _ := b.st.GetPeerLink(ctx, pl.ID)
	sv, _ := b.st.GetService(ctx, plink.Services["serpapi"])
	if sv == nil || sv.Provider != providers.PeerSlug {
		t.Fatalf("share token service %+v", sv)
	}
	type state struct {
		hidden int
		fp     string
		egress sql.NullInt64
	}
	read := func(t *rapid.T, id int64) state {
		var s state
		if err := b.st.DB.QueryRow(`SELECT hidden, secret_fp, egress_id FROM keys WHERE id=?`, id).Scan(&s.hidden, &s.fp, &s.egress); err != nil {
			t.Fatal(err)
		}
		return s
	}
	rapid.Check(t, func(t *rapid.T) {
		id := rapid.SampledFrom(locked).Draw(t, "key")
		before := read(t, id)
		body := map[string]any{}
		fields := map[string]func() any{
			"secret":    func() any { return rapid.StringMatching(`[A-Za-z0-9]{20,30}`).Draw(t, "secret") },
			"parts":     func() any { return map[string]string{"key": rapid.StringMatching(`[A-Za-z0-9]{20}`).Draw(t, "part")} },
			"hidden":    func() any { return rapid.Bool().Draw(t, "hidden") },
			"egress_id": func() any { return rapid.IntRange(0, 3).Draw(t, "egress") },
			"label":     func() any { return rapid.StringMatching(`[a-z]{1,10}`).Draw(t, "label") },
			"notes":     func() any { return rapid.StringMatching(`[a-z ]{0,20}`).Draw(t, "notes") },
		}
		for _, f := range []string{"secret", "parts", "hidden", "egress_id", "label", "notes"} {
			if rapid.Bool().Draw(t, "with "+f) {
				body[f] = fields[f]()
			}
		}
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest("PATCH", b.srv.URL+"/api/admin/keys/"+itoa(int(id)), bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		resp, err := b.super.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		_, touchesLocked := body["secret"]
		for _, f := range []string{"parts", "hidden", "egress_id"} {
			if _, ok := body[f]; ok {
				touchesLocked = true
			}
		}
		if touchesLocked && resp.StatusCode != 403 {
			t.Fatalf("PATCH %s answered %d, want 403", raw, resp.StatusCode)
		}
		if after := read(t, id); after != before || after.hidden != 1 {
			t.Fatalf("PATCH %s changed key %d: %+v to %+v", raw, id, before, after)
		}
	})
}
