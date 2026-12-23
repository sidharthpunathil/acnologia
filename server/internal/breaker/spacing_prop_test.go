package breaker

import (
	"testing"
	"time"

	"pgregory.net/rapid"
)

// breakerModel is one service's breaker for one app, as the package doc
// describes it: a failure is a strike only when it comes Spacing or more
// after the last counted strike, strikes older than Window drop when the
// next one is counted, and Threshold strikes open the breaker.
type breakerModel struct {
	th              int
	spacing, window time.Duration
	reset           time.Duration
	state           State
	strikes         []time.Time
	openedAt        time.Time
	probing         bool
}

func (m *breakerModel) failure(now time.Time) {
	switch m.state {
	case HalfOpen:
		m.state, m.openedAt, m.probing = Open, now, false
		return
	case Open:
		return
	}
	if n := len(m.strikes); n > 0 && now.Sub(m.strikes[n-1]) < m.spacing {
		return
	}
	var kept []time.Time
	for _, t := range m.strikes {
		if t.After(now.Add(-m.window)) {
			kept = append(kept, t)
		}
	}
	m.strikes = append(kept, now)
	if n := len(m.strikes); n > m.th {
		m.strikes = m.strikes[n-m.th:]
	}
	if len(m.strikes) >= m.th {
		m.state, m.openedAt = Open, now
	}
}

func (m *breakerModel) success() {
	m.state, m.strikes, m.probing = Closed, nil, false
}

func (m *breakerModel) allow(now time.Time) bool {
	switch m.state {
	case Open:
		if m.openedAt.Add(m.reset).Sub(now) > 0 {
			return false
		}
		m.state, m.probing = HalfOpen, true
		return true
	case HalfOpen:
		if m.probing {
			return false
		}
		m.probing = true
	}
	return true
}

// TestPropBreakerBurstIsOneStrike: Failure, Success, Allow and Abort calls
// with gaps around Spacing and Window keep the breaker's state and failure
// count equal to the model's, and a burst of failures that all fall within
// Spacing of the first never opens a closed breaker whose threshold is 2 or
// more. (A longer stream of failures does count again every Spacing, so a
// lasting outage still opens it.)
func TestPropBreakerBurstIsOneStrike(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		spacing := time.Duration(rapid.IntRange(1, 3).Draw(t, "spacing_sec")) * time.Second
		window := time.Duration(rapid.IntRange(2, 10).Draw(t, "window_sec")) * time.Second
		cfg := Settings{Threshold: rapid.IntRange(1, 5).Draw(t, "threshold"), Window: window,
			Reset: time.Duration(rapid.IntRange(1, 20).Draw(t, "reset_sec")) * time.Second}
		now := time.Unix(1_700_000_000, 0)
		s := New()
		s.Spacing = spacing
		s.now = func() time.Time { return now }
		m := &breakerModel{th: cfg.Threshold, spacing: spacing, window: window, reset: cfg.Reset, state: Closed}
		gaps := []time.Duration{0, time.Nanosecond, spacing - time.Nanosecond, spacing, spacing + time.Nanosecond, window, window + time.Nanosecond, cfg.Reset}

		// A burst first: every failure less than Spacing after the first.
		burst := rapid.IntRange(1, 8).Draw(t, "burst")
		start := now
		for range burst {
			at := start.Add(rapid.SampledFrom([]time.Duration{0, time.Nanosecond, spacing / 2, spacing - time.Nanosecond}).Draw(t, "burst_at"))
			if at.After(now) {
				now = at
			}
			s.Failure(1, 1, cfg, "503")
			m.failure(now)
		}
		if cfg.Threshold >= 2 {
			if st := s.Status(1, cfg); st.State != Closed || st.Failures != 1 {
				t.Fatalf("a burst of %d failures under %v apart left the breaker %s with %d failures, want closed with 1", burst, spacing, st.State, st.Failures)
			}
		}

		for i := range rapid.IntRange(0, 40).Draw(t, "ops") {
			now = now.Add(rapid.SampledFrom(gaps).Draw(t, "gap"))
			switch op := rapid.IntRange(0, 5).Draw(t, "op"); op {
			case 0, 1, 2:
				s.Failure(1, 1, cfg, "503")
				m.failure(now)
			case 3:
				s.Success(1)
				m.success()
			case 4:
				ok, _ := s.Allow(1, 1, cfg)
				if want := m.allow(now); ok != want {
					t.Fatalf("op %d: Allow = %v, model says %v", i, ok, want)
				}
			case 5:
				s.Abort(1, 1)
				if m.state == HalfOpen {
					m.probing = false
				}
			}
			st := s.Status(1, cfg)
			if st.State != m.state {
				t.Fatalf("op %d: state %s, model %s", i, st.State, m.state)
			}
			if want := min(len(m.strikes), cfg.Threshold); st.Failures != want {
				t.Fatalf("op %d: %d failures, model %d", i, st.Failures, want)
			}
		}
	})
}
