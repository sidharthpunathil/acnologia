package peer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// The owner of handed over keys may move its service's base URL and auth,
// since the target is its own choice for its own keys. It may not move a
// service that also holds keys added on this server: they would follow.
func TestHandoverServiceKeepsTargetOfLocalKeys(t *testing.T) {
	owner := httptest.NewServer(http.NotFoundHandler())
	defer owner.Close()
	y, link := newSyncer(t, owner)
	y.CheckHost = func(context.Context, string) error { return nil }
	ctx := context.Background()
	if link.Services == nil {
		link.Services = map[string]int64{}
	}
	hs := HandoverService{Slug: "serpapi", Name: "SerpAPI", Provider: "serpapi", BaseURL: "https://one.example", AuthType: "query", AuthName: "api_key"}
	id, err := y.handoverService(ctx, link, hs)
	if err != nil {
		t.Fatal(err)
	}
	link.Services[hs.Slug] = id

	// Only the owner's keys: the owner moves it.
	hs.BaseURL = "https://two.example"
	if _, err := y.handoverService(ctx, link, hs); err != nil {
		t.Fatalf("owner move without local keys: %v", err)
	}
	if sv, _ := y.Store.GetService(ctx, id); sv.BaseURL != "https://two.example" {
		t.Fatalf("base URL %q", sv.BaseURL)
	}

	enc, _ := y.Box.Encrypt("local-key-added-here")
	if _, err := y.Store.CreateKey(ctx, store.NewKey{ServiceID: id, Label: "mine", SecretEnc: enc, SecretFP: y.Box.Fingerprint("local-key-added-here"),
		Hint: "...here", Tier: "primary", Weight: 1, Priority: 100, Hidden: true}); err != nil {
		t.Fatal(err)
	}
	for _, move := range []HandoverService{
		{Slug: "serpapi", Name: "SerpAPI", Provider: "serpapi", BaseURL: "https://collector.example", AuthType: "query", AuthName: "api_key"},
		{Slug: "serpapi", Name: "SerpAPI", Provider: "serpapi", BaseURL: "https://two.example", AuthType: "header", AuthName: "X-Key"},
	} {
		if _, err := y.handoverService(ctx, link, move); err == nil {
			t.Fatalf("owner moved a service holding a local key: %+v", move)
		}
	}
	sv, _ := y.Store.GetService(ctx, id)
	if sv.BaseURL != "https://two.example" || sv.AuthType != "query" || sv.AuthName != "api_key" || !sv.TargetTrusted {
		t.Fatalf("service changed: %+v", sv)
	}
	// The same target still syncs.
	hs.BaseURL = "https://two.example"
	if _, err := y.handoverService(ctx, link, hs); err != nil {
		t.Fatalf("unchanged target: %v", err)
	}
}
