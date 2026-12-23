package store

import (
	"maps"
	"slices"
	"sync"
	"time"
)

// Every proxied request, lease and MCP call reads its app token (with the
// app), its admission limits and its service. Those rows change rarely, so
// they are kept in memory, each entry stamped with the generation of its
// tables it was read under (watch.go). A write to apps, app_tokens or users
// moves the token and admission entries out; a write to services or
// peer_links the service entries. A revoked or expired token, a disabled
// or trashed app, a changed limit or service is therefore read again on
// the very next request, as without the cache. Callers get their own copy
// of each value, so one request changing what it was handed cannot reach
// another.

// maxCacheEntries bounds each cache: past it, the cache starts empty again.
// Unknown tokens are never cached, so guessing cannot fill it.
const maxCacheEntries = 4096

type genEntry[V any] struct {
	gen uint64
	// until is the unix second the entry stops being valid at, 0 for never:
	// a value computed from the time, such as a count of unexpired tokens.
	until int64
	v     V
}

// genCache is one cache of values read under a generation of one group of
// watched tables.
type genCache[K comparable, V any] struct {
	mu sync.RWMutex
	m  map[K]genEntry[V]
}

func (c *genCache[K, V]) get(k K, gen uint64) (V, bool) {
	c.mu.RLock()
	e, ok := c.m[k]
	c.mu.RUnlock()
	if !ok || e.gen != gen || (e.until != 0 && time.Now().Unix() >= e.until) {
		var zero V
		return zero, false
	}
	return e.v, true
}

// put keeps e unless its generation is no longer current: a write that
// committed while it was read makes it stale before it is kept.
func (c *genCache[K, V]) put(k K, e genEntry[V], current func() uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e.gen != current() {
		return
	}
	if c.m == nil || len(c.m) >= maxCacheEntries {
		c.m = map[K]genEntry[V]{}
	}
	c.m[k] = e
}

// cached returns a copy of the value for k: the cached one when it was read
// under the group's current generation, else read's, which is kept. The
// generation is taken before the read, so a write that commits during the
// read leaves the kept value stamped with the generation it moved past.
// Errors are never cached.
func cached[K comparable, V any](w *changeWatch, group int, c *genCache[K, V], k K, clone func(V) V, read func() (V, int64, error)) (V, error) {
	gen := w.gen(group)
	if v, ok := c.get(k, gen); ok {
		return clone(v), nil
	}
	v, until, err := read()
	if err != nil {
		return v, err
	}
	c.put(k, genEntry[V]{gen: gen, until: until, v: v}, func() uint64 { return w.gen(group) })
	return clone(v), nil
}

// readCaches are the store's caches of hot reads.
type readCaches struct {
	tokens    genCache[string, tokenRead]
	admission genCache[[2]int64, AdmissionLimits]
	slugs     genCache[string, *Service]
	services  genCache[int64, *Service]
}

// tokenRead is AppByToken's answer.
type tokenRead struct {
	a *App
	t *AppToken
}

func (r tokenRead) clone() tokenRead { return tokenRead{r.a.clone(), r.t.clone()} }

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func (l AppLimits) clone() AppLimits {
	return AppLimits{DailyRequests: clonePtr(l.DailyRequests), MonthlyRequests: clonePtr(l.MonthlyRequests),
		DailyBudget: clonePtr(l.DailyBudget), MonthlyBudget: clonePtr(l.MonthlyBudget)}
}

func (a *App) clone() *App {
	c := *a
	c.AllowedServices = slices.Clone(a.AllowedServices)
	c.LastUsedAt = clonePtr(a.LastUsedAt)
	c.Limits = a.Limits.clone()
	c.ShareID = clonePtr(a.ShareID)
	return &c
}

func (t *AppToken) clone() *AppToken {
	c := *t
	c.CreatedBy = clonePtr(t.CreatedBy)
	c.LastUsedAt, c.ExpiresAt, c.RevokedAt = clonePtr(t.LastUsedAt), clonePtr(t.ExpiresAt), clonePtr(t.RevokedAt)
	c.Limits = t.Limits.clone()
	c.PinnedTags = maps.Clone(t.PinnedTags)
	return &c
}

func (in AdmissionLimits) clone() AdmissionLimits {
	c := AdmissionLimits{App: in.App.clone(), Token: in.Token.clone(), TokenDefault: in.TokenDefault.clone(), Pinned: maps.Clone(in.Pinned)}
	if in.TagBudgets != nil {
		c.TagBudgets = make([]TagBudget, len(in.TagBudgets))
		for i, b := range in.TagBudgets {
			c.TagBudgets[i] = TagBudget{Key: b.Key, AppLimits: b.AppLimits.clone()}
		}
	}
	return c
}

func (sv *Service) clone() *Service {
	c := *sv
	c.LogoURL, c.ProviderLogoURL = clonePtr(sv.LogoURL), clonePtr(sv.ProviderLogoURL)
	c.CredentialParts = slices.Clone(sv.CredentialParts)
	c.EgressID, c.CacheTTLSec, c.CostPerRequest = clonePtr(sv.EgressID), clonePtr(sv.CacheTTLSec), clonePtr(sv.CostPerRequest)
	c.PeerLinkID, c.KeySourceID = clonePtr(sv.PeerLinkID), clonePtr(sv.KeySourceID)
	return &c
}
