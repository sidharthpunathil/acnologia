package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// propDate draws an instant between 1970 and 2100, biased to leap days and
// the ends of months and years.
func propDate(t *rapid.T) time.Time {
	y := rapid.IntRange(1970, 2100).Draw(t, "year")
	m := time.Month(rapid.IntRange(1, 12).Draw(t, "month"))
	d := rapid.OneOf(rapid.IntRange(1, 31), rapid.SampledFrom([]int{1, 28, 29, 30, 31})).Draw(t, "day")
	if rapid.Bool().Draw(t, "leap day") {
		y = rapid.SampledFrom([]int{2000, 2024, 2028, 2096}).Draw(t, "leap year")
		m, d = time.February, 29
	}
	if last := time.Date(y, m+1, 0, 0, 0, 0, 0, time.UTC).Day(); d > last {
		d = last
	}
	return time.Date(y, m, d, rapid.IntRange(0, 23).Draw(t, "h"), rapid.IntRange(0, 59).Draw(t, "min"), rapid.IntRange(0, 59).Draw(t, "s"), 0, time.UTC)
}

// TestPropISOResetTimes (1969686): an iso8601 reset time is read whether a
// provider sends a full timestamp in any zone or a plain date, through a
// health check's quota paths as well; anything else reads as no time.
func TestPropISOResetTimes(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		d := propDate(t)
		zone := time.FixedZone("z", rapid.IntRange(-14*60, 14*60).Draw(t, "offset min")*60)
		var raw string
		var want *time.Time
		switch rapid.IntRange(0, 2).Draw(t, "form") {
		case 0:
			raw = d.In(zone).Format(time.RFC3339)
			want = &d
		case 1:
			raw = d.Format("2006-01-02")
			day := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
			want = &day
		default:
			raw = rapid.SampledFrom([]string{"", "tomorrow", "2026-13-01", "2026-02-30", "2026/11/23", "23-11-2026", "2026-11-23 10:00", "2026-11-23T10:00"}).Draw(t, "junk")
		}
		got := parseTime(raw, "iso8601")
		if (got == nil) != (want == nil) || got != nil && (!got.Equal(*want) || got.Location() != time.UTC) {
			t.Fatalf("parseTime(%q) = %v, want %v", raw, got, want)
		}
		// The same through a health check.
		body, _ := json.Marshal(map[string]any{"quota": map[string]any{"reset": raw, "left": 5}})
		s := Spec{BaseURL: "https://api.example.com", Auth: Auth{Type: "header", Name: "X-Key"}, Health: &Health{Method: "GET", Path: "/me",
			Quota: &QuotaPaths{Remaining: []string{"quota.left"}, ResetAt: "quota.reset", ResetFormat: "iso8601"}}}
		c := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
		})}
		res, err := s.Check(context.Background(), c, "", "k")
		if err != nil {
			t.Fatal(err)
		}
		if (res.ResetAt == nil) != (want == nil) || want != nil && !res.ResetAt.Equal(*want) {
			t.Fatalf("health check read reset %q as %v, want %v", raw, res.ResetAt, want)
		}
	})
}

// TestPropCheckStaysOnBase (14bf497, HC1): whatever its health path, method,
// query and from_origin, a health check either fails before sending or
// sends the key only to base_url's scheme and host, with no user info, under
// base_url's path.
func TestPropCheckStaysOnBase(t *testing.T) {
	bases := []string{"https://api.example.com", "https://api.example.com/v1", "http://h.example:8080/base/", "https://API.Example.com/a/b",
		"https://user:pw@api.example.com", "https://api.example.com:443"}
	heads := []string{"/", "@", ".", "//", `\`, `/\`, "%2F", "%2e%2e/", "/%2e%2e/", "/../", ":8080", "?", "#", "/é", "/%40evil.test", "@evil.test",
		".evil.test", "//evil.test/", `/\evil.test`, "/a/../..", "/./x", "/%2E", "/a%2F..%2F..", "/a/%2e"}
	tail := rapid.StringMatching(`[a-z0-9@:/.%?#=&\\-]{0,12}`)
	rapid.Check(t, func(t *rapid.T) {
		base := rapid.SampledFrom(bases).Draw(t, "base")
		path := rapid.SampledFrom(heads).Draw(t, "head") + tail.Draw(t, "tail")
		h := &Health{Method: rapid.SampledFrom([]string{"", "GET", "POST", "HEAD"}).Draw(t, "method"), Path: path,
			FromOrigin: rapid.Bool().Draw(t, "from origin")}
		if rapid.Bool().Draw(t, "query") {
			h.Query = map[string]string{"q": tail.Draw(t, "qv")}
		}
		if rapid.IntRange(0, 9).Draw(t, "peer") == 0 {
			h.Path, h.FromOrigin = PeerManifestPath, true
		}
		auth := rapid.SampledFrom([]Auth{{Type: "bearer"}, {Type: "query", Name: "key"}, {Type: "header", Name: "X-Key", Prefix: "Token "}}).Draw(t, "auth")
		s := Spec{BaseURL: "https://ignored.example", Auth: auth, Health: h}
		var sent []*url.URL
		c := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sent = append(sent, r.URL)
			return nil, errors.New("recorded")
		})}
		_, err := s.Check(context.Background(), c, base, "sk-secret")
		if len(sent) == 0 {
			if err == nil {
				t.Fatal("no request and no error")
			}
			return
		}
		b, _ := url.Parse(base)
		basePath := strings.TrimRight(b.Path, "/")
		for _, u := range sent {
			if u.Scheme != b.Scheme || !strings.EqualFold(u.Host, b.Host) || u.User != nil {
				t.Fatalf("base %q path %q sent to %s", base, path, u)
			}
			if !h.FromOrigin && !strings.HasPrefix(u.EscapedPath(), basePath+"/") {
				t.Fatalf("base %q path %q left the base path: %s", base, path, u)
			}
		}
	})
}

// refMatches is the rule match as documented, for the fields the classify
// property draws.
func refMatches(m Match, status int, h http.Header, body string) bool {
	if len(m.Status) > 0 {
		found := false
		for _, s := range m.Status {
			found = found || s == status
		}
		if !found {
			return false
		}
	} else if status < 400 {
		return false
	}
	if len(m.BodyContains) > 0 {
		hit := false
		for _, s := range m.BodyContains {
			hit = hit || s != "" && strings.Contains(strings.ToLower(body), strings.ToLower(s))
		}
		if !hit {
			return false
		}
	}
	if m.BodyRegex != "" {
		re, err := regexp.Compile("(?i)" + m.BodyRegex)
		if err != nil || !re.MatchString(body) {
			return false
		}
	}
	return m.HeaderPresent == "" || h.Get(m.HeaderPresent) != ""
}

// TestPropClassifyMatchesReference (CL1): ClassifyExplain is deterministic,
// picks the first matching rule in order and then the standard rules, never
// lets a rule without a status match below 400, answers only outcomes in
// Outcomes (a bad one reads as Error), and sets ResetAt only for an
// exhausted quota with a retry time.
func TestPropClassifyMatchesReference(t *testing.T) {
	outcomes := append(append([]Outcome{}, Outcomes...), "bogus")
	words := []string{"", "quota", "Rate", "limit", "invalid", "key"}
	rule := func(i int) *rapid.Generator[Rule] {
		return rapid.Custom(func(t *rapid.T) Rule {
			r := Rule{Name: fmt.Sprintf("r%d", i), Outcome: rapid.SampledFrom(outcomes).Draw(t, "outcome")}
			r.Match.Status = rapid.SliceOfN(rapid.SampledFrom([]int{200, 201, 400, 401, 402, 403, 404, 429, 500, 503}), 0, 2).Draw(t, "status")
			r.Match.BodyContains = rapid.SliceOfN(rapid.SampledFrom(words), 0, 2).Draw(t, "contains")
			r.Match.BodyRegex = rapid.SampledFrom([]string{"", "", "quota.*exceeded", "(", "^\\{", "[a"}).Draw(t, "regex")
			r.Match.HeaderPresent = rapid.SampledFrom([]string{"", "", "X-Limit", "Retry-After"}).Draw(t, "header")
			switch rapid.IntRange(0, 3).Draw(t, "retry") {
			case 1:
				r.RetryAfter = &RetryAfter{Source: "fixed", Value: rapid.SampledFrom([]string{"0", "5", "-3", "x"}).Draw(t, "fixed")}
			case 2:
				r.RetryAfter = &RetryAfter{Source: "header"}
			}
			return r
		})
	}
	rapid.Check(t, func(t *rapid.T) {
		s := &Spec{UseStandardRules: rapid.Bool().Draw(t, "standard")}
		for i, n := 0, rapid.IntRange(0, 5).Draw(t, "rules"); i < n; i++ {
			s.Rules = append(s.Rules, rule(i).Draw(t, "rule"))
		}
		status := rapid.SampledFrom([]int{200, 204, 301, 399, 400, 401, 402, 403, 404, 429, 500, 502, 503, 529, 599}).Draw(t, "status")
		h := http.Header{}
		if rapid.Bool().Draw(t, "x-limit") {
			h.Set("X-Limit", "1")
		}
		if rapid.Bool().Draw(t, "retry-after") {
			h.Set("Retry-After", rapid.SampledFrom([]string{"0", "7", "-1", "soon"}).Draw(t, "ra"))
		}
		body := rapid.SampledFrom([]string{"", "ok", `{"error":"Quota exceeded"}`, "RATE LIMIT", "invalid key", `{"a":1}`}).Draw(t, "body")

		res, name := s.ClassifyExplain(status, h, []byte(body))
		res2, name2 := s.ClassifyExplain(status, h, []byte(body))
		if res.Outcome != res2.Outcome || name != name2 {
			t.Fatalf("not deterministic: %v/%q then %v/%q", res.Outcome, name, res2.Outcome, name2)
		}
		if _, ok := ParseOutcome(string(res.Outcome)); !ok {
			t.Fatalf("outcome %q not in Outcomes", res.Outcome)
		}
		rules := s.Rules
		if s.UseStandardRules {
			rules = append(append([]Rule{}, s.Rules...), standardRules...)
		}
		var want *Rule
		for i := range rules {
			if refMatches(rules[i].Match, status, h, body) {
				want = &rules[i]
				break
			}
		}
		switch {
		case want != nil:
			o := want.Outcome
			if _, ok := ParseOutcome(string(o)); !ok {
				o = Error
			}
			if name != want.Name || res.Outcome != o {
				t.Fatalf("got %q/%s, reference %q/%s", name, res.Outcome, want.Name, o)
			}
			if len(want.Match.Status) == 0 && status < 400 {
				t.Fatalf("rule %q without a status matched %d", name, status)
			}
		case status >= 500:
			if name != "default 5xx" || res.Outcome != Error {
				t.Fatalf("got %q/%s for unmatched %d", name, res.Outcome, status)
			}
		default:
			if name != "" || res.Outcome != OK {
				t.Fatalf("got %q/%s for unmatched %d", name, res.Outcome, status)
			}
		}
		if res.ResetAt != nil && (res.Outcome != QuotaExhausted || res.RetryAfter <= 0) {
			t.Fatalf("ResetAt on %s with retry %s", res.Outcome, res.RetryAfter)
		}
		if res.Outcome == QuotaExhausted && res.RetryAfter > 0 && res.ResetAt == nil {
			t.Fatal("exhausted with a retry time but no ResetAt")
		}
		if res.RetryAfter < 0 {
			t.Fatalf("negative retry %s", res.RetryAfter)
		}
		for _, o := range Outcomes {
			if o.ProviderFault() != (o == Error) {
				t.Fatalf("%s.ProviderFault() = %v", o, o.ProviderFault())
			}
		}
	})
}

// TestPropRegistrySpecImmutable (RG1): a spec installed with Set is never
// written by the code that reads it, while other goroutines classify,
// price, build guides and health checks from it and others publish new
// versions (run with -race).
func TestPropRegistrySpecImmutable(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		slug := "prop-immutable"
		price := rapid.Float64Range(0, 1).Draw(t, "price")
		spec := &Spec{
			BaseURL: "https://api.example.com/v1",
			Auth:    Auth{Type: rapid.SampledFrom([]string{"bearer", "header", "query"}).Draw(t, "auth"), Name: "X-Key", Prefix: "Token "},
			Offers: []Offer{
				{Name: "chat", Match: &OfferMatch{Method: "POST", Path: "/v1/responses"}, Model: "gpt-x", Price: &Price{Amount: price, Unit: "token"}},
				{Name: "search", Match: &OfferMatch{Path: "/search*"}, Price: &Price{Amount: price, Unit: "request"}, Limits: []Limit{{Count: 5, Per: "minute"}}},
				{Name: "wide", Free: rapid.Bool().Draw(t, "free")},
			},
			Rules:            []Rule{{Name: "q", Match: Match{Status: []int{429}, BodyContains: []string{"quota"}}, Outcome: QuotaExhausted, RetryAfter: &RetryAfter{Source: "fixed", Value: "5"}}},
			UseStandardRules: rapid.Bool().Draw(t, "standard"),
			Health:           &Health{Path: "/me", Query: map[string]string{"a": "b"}, Quota: &QuotaPaths{Remaining: []string{"left"}}},
			Examples:         []Example{{Name: "search", Method: "GET", Path: "/search?q=x"}},
			Guide:            &Guide{Summary: "s", Notes: []string{"n"}, Endpoints: []GuideEndpoint{{Name: "e", Method: "GET", Path: "/search"}}},
		}
		spec.Normalize()
		Set(slug, spec)
		defer Remove(slug)
		before, _ := json.Marshal(spec)
		fallback, _ := json.Marshal(genericFallback)
		readers := rapid.IntRange(1, 4).Draw(t, "readers")
		var wg sync.WaitGroup
		for i := 0; i < readers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"left":3}`))}, nil
				})}
				for j := 0; j < 20; j++ {
					s := Get(slug)
					s.ClassifyExplain(429, http.Header{"Retry-After": {"3"}}, []byte("quota"))
					s.OffersFor("GET", "/search/x").All()
					s.CostFor("POST", "/v1/responses")
					s.TokenCost("POST", "/v1/chat/completions", "gpt-x-2026-01-01", 10, 20)
					_, _ = s.Check(context.Background(), c, "", "k")
					RenderGuide(GuideInput{Spec: s, Meta: GuideMeta{Slug: slug, Name: "P"}})
					s.Validate()
					s.RunTests()
					Get("prop-unknown").ClassifyExplain(503, nil, nil)
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				next := &Spec{BaseURL: "https://api.example.com", Auth: Auth{Type: "bearer"}}
				next.Normalize()
				Set(slug+"-other", next)
			}
			Remove(slug + "-other")
		}()
		wg.Wait()
		after, _ := json.Marshal(spec)
		if !bytes.Equal(before, after) {
			t.Fatalf("spec changed while read:\n%s\n%s", before, after)
		}
		if f, _ := json.Marshal(genericFallback); !bytes.Equal(f, fallback) {
			t.Fatalf("genericFallback changed: %s", f)
		}
		if Get(slug) != spec || !reflect.DeepEqual(spec.Rules[0].Match.Status, []int{429}) {
			t.Fatal("registry no longer holds the installed spec")
		}
	})
}
