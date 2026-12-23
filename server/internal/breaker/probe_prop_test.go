package breaker

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// Every Allow that says yes ends in exactly one verdict (Success, Failure
// or Abort), so a half open breaker never stays probing once every
// request has ended, and after Reset passes a held app is let through
// again, whatever the mix of apps, verdicts and clock steps.
func TestPropProbeAlwaysEnds(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := New()
		s.Spacing = 0
		var clock atomic.Int64
		start := time.Unix(1_700_000_000, 0)
		s.now = func() time.Time { return start.Add(time.Duration(clock.Load())) }
		cfg := Settings{Threshold: rapid.IntRange(1, 4).Draw(t, "threshold"), Window: time.Minute, Reset: time.Duration(rapid.IntRange(1, 30).Draw(t, "reset s")) * time.Second}
		n := rapid.IntRange(1, 60).Draw(t, "requests")
		apps := rapid.SliceOfN(rapid.Int64Range(1, 3), n, n).Draw(t, "apps")
		ends := rapid.SliceOfN(rapid.SampledFrom([]string{"success", "failure", "failure", "abort"}), n, n).Draw(t, "verdicts")
		steps := rapid.SliceOfN(rapid.IntRange(0, 15), n, n).Draw(t, "clock steps s")
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				clock.Add(int64(time.Duration(steps[i]) * time.Second))
				ok, _ := s.Allow(7, apps[i], cfg)
				if !ok {
					return
				}
				switch ends[i] {
				case "success":
					s.Success(7)
				case "failure":
					s.Failure(7, apps[i], cfg, "boom")
				default:
					s.Abort(7, apps[i])
				}
			}()
		}
		wg.Wait()
		s.mu.Lock()
		e := s.m[7]
		stuck := e != nil && e.state == HalfOpen && e.probing
		s.mu.Unlock()
		if stuck {
			t.Fatal("the breaker is half open with a probe out after every request ended")
		}
		clock.Add(int64(cfg.Reset + time.Second))
		for app := int64(1); app <= 3; app++ {
			ok, _ := s.Allow(7, app, cfg)
			if !ok {
				t.Fatalf("app %d is still held back after Reset passed (%v)", app, s.Status(7, cfg))
			}
			// Hand the probe back, so the next app's Allow is a fresh look.
			s.Abort(7, app)
		}
	})
}
