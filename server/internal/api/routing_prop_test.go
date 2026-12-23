package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// cheapest is a permutation of the candidates that puts every working one
// before every down one; among the working ones (and among the down ones)
// every priced candidate before every unpriced one, priced ones by cost
// and equal ones in their listed order. A cost of 0 with no known price is
// not free.
func TestPropCheapestPutsUnpricedLast(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(0, 8).Draw(t, "n")
		in := make([]routeCand, n)
		for i := range in {
			in[i] = routeCand{idx: i,
				cost:     rapid.SampledFrom([]float64{0, 0, 0.001, 0.01, 0.01, 0.5, 2}).Draw(t, fmt.Sprint("cost", i)),
				unpriced: rapid.Bool().Draw(t, fmt.Sprint("unpriced", i)),
				down:     rapid.Bool().Draw(t, fmt.Sprint("down", i))}
			if in[i].unpriced {
				in[i].cost = 0
			}
		}
		out := orderRoutes("prop", StrategyCheapest, in)
		if len(out) != n {
			t.Fatalf("%d candidates in, %d out", n, len(out))
		}
		seen := map[int]bool{}
		for _, c := range out {
			if seen[c.idx] {
				t.Fatalf("candidate %d twice: %v", c.idx, idxs(out))
			}
			seen[c.idx] = true
		}
		rank := func(c routeCand) [2]int {
			r := [2]int{0, 0}
			if c.down {
				r[0] = 1
			}
			if c.unpriced {
				r[1] = 1
			}
			return r
		}
		for i := 1; i < len(out); i++ {
			a, b := out[i-1], out[i]
			ra, rb := rank(a), rank(b)
			switch {
			case ra[0] != rb[0]:
				if ra[0] > rb[0] {
					t.Fatalf("a down candidate before a working one: %+v", out)
				}
			case ra[1] != rb[1]:
				if ra[1] > rb[1] {
					t.Fatalf("an unpriced candidate before a priced one: %+v", out)
				}
			case !a.unpriced && a.cost > b.cost:
				t.Fatalf("priced candidates out of cost order: %+v", out)
			case (a.unpriced || a.cost == b.cost) && a.idx > b.idx:
				t.Fatalf("equal candidates out of their listed order: %+v", out)
			}
		}
	})
}

// A capability falls back to the next route after a failure only when the
// request may be sent again or cannot have reached the provider, and never
// after an answer that is the caller's own (a 2xx, 3xx or plain 4xx). A
// request may be sent again when it is a GET, HEAD or OPTIONS, or carries
// an Idempotency-Key.
func TestPropCapFallbackResendRule(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		status := rapid.OneOf(rapid.SampledFrom([]int{200, 201, 301, 400, 401, 402, 403, 404, 408, 409, 422, 425, 429, 500, 502, 503}), rapid.IntRange(100, 599)).Draw(t, "status")
		method := rapid.SampledFrom([]string{"GET", "get", "HEAD", "OPTIONS", "POST", "PUT", "PATCH", "DELETE"}).Draw(t, "method")
		h := http.Header{}
		if rapid.Bool().Draw(t, "idempotency key") {
			h.Set("Idempotency-Key", rapid.SampledFrom([]string{"k1", "  ", "", " order-7 "}).Draw(t, "key"))
		}
		resend := resendable(method, h)
		wantResend := strings.ToUpper(method) == "GET" || strings.ToUpper(method) == "HEAD" || strings.ToUpper(method) == "OPTIONS" || strings.TrimSpace(h.Get("Idempotency-Key")) != ""
		if resend != wantResend {
			t.Fatalf("resendable(%s, %v) = %v", method, h, resend)
		}
		ran := rapid.Bool().Draw(t, "may have run")
		got := capFallback(status, ran, resend)
		if got && !(resend || !ran) {
			t.Fatalf("capFallback(%d, ran=%v, resend=%v) sends a request that may not be repeated again", status, ran, resend)
		}
		failure := status == 401 || status == 402 || status == 403 || status == 429 || status == 408 || status == 425 || status >= 500
		if got != (failure && (resend || !ran)) {
			t.Fatalf("capFallback(%d, ran=%v, resend=%v) = %v", status, ran, resend, got)
		}
	})
}

// pageRoute is a list route over rows: the rows after after_id, oldest
// first, at most cap of them, with next_cursor the newest id it answered.
func pageRoute(rows []map[string]any, after int64, limit int) map[string]any {
	var out []any
	next := after
	for _, r := range rows {
		if id := int64(r["id"].(float64)); id > after && len(out) < limit {
			out = append(out, r)
			next = id
		}
	}
	if out == nil {
		out = []any{}
	}
	b, _ := json.Marshal(map[string]any{"events": out, "next_cursor": next})
	return ctlText(string(b), false)
}

// Paging a list tool with after_id set to the last page's next_cursor
// visits every matching row once, oldest first, whatever the page size,
// filter, route page size and row sizes (rows big enough to cut a page
// under the result cap too): next_cursor never passes a matching row the
// page did not show, and passes rows the filter dropped once every match
// before them is shown.
func TestPropPageCursorVisitsEveryRow(t *testing.T) {
	page := ctlPaging["list_events"]
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(0, 40).Draw(t, "rows")
		big := rapid.Bool().Draw(t, "big rows")
		var rows []map[string]any
		id := 0
		for i := range n {
			id += rapid.IntRange(1, 5).Draw(t, fmt.Sprint("gap", i))
			r := map[string]any{"id": float64(id), "kind": rapid.SampledFrom([]string{"proxy", "error"}).Draw(t, fmt.Sprint("kind", i))}
			if big {
				r["detail"] = strings.Repeat("d", rapid.IntRange(1, 9).Draw(t, fmt.Sprint("size", i))<<10)
			}
			rows = append(rows, r)
		}
		var filter map[string]any
		if rapid.Bool().Draw(t, "filter") {
			filter = map[string]any{"kind": "proxy"}
		}
		limit := rapid.IntRange(1, 10).Draw(t, "limit")
		routeCap := rapid.IntRange(limit, 50).Draw(t, "route rows")
		var want []float64
		for _, r := range rows {
			if filter == nil || r["kind"] == "proxy" {
				want = append(want, r["id"].(float64))
			}
		}
		var got []float64
		cursor := float64(0)
		for step := 0; ; step++ {
			if step > 2*n+5 {
				t.Fatalf("paging did not end: saw %v of %v", got, want)
			}
			in := map[string]any{"after_id": cursor, "limit": float64(limit)}
			if filter != nil {
				in["filter"] = filter
			}
			res := pageResult(pageRoute(rows, int64(cursor), routeCap), in, &page)
			sc, ok := res["structuredContent"].(map[string]any)
			if !ok {
				t.Fatalf("page %d is not JSON: %v", step, res["content"])
			}
			evs, _ := sc["events"].([]any)
			for _, x := range evs {
				got = append(got, x.(map[string]any)["id"].(float64))
			}
			next, _ := sc["next_cursor"].(float64)
			shown := map[float64]bool{}
			for _, x := range evs {
				id := x.(map[string]any)["id"].(float64)
				shown[id] = true
				if id > next {
					t.Fatalf("page %d shows id %v past its next_cursor %v", step, id, next)
				}
			}
			for _, id := range want {
				if id > cursor && id <= next && !shown[id] {
					t.Fatalf("page %d: next_cursor %v passes over row %v, which it did not show", step, next, id)
				}
			}
			if next < cursor {
				t.Fatalf("next_cursor went back from %v to %v", cursor, next)
			}
			if next == cursor {
				break // nothing newer
			}
			cursor = next
		}
		if !reflect.DeepEqual(got, want) && !(len(got) == 0 && len(want) == 0) {
			t.Fatalf("paged %v, want %v", got, want)
		}
	})
}

// get_provider shows a provider's offers and API host counts and never its
// raw spec or versions, whether the API answers flat or wraps the provider.
func TestPropProviderViewShowsOffers(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var spec providers.Spec
		spec.BaseURL = "https://api.example.com"
		for i := range rapid.IntRange(0, 5).Draw(t, "offers") {
			spec.Offers = append(spec.Offers, providers.Offer{Name: fmt.Sprint("plan", i), Free: rapid.Bool().Draw(t, fmt.Sprint("free", i)),
				Notes: rapid.SampledFrom([]string{"", "per key"}).Draw(t, fmt.Sprint("notes", i))})
		}
		groups := map[string]int{}
		for i := range rapid.IntRange(0, 20).Draw(t, "hosts") {
			g := rapid.SampledFrom([]string{"", "maps", "search", "ads"}).Draw(t, fmt.Sprint("group", i))
			spec.Hosts = append(spec.Hosts, providers.Host{Name: fmt.Sprint("h", i), URL: fmt.Sprintf("https://h%d.example.com", i), Group: g})
			groups[g]++
		}
		raw, _ := json.Marshal(spec)
		var specMap any
		_ = json.Unmarshal(raw, &specMap)
		p := map[string]any{"slug": "prov", "name": "Prov", "spec": specMap, "versions": []any{map[string]any{"v": 1}}}
		m := p
		if rapid.Bool().Draw(t, "wrapped") {
			m = map[string]any{"provider": p}
		}
		out, ok := providerView(m).(map[string]any)
		if !ok {
			t.Fatalf("providerView gave %T", providerView(m))
		}
		if _, has := out["spec"]; has {
			t.Fatal("the raw spec leaked into get_provider")
		}
		if _, has := out["versions"]; has {
			t.Fatal("versions leaked into get_provider")
		}
		if out["slug"] != "prov" {
			t.Fatalf("not the provider itself: %v", out)
		}
		if len(spec.Offers) > 0 {
			if !reflect.DeepEqual(out["offers"], offerRows(spec.Offers)) {
				t.Fatalf("offers %v, want %v", out["offers"], offerRows(spec.Offers))
			}
		} else if out["offers"] != nil {
			t.Fatalf("offers on a provider with none: %v", out["offers"])
		}
		if len(spec.Hosts) > 0 {
			if out["apis"] != len(spec.Hosts) || !reflect.DeepEqual(out["api_groups"], groups) {
				t.Fatalf("apis %v groups %v, want %d %v", out["apis"], out["api_groups"], len(spec.Hosts), groups)
			}
		} else if out["apis"] != nil {
			t.Fatalf("apis on a provider with no hosts: %v", out["apis"])
		}
	})
}

// A gate cookie is valid exactly while its issue time is between 5 minutes
// ahead of the clock and the ttl behind it; a change to any byte, a cookie
// another gate (another password or master key) signed, and the known
// cookie, are never valid.
func TestPropGateCookieIntegrity(t *testing.T) {
	box1, _ := crypto.New(bytes.Repeat([]byte{7}, 32))
	box2, _ := crypto.New(bytes.Repeat([]byte{9}, 32))
	now := time.Unix(1_900_000_000, 0)
	rapid.Check(t, func(t *rapid.T) {
		pw := rapid.StringMatching(`[a-z0-9]{1,12}`).Draw(t, "password")
		box := rapid.SampledFrom([]*crypto.Box{nil, box1}).Draw(t, "box")
		g := newAccessGate(pw, box)
		g.now = func() time.Time { return now }
		ttl := g.ttl
		age := rapid.OneOf(
			rapid.SampledFrom([]time.Duration{-gateClockSkew - time.Second, -gateClockSkew, 0, ttl, ttl + time.Second}),
			rapid.Map(rapid.Int64Range(int64((-gateClockSkew-time.Hour)/time.Second), int64((ttl+time.Hour)/time.Second)), func(s int64) time.Duration { return time.Duration(s) * time.Second }),
		).Draw(t, "age")
		v := g.issue(now.Add(-age))
		if want := age >= -gateClockSkew && age <= ttl; g.valid(v) != want {
			t.Fatalf("cookie aged %v: valid=%v, want %v", age, g.valid(v), want)
		}
		fresh := g.issue(now)
		b := []byte(fresh)
		i := rapid.IntRange(0, len(b)-1).Draw(t, "byte")
		c := rapid.ByteRange(0x20, 0x7e).Filter(func(c byte) bool { return c != b[i] }).Draw(t, "to")
		b[i] = c
		if g.valid(string(b)) {
			t.Fatalf("a changed cookie %q (from %q) is valid", b, fresh)
		}
		if g.valid(g.issueKnown(now)) {
			t.Fatal("the known cookie passes as a gate cookie")
		}
		other := newAccessGate(pw+rapid.StringMatching(`[a-z]{1,3}`).Draw(t, "more"), box)
		other.now = g.now
		if g.valid(other.issue(now)) {
			t.Fatal("a cookie from a gate with another password is valid")
		}
		if box != nil {
			if g.valid(newAccessGate(pw, box2).issue(now)) {
				t.Fatal("a cookie from a gate with another master key is valid")
			}
		}
	})
}

// No credential prefix starts with another class's, so routing a token by
// its prefix is sound: whatever follows a prefix, exactly one class claims
// the token.
func TestPropTokenPrefixesDisjoint(t *testing.T) {
	classes := map[string]func(string) bool{
		"app":           store.IsAppToken,
		"admin":         store.IsAdminToken,
		"oauth access":  func(s string) bool { return strings.HasPrefix(s, oauthAccessPrefix) },
		"oauth refresh": func(s string) bool { return strings.HasPrefix(s, oauthRefreshPrefix) },
		"oauth code":    func(s string) bool { return strings.HasPrefix(s, oauthCodePrefix) },
		"oauth client":  func(s string) bool { return strings.HasPrefix(s, oauthClientPrefix) },
		"claim":         func(s string) bool { return strings.HasPrefix(s, store.ClaimPrefix) },
	}
	prefixes := []string{store.AppTokenPrefix, "cog_", store.AdminTokenPrefix, "cogadm_", oauthAccessPrefix, oauthRefreshPrefix, oauthCodePrefix, oauthClientPrefix, store.ClaimPrefix}
	for i, a := range prefixes {
		for j, b := range prefixes {
			if i != j && strings.HasPrefix(a, b) {
				t.Fatalf("prefix %q starts with %q", a, b)
			}
		}
	}
	names := make([]string, 0, len(classes))
	for n := range classes {
		names = append(names, n)
	}
	sort.Strings(names)
	rapid.Check(t, func(t *rapid.T) {
		p := rapid.SampledFrom(prefixes).Draw(t, "prefix")
		tok := p + rapid.StringMatching(`[A-Za-z0-9_-]{0,48}`).Draw(t, "body")
		var claimed []string
		for _, n := range names {
			if classes[n](tok) {
				claimed = append(claimed, n)
			}
		}
		if len(claimed) != 1 {
			t.Fatalf("%q is claimed by %v", tok, claimed)
		}
	})
}
