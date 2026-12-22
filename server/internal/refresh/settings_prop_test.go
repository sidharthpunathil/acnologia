package refresh

import (
	"context"
	"testing"

	"pgregory.net/rapid"
)

func cancelledCtx() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// TestPropSettingsNeverAutoUnlessSaved: Settings reports apply auto (or a
// schedule) only when that is what was saved, or nothing was ever saved,
// whatever reads fail, restarts happen or the saved value is damaged.
func TestPropSettingsNeverAutoUnlessSaved(t *testing.T) {
	e := newTEnv(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		if _, err := e.st.DB.Exec(`DELETE FROM meta WHERE k=?`, metaKey); err != nil {
			t.Fatal(err)
		}
		r := &Refresher{Store: e.st, Catalog: e.r.Catalog, AI: e.ai, Now: e.r.Now}
		// A simple model: what the database holds and what r has cached.
		type mode struct{ apply, schedule string }
		defaults, safe := mode{ApplyAuto, ScheduleMonthly}, mode{ApplyReview, ScheduleOff}
		db, cache := defaults, (*mode)(nil)
		check := func(got Settings, want mode) {
			if got.Apply != want.apply || got.Schedule != want.schedule {
				t.Fatalf("got %s %s, want %s %s", got.Apply, got.Schedule, want.apply, want.schedule)
			}
		}
		for range rapid.IntRange(1, 20).Draw(t, "steps") {
			switch rapid.IntRange(0, 4).Draw(t, "op") {
			case 0:
				s := Defaults()
				s.Apply = rapid.SampledFrom([]string{ApplyAuto, ApplyReview}).Draw(t, "apply")
				s.Schedule = rapid.SampledFrom([]string{ScheduleOff, ScheduleWeekly, ScheduleMonthly}).Draw(t, "schedule")
				if _, _, err := r.SaveSettings(ctx, s, "t"); err != nil {
					t.Fatal(err)
				}
				db = mode{s.Apply, s.Schedule}
				saved := db
				cache = &saved
			case 1: // restart
				r = &Refresher{Store: e.st, Catalog: e.r.Catalog, AI: e.ai, Now: e.r.Now}
				cache = nil
			case 2: // a read that fails is safe and not kept
				got := r.Settings(cancelledCtx())
				if cache != nil {
					check(got, *cache)
				} else {
					check(got, safe)
				}
			case 3: // the saved value is damaged behind the cache
				raw := rapid.SampledFrom([]string{"{", "null x", `{"apply":"sometimes"}`, `{"schedule":1}`}).Draw(t, "raw")
				if err := e.st.SetMeta(ctx, metaKey, raw); err != nil {
					t.Fatal(err)
				}
				db = safe
			case 4:
				if cache == nil {
					m := db
					cache = &m
				}
				check(r.Settings(ctx), *cache)
			}
		}
	})
}
