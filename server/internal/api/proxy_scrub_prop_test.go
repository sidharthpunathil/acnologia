package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// TestPropUpstreamCarriesProviderPrefix (a38d8d1): for a provider spec with
// query, header or bearer auth and any prefix, a service that keeps the
// spec's type and name sends exactly Auth.Value(secret) at the spec's place,
// and its lease reports that prefix; a service that changed either sends
// the bare secret (Bearer for bearer) and reports no prefix.
func TestPropUpstreamCarriesProviderPrefix(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		typ := rapid.SampledFrom([]string{"query", "header", "bearer"}).Draw(t, "type")
		name := rapid.SampledFrom([]string{"X-Api-Key", "Authorization", "key"}).Draw(t, "name")
		if typ == "bearer" && rapid.Bool().Draw(t, "default name") {
			name = ""
		}
		prefix := rapid.SampledFrom([]string{"", "Token ", "Bearer ", "Key=", "ApiKey "}).Draw(t, "prefix")
		spec := &providers.Spec{BaseURL: "https://api.example.com", Auth: providers.Auth{Type: typ, Name: name, Prefix: prefix}}
		providers.Set("prop-prefix", spec)
		defer providers.Remove("prop-prefix")
		specName := name
		if specName == "" {
			specName = "Authorization"
		}
		sv := store.Service{Provider: "prop-prefix", BaseURL: "https://api.example.com/v1", AuthType: typ, AuthName: specName}
		same := true
		switch rapid.IntRange(0, 3).Draw(t, "service auth") {
		case 1:
			sv.AuthType = rapid.SampledFrom([]string{"query", "header", "bearer"}).Draw(t, "other type")
		case 2:
			sv.AuthName = rapid.SampledFrom([]string{"X-Other", "Authorization", "token"}).Draw(t, "other name")
		}
		if sv.AuthType != typ || sv.AuthName != specName {
			same = false
		}
		secret := rapid.StringMatching(`[A-Za-z0-9+/=_.-]{8,24}`).Draw(t, "secret")
		r := httptest.NewRequest("GET", "https://acn.local/proxy/svc/x", nil)
		req, err := buildUpstream(context.Background(), r, &sv, "x", nil, secret)
		if err != nil {
			t.Fatal(err)
		}
		want := secret
		if same {
			want = spec.Auth.Value(secret)
		} else if sv.AuthType == "bearer" {
			want = "Bearer " + secret
		}
		var got string
		if sv.AuthType == "query" {
			got = req.URL.Query().Get(sv.AuthName)
		} else {
			got = req.Header.Get(sv.AuthName)
		}
		if got != want {
			t.Fatalf("spec %s %q prefix %q, service %s %q: sent %q, want %q", typ, name, prefix, sv.AuthType, sv.AuthName, got, want)
		}
		wantPrefix := ""
		if same {
			wantPrefix = prefix
		}
		if p := authPrefix(&sv); p != wantPrefix {
			t.Fatalf("lease reports prefix %q, want %q", p, wantPrefix)
		}
	})
}

// TestPropMayReadKeyOnlyForLeasers (2c2d74e): an echo of the key in a body
// is shown as is only to a caller that could lease that key anyway: an app
// that may lease, through a token that is not read-only, that is no share,
// on a service whose keys are its own (no handover, no peer).
func TestPropMayReadKeyOnlyForLeasers(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		a := &store.App{Mode: rapid.SampledFrom([]string{"proxy", "lease", "both"}).Draw(t, "mode"), TokenReadOnly: rapid.Bool().Draw(t, "read only")}
		if rapid.Bool().Draw(t, "share") {
			id := "s1"
			a.ShareID = &id
		}
		sv := &store.Service{Provider: rapid.SampledFrom([]string{"generic", "openai", providers.PeerSlug}).Draw(t, "provider")}
		if rapid.Bool().Draw(t, "linked") {
			link := int64(7)
			sv.PeerLinkID = &link
		}
		want := a.ShareID == nil && !a.TokenReadOnly && a.Mode != "proxy" && sv.PeerLinkID == nil && sv.Provider != providers.PeerSlug
		if got := mayReadKey(a, sv); got != want {
			t.Fatalf("mayReadKey(%+v, provider %s linked %v) = %v, want %v", a, sv.Provider, sv.PeerLinkID != nil, got, want)
		}
	})
}

// keyForms are the spellings an upstream may echo a key in, built here
// apart from keyscrub so a form keyscrub forgot still fails the check.
func keyForms(secret string) []string {
	js, _ := json.Marshal(secret)
	j := string(js[1 : len(js)-1])
	return []string{secret, url.QueryEscape(secret), url.PathEscape(secret), j, strings.ReplaceAll(j, "/", `\/`)}
}

func holdsForm(s, secret string) bool {
	for _, f := range keyForms(secret) {
		if strings.Contains(s, f) {
			return true
		}
	}
	return false
}

// echoPlan is what the echo upstream does with the next request: the
// header placements of the key and the cuts that split its body into
// flushed writes.
type echoPlan struct {
	headers map[string][]string // name -> values, "%s" for the key form
	cuts    []int
}

type echoServer struct {
	mu   sync.Mutex
	plan echoPlan
	got  string // the key of the last request
}

func (u *echoServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	p := u.plan
	key := r.Header.Get("X-Key")
	u.got = key
	u.mu.Unlock()
	forms := keyForms(key)
	for name, vs := range p.headers {
		for i, v := range vs {
			w.Header().Add(name, fmt.Sprintf(v, forms[i%3]))
		}
	}
	body := `{"raw":"` + forms[3] + `","q":"` + forms[1] + `","p":"` + forms[2] + `","slash":"` + forms[4] + `","glued":"` + forms[0] + forms[1] + `"}`
	w.Header().Set("Content-Type", "application/json")
	prev := 0
	for _, c := range p.cuts {
		c = min(max(c, prev), len(body))
		_, _ = io.WriteString(w, body[prev:c])
		w.(http.Flusher).Flush()
		prev = c
	}
	_, _ = io.WriteString(w, body[prev:])
}

// keySecret draws a key with characters that escape differently.
var keySecret = rapid.StringMatching(`[A-Za-z0-9][A-Za-z0-9 +/=&"._-]{8,18}[A-Za-z0-9]`)

// TestPropRelayedHeadersHoldNoKey (a38d8d1): whatever headers an upstream
// answers with, and wherever in them it puts the key (raw, query or path
// escaped, at the start, the end or inside, in several values), no header
// the proxy relays holds it, for any caller.
func TestPropRelayedHeadersHoldNoKey(t *testing.T) {
	e, _ := newFeatureEnv(t)
	up := &echoServer{}
	ts := httptest.NewServer(up)
	t.Cleanup(ts.Close)
	var sv store.Service
	e.do(e.super, "POST", "/api/admin/services", map[string]any{"provider": "generic", "slug": "echoh", "name": "echoh", "base_url": ts.URL, "auth_type": "header", "auth_name": "X-Key"}, 201, &sv)
	_, tok := e.app(map[string]any{"name": "site"})
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	rapid.Check(t, propBudget(15, func(t *rapid.T) {
		secret := keySecret.Draw(t, "secret")
		e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", sv.ID), map[string]any{"keys": []map[string]any{{"secret": secret}}}, 201, nil)
		plan := echoPlan{headers: map[string][]string{}}
		for _, name := range rapid.SliceOfNDistinct(rapid.SampledFrom([]string{"Location", "Link", "X-Debug", "Set-Cookie", "Www-Authenticate", "X-Request-Echo"}), 1, 4, func(s string) string { return s }).Draw(t, "headers") {
			for range rapid.IntRange(1, 3).Draw(t, "values") {
				plan.headers[name] = append(plan.headers[name], rapid.SampledFrom([]string{"%s", "https://api.example.com/next?key=%s", "%s; rel=next", "<https://x.test/%s>", "a%sb"}).Draw(t, "value"))
			}
		}
		if _, ok := plan.headers["Location"]; ok {
			plan.headers["Location"] = plan.headers["Location"][:1]
		}
		up.mu.Lock()
		up.plan = plan
		up.mu.Unlock()
		resp, err := c.Do(tokenReq("GET", e.srv.URL+"/proxy/echoh/x", tok))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		up.mu.Lock()
		got := up.got
		up.mu.Unlock()
		if got == "" {
			t.Fatalf("upstream got no key (status %d)", resp.StatusCode)
		}
		for name, vs := range resp.Header {
			for _, v := range vs {
				if holdsForm(v, got) {
					t.Fatalf("relayed header %s: %q holds key %q", name, v, got)
				}
			}
		}
	}))
}

func tokenReq(method, u, tok string) *http.Request {
	req, _ := http.NewRequest(method, u, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	return req
}

// TestPropEchoedKeyHiddenFromNonLeasers (391f4ba, 2c2d74e): an upstream that
// echoes the key in its body, cut into any flushed chunks, shows no form of
// it to a person share, a proxy only app, a read-only token, or any app on
// a service with handed over keys; an app that may lease the key gets the
// body byte for byte.
func TestPropEchoedKeyHiddenFromNonLeasers(t *testing.T) {
	e, _ := newFeatureEnv(t)
	up := &echoServer{}
	ts := httptest.NewServer(up)
	t.Cleanup(ts.Close)
	var plain, handed store.Service
	for _, s := range []struct {
		slug string
		out  *store.Service
	}{{"echob", &plain}, {"echoho", &handed}} {
		e.do(e.super, "POST", "/api/admin/services", map[string]any{"provider": "generic", "slug": s.slug, "name": s.slug, "base_url": ts.URL, "auth_type": "header", "auth_name": "X-Key", "target_trusted": true}, 201, s.out)
	}
	// echoho holds keys handed over by a trusted peer link: keys go in
	// before the link, since a linked service takes none from this server.
	e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", handed.ID), map[string]any{"keys": []map[string]any{
		{"secret": `ho/a+b=c&d"e-1`}, {"secret": "ho key with spaces 2"}, {"secret": "hoPlainKey000003"}}}, 201, nil)
	if _, err := e.st.DB.Exec(`INSERT INTO peer_links(id, peer_id, peer_url, peer_public_key, remote_share_id, status, prefix, trusted, created_at) VALUES (77, 'peer', 'https://peer.example', 'pk', 'r1', 'active', 'p', 1, 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB.Exec(`UPDATE services SET peer_link_id=77 WHERE id=?`, handed.ID); err != nil {
		t.Fatal(err)
	}
	_, code := e.newPersonShare(map[string]any{"name": "For Dana", "services": []string{"echob"}})
	share, _ := e.redeemProxy(code)
	_, proxyOnly := e.app(map[string]any{"name": "proxy only", "mode": "proxy"})
	leaserID, leaser := e.app(map[string]any{"name": "leaser", "mode": "both"})
	var ro map[string]any
	e.do(e.super, "POST", fmt.Sprintf("/api/admin/apps/%d/tokens", leaserID), map[string]any{"name": "ro", "read_only": true}, 201, &ro)
	readOnly := ro["token"].(string)
	type caller struct {
		name, tok, slug string
		mayRead         bool
	}
	callers := []caller{{"share", share, "echob", false}, {"proxy only", proxyOnly, "echob", false}, {"read-only token", readOnly, "echob", false},
		{"leaser on handed keys", leaser, "echoho", false}, {"leaser", leaser, "echob", true}}
	rapid.Check(t, propBudget(20, func(t *rapid.T) {
		secret := keySecret.Draw(t, "secret")
		e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", plain.ID), map[string]any{"keys": []map[string]any{{"secret": secret}}}, 201, nil)
		cl := rapid.SampledFrom(callers).Draw(t, "caller")
		plan := echoPlan{cuts: rapid.SliceOfN(rapid.IntRange(0, 160), 0, 8).Draw(t, "cuts")}
		for i := 1; i < len(plan.cuts); i++ {
			plan.cuts[i] = max(plan.cuts[i], plan.cuts[i-1])
		}
		if rapid.Bool().Draw(t, "byte at a time") {
			plan.cuts = nil
			for i := 1; i < 200; i++ {
				plan.cuts = append(plan.cuts, i)
			}
		}
		up.mu.Lock()
		up.plan = plan
		up.got = ""
		up.mu.Unlock()
		resp, err := http.DefaultClient.Do(tokenReq("GET", e.srv.URL+"/proxy/"+cl.slug+"/x", cl.tok))
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		body := string(raw)
		up.mu.Lock()
		got := up.got
		up.mu.Unlock()
		if resp.StatusCode != 200 || got == "" {
			t.Fatalf("%s: %d %s", cl.name, resp.StatusCode, body)
		}
		if cl.mayRead {
			forms := keyForms(got)
			want := `{"raw":"` + forms[3] + `","q":"` + forms[1] + `","p":"` + forms[2] + `","slash":"` + forms[4] + `","glued":"` + forms[0] + forms[1] + `"}`
			if body != want {
				t.Fatalf("leaser body changed:\n%s\n%s", body, want)
			}
			return
		}
		if holdsForm(body, got) {
			t.Fatalf("%s read key %q in %s", cl.name, got, body)
		}
		for name, vs := range resp.Header {
			for _, v := range vs {
				if holdsForm(v, got) {
					t.Fatalf("%s read the key in header %s: %q", cl.name, name, v)
				}
			}
		}
	}))
}
