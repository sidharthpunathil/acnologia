package api

import (
	"net/http"
	"net/netip"
	"sync"
	"time"
)

// clientLimit is a windowLimit for each client plus one for everyone.
//
// The client's own budget is what stops a single source: it runs out and
// only that source waits. The global one is a ceiling on many sources at
// once (rotated addresses, or a spoofed X-Forwarded-For when the proxy
// passes it through), and is kept short, a minute or a capped day of misses,
// so a flood can make others wait but never lock the owner out for a day.
//
// Clients are keyed by clientKey. Behind a reverse proxy without
// ACNOLOGIA_TRUST_PROXY_HEADERS every client shares the proxy's address and
// so one bucket, which is the old global behaviour.
type clientLimit struct {
	mu      sync.Mutex
	each    windowLimit // the limits a new client starts with
	all     windowLimit
	clients map[string]*clientWindow
}

type clientWindow struct {
	windowLimit
	last time.Time
}

// clientLimitCap bounds memory: at most this many clients are tracked. When
// it is full of live entries the least recently seen client is forgotten,
// which only helps that client; the global ceiling still holds.
const clientLimitCap = 10_000

// newClientLimit takes the per client and the global limits. An allMin of
// 0 means no global ceiling, for a route where one source's own budget
// already bounds the cost and a shared one would only let a flood shut out
// everyone else.
func newClientLimit(perMin, perDay, allMin, allDay int) *clientLimit {
	return &clientLimit{
		each:    windowLimit{perMin: perMin, perDay: perDay},
		all:     windowLimit{perMin: allMin, perDay: allDay},
		clients: map[string]*clientWindow{},
	}
}

// allow reports whether key still has budget of its own, without counting.
// A lookup that runs outside the limiter's lock takes reserve instead, or a
// parallel burst all passes this check before any miss is counted.
func (c *clientLimit) allow(key string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	cw := c.clients[key]
	return cw == nil || cw.ok(now)
}

// ok reports whether key and everyone together still have budget, without
// counting. wait is how long until the tightest exhausted limit resets.
func (c *clientLimit) ok(key string, now time.Time) (bool, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var wait time.Duration
	if cw := c.clients[key]; cw != nil && !cw.ok(now) {
		wait = cw.wait(now)
	}
	if !c.allOK(now) {
		wait = max(wait, c.all.wait(now))
	}
	return wait == 0, wait
}

// own is ok for a client that is exempt from the global ceiling: only its
// own budget counts.
func (c *clientLimit) own(key string, now time.Time) (bool, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cw := c.clients[key]; cw != nil && !cw.ok(now) {
		return false, cw.wait(now)
	}
	return true, 0
}

// take counts one hit for key and for everyone, and reports whether both
// were within their limits. A refused hit is not counted.
func (c *clientLimit) take(key string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	cw := c.clients[key]
	if cw != nil && !cw.ok(now) {
		return false
	}
	if !c.allOK(now) {
		return false
	}
	c.count(key, cw, now)
	return true
}

// takeOwn is take for a client exempt from the global ceiling: it is
// refused only when key's own budget is spent, and its hit counts against
// key whatever the global window holds, so the exemption never frees it
// from its own limit.
func (c *clientLimit) takeOwn(key string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	cw := c.clients[key]
	if cw != nil && !cw.ok(now) {
		return false
	}
	c.count(key, cw, now)
	return true
}

// guess is one secret guess reserve counted, so refund can give it back.
type guess struct {
	key string
	// all is whether the global window had room and counted it too.
	all bool
	// The window starts the hit was counted in: a window that has moved on
	// since keeps its count.
	since, daySince, allSince, allDaySince time.Time
}

// reserve counts a secret guess from key before the secret is looked up.
// It is refused, uncounted, when key's own budget is spent; otherwise the
// check and the count happen under one lock, so a parallel burst cannot
// all pass the check while none of its misses is counted yet. A full
// global window does not refuse it (a flood from elsewhere must not lock
// out the holder of a real secret): g.all says whether there was room,
// and a miss past it answers 429. Hand a right guess back with refund.
func (c *clientLimit) reserve(key string, now time.Time) (g guess, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cw := c.clients[key]
	if cw != nil && !cw.ok(now) {
		return guess{}, false
	}
	g = guess{key: key, all: c.allOK(now)}
	c.count(key, cw, now)
	cw = c.clients[key]
	g.since, g.daySince = cw.since, cw.daySince
	g.allSince, g.allDaySince = c.all.since, c.all.daySince
	return g, true
}

// refund gives back a guess that turned out right: only misses spend a
// budget.
func (c *clientLimit) refund(g guess) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cw := c.clients[g.key]; cw != nil {
		cw.untake(g.since, g.daySince)
	}
	if g.all && c.all.perMin > 0 {
		c.all.untake(g.allSince, g.allDaySince)
	}
}

// count adds one hit for key (cw, nil when new) and one for everyone while
// the global window has room. Caller holds mu.
func (c *clientLimit) count(key string, cw *clientWindow, now time.Time) {
	if cw == nil {
		c.makeRoom(now)
		cw = &clientWindow{windowLimit: windowLimit{perMin: c.each.perMin, perDay: c.each.perDay}}
		cw.ok(now) // start its windows at now
		c.clients[key] = cw
	}
	cw.last = now
	cw.take(now)
	if c.all.perMin > 0 {
		c.all.take(now)
	}
}

// allOK reports whether the global window has room; always, when there is
// no global ceiling. Caller holds mu.
func (c *clientLimit) allOK(now time.Time) bool {
	return c.all.perMin <= 0 || c.all.ok(now)
}

// makeRoom drops clients whose windows have all passed, and when the map is
// still full, the least recently seen one. Caller holds mu.
func (c *clientLimit) makeRoom(now time.Time) {
	if len(c.clients) < clientLimitCap {
		return
	}
	var oldest string
	var oldestAt time.Time
	for k, cw := range c.clients {
		if cw.idle(now) {
			delete(c.clients, k)
			continue
		}
		if oldest == "" || cw.last.Before(oldestAt) {
			oldest, oldestAt = k, cw.last
		}
	}
	if len(c.clients) >= clientLimitCap && oldest != "" {
		delete(c.clients, oldest)
	}
}

// clientKey is the client address a limiter counts against: clientIP, with
// an IPv6 address cut to its /64, since one host usually holds the whole
// /64 and could otherwise mint a fresh key per request.
func clientKey(r *http.Request) string {
	ip := clientIP(r)
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.WithZone("").Unmap()
	if a.Is4() {
		return a.String()
	}
	p, err := a.Prefix(64)
	if err != nil {
		return ip
	}
	return p.String()
}
