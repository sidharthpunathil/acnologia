package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/keyscrub"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// propBudget runs prop in full for the first n of rapid's checks and skips
// the rest, so a property that sends requests through a whole server stays
// fast. Once a check fails, every later one runs in full, so rapid can
// shrink and replay the failure.
func propBudget(n int, prop func(*rapid.T)) func(*rapid.T) {
	var runs atomic.Int32
	var failed atomic.Bool
	return func(t *rapid.T) {
		if !failed.Load() && runs.Add(1) > int32(n) {
			return
		}
		defer func() {
			if t.Failed() {
				failed.Store(true)
			}
		}()
		prop(t)
	}
}

// No Acnologia token reaches the provider, wherever and however the client
// put it, and no client value rides along under a name the credential owns.
func TestPropUpstreamCarriesNoAppToken(t *testing.T) {
	spec := providers.Spec{BaseURL: "https://api.example.com", Auth: providers.Auth{Type: providers.AuthOAuth2, Name: "Authorization",
		Fields: []providers.AuthField{
			{Key: "developer_token", In: "header", Name: "Developer-Token", Optional: true},
			{Key: "tenant", In: "query", Name: "tenant", Optional: true},
		}}}
	providers.Set("prop-oauth", &spec)
	t.Cleanup(func() { providers.Remove("prop-oauth") })
	type authCase struct {
		sv     store.Service
		secret string
	}
	cases := []authCase{
		{store.Service{Provider: "generic", AuthType: "header", AuthName: "X-Key"}, "pool-key-123"},
		{store.Service{Provider: "generic", AuthType: "bearer", AuthName: "Authorization"}, "pool-key-123"},
		{store.Service{Provider: "generic", AuthType: "basic", AuthName: "Authorization"}, "login:pool-key-123"},
		{store.Service{Provider: "generic", AuthType: "query", AuthName: "key"}, "pool-key-123"},
		{store.Service{Provider: "prop-oauth", AuthType: providers.AuthOAuth2, AuthName: "Authorization"}, `{"access_token":"pool-key-123"}`},
	}
	rapid.Check(t, func(t *rapid.T) {
		c := rapid.SampledFrom(cases).Draw(t, "auth")
		sv := c.sv
		sv.BaseURL = "https://api.example.com/v1"
		prefix := rapid.SampledFrom([]string{store.AppTokenPrefix, "cog_", oauthAccessPrefix}).Draw(t, "prefix")
		tok := prefix + rapid.StringMatching(`[A-Za-z0-9_-]{32,40}`).Draw(t, "token")
		scheme := rapid.SampledFrom([]string{"Bearer", "bearer", "BEARER", "beArer"}).Draw(t, "scheme")
		auths := rapid.SliceOfN(rapid.SampledFrom([]string{
			scheme + " " + tok, "Basic Y2xpZW50OnZhbA==", "Token client-auth", scheme + "  " + tok + " ",
		}), 0, 3).Draw(t, "authorization")
		r := httptest.NewRequest("POST", "https://acn.local/proxy/svc/things?other=1", nil)
		q := r.URL.Query()
		// The request authenticates with tok one of the ways the server
		// reads it, and may carry it in other places too.
		switch rapid.SampledFrom([]string{"authorization", "header", "param"}).Draw(t, "authenticates by") {
		case "authorization":
			auths = append([]string{"Bearer " + tok}, auths...)
		case "header":
			r.Header.Set("X-Acnologia-Token", tok)
		case "param":
			q.Set(tokenParam, tok)
		}
		for _, v := range auths {
			r.Header.Add("Authorization", v)
		}
		if rapid.Bool().Draw(t, "echo header") {
			r.Header.Set("X-Note", "from "+tok)
		}
		auth := serviceAuth(&sv)
		owned := map[string]bool{}
		for _, n := range auth.HeaderNames() {
			r.Header.Add(n, "client-owned")
			owned[http.CanonicalHeaderKey(n)] = true
		}
		for _, n := range auth.QueryNames() {
			q.Set(n, "client-owned")
		}
		r.URL.RawQuery = q.Encode()

		req, err := buildUpstream(context.Background(), r, &sv, "things", nil, c.secret)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(req.URL.String(), tok) {
			t.Fatalf("app token in the upstream URL %s", req.URL)
		}
		for k, vs := range req.Header {
			for _, v := range vs {
				if strings.Contains(v, tok) {
					t.Fatalf("app token reached the provider in %s: %q", k, v)
				}
				if owned[http.CanonicalHeaderKey(k)] && v == "client-owned" {
					t.Fatalf("client value under the credential's header %s", k)
				}
			}
		}
		for _, n := range auth.QueryNames() {
			if req.URL.Query().Get(n) == "client-owned" {
				t.Fatalf("client value under the credential's query param %s", n)
			}
		}
		if req.URL.Query().Get("other") != "1" {
			t.Fatalf("an ordinary query param was lost: %s", req.URL)
		}
	})
}

// dotResolve is how a lenient upstream reads a wire path: decoded once,
// split on / and \, ;parameters cut, dot segments resolved.
func dotResolve(wire string) []string {
	dec, err := url.PathUnescape(wire)
	if err != nil {
		dec = wire
	}
	var out []string
	for _, p := range strings.FieldsFunc(dec, func(c rune) bool { return c == '/' || c == '\\' }) {
		p, _, _ = strings.Cut(p, ";")
		switch p {
		case "", ".":
		case "..":
			if len(out) > 0 {
				out = out[:len(out)-1]
			}
		default:
			out = append(out, p)
		}
	}
	return out
}

// A proxied path stays below the service's base path however an upstream
// splits, decodes or cuts it, or is refused.
func TestPropUpstreamPathStaysUnderBase(t *testing.T) {
	t.Parallel()
	const base = "https://api.example.com/v1/projects/123"
	baseSegs := []string{"v1", "projects", "123"}
	piece := rapid.SampledFrom([]string{".", "..", "%2F", "%2f", "%5C", "%5c", `\`, ";", "a", "b", "%2e", "%2E", "x;y"})
	rapid.Check(t, func(t *rapid.T) {
		segs := rapid.SliceOfN(rapid.SliceOfN(piece, 1, 4), 1, 5).Draw(t, "segments")
		parts := make([]string, len(segs))
		for i, s := range segs {
			parts[i] = strings.Join(s, "")
		}
		raw := strings.Join(parts, "/")
		got, err := upstreamURL(base, raw, nil)
		if err != nil {
			if !errors.Is(err, errBadProxyPath) {
				t.Fatalf("unexpected error %v", err)
			}
			if !strings.ContainsAny(raw, ".%") {
				t.Fatalf("a path with no dot or escape was refused: %q", raw)
			}
			return
		}
		u, _ := url.Parse(got)
		res := dotResolve(u.EscapedPath())
		if len(res) < len(baseSegs) {
			t.Fatalf("%q escaped the base: wire %s reads as /%s", raw, u.EscapedPath(), strings.Join(res, "/"))
		}
		for i, s := range baseSegs {
			if res[i] != s {
				t.Fatalf("%q escaped the base: wire %s reads as /%s", raw, u.EscapedPath(), strings.Join(res, "/"))
			}
		}
	})
}

// oauthChargeUp serves /api/charge for the fake OAuth provider: a dead token
// gets a 401, a live one runs the charge and then answers or drops the
// connection as the plan says.
type oauthChargeUp struct {
	f    *fakeOAuth
	mu   sync.Mutex
	plan []string
	ran  atomic.Int32
}

func (u *oauthChargeUp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/charge" {
		u.f.serve(w, r)
		return
	}
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	u.f.mu.Lock()
	live := u.f.access[tok]
	u.f.mu.Unlock()
	if !live {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"error":{"code":401,"status":"UNAUTHENTICATED"}}`))
		return
	}
	n := int(u.ran.Add(1))
	u.mu.Lock()
	do := "ok"
	if n <= len(u.plan) {
		do = u.plan[n-1]
	}
	u.mu.Unlock()
	_, _ = io.ReadAll(r.Body)
	if do == "drop" {
		if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
			conn.Close()
		}
		return
	}
	_, _ = w.Write([]byte(`{"charged":true}`))
}

// The 401 retry of an OAuth key never runs a request that may not be
// repeated twice: a retry lost after it reached the provider ends the
// request with a 502 instead of moving to the next key.
func TestPropOAuthRetryRunsOnce(t *testing.T) {
	f := &fakeOAuth{codes: map[string]string{}, refresh: map[string]bool{}, access: map[string]bool{}, account: "ana@example.com"}
	up := &oauthChargeUp{f: f}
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
	_, tok := o.app(map[string]any{"name": "x"})
	rapid.Check(t, propBudget(25, func(t *rapid.T) {
		plan := rapid.SliceOfN(rapid.SampledFrom([]string{"ok", "drop"}), 1, 3).Draw(t, "plan")
		method := rapid.SampledFrom([]string{"POST", "PUT", "GET"}).Draw(t, "method")
		// Every access token was revoked early: each key's first try is a
		// 401, refreshed and sent again.
		f.mu.Lock()
		f.access = map[string]bool{}
		f.mu.Unlock()
		up.mu.Lock()
		up.plan = plan
		up.mu.Unlock()
		up.ran.Store(0)
		req, _ := http.NewRequest(method, o.srv.URL+"/proxy/fakeo/api/charge", strings.NewReader(`{"amount":1}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		ran := int(up.ran.Load())
		if method != "GET" && ran > 1 {
			t.Fatalf("%s ran %d times (plan %v): %d %s", method, ran, plan, resp.StatusCode, body)
		}
		if method != "GET" && ran == 1 && plan[0] == "drop" && resp.StatusCode != 502 {
			t.Fatalf("%s lost after it ran must answer 502, got %d %s", method, resp.StatusCode, body)
		}
	}))
}

// relayUp answers each key as the plan says: refuse (429, did nothing), ok,
// fail (500) or drop (read the request, then close the connection).
type relayUp struct {
	mu   sync.Mutex
	plan map[string]string
	ran  atomic.Int32
}

func (u *relayUp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	do := u.plan[r.Header.Get("X-Key")]
	u.mu.Unlock()
	if do == "refuse" {
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":"slow"}`))
		return
	}
	u.ran.Add(1)
	_, _ = io.ReadAll(r.Body)
	switch do {
	case "drop":
		if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
			conn.Close()
		}
	case "fail":
		w.WriteHeader(500)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	default:
		_, _ = w.Write([]byte(`{"ok":true}`))
	}
}

// The answer to a request that may not be repeated reflects the last
// attempt that may have run: never an earlier refusal, which would tell
// the caller it is safe to send it again. And it runs at most once.
func TestPropRelayAfterPossibleRun(t *testing.T) {
	e, _ := newFeatureEnv(t)
	up := &relayUp{plan: map[string]string{}}
	ts := httptest.NewServer(up)
	t.Cleanup(ts.Close)
	_, tok := e.app(map[string]any{"name": "x"})
	check := 0
	rapid.Check(t, propBudget(30, func(t *rapid.T) {
		check++
		nsv := rapid.IntRange(1, 3).Draw(t, "services")
		var slugs []string
		plan := map[string]string{}
		for i := range nsv {
			slug := fmt.Sprintf("relay-%d-%d", check, i)
			var sv store.Service
			e.do(e.super, "POST", "/api/admin/services", map[string]any{"provider": "generic", "slug": slug, "name": slug, "base_url": ts.URL,
				"auth_type": "header", "auth_name": "X-Key"}, 201, &sv)
			var keys []map[string]any
			for j := range rapid.IntRange(1, 3).Draw(t, "keys") {
				k := fmt.Sprintf("%s-k%d", slug, j)
				plan[k] = rapid.SampledFrom([]string{"refuse", "refuse", "ok", "fail", "drop"}).Draw(t, "behavior")
				keys = append(keys, map[string]any{"secret": k})
			}
			e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", sv.ID), map[string]any{"keys": keys}, 201, nil)
			slugs = append(slugs, slug)
		}
		target := slugs[0]
		if nsv > 1 {
			target = fmt.Sprintf("relay-%d-g", check)
			groupOf(e, target, slugs...)
		}
		up.mu.Lock()
		up.plan = plan
		up.mu.Unlock()
		up.ran.Store(0)
		r, body := callBody(e.t, e, "POST", "/proxy/"+target+"/charge", tok, `{"amount":1}`)
		ran := up.ran.Load()
		if ran > 1 {
			t.Fatalf("a POST ran %d times (plan %v): %d %s", ran, plan, r.StatusCode, body)
		}
		if ran == 1 && r.StatusCode == 429 {
			t.Fatalf("a POST that may have run was answered with an earlier refusal (plan %v): %s", plan, body)
		}
	}))
}

// A provider that goes quiet in the middle of an error answer is cut off
// after proxyIdleTimeout, so it cannot hold the key's slot.
func TestPropErrorBodyIdleReleasesSlot(t *testing.T) {
	old := proxyIdleTimeout
	proxyIdleTimeout = 150 * time.Millisecond
	t.Cleanup(func() { proxyIdleTimeout = old })
	e, _ := newFeatureEnv(t)
	var mu sync.Mutex
	prefix := ""
	stall := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		p := prefix
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(stallStatus(r))
		_, _ = io.WriteString(w, p)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	t.Cleanup(stall.Close)
	_, tok := e.app(map[string]any{"name": "x"})
	check := 0
	rapid.Check(t, propBudget(8, func(t *rapid.T) {
		check++
		p := rapid.StringMatching(`\{"error":[a-z ]{0,80}`).Draw(t, "prefix")
		status := rapid.SampledFrom([]int{400, 404, 500, 502}).Draw(t, "status")
		mu.Lock()
		prefix = p
		mu.Unlock()
		slug := fmt.Sprintf("stall-%d", check)
		var sv store.Service
		e.do(e.super, "POST", "/api/admin/services", map[string]any{"provider": "generic", "slug": slug, "name": slug, "base_url": stall.URL,
			"auth_type": "header", "auth_name": "X-Key", "max_attempts": 1}, 201, &sv)
		e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", sv.ID), map[string]any{"keys": []map[string]any{{"secret": slug + "-key"}}}, 201, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", e.srv.URL+"/proxy/"+slug+"/x?status="+itoa(status), nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		start := time.Now()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("no answer after %v: %v", time.Since(start), err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if took := time.Since(start); took > proxyIdleTimeout+time.Second || resp.StatusCode != status {
			t.Fatalf("answer %d after %v, want %d within the idle timeout", resp.StatusCode, took, status)
		}
	}))
}

// stallStatus is the status a stalling upstream answers with, from ?status.
func stallStatus(r *http.Request) int {
	var n int
	if _, err := fmt.Sscan(r.URL.Query().Get("status"), &n); err != nil || n < 100 {
		return 500
	}
	return n
}

// An error body relayed to a caller that may not read the key, and the
// message classified from it, never hold a piece of the key, wherever the
// read limit or a stalled upstream cuts the body.
func TestPropErrorBodyNeverLeaksKeyPart(t *testing.T) {
	t.Parallel()
	prov := providers.Get("generic")
	rapid.Check(t, func(t *rapid.T) {
		secret := rapid.StringMatching(`sk-[A-Za-z0-9/+]{16,40}`).Draw(t, "secret")
		forms := keyscrub.Forms(secret)
		limit := rapid.IntRange(64, 1024).Draw(t, "limit")
		// Padding puts the key across the read limit or the message cut.
		at := rapid.OneOf(rapid.IntRange(max(0, limit-len(secret)-30), limit), rapid.IntRange(250, 320)).Draw(t, "key at")
		const head = `{"error":{"message":"`
		pad := strings.Repeat(".", max(0, at-len(head)))
		body := head + pad + secret + `"}}` + strings.Repeat(".", rapid.IntRange(0, 64).Draw(t, "tail"))
		var r io.Reader = strings.NewReader(body)
		if rapid.Bool().Draw(t, "stalls") {
			// The upstream went quiet part way: the read ends in an error.
			r = io.MultiReader(strings.NewReader(body[:rapid.IntRange(0, len(body)).Draw(t, "cut")]), errReader{})
		}
		_, scrubbed := readErrorBody(r, forms, limit)
		msg := keyscrub.Text(prov.Classify(400, http.Header{}, scrubbed).Message, secret)
		for _, f := range forms {
			for i := 0; i+8 <= len(f); i++ {
				w := f[i : i+8]
				if bytes.Contains(scrubbed, w) {
					t.Fatalf("relayed body holds key part %q: %q", w, scrubbed)
				}
				if strings.Contains(msg, string(w)) {
					t.Fatalf("message holds key part %q: %q", w, msg)
				}
			}
		}
	})
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, context.Canceled }

// cancelAfterAnswer is an upstream transport that answers, then waits for
// the client's request to be cancelled before handing the answer over, so
// the proxy reads the answer after its client hung up.
type cancelAfterAnswer struct {
	remaining atomic.Int64
	hangUp    func()
}

func (c *cancelAfterAnswer) RoundTrip(req *http.Request) (*http.Response, error) {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("X-RateLimit-Remaining", itoa(int(c.remaining.Load())))
	c.hangUp()
	select {
	case <-req.Context().Done():
	case <-time.After(2 * time.Second):
	}
	return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
}

// The quota a successful answer reports lands on the key even when the
// client hung up before the proxy read it.
func TestPropOKVerdictOutlivesClient(t *testing.T) {
	e, s := newFeatureEnv(t)
	spec := providers.Spec{BaseURL: "https://quota.example", Auth: providers.Auth{Type: "header", Name: "X-Key"},
		Quota: providers.QuotaInfo{Headers: &providers.QuotaHeaders{Remaining: "X-RateLimit-Remaining"}}}
	raw, _ := json.Marshal(spec)
	if _, err := e.st.SaveProvider(context.Background(), &store.Provider{Slug: "quota-test", Name: "Quota", Status: "active", Source: "custom", Spec: raw}, "test", "test"); err != nil {
		t.Fatal(err)
	}
	providers.Set("quota-test", &spec)
	t.Cleanup(func() { providers.Remove("quota-test") })
	_, sv := e.upstream("quota", map[string]any{"provider": "quota-test", "base_url": "https://quota.example"}, "q1")
	_, tok := e.app(map[string]any{"name": "x"})
	rt := &cancelAfterAnswer{}
	s.UpClient = &http.Client{Transport: rt}
	var keyID int64
	last := int64(-1)
	rapid.Check(t, propBudget(15, func(t *rapid.T) {
		n := rapid.Int64Range(1, 1_000_000).Draw(t, "remaining")
		if n == last {
			n++
		}
		last = n
		rt.remaining.Store(n)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rt.hangUp = cancel
		req, _ := http.NewRequestWithContext(ctx, "GET", e.srv.URL+"/proxy/quota/v1/thing", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
		if keyID == 0 {
			ks, err := e.st.ListKeys(context.Background(), sv.ID, true)
			if err != nil || len(ks) != 1 {
				t.Fatalf("keys %v %v", ks, err)
			}
			keyID = ks[0].ID
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			k, err := e.st.GetKey(context.Background(), keyID)
			if err == nil && k.QuotaRemaining != nil && *k.QuotaRemaining == n {
				return
			}
			if time.Now().After(deadline) {
				got := "none"
				if err == nil && k.QuotaRemaining != nil {
					got = itoa(int(*k.QuotaRemaining))
				}
				t.Fatalf("the answer's quota %d never reached the key (has %s)", n, got)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}))
}

// A request bound to a key (by its X-Acnologia-Key-Affinity value) is only
// ever served by that key, or answered 503 key_unavailable_for_resource,
// in a group too, whatever keys are turned off and on.
func TestPropAffinityBindsAcrossGroup(t *testing.T) {
	e, _ := newFeatureEnv(t)
	ts := httptest.NewServer(&scripted{hits: map[string]int{}})
	t.Cleanup(ts.Close)
	_, tok := e.app(map[string]any{"name": "x"})
	check := 0
	rapid.Check(t, propBudget(20, func(t *rapid.T) {
		check++
		var slugs []string
		for i := range rapid.IntRange(2, 3).Draw(t, "members") {
			slug := fmt.Sprintf("aff-%d-%d", check, i)
			var sv store.Service
			e.do(e.super, "POST", "/api/admin/services", map[string]any{"provider": "generic", "slug": slug, "name": slug, "base_url": ts.URL,
				"auth_type": "header", "auth_name": "X-Key"}, 201, &sv)
			var keys []map[string]any
			for j := range rapid.IntRange(1, 2).Draw(t, "keys") {
				keys = append(keys, map[string]any{"secret": fmt.Sprintf("%s-k%d", slug, j)})
			}
			e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", sv.ID), map[string]any{"keys": keys}, 201, nil)
			slugs = append(slugs, slug)
		}
		group := fmt.Sprintf("aff-%d-g", check)
		strategy := rapid.SampledFrom([]string{"priority", "round_robin"}).Draw(t, "strategy")
		e.do(e.super, "POST", "/api/admin/groups", map[string]any{"slug": group, "name": group, "members": slugs, "strategy": strategy}, 201, nil)

		bound := map[string]string{} // affinity value -> key id
		var seen, off []string
		for range rapid.IntRange(3, 12).Draw(t, "steps") {
			switch act := rapid.SampledFrom([]string{"call", "call", "disable", "enable"}).Draw(t, "action"); {
			case act == "disable" && len(seen) > 0:
				id := rapid.SampledFrom(seen).Draw(t, "disable key")
				e.do(e.super, "PATCH", "/api/admin/keys/"+id, map[string]any{"status": "disabled"}, 200, nil)
				off = append(off, id)
			case act == "enable" && len(off) > 0:
				id := rapid.SampledFrom(off).Draw(t, "enable key")
				e.do(e.super, "PATCH", "/api/admin/keys/"+id, map[string]any{"status": "active"}, 200, nil)
			default:
				v := rapid.SampledFrom([]string{"s1", "s2"}).Draw(t, "value")
				r, body := call(e.t, e, "GET", "/proxy/"+group+"/chat", tok, affinityHeader, v)
				key := r.Header.Get("X-Acnologia-Key-Id")
				want, isBound := bound[v]
				switch {
				case isBound && r.StatusCode == 200 && key != want:
					t.Fatalf("value %s is bound to key %s but key %s served it", v, want, key)
				case isBound && r.StatusCode != 200 && !(r.StatusCode == 503 && strings.Contains(body, "key_unavailable_for_resource")):
					t.Fatalf("value %s bound to key %s: %d %s", v, want, r.StatusCode, body)
				case !isBound && r.StatusCode == 200:
					bound[v] = key
					seen = append(seen, key)
				}
			}
		}
	}))
}
