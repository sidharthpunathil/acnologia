package api

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/peer"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// Rotation never routes around an app's deny rules: across any number of
// rotated requests, no request reaches a service and path a rule denies
// for its method, the named service included, whatever the rules aim at.
func TestPropRotationHonorsDenyRules(t *testing.T) {
	e, _ := newFeatureEnv(t)
	ctx := context.Background()
	n := 0
	rapid.Check(t, propBudget(12, func(t *rapid.T) {
		n++
		host := fmt.Sprintf("scraper%d", n)
		size := rapid.IntRange(2, 4).Draw(t, "services")
		var slugs []string
		var ids []any
		ups := map[string]*scripted{}
		for i := range size {
			prov := fmt.Sprintf("rot%d-%d", n, i)
			selfHosted(e, prov, map[string]string{host: fmt.Sprintf("/p%d/%s", i, host)})
			slug := fmt.Sprintf("r%d-%d", n, i)
			up, sv := e.upstream(slug, map[string]any{"provider": prov, "auth_type": "header", "auth_name": "X-Key"}, slug+"-key")
			slugs = append(slugs, slug)
			ids = append(ids, sv.ID)
			ups[slug] = up
		}
		strategy := rapid.SampledFrom([]string{"round_robin", "round_robin", "round_robin", "fallback"}).Draw(t, "rotation")
		e.do(e.super, "POST", "/api/admin/services/rotation", map[string]any{"services": ids, "rotation": strategy}, 200, nil)
		defer e.do(e.super, "POST", "/api/admin/services/rotation", map[string]any{"services": ids, "rotation": "off"}, 200, nil)
		appID, tok := e.app(map[string]any{"name": fmt.Sprint("rot", n)})
		for i := range rapid.IntRange(0, 3).Draw(t, "rules") {
			rule := map[string]any{"method": rapid.SampledFrom([]string{"*", "GET", "POST"}).Draw(t, fmt.Sprint("method", i))}
			// Mostly aimed at a peer, which only rotation could reach.
			if svc := rapid.SampledFrom([]int{-1, 0, 1, 1, 2, 2, 3, 3}).Draw(t, fmt.Sprint("service", i)); svc >= 0 && svc < size {
				rule["service"] = slugs[svc]
			}
			if p := rapid.SampledFrom([]string{"", "/~" + host + "/products", "/~" + host + "/reviews", "/products"}).Draw(t, fmt.Sprint("path", i)); p != "" {
				rule["path_prefix"] = p
			}
			if rule["service"] == nil && rule["path_prefix"] == nil {
				rule["path_prefix"] = "/~" + host + "/reviews"
			}
			e.do(e.super, "POST", fmt.Sprintf("/api/admin/apps/%d/deny-rules", appID), rule, 201, nil)
		}
		rules, err := e.st.DenyRules(ctx, appID)
		if err != nil {
			t.Fatal(err)
		}
		for i := range rapid.IntRange(1, 12).Draw(t, "calls") {
			method := rapid.SampledFrom([]string{"GET", "POST"}).Draw(t, fmt.Sprint("call method", i))
			path := rapid.SampledFrom([]string{"/~" + host + "/products/details", "/~" + host + "/reviews/x"}).Draw(t, fmt.Sprint("call path", i))
			before := map[string]int32{}
			for s, up := range ups {
				before[s] = up.total.Load()
			}
			r, body := call(e.t, e, method, "/proxy/"+slugs[0]+path, tok)
			for s, up := range ups {
				if up.total.Load() == before[s] {
					continue
				}
				if rule := store.MatchDeny(rules, store.DenyTarget{Method: method, Slugs: []string{s}, Path: path}); rule != nil {
					t.Fatalf("%s %s reached %s, which rule %+v denies (answer %d %s)", method, path, s, *rule, r.StatusCode, body)
				}
			}
		}
	}))
}

// A share that includes an OAuth service is never a handover share: made
// as one, or switched to one, it is refused with oauth_handover_refused and
// keeps its mode; a proxy or reveal share of the same services is not
// refused for it; and delivery of a handover share (one stored before the
// check existed too) never hands over an OAuth service's key.
func TestPropHandoverRefusesOAuth(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var slugs []string
	oauth := map[string]bool{}
	for i := range 6 {
		slug := fmt.Sprintf("ho%d", i)
		var sv store.Service
		e.do(e.super, "POST", "/api/admin/services", map[string]any{"provider": "generic", "slug": slug, "name": slug, "base_url": "https://api.example.com", "auth_type": "header", "auth_name": "X-Key"}, 201, &sv)
		e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", sv.ID), map[string]any{"keys": []map[string]any{{"secret": slug + "-secret-1"}, {"secret": slug + "-secret-2"}}}, 201, nil)
		if i%2 == 1 {
			// Signed in accounts: the keys point at tokens on this server.
			if _, err := e.st.DB.ExecContext(ctx, `UPDATE services SET auth_type=? WHERE id=?`, providers.AuthOAuth2, sv.ID); err != nil {
				t.Fatal(err)
			}
			oauth[slug] = true
		}
		slugs = append(slugs, slug)
	}
	n := 0
	rapid.Check(t, propBudget(30, func(t *rapid.T) {
		n++
		pick := rapid.SliceOfNDistinct(rapid.SampledFrom(slugs), 1, 4, rapid.ID[string]).Draw(t, "services")
		hasOAuth := slices.ContainsFunc(pick, func(s string) bool { return oauth[s] })
		mode := rapid.SampledFrom([]string{store.ShareModeProxy, store.ShareModeReveal, store.ShareModeHandover}).Draw(t, "mode")
		var res struct {
			Error struct{ Code string } `json:"error"`
			Share struct {
				ID   string `json:"id"`
				Mode string `json:"mode"`
			} `json:"share"`
		}
		code, body := e.send(e.super, "POST", "/api/admin/shares", propJSON(map[string]any{"name": fmt.Sprint("s", n), "services": pick, "mode": mode}))
		_ = json.Unmarshal([]byte(body), &res)
		refused := code == 400 && res.Error.Code == "oauth_handover_refused"
		if want := mode == store.ShareModeHandover && hasOAuth; refused != want {
			t.Fatalf("a %s share of %v: %d %s, want refused=%v", mode, pick, code, body, want)
		}
		if code == 201 && mode != store.ShareModeHandover {
			// Switching it to handover is refused the same way.
			pcode, pbody := e.send(e.super, "PATCH", "/api/admin/shares/"+res.Share.ID, propJSON(map[string]any{"mode": store.ShareModeHandover}))
			var pres struct {
				Error struct{ Code string } `json:"error"`
			}
			_ = json.Unmarshal([]byte(pbody), &pres)
			if (pcode == 400 && pres.Error.Code == "oauth_handover_refused") != hasOAuth {
				t.Fatalf("switching a %s share of %v to handover: %d %s", mode, pick, pcode, pbody)
			}
			if hasOAuth {
				sh, err := e.st.GetShare(ctx, res.Share.ID)
				if err != nil || sh.Mode != mode {
					t.Fatalf("a refused switch changed the share's mode to %v (%v)", sh, err)
				}
			}
		}
		// A handover share stored as is, past the API's check: a proxy
		// share of the same services switched in the database.
		var px struct {
			Share struct {
				ID string `json:"id"`
			} `json:"share"`
		}
		e.do(e.super, "POST", "/api/admin/shares", map[string]any{"name": fmt.Sprint("d", n), "services": pick, "mode": store.ShareModeProxy}, 201, &px)
		if _, err := e.st.DB.ExecContext(ctx, `UPDATE shares SET mode=?, peer_id='peer', peer_box_public_key=? WHERE id=?`,
			store.ShareModeHandover, peer.BoxPublicKey(priv), px.Share.ID); err != nil {
			t.Fatal(err)
		}
		sh, err := e.st.GetShare(ctx, px.Share.ID)
		if err != nil {
			t.Fatal(err)
		}
		out, err := e.api.handoverKeys(ctx, sh)
		if err != nil {
			t.Fatalf("handover of %v: %v", pick, err)
		}
		for _, k := range out.Keys {
			if oauth[k.Service] {
				t.Fatalf("handed over key %d of the OAuth service %s", k.ID, k.Service)
			}
		}
		for _, s := range out.Services {
			if oauth[s.Slug] {
				t.Fatalf("handed over the OAuth service %s", s.Slug)
			}
		}

	}))
}

// A bulk key check reports the keys, and writes their health events, in
// the order the keys were given, whatever order the checks finish in;
// skipped keys (disabled, banned, hidden behind an untrusted target) are
// left out, and a key deleted while the batch runs gets no event.
func TestPropCheckKeysKeepInputOrder(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var mu sync.Mutex
	delay := map[string]time.Duration{}
	deleteOnCheck := map[string]int64{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k := r.URL.Query().Get("api_key")
		mu.Lock()
		d, del := delay[k], deleteOnCheck[k]
		mu.Unlock()
		time.Sleep(d)
		if del != 0 {
			_ = e.st.DeleteKey(context.Background(), del)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"searches_per_month":100,"total_searches_left":42}`))
	}))
	t.Cleanup(up.Close)
	var sv store.Service
	e.do(e.super, "POST", "/api/admin/services", map[string]any{"provider": "serpapi", "slug": "order", "base_url": up.URL}, 201, &sv)
	// Hidden keys are checked only behind a target a superadmin trusts.
	if _, err := e.st.DB.ExecContext(ctx, `UPDATE services SET target_trusted=0 WHERE id=?`, sv.ID); err != nil {
		t.Fatal(err)
	}
	n := 0
	rapid.Check(t, propBudget(15, func(t *rapid.T) {
		n++
		count := rapid.IntRange(1, 12).Draw(t, "keys")
		var spec []map[string]any
		for i := range count {
			spec = append(spec, map[string]any{"secret": fmt.Sprintf("ord-%d-%d", n, i)})
		}
		var created struct{ Keys []store.Key }
		e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", sv.ID), map[string]any{"keys": spec}, 201, &created)
		// Let the quiet checks of keys just added finish first.
		for _, k := range created.Keys {
			for deadline := time.Now().Add(5 * time.Second); ; {
				got, err := e.st.GetKey(ctx, k.ID)
				if err == nil && got.LastCheckedAt != nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("key %d was never checked after it was added", k.ID)
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
		var keys []*store.Key
		var want []int64
		for i, k := range created.Keys {
			secret := spec[i]["secret"].(string)
			// Later keys answer sooner, so checks finish out of order.
			mu.Lock()
			delay[secret] = time.Duration(rapid.IntRange(0, 3).Draw(t, fmt.Sprint("delay", i))*(count-i)) * 3 * time.Millisecond
			mu.Unlock()
			switch rapid.SampledFrom([]string{"ok", "ok", "ok", "disabled", "banned", "hidden", "deleted"}).Draw(t, fmt.Sprint("kind", i)) {
			case "disabled", "banned":
				st := store.StatusDisabled
				if rapid.Bool().Draw(t, fmt.Sprint("banned", i)) {
					st = store.StatusBanned
				}
				if _, err := e.st.DB.ExecContext(ctx, `UPDATE keys SET status=? WHERE id=?`, st, k.ID); err != nil {
					t.Fatal(err)
				}
			case "hidden":
				if _, err := e.st.DB.ExecContext(ctx, `UPDATE keys SET hidden=1 WHERE id=?`, k.ID); err != nil {
					t.Fatal(err)
				}
			case "deleted":
				mu.Lock()
				deleteOnCheck[secret] = k.ID
				mu.Unlock()
			default:
				want = append(want, k.ID)
			}
			fresh, err := e.st.GetKey(ctx, k.ID)
			if err != nil {
				t.Fatal(err)
			}
			keys = append(keys, fresh)
		}
		evs, _ := e.st.ListEvents(ctx, store.EventFilter{Limit: 1})
		after := int64(-1) // from the oldest: 0 would read newest first
		if len(evs) > 0 {
			after = evs[0].ID
		}
		svc, err := e.st.GetService(ctx, sv.ID)
		if err != nil {
			t.Fatal(err)
		}
		sum := e.api.checkKeys(ctx, svc, keys)
		var got []int64
		for _, k := range sum.Keys {
			got = append(got, k.ID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("checked keys %v, want %v in the order given", got, want)
		}
		healthEvs, err := e.st.ListEvents(ctx, store.EventFilter{ServiceID: sv.ID, Kind: "health", AfterID: after, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		var evKeys []int64
		for _, ev := range healthEvs {
			if ev.KeyID != nil {
				evKeys = append(evKeys, *ev.KeyID)
			}
		}
		if !slices.Equal(evKeys, want) {
			t.Fatalf("health events for keys %v, want %v in the order given", evKeys, want)
		}
	}))
}

func propJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
