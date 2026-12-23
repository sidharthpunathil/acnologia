package pool

import (
	"context"
	"strings"
	"testing"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// One party may hold several shares, so two share apps never confirm each
// other's verdict on a key: it lands once an app of the server's own agrees.
func TestShareAppsDoNotCorroborateEachOther(t *testing.T) {
	t.Parallel()
	p, st, sv, ids := leastUsedPool(t)
	ctx := context.Background()
	status := func(id int64) *store.Key {
		k, err := st.GetKey(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	for _, o := range []providers.Outcome{providers.Invalid, providers.Banned} {
		id := ids[0]
		if o == providers.Banned {
			id = ids[1]
		}
		r := providers.Result{Outcome: o, Message: "echoed"}
		for _, shareApp := range []int64{101, 102, 103} {
			if err := p.ApplyProxied(ctx, sv, status(id), shareApp, true, r); err != nil {
				t.Fatal(err)
			}
		}
		if k := status(id); k.Status != store.StatusActive || !strings.HasPrefix(k.LastError, "unconfirmed "+string(o)) {
			t.Fatalf("share apps alone retired the key: %s, %q", k.Status, k.LastError)
		}
		if err := p.ApplyProxied(ctx, sv, status(id), 1, false, r); err != nil {
			t.Fatal(err)
		}
		if k := status(id); k.Status == store.StatusActive {
			t.Fatalf("an own app agreeing with a share app should confirm %s", o)
		}
	}

	// Two of the server's own apps still confirm each other.
	r := providers.Result{Outcome: providers.Invalid}
	for _, app := range []int64{1, 2} {
		if err := p.ApplyProxied(ctx, sv, status(ids[2]), app, false, r); err != nil {
			t.Fatal(err)
		}
	}
	if k := status(ids[2]); k.Status != store.StatusInvalid {
		t.Fatalf("two own apps agreeing should confirm the verdict, got %s", k.Status)
	}
}
