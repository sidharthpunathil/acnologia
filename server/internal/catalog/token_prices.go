package catalog

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"strings"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// backfillTokenPrices gives a built-in provider's stored model offers the
// structured token price (Model and Price) this release ships, so budgets
// count their token spend on installs seeded before prices were
// structured. Only an offer that still reads exactly as shipped is filled:
// same name, same notes (which state the price), no price and no model of
// its own. An offer a person or the offers refresh changed is left alone.
// It writes in place, with no new version, as the refresh does for
// checked_at, so the provider still reads as unedited.
func (c *Catalog) backfillTokenPrices(ctx context.Context, cur *store.Provider, top specTop, b providers.Builtin) bool {
	if !cur.Builtin || top == nil {
		return false
	}
	shipped := map[string]providers.Offer{}
	for _, o := range b.Spec.Offers {
		if o.Model != "" && o.Price != nil && o.Price.Unit == "token" {
			shipped[strings.ToLower(o.Name)] = o
		}
	}
	if len(shipped) == 0 {
		return false
	}
	if top["offers"] == nil {
		return false
	}
	var offers []providers.Offer
	if json.Unmarshal(top["offers"], &offers) != nil {
		return false
	}
	changed := false
	for i, o := range offers {
		s, ok := shipped[strings.ToLower(o.Name)]
		if !ok || o.Price != nil || o.Model != "" || o.Free || strings.TrimSpace(o.Notes) != strings.TrimSpace(s.Notes) {
			continue
		}
		p := *s.Price
		offers[i].Model, offers[i].Price = s.Model, &p
		changed = true
	}
	if !changed {
		return false
	}
	next, err := json.Marshal(offers)
	if err != nil {
		return false
	}
	raw := maps.Clone(top)
	raw["offers"] = next
	spec, err := json.Marshal(raw)
	if err != nil {
		return false
	}
	if _, err := providers.DecodeSpec(spec); err != nil {
		return false
	}
	if ok, err := c.Store.TouchProviderSpec(ctx, cur.Slug, cur.Version, spec); err != nil || !ok {
		slog.Warn("could not add token prices to built-in provider", "slug", cur.Slug, "err", err)
		return false
	}
	return true
}
