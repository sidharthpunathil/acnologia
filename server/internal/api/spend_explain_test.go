package api

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// The spend explanation says what each dollar went to: one row per app,
// service and endpoint (ids in paths folded), named by the offer that priced
// it, plus Claude spend by feature and what it ran for, largest first.
func TestExplainSpendGroupsByAppServiceAndEndpoint(t *testing.T) {
	e, _, tok := newOfferEnv(t, 0, "k1")
	call(t, e, "POST", "/proxy/fish/paid", tok) // offer price 0.03
	call(t, e, "POST", "/proxy/fish/paid", tok)
	call(t, e, "GET", "/proxy/fish/items/12345", tok) // no offer: 0.002 each
	call(t, e, "GET", "/proxy/fish/items/67890", tok)
	call(t, e, "GET", "/proxy/fish/search", tok) // free offer
	if err := e.st.RecordAICall(context.Background(), store.AICall{Feature: store.AIFeatureFill, Ref: "form:service", Model: "m", CostUSD: 0.5, UserEmail: "a@x.io"}); err != nil {
		t.Fatal(err)
	}

	var ex spendExplanation
	e.do(e.super, "GET", "/api/admin/usage/explain?days=1", nil, 200, &ex)
	if math.Abs(ex.TotalUSD-(0.06+0.004+0.5)) > 1e-9 || math.Abs(ex.AIUSD-0.5) > 1e-9 || ex.Requests != 5 || ex.UnpricedCalls != 1 {
		t.Fatalf("totals: %+v", ex)
	}
	if len(ex.Reasons) != 4 {
		t.Fatalf("want 4 reasons (fill, paid, items, search), got %d: %+v", len(ex.Reasons), ex.Reasons)
	}
	ai, paid, items := ex.Reasons[0], ex.Reasons[1], ex.Reasons[2]
	if ai.Kind != "ai" || !strings.Contains(ai.Why, "Form filling") || !strings.Contains(ai.Why, "service form") {
		t.Fatalf("largest reason should be the Claude call: %+v", ai)
	}
	if paid.Operation != "POST /paid" || paid.Requests != 2 || math.Abs(paid.CostUSD-0.06) > 1e-9 || paid.App == nil || paid.Service == nil || len(paid.Keys) != 1 {
		t.Fatalf("paid endpoint: %+v", paid)
	}
	if items.Operation != "GET /items/{id}" || items.Requests != 2 || !strings.Contains(items.Why, "2 times") {
		t.Fatalf("ids in the path should fold into one endpoint: %+v", items)
	}
	var share float64
	for _, r := range ex.Reasons {
		share += r.Share
	}
	if math.Abs(share-1) > 1e-9 {
		t.Fatalf("shares should add up to 1, got %v", share)
	}

	// One day, and a day with nothing.
	e.do(e.super, "GET", "/api/admin/usage/explain?day="+ex.Until, nil, 200, &ex)
	if len(ex.Reasons) != 4 {
		t.Fatalf("today: %d reasons", len(ex.Reasons))
	}
	e.do(e.super, "GET", "/api/admin/usage/explain?day=2001-01-01", nil, 200, &ex)
	if len(ex.Reasons) != 0 || ex.TotalUSD != 0 {
		t.Fatalf("empty day: %+v", ex)
	}
	e.do(e.super, "GET", "/api/admin/usage/explain?days=0", nil, 400, nil)
	e.do(e.super, "GET", "/api/admin/usage/explain?day=yesterday", nil, 400, nil)
}

func TestFoldPathIDs(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"/v1/text-to-speech/21m00Tcm4TlvDq8ikWAM": "/v1/text-to-speech/{id}",
		"/v1/items/123": "/v1/items/{id}",
		"/v1/runs/0f8fad5b-d9cb-469f-a165-70867728950e":   "/v1/runs/{id}",
		"/v1/objects/deadbeefcafe1234":                    "/v1/objects/{id}",
		"/v1/chat/completions":                            "/v1/chat/completions",
		"/v2/models/gpt-4o-mini":                          "/v2/models/gpt-4o-mini",
		"/search.json":                                    "/search.json",
		"/v1beta/models/gemini-2.5-flash:generateContent": "/v1beta/models/gemini-2.5-flash:generateContent",
	} {
		if got := foldPathIDs(in); got != want {
			t.Errorf("foldPathIDs(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string][2]string{
		"POST /v1/x (queued 120ms for a free key)": {"POST", "/v1/x"},
		"GET /a?b=c": {"GET", "/a"},
	} {
		m, p, ok := splitRequestLine(in)
		if !ok || m != want[0] || p != want[1] {
			t.Errorf("splitRequestLine(%q) = %q %q %v", in, m, p, ok)
		}
	}
	if _, _, ok := splitRequestLine("MCP search_tool"); ok {
		t.Error("an MCP detail is not a request line")
	}
}

// Apps choose their paths, so a range may hold one request line per
// request. Only the costliest spendGroupLimit lines are read; the traffic of
// the rest is summed in Other, and the totals still count every request.
func TestExplainSpendBoundsRequestLines(t *testing.T) {
	e, _, tok := newOfferEnv(t, 0, "k1")
	call(t, e, "POST", "/proxy/fish/paid", tok) // 0.03
	call(t, e, "POST", "/proxy/fish/paid", tok)
	for _, p := range []string{"a", "b", "c", "d", "e"} {
		call(t, e, "GET", "/proxy/fish/unique-"+p, tok) // 0.002 each, one line each
	}
	old := spendGroupLimit
	spendGroupLimit = 3
	t.Cleanup(func() { spendGroupLimit = old })
	groups, err := e.st.SpendGroups(context.Background(), time.Now().Add(-time.Hour), time.Now().Add(time.Hour), true, spendGroupLimit)
	if err != nil || len(groups) != 3 || groups[0].Detail != "POST /paid" {
		t.Fatalf("groups: %v %+v", err, groups)
	}

	var ex spendExplanation
	e.do(e.super, "GET", "/api/admin/usage/explain?days=1", nil, 200, &ex)
	if ex.Requests != 7 || math.Abs(ex.ProviderUSD-(0.06+0.01)) > 1e-9 {
		t.Fatalf("totals: requests %d, cost %v", ex.Requests, ex.ProviderUSD)
	}
	if len(ex.Reasons) != 3 || ex.Other == nil || ex.Other.Requests != 3 || math.Abs(ex.Other.CostUSD-0.006) > 1e-9 || !strings.Contains(ex.Other.Why, "3 more request lines") {
		t.Fatalf("reasons %d, other %+v", len(ex.Reasons), ex.Other)
	}
	var share float64
	for _, r := range ex.Reasons {
		share += r.Share
	}
	if math.Abs(share+ex.Other.Share-1) > 1e-9 {
		t.Fatalf("shares should add up to 1, got %v", share+ex.Other.Share)
	}
}
