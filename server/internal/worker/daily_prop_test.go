package worker

import (
	"context"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// Usage today is zeroed at most once per UTC day, however ticks fall and
// whichever write fails; and once a day has begun, a tick whose writes go
// through zeroes it.
func TestPropDailyResetOncePerDay(t *testing.T) {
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
	if _, _, err := st.CreateKeys(ctx, []store.NewKey{{ServiceID: sv.ID, Label: "k", SecretEnc: []byte("x"), SecretFP: "fp"}}); err != nil {
		t.Fatal(err)
	}
	w := &Worker{Store: st}
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	rapid.Check(t, func(rt *rapid.T) {
		// Each run starts on a day of its own, after every earlier run's.
		base = base.AddDate(0, 0, 10)
		if _, err := st.DB.Exec(`DELETE FROM meta WHERE k='usage_day'`); err != nil {
			rt.Fatal(err)
		}
		if _, err := st.DB.Exec(`DROP TRIGGER IF EXISTS fail_usage_day_insert; DROP TRIGGER IF EXISTS fail_usage_day_update`); err != nil {
			rt.Fatal(err)
		}
		at := base
		resets := map[string]int{}
		for range rapid.IntRange(1, 30).Draw(rt, "ticks") {
			at = at.Add(time.Duration(rapid.Int64Range(0, int64(20*time.Hour)).Draw(rt, "gap")))
			day := at.UTC().Format("2006-01-02")
			// Picks since the last tick.
			if _, err := st.DB.Exec(`UPDATE keys SET usage_today=usage_today+?`, 1+rapid.IntRange(0, 500).Draw(rt, "picks")); err != nil {
				rt.Fatal(err)
			}
			fail := rapid.Bool().Draw(rt, "meta write fails")
			if fail {
				if _, err := st.DB.Exec(`CREATE TRIGGER IF NOT EXISTS fail_usage_day_insert BEFORE INSERT ON meta WHEN NEW.k='usage_day' BEGIN SELECT RAISE(ABORT, 'disk full'); END;
					CREATE TRIGGER IF NOT EXISTS fail_usage_day_update BEFORE UPDATE ON meta WHEN NEW.k='usage_day' BEGIN SELECT RAISE(ABORT, 'disk full'); END;`); err != nil {
					rt.Fatal(err)
				}
			} else if _, err := st.DB.Exec(`DROP TRIGGER IF EXISTS fail_usage_day_insert; DROP TRIGGER IF EXISTS fail_usage_day_update`); err != nil {
				rt.Fatal(err)
			}
			w.resetDaily(ctx, at)
			var used int
			if err := st.DB.QueryRow(`SELECT usage_today FROM keys`).Scan(&used); err != nil {
				rt.Fatal(err)
			}
			if used == 0 {
				resets[day]++
			}
			if resets[day] > 1 {
				rt.Fatalf("usage today was zeroed %d times on %s", resets[day], day)
			}
			if !fail {
				if resets[day] == 0 {
					rt.Fatalf("a tick on %s whose writes went through left usage today at %d", day, used)
				}
			}
		}
	})
}
