package api

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
	"github.com/sidharthpunathil/acnologia/server/internal/tokenmeter"
)

// TestChatCompletionsTokenCost: OpenAI's model offers match the Responses
// API, and a Chat Completions call of the same model is priced by its
// tokens at the same rates, so the app's spend counts it.
func TestChatCompletionsTokenCost(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"x","model":"gpt-6-astra","choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":1000,"completion_tokens":500,"total_tokens":1500}}`)
	}))
	t.Cleanup(llm.Close)
	var svc store.Service
	e.do(e.super, "POST", "/api/admin/services", map[string]any{"provider": "openai", "slug": "gpt", "base_url": llm.URL}, 201, &svc)
	e.do(e.super, "POST", "/api/admin/services/"+itoa(int(svc.ID))+"/keys", map[string]any{"keys": []map[string]any{{"secret": "sk-test-chat-cost-1"}}}, 201, nil)
	appID, tok := e.app(map[string]any{"name": "chat", "mode": "proxy"})
	e.do(http.DefaultClient, "POST", "/proxy/gpt/v1/chat/completions", map[string]any{"model": "gpt-6-astra", "messages": []any{}}, 200, nil, "Authorization", "Bearer "+tok)

	// GPT-6 Astra is $10 input and $50 output per million tokens.
	want := (1000*10.0 + 500*50.0) / 1e6
	var u store.AppUsage
	deadline := time.Now().Add(3 * time.Second)
	for {
		u, _ = e.st.GetAppUsage(context.Background(), appID, time.Now())
		if u.TodayCost > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if math.Abs(u.TodayCost-want) > 1e-9 {
		t.Fatalf("chat completions spend %v, want %v", u.TodayCost, want)
	}
}

// TestTokenCostModel: the request's "model" key is read exactly (a "MODEL"
// the upstream ignores does not set the price), and when the answer names a
// dearer model than the request, the dearer one is charged.
func TestTokenCostModel(t *testing.T) {
	t.Parallel()
	prov := &providers.Spec{Offers: []providers.Offer{
		{Name: "Big", Match: &providers.OfferMatch{Method: "POST", Path: "/v1/chat"}, Model: "big", Price: &providers.Price{Amount: 1e-5, Unit: "token"}},
		{Name: "Small", Match: &providers.OfferMatch{Method: "POST", Path: "/v1/chat"}, Model: "small", Price: &providers.Price{Amount: 1e-7, Unit: "token"}},
		{Name: "Any", Match: &providers.OfferMatch{Method: "POST", Path: "/v1/chat"}, Price: &providers.Price{Amount: 1e-6, Unit: "token"}},
	}}
	big, small, anyModel := 2000*1e-5, 2000*1e-7, 2000*1e-6
	cases := []struct {
		name, body, answer string
		want               float64
	}{
		{"request model", `{"model":"big"}`, `{}`, big},
		{"case variant key ignored", `{"model":"big","MODEL":"small"}`, `{}`, big},
		{"only a case variant key", `{"Model":"small"}`, `{"model":"big"}`, big},
		{"answer dearer than request", `{"model":"small"}`, `{"model":"big"}`, big},
		{"answer cheaper than request", `{"model":"big"}`, `{"model":"small"}`, big},
		{"same model", `{"model":"small"}`, `{"model":"small"}`, small},
		{"answer only", ``, `{"model":"small"}`, small},
		{"no model", ``, `{}`, anyModel},
	}
	for _, c := range cases {
		m := tokenmeter.New(io.NopCloser(strings.NewReader(c.answer)))
		_, _ = io.ReadAll(m)
		if got := tokenCost(prov, "POST", "/v1/chat", []byte(c.body), m, 1000, 1000); math.Abs(got-c.want) > 1e-12 {
			t.Errorf("%s: cost %v, want %v", c.name, got, c.want)
		}
	}
	if got := requestModel([]byte(`{"model":"big","MODEL":"small"}`)); got != "big" {
		t.Fatalf("requestModel read %q", got)
	}
}
