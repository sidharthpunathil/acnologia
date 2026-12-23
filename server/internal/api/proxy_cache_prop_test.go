package api

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// forwarded is what of an upstream request can shape the answer, for the
// cache: method, URL, body and the headers outside variantIgnored. A
// Content-Type with no body describes nothing, so it is left out then.
func forwarded(t *rapid.T, u *http.Request) string {
	body, err := io.ReadAll(u.Body)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for k := range u.Header {
		ck := http.CanonicalHeaderKey(k)
		if !variantIgnored[ck] && (ck != "Content-Type" || len(body) > 0) {
			names = append(names, ck)
		}
	}
	sort.Strings(names)
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n", u.Method, u.URL.String())
	for _, n := range names {
		fmt.Fprintf(&b, "%s: %q\n", n, u.Header.Values(n))
	}
	b.Write(body)
	return b.String()
}

// Two requests to one service share a cache entry only when the upstream
// would see the same request: any difference in what is forwarded (a
// header outside variantIgnored, an Authorization value the proxy passes
// on, the body, the query) gives another key, and so does a share app
// against anyone else. Differences the upstream never sees (the app
// token, ignored headers, query order) keep the key.
func TestPropCacheKeyCoversForwardedRequest(t *testing.T) {
	svcs := []store.Service{
		{ID: 3, Slug: "hdr", Provider: "generic", BaseURL: "https://api.example.com/v1", AuthType: "header", AuthName: "X-Key"},
		{ID: 4, Slug: "qry", Provider: "generic", BaseURL: "https://api.example.com/v1", AuthType: "query", AuthName: "key"},
		{ID: 5, Slug: "brr", Provider: "generic", BaseURL: "https://api.example.com/v1", AuthType: "bearer", AuthName: "Authorization"},
	}
	share := "share-9"
	headerNames := []string{"X-Custom", "x-custom", "X-Model", "Authorization", "User-Agent", "Accept", "X-Request-Id", "Cache-Control",
		"Connection", "Cookie", "X-Forwarded-For", "X-Key", "Content-Type", "Idempotency-Key", "Traceparent"}
	headerVals := []string{"a", "b", "Basic Y2xpZW50OnZhbA==", "Bearer provider-tok", "Token other", "text/plain"}
	type req struct {
		tokenVia string
		token    string
		hdrs     [][2]string
		query    [][2]string
		body     string
		app      *store.App
	}
	build := func(q req) *http.Request {
		var qs []string
		for _, p := range q.query {
			qs = append(qs, p[0]+"="+p[1])
		}
		switch q.tokenVia {
		case "query":
			qs = append(qs, tokenParam+"="+q.token)
		}
		r := httptest.NewRequest("GET", "https://acn.local/proxy/svc/things?"+strings.Join(qs, "&"), strings.NewReader(q.body))
		switch q.tokenVia {
		case "authorization":
			r.Header.Add("Authorization", "Bearer "+q.token)
		case "header":
			r.Header.Set("X-Acnologia-Token", q.token)
		}
		for _, h := range q.hdrs {
			r.Header.Add(h[0], h[1])
		}
		return r
	}
	rapid.Check(t, func(t *rapid.T) {
		sv := rapid.SampledFrom(svcs).Draw(t, "service")
		genHdr := func(label string) [2]string {
			return [2]string{rapid.SampledFrom(headerNames).Draw(t, label+" name"), rapid.SampledFrom(headerVals).Draw(t, label+" value")}
		}
		a := req{
			tokenVia: rapid.SampledFrom([]string{"authorization", "header", "query"}).Draw(t, "token via"),
			token:    store.AppTokenPrefix + rapid.StringMatching(`[a-z0-9]{24}`).Draw(t, "token"),
			body:     rapid.SampledFrom([]string{"", "", `{"q":1}`}).Draw(t, "body"),
			app:      &store.App{ID: 1},
		}
		for range rapid.IntRange(0, 4).Draw(t, "headers") {
			a.hdrs = append(a.hdrs, genHdr("header"))
		}
		for range rapid.IntRange(0, 3).Draw(t, "params") {
			a.query = append(a.query, [2]string{rapid.SampledFrom([]string{"q", "page", "key"}).Draw(t, "param"), rapid.SampledFrom([]string{"1", "2", "x"}).Draw(t, "param value")})
		}
		b := a
		b.hdrs = append([][2]string(nil), a.hdrs...)
		b.query = append([][2]string(nil), a.query...)
		same := false // the change is one the upstream never sees
		switch change := rapid.SampledFrom([]string{"header", "authorization", "body", "param", "token", "app", "share", "reorder query", "ignored header"}).Draw(t, "change"); change {
		case "authorization":
			// A second Authorization value next to the app token.
			b.hdrs = append(b.hdrs, [2]string{"Authorization", rapid.SampledFrom([]string{"Basic Y2xpZW50OnZhbA==", "Bearer provider-tok", "a", "Bearer " + store.AppTokenPrefix + "other0000000000000000"}).Draw(t, "second authorization")})
		case "header":
			b.hdrs = append(b.hdrs, genHdr("extra"))
		case "body":
			b.body = rapid.SampledFrom([]string{"", `{"q":2}`, `{"q":1} `}).Draw(t, "other body")
		case "param":
			b.query = append(b.query, [2]string{"q", rapid.SampledFrom([]string{"1", "3"}).Draw(t, "other param")})
		case "token":
			b.token = store.AppTokenPrefix + rapid.StringMatching(`[a-z0-9]{24}`).Draw(t, "other token")
			b.tokenVia = rapid.SampledFrom([]string{"authorization", "header", "query"}).Draw(t, "other token via")
			b.app = &store.App{ID: 2}
			same = true
		case "app":
			b.app = &store.App{ID: 2}
			same = true
		case "share":
			b.app = &store.App{ID: 2, ShareID: &share}
		case "reorder query":
			// Names move; the values of one name keep their order, which
			// reaches the upstream.
			rank := map[string]int{}
			for _, p := range b.query {
				if _, ok := rank[p[0]]; !ok {
					rank[p[0]] = rapid.IntRange(0, 9).Draw(t, "rank")
				}
			}
			sort.SliceStable(b.query, func(i, j int) bool { return rank[b.query[i][0]] < rank[b.query[j][0]] })
			same = true
		case "ignored header":
			b.hdrs = append(b.hdrs, [2]string{rapid.SampledFrom([]string{"User-Agent", "X-Request-Id", "Cache-Control", "Traceparent", "Connection", "X-Forwarded-For"}).Draw(t, "ignored"),
				rapid.SampledFrom(headerVals).Draw(t, "ignored value")})
			same = true
		}
		r1, r2 := build(a), build(b)
		k1 := responseCacheKey(&sv, a.app, r1, "things", []byte(a.body))
		k2 := responseCacheKey(&sv, b.app, r2, "things", []byte(b.body))
		u1, err1 := buildUpstream(context.Background(), build(a), &sv, "things", []byte(a.body), "pool-secret-1")
		u2, err2 := buildUpstream(context.Background(), build(b), &sv, "things", []byte(b.body), "pool-secret-1")
		if err1 != nil || err2 != nil {
			t.Fatalf("buildUpstream: %v %v", err1, err2)
		}
		f1, f2 := forwarded(t, u1), forwarded(t, u2)
		scoped := (a.app.ShareID != nil || b.app.ShareID != nil) && a.app.ID != b.app.ID
		if (f1 != f2 || scoped) && k1 == k2 {
			t.Fatalf("one cache key for different upstream requests:\n%s\n---\n%s", f1, f2)
		}
		if same && f1 == f2 && !scoped && k1 != k2 {
			t.Fatalf("requests the upstream sees alike got two keys:\n%v\n%v", r1.Header, r2.Header)
		}
	})
}

// A partial answer (206) is never shared, whatever else allows it.
func TestPropPartialContentNeverCached(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		status := rapid.OneOf(rapid.Just(206), rapid.IntRange(100, 599)).Draw(t, "status")
		cc := rapid.SampledFrom([]string{"", "public, max-age=60", "private", "no-store", "max-age=0"}).Draw(t, "cache-control")
		k := &store.Key{Hidden: rapid.Bool().Draw(t, "hidden"), Restricted: rapid.Bool().Draw(t, "restricted")}
		secret := "sk-cache-secret-123"
		body := rapid.SampledFrom([]string{`{"ok":true}`, `{"echo":"` + secret + `"}`}).Draw(t, "body")
		resp := &http.Response{StatusCode: status, Header: http.Header{}}
		if cc != "" {
			resp.Header.Set("Cache-Control", cc)
		}
		got := cacheable(resp, []byte(body), k, secret)
		want := status >= 200 && status <= 299 && status != 206 && !k.Hidden && !k.Restricted &&
			cc != "private" && cc != "no-store" && !strings.Contains(body, secret)
		if got != want {
			t.Fatalf("cacheable(%d, %q, hidden=%v restricted=%v, echo=%v) = %v, want %v", status, cc, k.Hidden, k.Restricted, strings.Contains(body, secret), got, want)
		}
	})
}

// No app's idempotency prefix starts another app's entries: app 1 never
// matches app 12 or 10..19, whatever the ids.
func TestPropIdempotencyPrefixesDisjoint(t *testing.T) {
	sv := &store.Service{ID: 1, Slug: "svc"}
	rapid.Check(t, func(t *rapid.T) {
		a := rapid.OneOf(rapid.Int64Range(1, 30), rapid.Int64Range(1, 1<<40)).Draw(t, "app a")
		b := rapid.OneOf(rapid.Int64Range(1, 30), rapid.Int64Range(a*10, a*10+9), rapid.Int64Range(1, 1<<40)).Draw(t, "app b")
		if a == b {
			return
		}
		r := httptest.NewRequest("POST", "/proxy/svc/x", bytes.NewReader(nil))
		r.Header.Set("Idempotency-Key", rapid.StringMatching(`[a-z0-9|]{1,20}`).Draw(t, "idempotency key"))
		kb := idempotencyKey(r, &store.App{ID: b, TokenID: rapid.Int64Range(0, 99).Draw(t, "token")}, sv.Slug, "x")
		if kb == "" {
			t.Fatal("no idempotency key built")
		}
		if strings.HasPrefix(kb, idempotencyPrefix(a)) {
			t.Fatalf("app %d's prefix %q matches app %d's entry %q", a, idempotencyPrefix(a), b, kb)
		}
		if !strings.HasPrefix(kb, idempotencyPrefix(b)) {
			t.Fatalf("app %d's entry %q is outside its own prefix", b, kb)
		}
	})
}

// Whatever order services and apps are created, called and deleted in,
// no id is handed out twice (a reused id would inherit the deleted row's
// cached answers and replays), and no cached answer or replay written
// for a deleted service is served after it: every answer is the current
// service's.
func TestPropDeletedRowsLeaveNoCache(t *testing.T) {
	e, _ := newFeatureEnv(t)
	var mu sync.Mutex
	gen := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		g := gen
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"gen":%d}`, g)
	}))
	t.Cleanup(ts.Close)
	seenSv, seenApp := map[int64]bool{}, map[int64]bool{}
	var svID, appID int64
	tok, slug := "", ""
	check := 0
	rapid.Check(t, propBudget(20, func(t *rapid.T) {
		check++
		for i := range rapid.IntRange(2, 14).Draw(t, "steps") {
			switch op := rapid.SampledFrom([]string{"get", "post", "post", "drop service", "drop app"}).Draw(t, fmt.Sprint("op", i)); op {
			case "drop service":
				if svID != 0 {
					e.do(e.super, "DELETE", fmt.Sprintf("/api/admin/services/%d", svID), nil, 200, nil)
					svID = 0
				}
			case "drop app":
				if appID != 0 {
					e.do(e.super, "DELETE", fmt.Sprintf("/api/admin/apps/%d", appID), nil, 200, nil)
					appID = 0
				}
			default:
				if svID == 0 {
					mu.Lock()
					gen++
					mu.Unlock()
					// The trashed service keeps its slug for a week.
					slug = fmt.Sprintf("gone-%d-%d", check, i)
					var sv store.Service
					e.do(e.super, "POST", "/api/admin/services", map[string]any{"provider": "generic", "slug": slug, "name": slug, "base_url": ts.URL,
						"auth_type": "header", "auth_name": "X-Key", "cache_ttl_sec": 600}, 201, &sv)
					e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", sv.ID), map[string]any{"keys": []map[string]any{{"secret": slug + "-key"}}}, 201, nil)
					if seenSv[sv.ID] {
						t.Fatalf("service id %d handed out twice", sv.ID)
					}
					svID, seenSv[sv.ID] = sv.ID, true
				}
				if appID == 0 {
					appID, tok = e.app(map[string]any{"name": fmt.Sprintf("app-%d-%d", check, i)})
					if seenApp[appID] {
						t.Fatalf("app id %d handed out twice", appID)
					}
					seenApp[appID] = true
				}
				method, hdr := "GET", []string{}
				if op == "post" {
					method, hdr = "POST", []string{"Idempotency-Key", "same-key"}
				}
				mu.Lock()
				now := gen
				mu.Unlock()
				r, body := call(e.t, e, method, "/proxy/"+slug+"/q", tok, hdr...)
				if r.StatusCode != 200 || !strings.Contains(body, fmt.Sprintf(`"gen":%d}`, now)) {
					t.Fatalf("%s got an answer written before the current service (gen %d, cache %q, replay %q): %d %s", method, now,
						r.Header.Get("X-Acnologia-Cache"), r.Header.Get("Idempotent-Replayed"), r.StatusCode, body)
				}
			}
		}
	}))
}
