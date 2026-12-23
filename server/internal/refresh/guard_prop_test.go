package refresh

import (
	"flag"
	"math"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/agent"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
)

// checks sets rapid's check count for a property, unless -rapid.checks
// was given: a cheap pure property gets more, one that runs whole
// refreshes fewer.
func checks(t *testing.T, n int) {
	f := flag.Lookup("rapid.checks")
	if f == nil || f.Value.String() != f.DefValue {
		return
	}
	_ = f.Value.Set(strconv.Itoa(n))
	t.Cleanup(func() { _ = f.Value.Set(f.DefValue) })
}

// onOwnSite is the oracle's own reading of "an http(s) page on one of
// domains": a parsed URL with no user info whose host is a domain or a
// subdomain of one.
func onOwnSite(raw string, domains []string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Hostname() == "" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	for _, d := range domains {
		if h == d || strings.HasSuffix(h, "."+d) {
			return true
		}
	}
	return false
}

// within is the oracle's price bound: equal, or both finite and positive
// with a ratio in [1/4, 4].
func within(a, b float64) bool {
	if a == b {
		return true
	}
	if !(a > 0) || !(b > 0) || math.IsInf(a, 0) || math.IsInf(b, 0) {
		return false
	}
	return b/a <= 4 && b/a >= 0.25
}

var (
	priceValues = []float64{0, 1e-7, 3e-6, 0.001, 0.5, 1, 5, 1000}
	priceRatios = []float64{1, 1, 0.25, 0.2499, 4, 4.0001, 3.9, 2, 0.5, 10, 0, -1, math.NaN(), math.Inf(1)}
	nameVariant = []func(string) string{
		func(s string) string { return s },
		strings.ToLower,
		strings.ToUpper,
		func(s string) string { return " " + s + " " },
		func(s string) string { return strings.Replace(s, " ", "  ", 1) },
		func(s string) string { return strings.Replace(s, " ", "\u200b", 1) },
		func(s string) string { return strings.Replace(s, " ", "\t", 1) },
	}
	cites = []string{"https://acme.com/pricing", "http://docs.acme.com/limits", "https://ACME.com/p",
		"https://acme.com.evil.io/p", "https://evil.io/acme.com", "https://user@acme.com/p", "javascript:alert(1)",
		"", "https://notacme.com/p", "//acme.com/p"}
)

func drawPrice(t *rapid.T, label string) *providers.Price {
	if rapid.IntRange(0, 5).Draw(t, label+"nil") == 0 {
		return nil
	}
	p := &providers.Price{Amount: rapid.SampledFrom(priceValues).Draw(t, label+"amount"),
		Unit:     rapid.SampledFrom([]string{"request", "token", "credit"}).Draw(t, label+"unit"),
		Currency: rapid.SampledFrom([]string{"", "USD", "EUR"}).Draw(t, label+"currency")}
	if p.Unit == "token" && rapid.Bool().Draw(t, label+"out") {
		p.OutputAmount = rapid.SampledFrom(priceValues).Draw(t, label+"outAmount")
	}
	if rapid.Bool().Draw(t, label+"per") {
		p.PerRequest = rapid.SampledFrom([]float64{1, 2, 5}).Draw(t, label+"perRequest")
	}
	return p
}

func drawLimits(t *rapid.T, label string) []providers.Limit {
	var out []providers.Limit
	pers := []string{"second", "minute", "day", "month"}
	for i := range rapid.IntRange(0, 2).Draw(t, label+"n") {
		out = append(out, providers.Limit{Count: rapid.SampledFrom([]int64{1, 10, 100}).Draw(t, label+"count"),
			Per: pers[i], Unit: rapid.SampledFrom([]string{"", "requests", "credits"}).Draw(t, label+"unit")})
	}
	return out
}

// mutate is what a proposal may do to one offer: each field kept or moved
// toward an edge.
func mutate(t *rapid.T, o providers.Offer) providers.Offer {
	n := o
	n.Name = rapid.SampledFrom(nameVariant).Draw(t, "nameVariant")(o.Name)
	n.CheckedAt = "2027-01-15"
	if o.Price != nil {
		c := *o.Price
		n.Price = &c
	}
	change := rapid.IntRange(0, 20).Draw(t, "change")
	if change > 10 {
		return n // only checked_at and the spelling of the name move
	}
	n.SourceURL = rapid.SampledFrom(append(cites, cites[0], cites[0], cites[1])).Draw(t, "cite")
	switch change {
	case 0, 1:
		if n.Price != nil {
			n.Price.Amount *= rapid.SampledFrom(priceRatios).Draw(t, "ratio")
		}
	case 2:
		if n.Price != nil {
			n.Price.OutputAmount *= rapid.SampledFrom(priceRatios).Draw(t, "outRatio")
			if n.Price.OutputAmount == 0 {
				n.Price.OutputAmount = rapid.SampledFrom(priceValues).Draw(t, "newOut")
			}
		}
	case 3:
		n.Price = drawPrice(t, "new")
	case 4:
		n.Limits = drawLimits(t, "newLimits")
	case 5:
		if len(n.Limits) > 0 {
			ls := append([]providers.Limit{}, n.Limits...)
			ls[0].Count += rapid.SampledFrom([]int64{-1, 1, 1000}).Draw(t, "countDelta")
			n.Limits = ls
		}
	case 6:
		n.Concurrency = rapid.SampledFrom([]int{0, 1, 2, 5, 10}).Draw(t, "concurrency")
	case 7:
		n.Free = !n.Free
	case 8:
		n.Notes = rapid.SampledFrom([]string{"", "new notes", o.Notes + " ", "  " + o.Notes}).Draw(t, "notes")
	case 9:
		n.Match = rapid.SampledFrom([]*providers.OfferMatch{nil, {Path: "/search"}, {Method: "post", Path: "/x"}, {Method: "get"}}).Draw(t, "match")
	case 10:
		n.Model = rapid.SampledFrom([]string{"", "m1", " m1 ", "m2"}).Draw(t, "model")
	}
	return n
}

func drawOffers(t *rapid.T) []providers.Offer {
	names := []string{"Basic Plan", "Pro Plan", "Search Api", "Token Use"}
	var cur []providers.Offer
	for i := range rapid.SampledFrom([]int{1, 1, 2, 2, 3, len(names)}).Draw(t, "curN") {
		cur = append(cur, providers.Offer{Name: names[i], Price: drawPrice(t, "cur"), Limits: drawLimits(t, "curLimits"),
			Concurrency: rapid.SampledFrom([]int{0, 2, 5}).Draw(t, "curConc"), Notes: rapid.SampledFrom([]string{"", "per call"}).Draw(t, "curNotes"),
			Model: rapid.SampledFrom([]string{"", "m1"}).Draw(t, "curModel"), SourceURL: "https://acme.com/pricing"})
	}
	return cur
}

// checkApplied is the oracle for one proposed offer that AutoApply let
// through against the stored one it replaces.
func checkApplied(t *rapid.T, c, n providers.Offer, domains []string) {
	if len(offerFields(c, n)) == 0 {
		return
	}
	if !onOwnSite(n.SourceURL, domains) {
		t.Fatalf("%q changed citing %q, off %v", n.Name, n.SourceURL, domains)
	}
	a, b := normPrice(c.Price), normPrice(n.Price)
	if !reflect.DeepEqual(a, b) {
		if a == nil || b == nil || a.Unit != b.Unit || a.Currency != b.Currency || a.PerRequest != b.PerRequest {
			t.Fatalf("%q price %+v became %+v on its own", n.Name, a, b)
		}
		if !within(a.Amount, b.Amount) || !within(a.OutputAmount, b.OutputAmount) {
			t.Fatalf("%q price moved %v -> %v (output %v -> %v) on its own", n.Name, a.Amount, b.Amount, a.OutputAmount, b.OutputAmount)
		}
	}
	old := map[string]int64{}
	for _, l := range normLimits(c.Limits) {
		old[l.Per+"|"+l.Unit] = l.Count
	}
	nl := map[string]int64{}
	for _, l := range normLimits(n.Limits) {
		nl[l.Per+"|"+l.Unit] = l.Count
		if was, ok := old[l.Per+"|"+l.Unit]; !ok || l.Count < was {
			t.Fatalf("%q limits %v became %v on its own", n.Name, c.Limits, n.Limits)
		}
	}
	if len(nl) < len(old) {
		t.Fatalf("%q dropped a limit on its own: %v -> %v", n.Name, c.Limits, n.Limits)
	}
	if n.Concurrency != c.Concurrency && !(c.Concurrency > 0 && n.Concurrency > c.Concurrency) {
		t.Fatalf("%q concurrency %d -> %d on its own", n.Name, c.Concurrency, n.Concurrency)
	}
	if !reflect.DeepEqual(normMatch(c.Match), normMatch(n.Match)) || c.Free != n.Free ||
		strings.Join(strings.Fields(c.Notes), " ") != strings.Join(strings.Fields(n.Notes), " ") ||
		strings.TrimSpace(c.Model) != strings.TrimSpace(n.Model) {
		t.Fatalf("%q match, free, notes or model changed on its own: %+v -> %+v", n.Name, c, n)
	}
}

// TestPropAutoApplyBounded: whatever offers the model proposes (cleaned as
// the refresh cleans them), a change that applies with no person keeps
// every offer, cites the provider's own site for each changed one, moves
// prices within 4x with the same unit, currency and per request use,
// loosens limits only, and leaves match, free, notes and model alone. The
// same holds for what is actually published.
func TestPropAutoApplyBounded(t *testing.T) {
	checks(t, 1000)
	domains := []string{"acme.com"}
	rapid.Check(t, func(t *rapid.T) {
		cur := drawOffers(t)
		var next []providers.Offer
		for _, o := range cur {
			if rapid.IntRange(0, 9).Draw(t, "drop") == 0 {
				continue
			}
			next = append(next, mutate(t, o))
			if rapid.IntRange(0, 4).Draw(t, "dup") == 0 {
				next = append(next, mutate(t, o)) // the same name, spelled another way
			}
		}
		if rapid.IntRange(0, 9).Draw(t, "add") == 0 {
			next = append(next, providers.Offer{Name: "Extra", SourceURL: rapid.SampledFrom(cites).Draw(t, "addCite")})
		}
		next = cleanOffers(next)
		d := DiffOffers(cur, next)
		ok, why := AutoApply(d, cur, next, domains)
		if !ok {
			if why == "" {
				t.Fatal("refused without a reason")
			}
			return
		}
		if len(next) == 0 {
			t.Fatal("applied a proposal with no offers")
		}
		byKey := map[string]providers.Offer{}
		for _, c := range cur {
			byKey[strings.ToLower(strings.TrimSpace(c.Name))] = c
		}
		seen := map[string]bool{}
		for _, n := range next {
			k := strings.ToLower(strings.TrimSpace(n.Name))
			c, ok := byKey[k]
			if !ok {
				t.Fatalf("applied a proposal that adds %q", n.Name)
			}
			seen[k] = true
			checkApplied(t, c, n, domains)
		}
		if len(seen) != len(byKey) {
			t.Fatalf("applied a proposal that removes an offer: %d of %d kept", len(seen), len(byKey))
		}
		merged := mergeApproved(cur, next)
		for i, m := range merged {
			checkApplied(t, cur[i], m, domains)
		}
	})
}

// TestPropTokenPriceChangesNeedReview: for a token priced offer, a
// proposal that changes its model, or whose output price appears,
// vanishes or moves past 4x, waits for review; one that moves only the
// input and output prices within 4x, citing the provider's own site,
// applies on its own.
func TestPropTokenPriceChangesNeedReview(t *testing.T) {
	domains := []string{"acme.com"}
	amount := rapid.Float64Range(1e-7, 1e-4)
	ratio := rapid.OneOf(rapid.SampledFrom([]float64{1, 0.25, 4, 4 * (1 + 1e-9), 0.25 * (1 - 1e-9), 3.999, 0.2501, 0}), rapid.Float64Range(0.1, 6))
	rapid.Check(t, func(t *rapid.T) {
		model := rapid.SampledFrom([]string{"claude-x", "gpt-y"}).Draw(t, "model")
		o := providers.Offer{Name: "Tokens", Model: model, SourceURL: "https://acme.com/pricing",
			Price: &providers.Price{Unit: "token", Amount: amount.Draw(t, "in"), OutputAmount: amount.Draw(t, "out")}}
		if rapid.IntRange(0, 4).Draw(t, "noOut") == 0 {
			o.Price.OutputAmount = 0
		}
		n := o
		p := *o.Price
		n.Price = &p
		n.Model = rapid.SampledFrom([]string{model, " " + model + " ", "", "other-model"}).Draw(t, "newModel")
		rIn, rOut := ratio.Draw(t, "rIn"), ratio.Draw(t, "rOut")
		n.Price.Amount *= rIn
		n.Price.OutputAmount *= rOut
		if o.Price.OutputAmount == 0 && rapid.Bool().Draw(t, "outAppears") {
			n.Price.OutputAmount = amount.Draw(t, "newOut")
		}
		n.SourceURL = rapid.SampledFrom([]string{"https://acme.com/pricing", "https://docs.acme.com/tokens"}).Draw(t, "cite")
		got, _ := AutoApply(DiffOffers([]providers.Offer{o}, []providers.Offer{n}), []providers.Offer{o}, []providers.Offer{n}, domains)
		want := strings.TrimSpace(n.Model) == strings.TrimSpace(o.Model) &&
			within(o.Price.Amount, n.Price.Amount) && within(o.Price.OutputAmount, n.Price.OutputAmount)
		if got != want {
			t.Fatalf("model %q -> %q, price %g/%g -> %g/%g: applied=%v, want %v", o.Model, n.Model,
				o.Price.Amount, o.Price.OutputAmount, n.Price.Amount, n.Price.OutputAmount, got, want)
		}
	})
}

// TestPropAutoApplyPricesBounded: Claude price changes apply with no
// person only when every changed model has a current price, cites an
// https page on anthropic.com or claude.com, and moves each price within
// 4x of the current one.
func TestPropAutoApplyPricesBounded(t *testing.T) {
	models := []string{"claude-opus-5-5", "claude-haiku-5-5", "claude-sonnet-5-5"}
	value := rapid.SampledFrom([]float64{0, 0.08, 0.3, 1, 1.25, 3, 5, 15, 75, 1000})
	srcs := []string{"https://www.anthropic.com/pricing", "https://docs.claude.com/en/pricing", "https://anthropic.com/p",
		"http://www.anthropic.com/pricing", "https://anthropic.com.evil.io/p", "https://user@anthropic.com/p",
		"https://evil.io/anthropic.com", "https://notanthropic.com/p", "", "javascript:alert(1)", "https://claude.ai/pricing"}
	rapid.Check(t, func(t *rapid.T) {
		var cur []agent.ModelPrice
		for _, m := range models[:rapid.IntRange(1, len(models)).Draw(t, "curN")] {
			cur = append(cur, agent.ModelPrice{Model: m, Input: value.Draw(t, "in"), Output: value.Draw(t, "out"),
				CacheWrite: value.Draw(t, "cw"), CacheRead: value.Draw(t, "cr")})
		}
		var next []agent.ModelPrice
		for range rapid.IntRange(0, 4).Draw(t, "nextN") {
			n := agent.ModelPrice{Model: rapid.SampledFrom(append(models, "claude-new-9")).Draw(t, "model"),
				SourceURL: rapid.SampledFrom(srcs).Draw(t, "src")}
			base := cur[0]
			for _, c := range cur {
				if c.Model == n.Model {
					base = c
				}
			}
			mul := func(v float64) float64 { return v * rapid.SampledFrom(priceRatios[:10]).Draw(t, "ratio") }
			n.Input, n.Output, n.CacheWrite, n.CacheRead = mul(base.Input), mul(base.Output), mul(base.CacheWrite), mul(base.CacheRead)
			next = append(next, n)
		}
		_, changed := DiffPrices(cur, next)
		ok, _ := AutoApplyPrices(cur, changed)
		if !ok {
			return
		}
		was := map[string]agent.ModelPrice{}
		for _, c := range cur {
			was[c.Model] = c
		}
		for _, p := range changed {
			c, known := was[p.Model]
			if !known {
				t.Fatalf("applied a price for %s, which has none", p.Model)
			}
			u, err := url.Parse(p.SourceURL)
			if err != nil || u.Scheme != "https" || !onOwnSite(p.SourceURL, agent.PriceSourceDomains) {
				t.Fatalf("applied %s citing %q", p.Model, p.SourceURL)
			}
			for _, f := range [][2]float64{{c.Input, p.Input}, {c.Output, p.Output}, {c.CacheWrite, p.CacheWrite}, {c.CacheRead, p.CacheRead}} {
				if math.Abs(f[0]-f[1]) > 1e-9 && !within(f[0], f[1]) {
					t.Fatalf("applied %s moving %v -> %v", p.Model, f[0], f[1])
				}
			}
		}
	})
}

// TestPropCleanOffersSafe: whatever names, notes and source URLs the model
// writes, the cleaned offers have names and notes with no control or
// invisible format characters and no runs of space, and keep a source URL
// only when it is a plain http(s) URL with a host and no user info.
func TestPropCleanOffersSafe(t *testing.T) {
	tricky := rapid.SampledFrom([]string{"\u202e", "\u200b", "\u2028", "\x00", "\t", "\n", "\r", "  ", "\u00a0", "\ufeff", "\x7f", "\u0085", "é", "名"})
	text := rapid.Custom(func(t *rapid.T) string {
		var b strings.Builder
		for range rapid.IntRange(0, 8).Draw(t, "parts") {
			if rapid.Bool().Draw(t, "trick") {
				b.WriteString(tricky.Draw(t, "tricky"))
			} else {
				b.WriteString(rapid.StringN(0, 4, -1).Draw(t, "plain"))
			}
		}
		return b.String()
	})
	rawURL := rapid.OneOf(rapid.SampledFrom([]string{"https://acme.com/p", " https://acme.com/p ", "https://user:pw@acme.com/p",
		"https://acme.com\\@evil.io/p", "javascript:alert(1)", "data:text/html,x", "https://", "http:///x", "https://ac me.com/p",
		"https://xn--80ak6aa92e.com/p", "//acme.com/p", "HTTPS://ACME.COM/P", "ftp://acme.com/p", ""}), text)
	rapid.Check(t, func(t *rapid.T) {
		var in []providers.Offer
		for range rapid.IntRange(0, 4).Draw(t, "n") {
			in = append(in, providers.Offer{Name: text.Draw(t, "name"), Notes: text.Draw(t, "notes"), SourceURL: rawURL.Draw(t, "url")})
		}
		out := cleanOffers(in)
		if len(out) != len(in) {
			t.Fatalf("%d offers in, %d out", len(in), len(out))
		}
		for _, o := range out {
			for _, s := range []string{o.Name, o.Notes} {
				for _, r := range s {
					if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
						t.Fatalf("%q keeps %U", s, r)
					}
				}
				if s != strings.TrimSpace(s) || strings.Join(strings.Fields(s), " ") != s {
					t.Fatalf("%q keeps a run of space", s)
				}
			}
			if o.SourceURL == "" {
				continue
			}
			u, err := url.Parse(o.SourceURL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
				t.Fatalf("kept source_url %q", o.SourceURL)
			}
		}
	})
}
