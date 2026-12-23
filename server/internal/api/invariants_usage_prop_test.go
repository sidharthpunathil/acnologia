package api

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// A stored answer is replayed only for the same app, token, service,
// method, path, query and Idempotency-Key, and only with the same body: a
// second request that differs in any one of them is never answered with
// Idempotent-Replayed (another body gets 422). The same request again is.
func TestPropReplayOnlyForSameRequest(t *testing.T) {
	e, _ := newFeatureEnv(t)
	upA, _ := e.upstream("idem-a", nil, "ka1")
	upB, _ := e.upstream("idem-b", nil, "kb1")
	answer := func(_ string, r *http.Request) (int, map[string]string, string) {
		return 200, nil, fmt.Sprintf(`{"at":%d}`, time.Now().UnixNano())
	}
	upA.answer, upB.answer = answer, answer
	app1, tok1 := e.app(map[string]any{"name": "one"})
	tok1b := e.newAppToken(app1, map[string]any{"name": "second"}).Token
	_, tok2 := e.app(map[string]any{"name": "two"})
	type req struct{ tok, slug, method, path, query, key, body string }
	send := func(q req) (*http.Response, string) {
		return callBody(e.t, e, q.method, "/proxy/"+q.slug+q.path+"?"+q.query, q.tok, q.body, "Idempotency-Key", q.key)
	}
	check := 0
	rapid.Check(t, propBudget(40, func(t *rapid.T) {
		check++
		a := req{tok1, "idem-a", "POST", "/charge", "x=1", fmt.Sprintf("key-%d", check), `{"amount":1}`}
		r1, b1 := send(a)
		if r1.StatusCode != 200 || r1.Header.Get("Idempotent-Replayed") != "" {
			t.Fatalf("first request: %d %v %s", r1.StatusCode, r1.Header, b1)
		}
		b := a
		dim := rapid.SampledFrom([]string{"none", "app", "token", "slug", "method", "path", "query", "key", "body"}).Draw(t, "differs in")
		switch dim {
		case "app":
			b.tok = tok2
		case "token":
			b.tok = tok1b
		case "slug":
			b.slug = "idem-b"
		case "method":
			b.method = rapid.SampledFrom([]string{"PUT", "PATCH", "DELETE"}).Draw(t, "other method")
		case "path":
			b.path = rapid.SampledFrom([]string{"/charge/", "/Charge", "/charges"}).Draw(t, "other path")
		case "query":
			b.query = rapid.SampledFrom([]string{"x=2", "x=1&y=1", ""}).Draw(t, "other query")
		case "key":
			b.key = a.key + rapid.SampledFrom([]string{"x", " x", "-2"}).Draw(t, "other key")
		case "body":
			b.body = rapid.SampledFrom([]string{`{"amount":2}`, `{"amount":1} `, ``}).Draw(t, "other body")
		}
		r2, b2 := send(b)
		replayed := r2.Header.Get("Idempotent-Replayed") != ""
		switch {
		case dim == "none" && (!replayed || b2 != b1):
			t.Fatalf("the same request again was not replayed: %d %s (first %s)", r2.StatusCode, b2, b1)
		case dim == "body" && r2.StatusCode != 422:
			t.Fatalf("the same key with another body got %d %s", r2.StatusCode, b2)
		case dim != "none" && (replayed || (r2.StatusCode == 200 && b2 == b1)):
			t.Fatalf("a request that differs in its %s got the stored answer: %d %s", dim, r2.StatusCode, b2)
		}
	}))
}

// Each proxied request is recorded at most once: a fresh answer counts one
// request at the service's price, a relayed failure one request at no cost,
// a cache hit one hit and no request, a replay or a request no key served
// nothing.
func TestPropUsageRecordedOncePerRequest(t *testing.T) {
	e, _ := newFeatureEnv(t)
	up, _ := e.upstream("use", map[string]any{"cache_ttl_sec": 600, "cost_per_request": 0.25}, "ku1")
	e.upstream("nokeys", nil)
	appID, tok := e.app(map[string]any{"name": "x"})
	ctx := context.Background()
	usage := func() (int64, int64, float64) {
		u, err := e.st.GetAppUsage(ctx, appID, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return u.TodayRequests, u.TodayHits, u.TodayCost
	}
	check := 0
	rapid.Check(t, propBudget(40, func(t *rapid.T) {
		check++
		status := rapid.SampledFrom([]int{200, 200, 404, 429, 500}).Draw(t, "upstream status")
		up.answer = func(string, *http.Request) (int, map[string]string, string) {
			return status, nil, `{"n":1}`
		}
		kind := rapid.SampledFrom([]string{"get", "get again", "post", "post again", "no key"}).Draw(t, "request")
		path := fmt.Sprintf("/proxy/use/p%d", check)
		key := fmt.Sprintf("k%d", check)
		do := func() (*http.Response, string) {
			switch kind {
			case "get", "get again":
				return call(e.t, e, "GET", path, tok)
			case "no key":
				return call(e.t, e, "GET", "/proxy/nokeys/x", tok)
			default:
				return callBody(e.t, e, "POST", path, tok, `{}`, "Idempotency-Key", key)
			}
		}
		if strings.HasSuffix(kind, "again") {
			do()
			time.Sleep(20 * time.Millisecond)
		}
		r0, h0, c0 := usage()
		r, _ := do()
		hit := r.Header.Get("X-Acnologia-Cache") == "hit"
		replay := r.Header.Get("Idempotent-Replayed") != ""
		var wantReq, wantHit int64
		wantCost := 0.0
		switch {
		case hit:
			wantHit = 1
		case replay, kind == "no key":
		case r.StatusCode < 400:
			wantReq, wantCost = 1, 0.25
		case r.StatusCode == status:
			wantReq = 1 // the upstream's own failure, relayed
		}
		deadline := time.Now().Add(time.Second)
		for {
			r1, h1, c1 := usage()
			dr, dh, dc := r1-r0, h1-h0, c1-c0
			if dr == wantReq && dh == wantHit && math.Abs(dc-wantCost) < 1e-9 {
				time.Sleep(20 * time.Millisecond)
				if r2, h2, _ := usage(); r2 != r1 || h2 != h1 {
					t.Fatalf("%s (%d): recorded again later: %d requests %d hits", kind, r.StatusCode, r2-r0, h2-h0)
				}
				return
			}
			if dr > 1 || dh > 1 || (dr > 0 && dh > 0) || time.Now().After(deadline) {
				t.Fatalf("%s got %d (hit %v replay %v): %d requests, %d hits, cost %v; want %d, %d, %v", kind, r.StatusCode, hit, replay, dr, dh, dc, wantReq, wantHit, wantCost)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}))
}
