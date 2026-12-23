package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// oauthEchoUp serves /api/echo for the fake OAuth provider: a dead token
// gets a 401 that quotes it, a live one a 200 that quotes it. It remembers
// every token it was sent.
type oauthEchoUp struct {
	f    *fakeOAuth
	mu   sync.Mutex
	seen map[string]bool
}

func (u *oauthEchoUp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/echo" {
		u.f.serve(w, r)
		return
	}
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	u.mu.Lock()
	u.seen[tok] = true
	u.mu.Unlock()
	u.f.mu.Lock()
	live := u.f.access[tok]
	u.f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if !live {
		w.WriteHeader(401)
		_, _ = fmt.Fprintf(w, `{"error":{"code":401,"message":"token %s expired","status":"UNAUTHENTICATED"}}`, tok)
		return
	}
	_, _ = fmt.Fprintf(w, `{"you":%q}`, tok)
}

// The secret the proxy scrubs is the one it sent: an OAuth key whose token
// was refreshed and sent again between attempts never reaches a proxy only
// app, in the answer or in any event, whether the provider took the token
// or quoted it in its refusal.
func TestPropOAuthWireSecretScrubbed(t *testing.T) {
	f := &fakeOAuth{codes: map[string]string{}, refresh: map[string]bool{}, access: map[string]bool{}, account: "ana@example.com"}
	up := &oauthEchoUp{f: f, seen: map[string]bool{}}
	f.srv = httptest.NewServer(up)
	t.Cleanup(f.srv.Close)
	o := newOAuthEnvOn(t, f)
	o.setClient()
	for _, acct := range []string{"ana@example.com", "bob@example.com"} {
		f.mu.Lock()
		f.account = acct
		f.mu.Unlock()
		if done := o.connect(t, o.path("/oauth/connect"), map[string]any{}); done.Status != "done" {
			t.Fatalf("connect %s: %+v", acct, done)
		}
	}
	_, tok := o.app(map[string]any{"name": "proxy only", "mode": "proxy"})
	rapid.Check(t, propBudget(20, func(t *rapid.T) {
		if rapid.Bool().Draw(t, "revoke every access token") {
			f.mu.Lock()
			f.access = map[string]bool{}
			f.mu.Unlock()
		}
		r, body := call(o.t, o.env, "GET", "/proxy/fakeo/api/echo", tok)
		up.mu.Lock()
		seen := make([]string, 0, len(up.seen))
		for s := range up.seen {
			if len(s) >= 8 {
				seen = append(seen, s)
			}
		}
		up.mu.Unlock()
		evs, _ := o.st.ListEvents(context.Background(), store.EventFilter{ServiceID: o.svc, Limit: 20})
		for _, s := range seen {
			if strings.Contains(body, s) {
				t.Fatalf("a proxy only app got a token the provider was sent (%d): %s", r.StatusCode, body)
			}
			for _, ev := range evs {
				if strings.Contains(ev.Detail, s) {
					t.Fatalf("event %q holds a token the provider was sent", ev.Detail)
				}
			}
		}
	}))
}

// The forward proxy relays plain HTTP only to service hosts: a request for
// any other host, by absolute URI or Host header, gets 403 not_a_service
// and never reaches that host; and a tunnel to a host that is no service
// goes only to public addresses on 443 or 8443, so a local one is refused
// even with passthrough on.
func TestPropForwardProxyIsNoOpenRelay(t *testing.T) {
	e := newEnv(t)
	e.addKeys(map[string]any{"secret": "fwdkey01"})
	var otherHits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { otherHits.Add(1) }))
	t.Cleanup(other.Close)
	_, tok := e.app(map[string]any{"name": "fwd", "mode": "proxy"})
	otherHost := strings.TrimPrefix(other.URL, "http://")
	rapid.Check(t, propBudget(40, func(t *rapid.T) {
		e.api.Cfg.ForwardPassthrough = rapid.Bool().Draw(t, "passthrough")
		switch rapid.SampledFrom([]string{"plain", "connect"}).Draw(t, "kind") {
		case "plain":
			host := rapid.SampledFrom([]string{otherHost, "localhost:" + strings.Split(otherHost, ":")[1], "example.invalid", "169.254.169.254"}).Draw(t, "host")
			method := rapid.SampledFrom([]string{"GET", "POST", "DELETE"}).Draw(t, "method")
			before := otherHits.Load()
			req, _ := http.NewRequest(method, "http://"+host+"/anything?x=1", nil)
			resp, err := e.proxyClient(tok, nil).Do(req)
			if err != nil {
				t.Fatalf("%s %s: %v", method, host, err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 403 || !strings.Contains(string(b), "not_a_service") {
				t.Fatalf("plain %s to %s through the forward proxy: %d %s", method, host, resp.StatusCode, b)
			}
			if otherHits.Load() != before {
				t.Fatalf("the forward proxy relayed %s to %s", method, host)
			}
		case "connect":
			authority := rapid.SampledFrom([]string{otherHost, "127.0.0.1:443", "10.0.0.1:443", "169.254.169.254:443", "203.0.113.5:22"}).Draw(t, "authority")
			before := otherHits.Load()
			if got := e.connectStatus(tok, authority); got == "200" {
				t.Fatalf("CONNECT %s (passthrough %v) opened a tunnel", authority, e.api.Cfg.ForwardPassthrough)
			}
			if otherHits.Load() != before {
				t.Fatalf("CONNECT %s reached the other host", authority)
			}
		}
	}))
}

// A hidden key serves an app only when the app may lease hidden keys and a
// superadmin confirmed the service's target; otherwise only the visible
// keys serve, or the request is refused, whatever the order of trust and
// grant changes.
func TestPropHiddenKeyNeedsGrantAndTrust(t *testing.T) {
	e, _ := newFeatureEnv(t)
	up, sv := e.upstream("hid", nil)
	e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", sv.ID), map[string]any{"keys": []map[string]any{{"secret": "hidden-key-1", "hidden": true}}}, 201, nil)
	appID, tok := e.app(map[string]any{"name": "x"})
	visible := false
	rapid.Check(t, propBudget(40, func(t *rapid.T) {
		grant := rapid.Bool().Draw(t, "lease_hidden")
		trust := rapid.Bool().Draw(t, "target_trusted")
		e.do(e.super, "PATCH", "/api/admin/apps/"+itoa(int(appID)), map[string]any{"lease_hidden": grant}, 200, nil)
		e.do(e.super, "PATCH", fmt.Sprintf("/api/admin/services/%d", sv.ID), map[string]any{"target_trusted": trust}, 200, nil)
		if !visible && rapid.Bool().Draw(t, "add a visible key") {
			e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", sv.ID), map[string]any{"keys": []map[string]any{{"secret": "visible-key-1"}}}, 201, nil)
			visible = true
		}
		before := up.hitsFor("hidden-key-1")
		r, body := call(e.t, e, "GET", "/proxy/hid/x", tok)
		used := up.hitsFor("hidden-key-1") - before
		if used > 0 && !(grant && trust) {
			t.Fatalf("the hidden key served (lease_hidden %v, trusted %v): %d %s", grant, trust, r.StatusCode, body)
		}
		if grant && trust && !visible && r.StatusCode != 200 {
			t.Fatalf("granted and trusted, the hidden key did not serve: %d %s", r.StatusCode, body)
		}
	}))
}

// Requests with one Idempotency-Key that race each other run upstream at
// most once: every answer is the one stored answer (replayed) or a refusal
// to run alongside, never a second run.
func TestPropIdempotentRaceRunsOnce(t *testing.T) {
	e, _ := newFeatureEnv(t)
	up, _ := e.upstream("once", nil, "once-key-1")
	up.answer = func(string, *http.Request) (int, map[string]string, string) {
		time.Sleep(20 * time.Millisecond)
		return 200, nil, fmt.Sprintf(`{"at":%d}`, time.Now().UnixNano())
	}
	_, tok := e.app(map[string]any{"name": "x"})
	check := 0
	rapid.Check(t, propBudget(15, func(t *rapid.T) {
		check++
		n := rapid.IntRange(2, 12).Draw(t, "racers")
		key := fmt.Sprintf("race-%d", check)
		before := up.total.Load()
		var wg sync.WaitGroup
		var mu sync.Mutex
		bodies := map[string]int{}
		codes := map[int]int{}
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, b := callBody(e.t, e, "POST", "/proxy/once/pay", tok, `{"a":1}`, "Idempotency-Key", key)
				mu.Lock()
				codes[r.StatusCode]++
				if r.StatusCode == 200 {
					bodies[b]++
				}
				mu.Unlock()
			}()
		}
		wg.Wait()
		if ran := up.total.Load() - before; ran > 1 {
			t.Fatalf("%d racers with one key ran upstream %d times (codes %v)", n, ran, codes)
		}
		if len(bodies) > 1 {
			t.Fatalf("racers got %d different answers: %v", len(bodies), bodies)
		}
		for c := range codes {
			if c != 200 && c != 409 && c != 425 && c != 429 {
				t.Fatalf("a racer got %d (codes %v)", c, codes)
			}
		}
	}))
}

// A member's GETs under /api/admin never return secret material: no pool
// key, webhook secret or egress password shows in any answer, whatever
// route and ids it asks for.
func TestPropMemberReadsNoSecrets(t *testing.T) {
	e := newEnv(t)
	e.addKeys(map[string]any{"secret": "pool-plaintext-key-7781"})
	e.do(e.super, "POST", "/api/admin/webhooks", map[string]any{"name": "h", "url": "https://hooks.example.com/path-secret-5521", "secret": "hook-signing-secret-9931",
		"events": []string{"key.invalid"}}, 201, nil)
	e.do(e.super, "POST", "/api/admin/egress", map[string]any{"name": "eg", "url": "http://user:egress-pass-4417@proxy.example.com:8080"}, 201, nil)
	e.do(e.super, "POST", "/api/admin/users", map[string]any{"email": "m@x.io", "password": "memberpass12", "role": "member"}, 201, nil)
	member := client()
	e.do(member, "POST", "/api/auth/login", map[string]any{"email": "m@x.io", "password": "memberpass12"}, 200, nil)
	secrets := []string{"pool-plaintext-key-7781", "path-secret-5521", "hook-signing-secret-9931", "egress-pass-4417"}
	var gets []string
	_ = chi.Walk(e.api.Router().(*chi.Mux), func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		// Streams (events, chat) never end on their own.
		if method == "GET" && strings.HasPrefix(pattern, "/api/admin/") && !strings.Contains(pattern, "stream") {
			gets = append(gets, pattern)
		}
		return nil
	})
	if len(gets) < 20 {
		t.Fatalf("only %d admin GET routes", len(gets))
	}
	rapid.Check(t, func(t *rapid.T) {
		p := fillParams(rapid.SampledFrom(gets).Draw(t, "route"), rapid.SampledFrom([]string{"1", "2", "serpapi"}).Draw(t, "id"))
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", e.srv.URL+p, nil)
		resp, err := member.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		for _, s := range secrets {
			if strings.Contains(string(b), s) {
				t.Fatalf("member GET %s (%d) holds %q", p, resp.StatusCode, s)
			}
		}
	})
}
