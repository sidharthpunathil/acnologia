// Package breaker stops traffic to a service whose provider is failing.
//
// A key that is rate limited or out of quota is the key's problem and is
// handled by cooldowns. A provider that answers 5xx or cannot be reached is
// everyone's problem: trying the next key only burns attempts. After enough
// such failures inside a window the breaker opens and requests fail fast.
// When the reset time passes one probe request is let through (half open);
// its result closes the breaker or opens it again.
//
// Failures that arrive less than Spacing apart count as one strike: a burst
// of concurrent requests that all fail at once is one outage seen many
// times, not many outages.
//
// A caller shapes its own requests, and a request can make a provider fail
// (a path or input it answers 5xx to). So when every strike came from one
// app, the breaker opens for that app alone: the others keep going, and
// their answers decide. A success from any app closes the breaker, and a
// failure from a second app opens it for everyone.
package breaker

import (
	"sync"
	"time"
)

type State string

const (
	Closed   State = "closed"
	Open     State = "open"
	HalfOpen State = "half_open"
)

// Settings for one service. Threshold <= 0 disables the breaker.
type Settings struct {
	Threshold int
	Window    time.Duration
	Reset     time.Duration
}

type entry struct {
	state    State
	failures []time.Time
	openedAt time.Time
	probing  bool
	reason   string
	// apps holds each app's last failure in the window.
	apps map[int64]time.Time
	// solo is set while the breaker is open for app soloApp alone.
	solo    bool
	soloApp int64
	// down is the state OnChange last delivered; delivering is set while a
	// caller delivers for this service.
	down       bool
	delivering bool
}

// held reports whether the open or half open breaker holds app back. A
// breaker one app opened alone holds back only that app.
func (e *entry) held(app int64) bool {
	return !e.solo || app == e.soloApp
}

// Status is a snapshot for the dashboard.
type Status struct {
	State      State      `json:"state"`
	Failures   int        `json:"failures"`
	OpenedAt   *time.Time `json:"opened_at"`
	RetryAfter float64    `json:"retry_after_sec"`
	Reason     string     `json:"reason"`
}

// Set holds one breaker per service id. The zero value is not usable; use New.
type Set struct {
	mu  sync.Mutex
	m   map[int64]*entry
	now func() time.Time

	// OnChange is called outside the lock when a breaker opens (down=true)
	// or closes again (down=false). Calls for one service come one at a
	// time, alternate between down and up starting with down, and the last
	// one matches the breaker's state: a change made while one is delivered
	// is delivered after it, by the same caller. It runs on the goroutine of
	// a request, so keep it short.
	OnChange func(serviceID int64, down bool, reason string)

	// Spacing is how far apart two failures of one service must be to count
	// as two strikes. Set it before use; 0 counts every failure.
	Spacing time.Duration
}

// DefaultSpacing is the Spacing New sets.
const DefaultSpacing = time.Second

func New() *Set { return &Set{m: map[int64]*entry{}, now: time.Now, Spacing: DefaultSpacing} }

func (s *Set) get(id int64) *entry {
	e, ok := s.m[id]
	if !ok {
		e = &entry{state: Closed}
		s.m[id] = e
	}
	return e
}

// Allow reports whether a request by app may go to the service. When it
// returns false, retryAfter says how long until the next probe. A true
// answer while the breaker is half open makes the caller the probe: it must
// report Success, Failure or Abort.
func (s *Set) Allow(id, app int64, cfg Settings) (ok bool, retryAfter time.Duration) {
	if cfg.Threshold <= 0 {
		return true, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.get(id)
	now := s.now()
	if e.state != Closed && !e.held(app) {
		return true, 0
	}
	switch e.state {
	case Open:
		left := e.openedAt.Add(cfg.Reset).Sub(now)
		if left > 0 {
			return false, left
		}
		e.state, e.probing = HalfOpen, true
		return true, 0
	case HalfOpen:
		if e.probing {
			return false, time.Second
		}
		e.probing = true
		return true, 0
	}
	return true, 0
}

// Success records that the provider answered without a provider-side error.
func (s *Set) Success(id int64) {
	s.mu.Lock()
	e, ok := s.m[id]
	if !ok {
		s.mu.Unlock()
		return
	}
	e.state, e.failures, e.probing, e.reason = Closed, nil, false, ""
	e.apps, e.solo = nil, false
	s.deliver(id, e)
}

// deliver hands state changes of e to OnChange, in order, and unlocks s.mu.
// Only one caller delivers for a service at a time; it loops until what it
// delivered last is the current state, so a change another caller made
// meanwhile is never lost or delivered out of order.
func (s *Set) deliver(id int64, e *entry) {
	if s.OnChange == nil || e.delivering {
		s.mu.Unlock()
		return
	}
	e.delivering = true
	for {
		down := e.state != Closed
		if down == e.down {
			e.delivering = false
			s.mu.Unlock()
			return
		}
		e.down = down
		reason := e.reason
		s.mu.Unlock()
		func() {
			// A panicking callback must not leave the service stuck as
			// delivering.
			defer func() {
				if p := recover(); p != nil {
					s.mu.Lock()
					e.delivering = false
					s.mu.Unlock()
					panic(p)
				}
			}()
			s.OnChange(id, down, reason)
		}()
		s.mu.Lock()
	}
}

// Failure records a provider-side error (5xx, timeout, connection refused)
// on a request by app.
func (s *Set) Failure(id, app int64, cfg Settings, reason string) {
	if cfg.Threshold <= 0 {
		return
	}
	s.mu.Lock()
	e := s.get(id)
	now := s.now()
	switch {
	case e.state != Closed && !e.held(app):
		// A second app fails too: the provider is down for everyone.
		e.state, e.openedAt, e.probing, e.reason, e.solo = Open, now, false, reason, false
	case e.state == HalfOpen:
		e.state, e.openedAt, e.probing, e.reason = Open, now, false, reason
	case e.state == Open:
		// A request that started before the breaker opened. Nothing to change.
	default:
		if e.apps == nil {
			e.apps = map[int64]time.Time{}
		}
		e.apps[app] = now
		if n := len(e.failures); n > 0 && now.Sub(e.failures[n-1]) < s.Spacing {
			// Part of the strike already counted.
			break
		}
		cut := now.Add(-cfg.Window)
		kept := e.failures[:0]
		for _, t := range e.failures {
			if t.After(cut) {
				kept = append(kept, t)
			}
		}
		e.failures = append(kept, now)
		if n := len(e.failures); n > cfg.Threshold {
			// The threshold was lowered: only the last Threshold count.
			e.failures = append(e.failures[:0], e.failures[n-cfg.Threshold:]...)
		}
		if len(e.failures) >= cfg.Threshold {
			e.state, e.openedAt, e.reason = Open, now, reason
			e.solo, e.soloApp = true, app
			for a, t := range e.apps {
				if a != app && t.After(cut) {
					e.solo = false
				}
			}
		}
	}
	s.deliver(id, e)
}

// Abort gives up the probe slot without a verdict, for example when no key
// was available to make the probe request with. Only an app the breaker
// holds back can have the probe.
func (s *Set) Abort(id, app int64) {
	s.mu.Lock()
	if e, ok := s.m[id]; ok && e.state == HalfOpen && e.held(app) {
		e.probing = false
	}
	s.mu.Unlock()
}

// Reset closes the breaker by hand.
func (s *Set) Reset(id int64) { s.Success(id) }

func (s *Set) Status(id int64, cfg Settings) Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[id]
	if !ok {
		return Status{State: Closed}
	}
	st := Status{State: e.state, Failures: min(len(e.failures), max(cfg.Threshold, 0)), Reason: e.reason}
	if e.state != Closed {
		t := e.openedAt
		st.OpenedAt = &t
		if e.state == Open {
			if left := e.openedAt.Add(cfg.Reset).Sub(s.now()); left > 0 {
				st.RetryAfter = left.Seconds()
			}
		}
	}
	return st
}
