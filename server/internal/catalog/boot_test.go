package catalog

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// A restart runs the backfills in order, each on what the one before it
// wrote, fills a logo that went missing, and a second restart changes
// nothing.
func TestBootBackfillsChainAndLogo(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	c := &Catalog{Store: st}
	if err := c.Boot(ctx); err != nil {
		t.Fatal(err)
	}
	// An install from before offers, guides and affinity: version 1 with
	// none of them, and a logo that is gone.
	p, err := st.GetProvider(ctx, "openai")
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(p.Spec, &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"offers", "guide", "affinity"} {
		if raw[k] == nil {
			t.Fatalf("openai ships no %s; pick another provider for this test", k)
		}
		delete(raw, k)
	}
	old, _ := json.Marshal(raw)
	if ok, err := st.TouchProviderSpec(ctx, "openai", p.Version, old); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := st.SetProviderLogo(ctx, "tavily", nil, ""); err != nil {
		t.Fatal(err)
	}

	if err := c.Boot(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := st.GetProvider(ctx, "openai")
	if err != nil {
		t.Fatal(err)
	}
	raw = nil
	if err := json.Unmarshal(after.Spec, &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"offers", "guide", "affinity"} {
		if raw[k] == nil || string(raw[k]) == "null" {
			t.Fatalf("%s not backfilled: %s", k, after.Spec)
		}
	}
	if after.Version != 4 {
		t.Fatalf("version %d, want 4 (offers, guide, affinity)", after.Version)
	}
	if data, _, err := st.ProviderLogo(ctx, "tavily"); err != nil || len(data) == 0 {
		t.Fatalf("tavily logo not restored: %v", err)
	}

	if err := c.Boot(ctx); err != nil {
		t.Fatal(err)
	}
	if again, _ := st.GetProvider(ctx, "openai"); again.Version != 4 {
		t.Fatalf("a second restart wrote version %d", again.Version)
	}
}
