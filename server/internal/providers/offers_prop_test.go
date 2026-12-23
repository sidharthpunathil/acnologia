package providers

import (
	"math"
	"net/url"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// pathVariant draws path with or without its leading and trailing slash.
func pathVariant(t *rapid.T, path string) string {
	if rapid.Bool().Draw(t, "no leading slash") {
		path = strings.TrimPrefix(path, "/")
	}
	return path + rapid.SampledFrom([]string{"", "/", "//"}).Draw(t, "trailing")
}

// chatMatchedItself reports whether an offer that prices tokens matches
// path by its own match, not through the Responses alias.
func chatMatchedItself(s *Spec, path string) bool {
	for i := range s.Offers {
		o := &s.Offers[i]
		if !o.Wide() && o.tokenPrice() != nil && s.offerMatches(o, "POST", path) {
			return true
		}
	}
	return false
}

// TestPropChatTokenCostMatchesResponses (bae83e3): a token price on the
// Responses API prices Chat Completions and the legacy Completions the same,
// for any model and token counts and any slash variant of the path, as long
// as no token offer matches the chat path itself. The alias is for token
// costs only: the offer that sets a chat request's limits and request price
// is still picked by its own match.
func TestPropChatTokenCostMatchesResponses(t *testing.T) {
	var openai Spec
	for _, b := range Builtins() {
		if b.Slug == "openai" {
			openai = b.Spec
		}
	}
	var models []string
	for _, o := range openai.Offers {
		if o.Model != "" {
			models = append(models, o.Model)
		}
	}
	if len(models) == 0 {
		t.Fatal("no OpenAI model offers")
	}
	count := rapid.OneOf(rapid.SampledFrom([]int64{0, 1, 1 << 40}), rapid.Int64Range(0, 1<<32))
	rapid.Check(t, func(t *rapid.T) {
		var s Spec
		pick := models
		if rapid.Bool().Draw(t, "builtin") {
			s = openai
		} else {
			// One offer prices /v1/responses; others may be wide, unpriced
			// on the chat path, or price the chat path itself.
			s = Spec{Offers: []Offer{{Name: "resp", Match: &OfferMatch{Method: "POST", Path: "/v1/responses"}, Model: "gpt-x",
				Price: &Price{Amount: rapid.Float64Range(0, 1e-3).Draw(t, "in"), OutputAmount: rapid.Float64Range(0, 1e-3).Draw(t, "out"), Unit: "token"}}}}
			for i, n := 0, rapid.IntRange(0, 3).Draw(t, "more"); i < n; i++ {
				o := Offer{Name: "o" + string(rune('a'+i))}
				switch rapid.IntRange(0, 3).Draw(t, "kind") {
				case 0:
					o.Match = &OfferMatch{Method: "POST", Path: "/v1/chat/completions"}
					o.Limits = []Limit{{Count: 3, Per: "minute"}}
				case 1:
					o.Match = &OfferMatch{Method: "POST", Path: "/v1/chat/completions"}
					o.Price = &Price{Amount: 9, Unit: "token"}
				case 2:
					o.Price = &Price{Amount: 1e-6, Unit: "token"}
				case 3:
					o.Match = &OfferMatch{Path: "/v1/"}
					o.Price = &Price{Amount: 0.01, Unit: "request"}
				}
				s.Offers = append(s.Offers, o)
			}
			s.Offers = rapid.Permutation(s.Offers).Draw(t, "order")
			pick = append(models[:len(models):len(models)], "gpt-x")
		}
		model := rapid.SampledFrom(pick).Draw(t, "model")
		switch rapid.IntRange(0, 3).Draw(t, "model form") {
		case 1:
			model += "-2025-01-01"
		case 2:
			model = "unknown-" + model
		case 3:
			model = strings.ToUpper(model)
		}
		in, out := count.Draw(t, "in tokens"), count.Draw(t, "out tokens")
		chat := rapid.SampledFrom([]string{"/v1/chat/completions", "/v1/completions"}).Draw(t, "chat")
		if chatMatchedItself(&s, chat) {
			return
		}
		want, wantOK := s.TokenCost("POST", "/v1/responses", model, in, out)
		got, ok := s.TokenCost("POST", pathVariant(t, chat), model, in, out)
		if got != want || ok != wantOK {
			t.Fatalf("%s %s: %v %v, /v1/responses %v %v", chat, model, got, ok, want, wantOK)
		}
		if got < 0 || math.IsNaN(got) {
			t.Fatalf("token cost %v", got)
		}
		// Limits and request prices follow the chat request's own match.
		a := s.OffersFor("POST", chat)
		if a.Specific != nil && !s.offerMatches(a.Specific, "POST", chat) {
			t.Fatalf("offer %q set the limits of %s through the alias", a.Specific.Name, chat)
		}
	})
}

// TestPropOfferCostReference (OF1): for a valid offer list, the cost of a
// request is finite and at least 0, comes from the first specific offer
// that matches in stored order (else the first provider wide one), is 0
// for a free offer, and a price in another currency never decides it.
func TestPropOfferCostReference(t *testing.T) {
	paths := []string{"/v1/search", "/v1/search$", "/v1/*/items", "/v1/", "/v2/run$", "/"}
	reqPaths := []string{"/v1/search", "/v1/search/deep", "/v1/x/items", "/v1/x/items/1", "/v2/run", "/v2/run/", "/other", "v1/search", "/v1/%73earch", ""}
	offer := func(i int) *rapid.Generator[Offer] {
		return rapid.Custom(func(t *rapid.T) Offer {
			o := Offer{Name: "o" + string(rune('a'+i))}
			if !rapid.Bool().Draw(t, "wide") {
				o.Match = &OfferMatch{Method: rapid.SampledFrom([]string{"", "GET", "post"}).Draw(t, "method"), Path: rapid.SampledFrom(paths).Draw(t, "path")}
			}
			if o.Free = rapid.IntRange(0, 3).Draw(t, "free") == 0; o.Free {
				return o
			}
			if rapid.IntRange(0, 4).Draw(t, "priced") > 0 {
				o.Price = &Price{
					Amount:     rapid.OneOf(rapid.Float64Range(0, 1000), rapid.SampledFrom([]float64{0, 1e-9, 1000})).Draw(t, "amount"),
					Currency:   rapid.SampledFrom([]string{"", "USD", "EUR"}).Draw(t, "currency"),
					Unit:       rapid.SampledFrom([]string{"request", "search", "token", "minute", "credit"}).Draw(t, "unit"),
					PerRequest: rapid.SampledFrom([]float64{0, 0, 1, 2.5, 1e6}).Draw(t, "per request"),
				}
			}
			return o
		})
	}
	rapid.Check(t, func(t *rapid.T) {
		s := &Spec{BaseURL: "https://api.example.com", Auth: Auth{Type: "bearer"}, Quota: QuotaInfo{CostPerRequest: rapid.SampledFrom([]float64{0, 0.002}).Draw(t, "fallback")}}
		for i, n := 0, rapid.IntRange(0, 6).Draw(t, "offers"); i < n; i++ {
			s.Offers = append(s.Offers, offer(i).Draw(t, "offer"))
		}
		if errs := s.Validate(); len(errs) > 0 {
			t.Fatalf("drew an invalid spec: %v", errs)
		}
		method := rapid.SampledFrom([]string{"", "GET", "POST", "DELETE"}).Draw(t, "req method")
		path := rapid.SampledFrom(reqPaths).Draw(t, "req path")

		// Reference: stored order, specific first match, wide ones all.
		norm := path
		if dec, err := url.PathUnescape(norm); err == nil {
			norm = dec
		}
		if !strings.HasPrefix(norm, "/") {
			norm = "/" + norm
		}
		var specific, priced *Offer
		var wide []*Offer
		for i := range s.Offers {
			o := &s.Offers[i]
			if o.Wide() {
				wide = append(wide, o)
			} else if specific == nil && method != "" && s.offerMatches(o, method, norm) {
				specific = o
			}
		}
		priced = specific
		if priced == nil && len(wide) > 0 {
			priced = wide[0]
		}
		a := s.OffersFor(method, path)
		if a.Specific != specific || len(a.Wide) != len(wide) || a.Priced() != priced {
			t.Fatalf("OffersFor(%s %s) = %+v, reference specific %v priced %v", method, path, a, specific, priced)
		}
		want, decided := s.Quota.CostPerRequest, false
		if priced != nil {
			switch p := priced.Price; {
			case priced.Free:
				want, decided = 0, true
			case p == nil || p.Currency != "" && p.Currency != "USD":
			default:
				n := p.PerRequest
				if n == 0 && callUnits[p.Unit] {
					n = 1
				}
				if n != 0 {
					want, decided = p.Amount*n, true
				}
			}
		}
		got, known := s.CostKnown(method, path)
		if got != want || math.IsNaN(got) || math.IsInf(got, 0) || got < 0 {
			t.Fatalf("cost of %s %s = %v, reference %v (decided %v)", method, path, got, want, decided)
		}
		if known != (decided || s.Quota.CostPerRequest > 0) {
			t.Fatalf("known = %v, offer decided %v", known, decided)
		}
		if s.CostFor(method, path) != got {
			t.Fatal("CostFor and CostKnown disagree")
		}
	})
}
