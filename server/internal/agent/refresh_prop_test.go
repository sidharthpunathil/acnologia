package agent

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// fewChecks lowers rapid's check count for a property that runs whole
// agent runs, unless -rapid.checks was given.
func fewChecks(t *testing.T, n int) {
	f := flag.Lookup("rapid.checks")
	if f == nil || f.Value.String() != f.DefValue {
		return
	}
	_ = f.Value.Set(strconv.Itoa(n))
	t.Cleanup(func() { _ = f.Value.Set(f.DefValue) })
}

// TestPropRefreshCallErrHidesBody: whatever status and body Anthropic
// answers a refresh with, the error the run history stores is one short
// line with the status and none of the body or the request URL, also when
// the SDK error arrives wrapped.
func TestPropRefreshCallErrHidesBody(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		status := rapid.OneOf(rapid.SampledFrom([]int{400, 401, 403, 404, 408, 429, 500, 529}), rapid.IntRange(400, 599)).Draw(t, "status")
		secret := "sk-ant-" + rapid.StringMatching(`[A-Za-z0-9]{24,40}`).Draw(t, "secret")
		filler := rapid.StringN(0, 2000, -1).Draw(t, "filler")
		body := rapid.SampledFrom([]string{
			`{"type":"error","error":{"type":"invalid_request_error","message":"bad key ` + secret + `"}}`,
			"{\n  \"error\": {\n    \"message\": \"" + secret + "\"\n  }\n}",
			secret + "\n" + filler,
			filler + secret,
		}).Draw(t, "body")
		if rapid.Bool().Draw(t, "big") {
			body += strings.Repeat("x", rapid.IntRange(0, 64<<10).Draw(t, "pad"))
		}
		req, _ := http.NewRequest("POST", "https://api.anthropic.com/v1/messages?beta=true&key="+secret, nil)
		apiErr := &anthropic.Error{StatusCode: status, Request: req, Response: &http.Response{StatusCode: status}}
		_ = apiErr.UnmarshalJSON([]byte(body))
		if !strings.Contains(apiErr.Error(), secret) {
			t.Fatalf("the generator did not put the secret in the SDK error: %s", apiErr.Error())
		}
		var err error = apiErr
		if rapid.Bool().Draw(t, "wrapped") {
			err = fmt.Errorf("messages: %w", apiErr)
		}
		got := refreshCallErr(err).Error()
		if strings.ContainsAny(got, "\r\n") || len(got) > 200 {
			t.Fatalf("not one short line (%d bytes): %q", len(got), got)
		}
		if strings.Contains(got, secret) || strings.Contains(got, "api.anthropic.com") || strings.Contains(got, "invalid_request_error") {
			t.Fatalf("the stored error carries the response or request: %q", got)
		}
		if !strings.Contains(got, strconv.Itoa(status)) {
			t.Fatalf("the stored error lacks the status %d: %q", status, got)
		}
		// Anything else still says what went wrong.
		if other := refreshCallErr(errors.New("dial tcp: timeout")).Error(); !strings.Contains(other, "timeout") {
			t.Fatalf("a plain error lost its text: %q", other)
		}
	})
}

// TestPropSubmitDefaultsNeverCreateOnUpdate: a run request's auto_publish
// and create_service land as Submit promises: an update run waits for
// review unless auto publish is asked for, and never creates a service.
func TestPropSubmitDefaultsNeverCreateOnUpdate(t *testing.T) {
	fewChecks(t, 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"no"}}`))
	}))
	t.Cleanup(srv.Close)
	a, u := newLiveAgent(t, srv.URL)
	ctx := context.Background()
	optBool := rapid.SampledFrom([]*bool{nil, new(true), new(false)})
	rapid.Check(t, func(t *rapid.T) {
		kind := rapid.SampledFrom([]string{"create_provider", "update_provider"}).Draw(t, "kind")
		auto, create := optBool.Draw(t, "auto_publish"), optBool.Draw(t, "create_service")
		req := RunRequest{Kind: kind, Context: "Search Co", AutoPublish: auto, CreateService: create}
		if kind == "update_provider" {
			req.ProviderSlug = "serpapi"
		}
		if rapid.Bool().Draw(t, "testKey") {
			req.TestKey = "sk-test-0123456789"
		}
		run, err := a.Submit(ctx, u, req)
		if err != nil {
			t.Fatal(err)
		}
		wantAuto := kind == "create_provider"
		if auto != nil {
			wantAuto = *auto
		}
		wantCreate := kind == "create_provider" && (create == nil || *create)
		if run.Input.AutoPublish != wantAuto || run.Input.CreateService != wantCreate {
			t.Fatalf("%s auto=%v create=%v: stored auto_publish=%v create_service=%v", kind, auto, create, run.Input.AutoPublish, run.Input.CreateService)
		}
		// The fake answers 400, so the run fails; wait for it.
		for i := 0; i < 500; i++ {
			if r, _ := a.Store.GetRun(ctx, run.ID); r != nil && r.Status == "failed" {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
}

// TestPropUnpinnedDraftWaitsForReview: whatever URLs the operator gave,
// whatever base_url the model submits, with or without test keys and
// whatever auto_publish says, a draft accepted with test keys either passed
// a live check on a vouched host or waits for review, nothing unvouched
// publishes, and an update run never creates a service.
func TestPropUnpinnedDraftWaitsForReview(t *testing.T) {
	a := newTestAgent(t)
	ctx := context.Background()
	// An update target whose own URLs pin to an address the live check
	// refuses at once, so no check leaves the machine.
	p, err := a.Store.GetProvider(ctx, "serpapi")
	if err != nil {
		t.Fatal(err)
	}
	p.Slug, p.Name, p.Website, p.DocsURL, p.Builtin = "pinprov", "Pin", "https://127.0.0.1", "", false
	var m map[string]any
	_ = json.Unmarshal(p.Spec, &m)
	m["base_url"] = "https://127.0.0.1/api"
	p.Spec, _ = json.Marshal(m)
	if _, err := a.Store.SaveProvider(ctx, p, "x", "test"); err != nil {
		t.Fatal(err)
	}
	var seq atomic.Int64
	rapid.Check(t, func(t *rapid.T) {
		kind := rapid.SampledFrom([]string{"create_provider", "update_provider"}).Draw(t, "kind")
		urls := rapid.SampledFrom([][]string{nil, {"https://github.com/acme/api"}, {"https://127.0.0.1/docs"},
			{"https://github.com/acme/api", "127.0.0.1"}, {" "}}).Draw(t, "urls")
		auto := rapid.Bool().Draw(t, "auto")
		in := store.AgentInput{Context: "Search Co", URLs: urls, AutoPublish: auto, CreateService: kind == "create_provider" && rapid.Bool().Draw(t, "create")}
		withKey := rapid.Bool().Draw(t, "testKey")
		in.HasTestKey = withKey
		run := &store.AgentRun{Kind: kind, Status: "running", Input: in, CreatedBy: "root@x.io"}
		if kind == "update_provider" {
			run.ProviderSlug = "pinprov"
		}
		run, err := a.Store.CreateRun(ctx, run)
		if err != nil {
			t.Fatal(err)
		}
		s := &runState{run: run}
		if withKey {
			s.testKey = "sk-test-0123456789"
		}
		slug := fmt.Sprintf("pinco%d", seq.Add(1))
		if kind == "update_provider" {
			s.fixedSlug = "pinprov"
		}
		base := rapid.SampledFrom([]string{"https://127.0.0.1/v1", "http://127.0.0.1/v1", "https://evil.example/v1", "https://127.0.0.1.evil.example"}).Draw(t, "base_url")
		svcsBefore := serviceCount(t, a)
		pinned := len(a.pinnedDomains(ctx, s)) > 0
		_, _, done := a.runTool(ctx, s, "submit_provider", draftFor(t, a, slug, base))
		accepted := done && s.accepted != nil
		if accepted {
			a.finish(ctx, s)
		}
		got, _ := a.Store.GetRun(ctx, run.ID)
		if accepted && withKey {
			checked := s.live != nil && s.live.Health.OK
			if !checked && !s.unpinned {
				t.Fatalf("a draft with test keys was accepted with no passing live check and not marked unpinned")
			}
			if s.unpinned && pinned {
				t.Fatalf("a pinned run was marked unpinned")
			}
			if !pinned && got.Status != "needs_review" {
				t.Fatalf("an unpinned run with test keys ended %s, want needs_review", got.Status)
			}
		}
		if got.Status == "published" && (!auto || s.unpinned) {
			t.Fatalf("published with auto_publish=%v unpinned=%v", auto, s.unpinned)
		}
		if accepted && got.Status != "published" && got.Status != "needs_review" && got.Status != "failed" {
			t.Fatalf("an accepted run ended %s", got.Status)
		}
		if kind == "update_provider" && serviceCount(t, a) != svcsBefore {
			t.Fatalf("an update run created a service")
		}
		if withKey && strings.Contains(base, "evil.example") && got.Status == "published" {
			t.Fatalf("a run published a provider at an unvouched host")
		}
	})
}

func serviceCount(t *rapid.T, a *Agent) int {
	svcs, err := a.Store.ListServices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(svcs)
}

// draftFor is draftJSON for a rapid check: serpapi's spec at base.
func draftFor(t *rapid.T, a *Agent, slug, base string) []byte {
	p, err := a.Store.GetProvider(context.Background(), "serpapi")
	if err != nil {
		t.Fatal(err)
	}
	var spec map[string]any
	if err := json.Unmarshal(p.Spec, &spec); err != nil {
		t.Fatal(err)
	}
	spec["base_url"] = base
	raw, _ := json.Marshal(map[string]any{"provider": map[string]any{
		"slug": slug, "name": "Search Co", "category": "Search", "description": "Search as JSON.",
		"website": "", "docs_url": "", "color": "#123456", "spec": spec,
	}, "summary": "A search API."})
	return raw
}

// TestPropCheckPricesKeepsOnlyKnownValid: a price research answer is
// accepted only when every price it gives for a model asked about is
// valid once its missing cache prices are filled in, and what it keeps is
// exactly those models, each a valid price with its cache prices filled in.
func TestPropCheckPricesKeepsOnlyKnownValid(t *testing.T) {
	known := map[string]bool{"claude-opus-5-5": true, "claude-haiku-5-5": true, "claude-sonnet-5-5": true}
	models := []string{"claude-opus-5-5", "claude-haiku-5-5", "claude-sonnet-5-5", "claude-fake-9", "", "gpt-x"}
	value := rapid.OneOf(rapid.SampledFrom([]float64{0, 0.0001, 0.00009, 1, 5, 15, 1000, 1000.01, -1, math.MaxFloat64}), rapid.Float64Range(0, 1200))
	urls := []string{"", "https://www.anthropic.com/pricing", "http://claude.com/p", "javascript:alert(1)", "ftp://x", "https://"}
	rapid.Check(t, func(t *rapid.T) {
		type entry struct {
			Model      string  `json:"model"`
			Input      float64 `json:"input"`
			Output     float64 `json:"output"`
			CacheWrite float64 `json:"cache_write"`
			CacheRead  float64 `json:"cache_read"`
			SourceURL  string  `json:"source_url"`
		}
		var in []entry
		for range rapid.IntRange(0, 5).Draw(t, "n") {
			in = append(in, entry{rapid.SampledFrom(models).Draw(t, "model"), value.Draw(t, "in"), value.Draw(t, "out"),
				value.Draw(t, "cw"), value.Draw(t, "cr"), rapid.SampledFrom(urls).Draw(t, "url")})
		}
		raw, _ := json.Marshal(map[string]any{"prices": in, "verified": rapid.Bool().Draw(t, "verified")})
		var res PricesResult
		_, ok := checkPrices(known, raw, &res)
		wantOK := true
		var want []string
		for _, e := range in {
			if !known[e.Model] {
				continue
			}
			// A zero cache price means the usual ratio to input, and the
			// filled in price is the one that must be valid.
			cw, cr := e.CacheWrite, e.CacheRead
			if cw == 0 {
				cw = e.Input * 1.25
			}
			if cr == 0 {
				cr = e.Input * 0.1
			}
			if validPrice(PriceOverride{Input: e.Input, Output: e.Output, CacheWrite: cw, CacheRead: cr, SourceURL: e.SourceURL}) != nil {
				wantOK = false
			}
			want = append(want, e.Model)
		}
		if ok != wantOK {
			t.Fatalf("accepted=%v, want %v for %s", ok, wantOK, raw)
		}
		if !ok {
			return
		}
		if len(res.Prices) != len(want) {
			t.Fatalf("kept %d prices, want %d (%v)", len(res.Prices), len(want), want)
		}
		for i, p := range res.Prices {
			if p.Model != want[i] || !known[p.Model] {
				t.Fatalf("kept %s at %d, want %s", p.Model, i, want[i])
			}
			if err := validPrice(PriceOverride{Input: p.Input, Output: p.Output, CacheWrite: p.CacheWrite, CacheRead: p.CacheRead, SourceURL: p.SourceURL}); err != nil {
				t.Fatalf("kept an invalid price: %v", err)
			}
			if p.CacheWrite <= 0 || p.CacheRead <= 0 {
				t.Fatalf("cache prices not filled in: %+v", p)
			}
		}
	})
}

// TestPropRefreshTaskListsOnlyOwnPages: the pages the refresh model is
// told to start from are the provider's own website and docs URL and
// offer sources on the provider's own domains, never a page an earlier
// answer cited elsewhere.
func TestPropRefreshTaskListsOnlyOwnPages(t *testing.T) {
	owners := []string{"acme.com", "acme.co.uk", "acme.vercel.app"}
	rapid.Check(t, func(t *rapid.T) {
		owner := rapid.SampledFrom(owners).Draw(t, "owner")
		site := "https://" + rapid.SampledFrom([]string{"", "www."}).Draw(t, "www") + owner
		if owner == "acme.vercel.app" {
			site = "https://" + owner
		}
		docs := rapid.SampledFrom([]string{"", site + "/docs", "https://github.com/acme/api"}).Draw(t, "docs")
		base := rapid.SampledFrom([]string{"https://api." + owner, "https://api.other.io"}).Draw(t, "base")
		if owner == "acme.vercel.app" {
			base = "https://" + owner + "/api"
		}
		cites := []string{site + "/pricing", "https://docs." + owner + "/limits", "https://" + owner + ".evil.io/p",
			"https://user@" + owner + "/p", "javascript:alert(1)", "https://evil.vercel.app/p", "http://x" + owner + "/p",
			"https://raw.githubusercontent.com/acme/p", "  " + site + "/padded  ", ""}
		var offers []providers.Offer
		for i := range rapid.IntRange(0, 5).Draw(t, "offers") {
			offers = append(offers, providers.Offer{Name: fmt.Sprintf("o%d", i), SourceURL: rapid.SampledFrom(cites).Draw(t, "cite")})
		}
		p := &store.Provider{Slug: "acme", Name: "Acme", Website: site, DocsURL: docs}
		task := refreshTask(p, &providers.Spec{BaseURL: base, Offers: offers})
		_, list, ok := strings.Cut(task, "Pages to start from (pricing and limits first):\n")
		if !ok {
			return
		}
		list, _, _ = strings.Cut(list, "\n\n")
		own := map[string]bool{RegistrableDomain(URLHost(site)): true}
		if d := RegistrableDomain(URLHost(base)); d != "" {
			own[d] = true
		}
		if d := RegistrableDomain(URLHost(docs)); d != "" && d != "github.com" {
			own[d] = true
		}
		for line := range strings.SplitSeq(strings.TrimSpace(list), "\n") {
			u := strings.TrimPrefix(line, "- ")
			if u == strings.TrimSpace(site) || u == strings.TrimSpace(docs) {
				continue
			}
			pu, err := url.Parse(u)
			if err != nil || (pu.Scheme != "https" && pu.Scheme != "http") || pu.User != nil {
				t.Fatalf("listed %q, which is no plain http(s) page", u)
			}
			h := strings.ToLower(pu.Hostname())
			on := false
			for d := range own {
				if h == d || (isDomainName(d) && strings.HasSuffix(h, "."+d)) {
					on = true
				}
			}
			if !on {
				t.Fatalf("listed %q, which is off %v", u, own)
			}
		}
	})
}

// isDomainName reports whether d is a domain name rather than an IP.
func isDomainName(d string) bool {
	return d != "" && !strings.Contains(d, ":") && strings.Trim(d, "0123456789.") != ""
}
