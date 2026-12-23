package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/keyscrub"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// upHits is how many requests the fake SerpAPI has had.
func (e *env) upHits() int {
	e.up.mu.Lock()
	defer e.up.mu.Unlock()
	n := 0
	for _, c := range e.up.hits {
		n += c
	}
	return n
}

// A read-only token sends nothing but GET, HEAD and OPTIONS upstream, by
// any way in: the proxy, the forward proxy and MCP's proxy_request. And it
// never gets a passthrough tunnel to a host that is no service.
func TestPropReadOnlyTokenOnlyReads(t *testing.T) {
	e := newEnv(t)
	e.addKeys(map[string]any{"secret": "rokey001"})
	e.api.Cfg.ForwardPassthrough = true
	id, _ := e.app(map[string]any{"name": "site"})
	e.do(e.super, "PUT", "/api/admin/apps/"+itoa(int(id))+"/mcp", map[string]any{"core": true}, 200, nil)
	ro := e.newAppToken(id, map[string]any{"name": "viewer", "read_only": true}).Token
	fwd := e.proxyClient(ro, nil)
	m := &mcpClient{e: e, tok: ro}
	safe := map[string]bool{"GET": true, "HEAD": true, "OPTIONS": true}
	rapid.Check(t, propBudget(40, func(t *rapid.T) {
		method := rapid.SampledFrom([]string{"GET", "HEAD", "OPTIONS", "POST", "PUT", "PATCH", "DELETE", "post", "Delete"}).Draw(t, "method")
		way := rapid.SampledFrom([]string{"proxy", "forward", "mcp", "connect"}).Draw(t, "way")
		before := e.upHits()
		switch way {
		case "proxy":
			req, _ := http.NewRequest(method, e.srv.URL+"/proxy/serpapi/search.json?q=x", strings.NewReader(`{"a":1}`))
			req.Header.Set("Authorization", "Bearer "+ro)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		case "forward":
			req, _ := http.NewRequest(method, e.upURL+"/search.json?q=x", strings.NewReader(`{"a":1}`))
			if resp, err := fwd.Do(req); err == nil {
				resp.Body.Close()
			}
		case "mcp":
			m.tool("proxy_request", map[string]any{"service": "serpapi", "method": method, "path": "/search.json", "query": map[string]any{"q": "x"}})
		case "connect":
			host := rapid.SampledFrom([]string{"127.0.0.1:443", "203.0.113.7:443", "example.invalid:8443"}).Draw(t, "authority")
			if got := e.connectStatus(ro, host); got != "403" {
				t.Fatalf("read-only CONNECT %s: %s", host, got)
			}
			return
		}
		if sent := e.upHits() - before; !safe[strings.ToUpper(method)] && sent != 0 {
			t.Fatalf("a read-only %s through %s reached the provider %d times", method, way, sent)
		}
	}))
}

// No client that carries a pool key follows a redirect: whatever redirect
// status an upstream sends, the target is never called, and the client
// gets the redirect itself with the key gone from Location.
func TestPropRedirectNeverFollowedWithKey(t *testing.T) {
	e, s := newFeatureEnv(t)
	var hits atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	t.Cleanup(second.Close)
	var mu sync.Mutex
	status := 302
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		st := status
		mu.Unlock()
		// The redirect keeps the query, so a query key rides along.
		w.Header().Set("Location", second.URL+"/landing?"+r.URL.RawQuery)
		w.WriteHeader(st)
	}))
	t.Cleanup(first.Close)
	_, tok := e.app(map[string]any{"name": "x"})
	n := 0
	rapid.Check(t, propBudget(25, func(t *rapid.T) {
		n++
		st := rapid.SampledFrom([]int{301, 302, 303, 307, 308}).Draw(t, "status")
		auth := rapid.SampledFrom([]string{"query", "header"}).Draw(t, "auth")
		mu.Lock()
		status = st
		mu.Unlock()
		slug := fmt.Sprintf("redir-%d", n)
		secret := fmt.Sprintf("redirect-key-%04d-secret", n)
		name := "X-Key"
		if auth == "query" {
			name = "api_key"
		}
		var sv store.Service
		e.do(e.super, "POST", "/api/admin/services", map[string]any{"provider": "generic", "slug": slug, "name": slug, "base_url": first.URL,
			"auth_type": auth, "auth_name": name}, 201, &sv)
		e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", sv.ID), map[string]any{"keys": []map[string]any{{"secret": secret}}}, 201, nil)
		before := hits.Load()
		method := rapid.SampledFrom([]string{"GET", "POST"}).Draw(t, "method")
		// The test's own client must not follow the redirect either.
		noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		req, _ := http.NewRequest(method, e.srv.URL+"/proxy/"+slug+"/go?x=1", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		r, err := noFollow.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if hits.Load() != before {
			t.Fatalf("a %d to another server was followed with the key", st)
		}
		if r.StatusCode != st {
			t.Fatalf("client got %d for an upstream %d", r.StatusCode, st)
		}
		if loc := r.Header.Get("Location"); keyscrub.Contains([]byte(loc), keyscrub.Forms(secret)) {
			t.Fatalf("Location holds the key: %s", loc)
		}
		k := &store.Key{ID: 1, ServiceID: sv.ID}
		c, err := s.upstreamClient(context.Background(), &sv, k)
		if err != nil {
			t.Fatal(err)
		}
		if c.CheckRedirect == nil || !errors.Is(c.CheckRedirect(&http.Request{}, nil), http.ErrUseLastResponse) {
			t.Fatal("the upstream client would follow a redirect")
		}
	}))
}

// inFlight is the number of key slots the pool holds.
func inFlight(s *Server) int {
	n := 0
	for _, c := range s.Pool.InFlight() {
		n += c
	}
	return n
}

// Every key slot a proxied request takes is given back, however the
// upstream answers (2xx, a rotating 429, 5xx, a dropped connection) and
// whenever the client hangs up: the pool holds no slot once the request
// has ended.
func TestPropSlotsReleasedAfterEveryRequest(t *testing.T) {
	e, s := newFeatureEnv(t)
	s.Breakers.Spacing = 0
	up := &seqUp{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		}
		up.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	_, tok := e.app(map[string]any{"name": "x"})
	check := 0
	rapid.Check(t, propBudget(25, func(t *rapid.T) {
		check++
		slug := fmt.Sprintf("slot-%d", check)
		var sv store.Service
		e.do(e.super, "POST", "/api/admin/services", map[string]any{"provider": "generic", "slug": slug, "name": slug, "base_url": ts.URL,
			"auth_type": "header", "auth_name": "X-Key", "max_attempts": 4}, 201, &sv)
		plan := map[string]string{}
		var keys []map[string]any
		for j := range rapid.IntRange(1, 3).Draw(t, "keys") {
			k := fmt.Sprintf("%s-k%d", slug, j)
			plan[k] = rapid.SampledFrom([]string{"refuse", "drop", "fail", "ok"}).Draw(t, "behavior")
			keys = append(keys, map[string]any{"secret": k, "max_concurrency": rapid.IntRange(0, 2).Draw(t, "concurrency")})
		}
		e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", sv.ID), map[string]any{"keys": keys}, 201, nil)
		up.mu.Lock()
		if up.plan == nil {
			up.plan = map[string]string{}
		}
		for k, v := range plan {
			up.plan[k] = v
		}
		up.log = nil
		up.mu.Unlock()
		path := rapid.SampledFrom([]string{"/thing", "/thing", "/slow"}).Draw(t, "path")
		method := rapid.SampledFrom([]string{"GET", "POST"}).Draw(t, "method")
		ctx, cancel := context.WithCancel(context.Background())
		if path == "/slow" {
			time.AfterFunc(time.Duration(rapid.IntRange(0, 100).Draw(t, "hang up ms"))*time.Millisecond, cancel)
		}
		req, _ := http.NewRequestWithContext(ctx, method, e.srv.URL+"/proxy/"+slug+path, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		cancel()
		deadline := time.Now().Add(3 * time.Second)
		for inFlight(s) != 0 {
			if time.Now().After(deadline) {
				t.Fatalf("%d slots still held after %s %s (plan %v)", inFlight(s), method, path, plan)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}))
}
