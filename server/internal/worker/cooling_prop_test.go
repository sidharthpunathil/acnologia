package worker

import (
	"context"
	"fmt"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/notify"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// A key's rest is reported once, however often the server restarts during
// it: key.cooling goes out when a key is resting and no rest reported
// before runs past now, and never twice for one key and end time.
func TestPropKeyCoolingOncePerRestAcrossRestarts(t *testing.T) {
	t.Parallel()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	sv, err := st.CreateService(ctx, &store.Service{Slug: "svc", Name: "Svc", Provider: "generic", BaseURL: "https://x.example",
		AuthType: "header", AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 60, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	var keys []int64
	for i := range 3 {
		ks, _, err := st.CreateKeys(ctx, []store.NewKey{{ServiceID: sv.ID, Label: fmt.Sprint("k", i), SecretEnc: []byte("x"), SecretFP: fmt.Sprint("fp", i)}})
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, ks[0].ID)
	}
	// Every run starts later than the one before, so marks a run left are
	// long past.
	clock := time.Now().Add(24 * time.Hour)
	rapid.Check(t, func(rt *rapid.T) {
		clock = clock.Add(365 * 24 * time.Hour)
		now := clock
		if _, err := st.DB.Exec(`UPDATE keys SET cooldown_until=NULL`); err != nil {
			rt.Fatal(err)
		}
		var got []notify.Event
		newWorker := func() *Worker {
			return &Worker{Store: st, emit: func(e notify.Event) { got = append(got, e) }}
		}
		w := newWorker()
		reported := map[int64]time.Time{} // the latest end reported per key
		sent := map[string]int{}
		rt.Repeat(map[string]func(*rapid.T){
			"rest": func(rt *rapid.T) {
				k := rapid.SampledFrom(keys).Draw(rt, "key")
				until := now.Add(time.Duration(rapid.IntRange(1, 120).Draw(rt, "minutes")) * time.Minute)
				if _, err := st.DB.Exec(`UPDATE keys SET cooldown_until=? WHERE id=?`, until.Unix(), k); err != nil {
					rt.Fatal(err)
				}
			},
			"time passes": func(rt *rapid.T) {
				now = now.Add(time.Duration(rapid.IntRange(1, 90).Draw(rt, "minutes")) * time.Minute)
			},
			"restart": func(rt *rapid.T) {
				w = newWorker()
			},
			"check": func(rt *rapid.T) {
				resting, err := st.CoolingKeys(ctx, now)
				if err != nil {
					rt.Fatal(err)
				}
				want := map[int64]bool{}
				for _, k := range resting {
					if last, ok := reported[k.ID]; !ok || !last.After(now) {
						want[k.ID] = true
					}
					if k.Until.After(reported[k.ID]) {
						reported[k.ID] = k.Until
					}
				}
				got = got[:0]
				w.CheckCooling(ctx, now)
				if len(got) != len(want) {
					rt.Fatalf("%d key.cooling alerts, want %d (%v)", len(got), len(want), want)
				}
				for _, e := range got {
					if !want[e.KeyID] {
						rt.Fatalf("key %d reported again during a rest already reported", e.KeyID)
					}
					id := fmt.Sprint(e.KeyID, e.Data["until"])
					if sent[id]++; sent[id] > 1 {
						rt.Fatalf("key %d reported twice for the rest until %v", e.KeyID, e.Data["until"])
					}
				}
			},
		})
	})
}
