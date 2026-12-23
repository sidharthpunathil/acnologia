// Package pool picks keys by availability and applies outcomes to them.
package pool

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/fnv"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sidharthpunathil/acnologia/server/internal/catalog"
	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/egress"
	"github.com/sidharthpunathil/acnologia/server/internal/mcpclient"
	"github.com/sidharthpunathil/acnologia/server/internal/notify"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

const maxCooldown = time.Hour

// maxRetryAfter caps any cooldown a single outcome can set.
const maxRetryAfter = 24 * time.Hour

var Strategies = []string{"round_robin", "fill_first", "least_used", "most_quota", "random", Sequential}

// Sequential sends every request to one key and moves to the next only when
// that key is spent: out of quota, banned, invalid, disabled, or cooling down
// for longer than sequentialHold. A busy or briefly cooling key makes requests
// wait instead of spilling onto another key, so a provider that links
// accounts by address only ever sees one of them in use.
const Sequential = "sequential"

// sequentialHold is the longest cooldown the sequential strategy waits out on
// its current key. A longer one (a daily limit, a reset hours away) counts as
// spent and the next key takes over.
const sequentialHold = 5 * time.Minute

// SequentialLeaseMax caps how long a lease on a sequential service runs
// before it must be renewed. Every request waits on the one current key, so
// a lease's slot holds the whole service, not just one key: a forgotten
// lease frees it within minutes, as a busy key would.
const SequentialLeaseMax = sequentialHold

func ValidStrategy(s string) bool {
	for _, x := range Strategies {
		if x == s {
			return true
		}
	}
	return false
}

// NoKeyError means no key is available right now. Busy is set when usable
// keys exist but every one of them is at its concurrency limit.
type NoKeyError struct {
	RetryAfter time.Duration
	Busy       bool
	// Paced is set when some usable key is held back by a rate limit its
	// provider publishes in offers, rather than by a concurrency slot.
	Paced bool
	// Pinned is set when the request had to use one key (Request.Key) and
	// that key cannot take it now.
	Pinned bool
}

func (e *NoKeyError) Error() string {
	if e.Busy {
		return "all keys are busy"
	}
	return "no key available"
}

type Pool struct {
	Store  *store.Store
	Box    *crypto.Box
	Client *http.Client
	// PublicClient is Client restricted to public addresses, for health
	// checks of services from a share whose link is not on a private network.
	PublicClient *http.Client
	// Notify receives key and pool events for webhooks; nil is fine.
	Notify *notify.Notifier
	// Egress routes health checks through a key's or service's proxy; nil connects directly.
	Egress *egress.Manager
	// KeyScope returns the key scope an app has for a service, or nil when
	// the app may use every key. It limits the keys of a share app; nil
	// skips scoping.
	KeyScope func(ctx context.Context, appID int64, svc *store.Service) (*store.KeyScope, error)
	// Resolver turns an OAuth key's stored secret, which names its
	// connection, into the credential sent upstream: a current access token
	// (refreshed when it is about to expire) with the key's extra fields.
	// Keys of other auth types go out as stored. Nil sends every key as
	// stored.
	Resolver func(ctx context.Context, svc *store.Service, k *store.Key, stored string) (string, error)

	mu    sync.Mutex
	locks map[int64]*sync.Mutex
	slots *slots
	pacer *pacer
	// picked holds the last pick time per key in nanoseconds (key id -> int64).
	picked sync.Map
	// lastPick is the newest pick time handed out. Pick times only move
	// forward, so two picks never tie even where the clock is coarse
	// (Windows), and round robin keeps spreading a burst.
	lastPick atomic.Int64
	// suspects holds verdicts from proxied answers that wait for
	// corroboration (corroborate.go).
	suspects suspects
}

func New(s *store.Store, box *crypto.Box) *Pool {
	return &Pool{
		Store: s, Box: box, locks: map[int64]*sync.Mutex{}, slots: newSlots(), pacer: newPacer(),
		Client: &http.Client{
			Timeout:   20 * time.Second,
			Transport: checkTransport(),
			// Never follow a redirect with a key attached: Go forwards custom
			// auth headers (x-api-key and friends) to the new host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		PublicClient: publicClient(),
	}
}

// checkTransport reaches any address a base URL resolves to but link local
// and cloud metadata ones, like the proxy does. Loopback and private
// addresses stay allowed for model servers on the same network.
func checkTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = catalog.UpstreamDialer().DialContext
	t.Proxy = catalog.GuardProxy(http.ProxyFromEnvironment)
	return egress.Tune(t)
}

func publicClient() *http.Client {
	c := catalog.SafeClient(20 * time.Second)
	if t, ok := c.Transport.(*http.Transport); ok {
		egress.Tune(t)
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

func (p *Pool) lock(serviceID int64) *sync.Mutex {
	p.mu.Lock()
	defer p.mu.Unlock()
	l, ok := p.locks[serviceID]
	if !ok {
		l = &sync.Mutex{}
		p.locks[serviceID] = l
	}
	return l
}

// Picked is a selected key with its decrypted secret. It holds one
// concurrency slot on the key until Release is called (or, for a lease,
// until the lease is reported or expires).
type Picked struct {
	Key    *store.Key
	Secret string

	once      sync.Once
	release   func()
	exclusive bool
	// reserved is an exclusive pick's mark on the key, which its lease
	// takes over; freeOffer frees an endpoint offer's concurrency, if taken.
	reserved  string
	freeOffer func()
	// svcID and appID are what the slot was taken for.
	svcID, appID int64
}

// Release frees the key's concurrency slot. Safe to call more than once.
func (pk *Picked) Release() {
	pk.once.Do(func() {
		if pk.release != nil {
			pk.release()
		}
	})
}

// Pick selects a key for the app, takes a concurrency slot on it, marks it
// used, and returns it decrypted. Callers must Release it or hand it to a lease.
// Hidden keys are considered only when allowHidden is set and a superadmin
// vouched for the service's target, so they never reach a host or an app
// token holder that only an admin controls.
func (p *Pool) Pick(ctx context.Context, svc *store.Service, appID int64, allowHidden bool, exclude map[int64]bool) (*Picked, error) {
	return p.pick(ctx, svc, appID, allowHidden, exclude, false, Request{})
}

func (p *Pool) pick(ctx context.Context, svc *store.Service, appID int64, allowHidden bool, exclude map[int64]bool, exclusive bool, req Request) (*Picked, error) {
	allowHidden = allowHidden && svc.TargetTrusted
	scoped, err := p.scopedKeys(ctx, svc, appID, allowHidden)
	if err != nil {
		return nil, err
	}
	// least_used orders keys by their stored usage, so it reads them under
	// the service lock (see below). Every other strategy decides on state
	// kept in memory (slots, pacing, pick times) or on key state that only
	// changes after an upstream answers, never under this lock, so its keys
	// are read before taking it: picks on one service do not queue behind
	// each other's database reads.
	leastUsed := svc.Strategy == "least_used"
	var keys []*store.Key
	var src *store.Service
	if !leastUsed {
		if keys, src, err = p.candidates(ctx, svc); err != nil {
			return nil, err
		}
	}
	l := p.lock(svc.ID)
	l.Lock()
	locked := true
	defer func() {
		if locked {
			l.Unlock()
		}
	}()

	// Usage writes run after the unlock, so least_used counts the ones still
	// in flight. Taking the snapshot before reading the keys means a write
	// that commits in between is counted twice (harmless), never missed:
	// new pending writes on this service only start under this lock.
	var pending map[int64]int64
	if leastUsed {
		pending = p.slots.pendingSnapshot()
		if keys, src, err = p.candidates(ctx, svc); err != nil {
			return nil, err
		}
	}
	now := time.Now()
	p.slots.sweep(now)
	spec := providers.Get(svc.Provider)
	applied := spec.OffersFor(req.Method, req.Path)
	// A borrowed key is still its owner's account: the owner's concurrency
	// cap and its provider's published limits bind it too, whichever
	// service picks it. The strictest cap wins.
	var srcSpec *providers.Spec
	paceBorrowed := []providers.Applied{applied}
	if src != nil {
		srcSpec = providers.Get(src.Provider)
		if src.Provider != svc.Provider {
			paceBorrowed = append(paceBorrowed, srcSpec.OffersFor(req.Method, req.Path))
		}
	}
	paceOwn := paceBorrowed[:1]
	borrowed := func(k *store.Key) bool { return src != nil && k.ServiceID == src.ID && k.ServiceID != svc.ID }
	limitOf := func(k *store.Key) int {
		lim := ConcurrencyLimit(k, svc, spec)
		if borrowed(k) {
			lim = strictestCap(lim, ConcurrencyLimit(k, src, srcSpec))
		}
		return lim
	}
	paceOf := func(k *store.Key) []providers.Applied {
		if borrowed(k) {
			return paceBorrowed
		}
		return paceOwn
	}
	var primary, backup []*store.Key
	var earliest *time.Time
	busy, slotBusy := false, false
	var paceWait time.Duration
	// pin is the key a pinned request belongs on, among every key the app
	// may use here, whether or not it is free right now.
	var pin *store.Key
	eligible := func(k *store.Key) bool {
		return k.AllowsApp(appID) && (!k.Hidden || allowHidden) && (scoped == nil || scoped[k.ID]) && (req.Key == 0 || k.ID == req.Key)
	}
	sequential := svc.Strategy == Sequential
	var current *store.Key
	if sequential {
		// The current key is the service's, not the request's: an
		// affinity, a key restricted to some apps or a hidden key grant
		// must not put a second key in use. A request that may not use
		// the current key gets none.
		current = sequentialCurrent(keys, func(k *store.Key) bool { return !k.Hidden || svc.TargetTrusted }, now)
		// Pins spread requests over keys; this strategy keeps them on one.
		req.Pin = ""
	}
	for _, k := range keys {
		if !eligible(k) {
			continue
		}
		if sequential && (current == nil || k.ID != current.ID) {
			continue
		}
		if req.Pin != "" && (pin == nil || pinScore(req.Pin, k.ID) > pinScore(req.Pin, pin.ID)) {
			pin = k
		}
		if exclude[k.ID] {
			continue
		}
		if !k.Available(now) {
			// Only a cooldown ends by itself; a disabled, banned or
			// exhausted key does not come back when it ends.
			if k.CooldownUntil != nil && k.CooldownUntil.After(now) && k.Available(*k.CooldownUntil) && (earliest == nil || k.CooldownUntil.Before(*earliest)) {
				earliest = k.CooldownUntil
			}
			continue
		}
		// At its concurrency cap, or held by an exclusive lease, or (for an
		// exclusive request) not idle.
		if !p.slots.free(k.ID, limitOf(k), exclusive) {
			busy, slotBusy = true, true
			continue
		}
		// Stay under the limits the provider publishes for this endpoint.
		if ok, wait := p.pacer.checkAll(k.ID, paceOf(k), now); !ok {
			busy = true
			if wait <= 0 {
				slotBusy = true
			} else if paceWait == 0 || wait < paceWait {
				paceWait = wait
			}
			continue
		}
		if k.Tier == "backup" {
			backup = append(backup, k)
		} else {
			primary = append(primary, k)
		}
	}
	set := primary
	if len(set) == 0 {
		set = backup
	}
	if len(set) == 0 {
		e := &NoKeyError{Busy: busy, Paced: paceWait > 0, Pinned: req.Key != 0}
		switch {
		case busy && paceWait > 0 && (!slotBusy || paceWait < time.Second):
			e.RetryAfter = paceWait
		case busy:
			e.RetryAfter = time.Second
		case earliest != nil:
			e.RetryAfter = time.Until(*earliest)
		}
		return nil, e
	}
	// The database stores last use in whole seconds, so a burst would tie
	// and always pick the lowest id. Use the precise in-memory pick time.
	for _, c := range set {
		c.UsageToday += pending[c.ID]
		if v, ok := p.picked.Load(c.ID); ok {
			t := time.Unix(0, v.(int64))
			if c.LastUsedAt == nil || t.After(*c.LastUsedAt) {
				c.LastUsedAt = &t
			}
		}
	}
	// The slot and the pace are checked and taken in one step each: a
	// borrowed key is picked under its owner's lock too, so the checks
	// above may be stale. A key taken in between drops out of the choice.
	var k *store.Key
	var reserved string
	var freeOffer func()
	for {
		k = pinnedKey(pin, set)
		if k == nil {
			k = choose(svc.Strategy, set)
		}
		ok, mark := p.slots.tryAcquire(k.ID, svc.ID, appID, limitOf(k), exclusive)
		if ok {
			if fo, paced := p.pacer.tryTake(k.ID, paceOf(k), now); paced {
				reserved, freeOffer = mark, fo
				break
			}
			p.slots.unreserve(k.ID, mark)
			p.slots.release(k.ID, svc.ID, appID)
		}
		rest := set[:0:0]
		for _, c := range set {
			if c.ID != k.ID {
				rest = append(rest, c)
			}
		}
		if set = rest; len(set) == 0 {
			return nil, &NoKeyError{Busy: true, RetryAfter: time.Second, Pinned: req.Key != 0}
		}
	}
	keyID, svcID := k.ID, svc.ID
	release := func() {
		if freeOffer != nil {
			freeOffer()
		}
		p.slots.unreserve(keyID, reserved)
		p.slots.release(keyID, svcID, appID)
	}
	// Hand the key out with its stored usage, not the ordering adjustment.
	k.UsageToday -= pending[k.ID]
	p.picked.Store(k.ID, p.nextPick(time.Now().UnixNano()))
	secret, err := p.Box.Decrypt(k.SecretEnc)
	if err != nil {
		release()
		return nil, errors.New("cannot decrypt key, is ACNOLOGIA_MASTER_KEY correct?")
	}
	// The slot and the pace are taken, so the choice is final. The usage
	// write waits on the single writer, so it runs after the unlock: other
	// picks on the service need not queue behind a group commit. The pick
	// still returns only once the write has committed.
	p.slots.addPending(keyID, 1)
	l.Unlock()
	locked = false
	if p.Resolver != nil && svc.AuthType == providers.AuthOAuth2 {
		// Resolved before the usage write: a key that cannot be handed out
		// is not counted as used.
		wire, err := p.Resolver(ctx, svc, k, secret)
		if err != nil {
			// No token for this account right now (its grant is gone, or
			// the token endpoint failed): try the next key.
			p.slots.addPending(keyID, -1)
			release()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			next := make(map[int64]bool, len(exclude)+1)
			for id := range exclude {
				next[id] = true
			}
			next[k.ID] = true
			return p.pick(ctx, svc, appID, allowHidden, next, exclusive, req)
		}
		secret = wire
	}
	// The pending count drops the moment the write commits, as it did when
	// the write was direct: a commit waiting for its group to wake would
	// otherwise be counted twice by least_used for that long.
	err = p.Store.MarkUsedThen(ctx, keyID, func() { p.slots.addPending(keyID, -1) })
	if err != nil {
		// Free the slot and any endpoint concurrency. The request already
		// counted in the pacer's rate window stays counted, so a failed
		// write can only make the key's pacing stricter, never looser.
		release()
		return nil, err
	}
	return &Picked{Key: k, Secret: secret, exclusive: exclusive, reserved: reserved, freeOffer: freeOffer, release: release, svcID: svcID, appID: appID}, nil
}

// candidates are the active keys a pick on the service chooses from: its
// own, then the shared keys of its key source (src, nil when it has none) as
// backups.
func (p *Pool) candidates(ctx context.Context, svc *store.Service) ([]*store.Key, *store.Service, error) {
	keys, err := p.Store.CandidateKeys(ctx, svc.ID)
	if err != nil {
		return nil, nil, err
	}
	src := p.keySource(ctx, svc)
	shared, err := p.sharedKeys(ctx, svc, src)
	if err != nil {
		return nil, nil, err
	}
	// A service's own keys go first; the account's shared keys back them
	// up, as backup tier keys do.
	for _, k := range shared {
		k.Tier = "backup"
	}
	return append(keys, shared...), src, nil
}

// strictestCap is the smaller of two concurrency caps, 0 being none.
func strictestCap(a, b int) int {
	if a == 0 || (b > 0 && b < a) {
		return b
	}
	return a
}

// scopedKeys returns the only keys the app may use on the service, or nil
// when its scope allows every key.
func (p *Pool) scopedKeys(ctx context.Context, svc *store.Service, appID int64, allowHidden bool) (map[int64]bool, error) {
	if p.KeyScope == nil || appID == 0 {
		return nil, nil
	}
	sc, err := p.KeyScope(ctx, appID, svc)
	if err != nil || sc.IsAll() {
		return nil, err
	}
	if sc.Mode == store.ScopePick {
		ids := make(map[int64]bool, len(sc.KeyIDs))
		for _, id := range sc.KeyIDs {
			ids[id] = true
		}
		return ids, nil
	}
	res, err := p.Store.ScopeKeys(ctx, svc.ID, appID, allowHidden, sc)
	if err != nil {
		return nil, err
	}
	return res.IDs, nil
}

// sharedKeys is the key source's keys a linked service may use, empty when
// it has no source (src, from keySource).
func (p *Pool) sharedKeys(ctx context.Context, svc, src *store.Service) ([]*store.Key, error) {
	if src == nil {
		return nil, nil
	}
	return p.Store.SharedCandidateKeys(ctx, src.ID, svc.ID)
}

// keySource is the service whose keys svc may use, or nil when it has none
// or the two no longer send keys to the same site. The link is checked on
// every use: a base URL or auth placement changed after linking stops the
// sharing rather than moving keys.
func (p *Pool) keySource(ctx context.Context, svc *store.Service) *store.Service {
	if svc.KeySourceID == nil {
		return nil
	}
	src, err := p.Store.GetService(ctx, *svc.KeySourceID)
	if err != nil || !catalog.CanShareKeys(svc, src) {
		return nil
	}
	return src
}

// sourceFits reports whether svc may still use its key source's keys.
func (p *Pool) sourceFits(ctx context.Context, svc *store.Service) bool {
	return p.keySource(ctx, svc) != nil
}

// MayUse reports whether the app may still be handed the key on the
// service, by the same rules Pick applies: the key's service, its app
// restriction, hidden keys, and the app's share scope.
func (p *Pool) MayUse(ctx context.Context, svc *store.Service, appID int64, allowHidden bool, k *store.Key) bool {
	allowHidden = allowHidden && svc.TargetTrusted
	own := k.ServiceID == svc.ID
	shared := !own && svc.KeySourceID != nil && *svc.KeySourceID == k.ServiceID && !k.Hidden && !k.Restricted && p.sourceFits(ctx, svc)
	if (!own && !shared) || !k.AllowsApp(appID) || (k.Hidden && !allowHidden) || k.IsHandedOver() {
		return false
	}
	scoped, err := p.scopedKeys(ctx, svc, appID, allowHidden)
	if err != nil {
		return false
	}
	return scoped == nil || scoped[k.ID]
}

// StoreKeyScope is the KeyScope hook backed by the store's share scopes.
func StoreKeyScope(st *store.Store) func(context.Context, int64, *store.Service) (*store.KeyScope, error) {
	return func(ctx context.Context, appID int64, svc *store.Service) (*store.KeyScope, error) {
		return st.AppKeyScope(ctx, appID, svc.Slug)
	}
}

// nextPick returns now, or one nanosecond after the last pick when the clock
// has not moved past it.
func (p *Pool) nextPick(now int64) int64 {
	for {
		last := p.lastPick.Load()
		n := now
		if n <= last {
			n = last + 1
		}
		if p.lastPick.CompareAndSwap(last, n) {
			return n
		}
	}
}

// pinScore ranks keys for a pin (highest random weight hashing): each key
// scores independently, so adding or removing a key moves only the pins
// that belonged to it.
func pinScore(pin string, keyID int64) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(pin))
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], uint64(keyID))
	_, _ = h.Write(b[:])
	return h.Sum64()
}

// pinnedKey is the pinned key when it can take the request now, else nil
// and the strategy chooses as usual.
func pinnedKey(pin *store.Key, set []*store.Key) *store.Key {
	if pin == nil {
		return nil
	}
	for _, k := range set {
		if k.ID == pin.ID {
			return k
		}
	}
	return nil
}

// sequentialCurrent is the key the sequential strategy uses now: the first
// eligible key, primary tier before backup, then by priority and id, that is
// not spent. Nil when every key is spent.
func sequentialCurrent(keys []*store.Key, eligible func(*store.Key) bool, now time.Time) *store.Key {
	var cur *store.Key
	for _, k := range keys {
		if !eligible(k) || sequentialSpent(k, now) {
			continue
		}
		if cur == nil || sequentialBefore(k, cur) {
			cur = k
		}
	}
	return cur
}

func sequentialBefore(a, b *store.Key) bool {
	if ab, bb := a.Tier == "backup", b.Tier == "backup"; ab != bb {
		return bb
	}
	if a.Priority != b.Priority {
		return a.Priority < b.Priority
	}
	return a.ID < b.ID
}

// sequentialSpent reports whether a key is done for now: it cannot serve and
// will not be back within sequentialHold.
func sequentialSpent(k *store.Key, now time.Time) bool {
	if k.Status != store.StatusActive || (k.QuotaRemaining != nil && *k.QuotaRemaining <= 0) {
		return true
	}
	return k.CooldownUntil != nil && k.CooldownUntil.Sub(now) > sequentialHold
}

func lastUsed(k *store.Key) int64 {
	if k.LastUsedAt == nil {
		return 0
	}
	return k.LastUsedAt.UnixNano()
}

func choose(strategy string, keys []*store.Key) *store.Key {
	lru := func(i, j int) bool {
		if a, b := lastUsed(keys[i]), lastUsed(keys[j]); a != b {
			return a < b
		}
		return keys[i].ID < keys[j].ID
	}
	switch strategy {
	case "fill_first":
		sort.SliceStable(keys, func(i, j int) bool {
			if keys[i].Priority != keys[j].Priority {
				return keys[i].Priority < keys[j].Priority
			}
			return keys[i].ID < keys[j].ID
		})
	case "least_used":
		sort.SliceStable(keys, func(i, j int) bool {
			if keys[i].UsageToday != keys[j].UsageToday {
				return keys[i].UsageToday < keys[j].UsageToday
			}
			return lru(i, j)
		})
	case "most_quota":
		q := func(k *store.Key) int64 {
			if k.QuotaRemaining == nil {
				return 1 << 62
			}
			return *k.QuotaRemaining
		}
		sort.SliceStable(keys, func(i, j int) bool {
			if a, b := q(keys[i]), q(keys[j]); a != b {
				return a > b
			}
			return lru(i, j)
		})
	case "random":
		total := 0
		for _, k := range keys {
			total += max(k.Weight, 1)
		}
		n := rand.IntN(total)
		for _, k := range keys {
			n -= max(k.Weight, 1)
			if n < 0 {
				return k
			}
		}
	default: // round_robin
		sort.SliceStable(keys, lru)
	}
	return keys[0]
}

// Apply records what happened when a key was used and updates its state.
func (p *Pool) Apply(ctx context.Context, svc *store.Service, k *store.Key, r providers.Result) error {
	return p.apply(ctx, svc, k, r, nil)
}

// apply is Apply that also records ev, when not nil (see
// store.ApplyEffectEvent).
func (p *Pool) apply(ctx context.Context, svc *store.Service, k *store.Key, r providers.Result, ev *store.NewEvent) error {
	e := effect(svc, k, r, time.Now())
	err := p.Store.ApplyEffectEvent(ctx, k.ID, e, ev)
	p.notifyEffect(svc, k, e, r.Message)
	return err
}

// effect is the change an outcome makes to a key.
func effect(svc *store.Service, k *store.Key, r providers.Result, now time.Time) store.KeyEffect {
	e := store.KeyEffect{}
	switch r.Outcome {
	case providers.OK:
		zero := 0
		e.ConsecutiveFails = &zero
		e.MarkOK = true
		// A quota header beats counting: it is the provider's own number.
		if providers.Get(svc.Provider).CountsPerRequest() && r.Quota.Remaining == nil {
			e.DecrementQuota = true
		}
	case providers.Busy:
		// The account is healthy, just at its concurrency cap: step aside
		// briefly without climbing the backoff ladder.
		d := r.RetryAfter
		if d <= 0 {
			d = time.Second
		}
		until := now.Add(min(d, maxBusyCooldown))
		e.CooldownUntil, e.LastError = &until, ptr("busy: "+r.Message)
	case providers.Banned:
		st := store.StatusBanned
		e.Status, e.LastError = &st, ptr("account suspended: "+r.Message)
	case providers.RateLimited:
		// The failure is counted in the write, not from k, which was read
		// at pick time: rate limits arriving together must all count.
		e.IncFails, e.LastError = true, ptr("rate limited: "+r.Message)
		if r.RetryAfter > 0 {
			// A Retry-After comes from an upstream or a lease report; neither
			// may park a shared key for longer than a day.
			until := now.Add(min(r.RetryAfter, maxRetryAfter))
			e.CooldownUntil = &until
		} else {
			// The service's cooldown, doubled for each failure in a row.
			e.BackoffBase, e.BackoffMax = time.Duration(max(svc.CooldownSec, 1))*time.Second, maxCooldown
		}
	case providers.QuotaExhausted:
		st := store.StatusExhausted
		reset := r.ResetAt
		if reset == nil {
			reset = r.Quota.ResetAt
		}
		if reset == nil && k.QuotaResetAt != nil && k.QuotaResetAt.After(now) {
			reset = k.QuotaResetAt
		}
		if reset == nil {
			t := now.Add(24 * time.Hour)
			reset = &t
		}
		var zero int64
		zp := &zero
		e.Status, e.QuotaResetAt, e.QuotaRemaining, e.LastError = &st, &reset, &zp, ptr("quota exhausted: "+r.Message)
	case providers.Invalid:
		st := store.StatusInvalid
		e.Status, e.LastError = &st, ptr("invalid key: "+r.Message)
	case providers.Error:
		e.LastError = ptr("upstream error: " + r.Message)
	}
	applyQuotaReading(&e, r, now)
	return e
}

// Check runs the provider health check, stores the result and reports any
// change of the key's state to webhooks.
func (p *Pool) Check(ctx context.Context, svc *store.Service, k *store.Key) error {
	err := p.check(ctx, svc, k)
	p.notifyAfterCheck(ctx, svc, k)
	return err
}

func (p *Pool) check(ctx context.Context, svc *store.Service, k *store.Key) error {
	// A check sends the secret to the service's base URL, so a key is only
	// ever checked against its own service.
	if k.ServiceID != svc.ID {
		return ErrWrongService
	}
	secret, err := p.Box.Decrypt(k.SecretEnc)
	if err != nil {
		return err
	}
	spec := providers.Get(svc.Provider)
	mcpURL := providers.ResolveMCPURL(svc.BaseURL, svc.MCPURL, spec.MCP)
	if spec.Health == nil && mcpURL == "" {
		return ErrNoHealthCheck
	}
	if k.Hidden && !svc.TargetTrusted {
		return ErrUntrustedTarget
	}
	if k.Hidden && !p.stillTrusted(ctx, svc) {
		return ErrUntrustedTarget
	}
	if k.Status == store.StatusBanned {
		return ErrBanned
	}
	if p.Resolver != nil && svc.AuthType == providers.AuthOAuth2 {
		// The check sends the access token, refreshed when due. A
		// connection that cannot get one was already marked.
		if secret, err = p.Resolver(ctx, svc, k, secret); err != nil {
			return err
		}
	}
	client, err := p.checkClient(ctx, svc, k)
	if err != nil {
		return err
	}
	var res *providers.CheckResult
	if spec.Health != nil {
		res, err = spec.Check(ctx, client, svc.BaseURL, secret)
	} else {
		res, err = checkMCPKey(ctx, client, svc, spec, mcpURL, secret)
	}
	e := store.KeyEffect{Checked: true}
	if err != nil {
		// Transport errors quote the request URL, which carries query-auth keys.
		err = scrubErr(err, secret)
		e.LastError = ptr("health check failed: " + err.Error())
		_ = p.Store.ApplyEffect(ctx, k.ID, e)
		return err
	}
	res.Message = crypto.Scrub(res.Message, secret)
	if res.Valid {
		e.MarkOK = true
	}
	if !res.Valid {
		st := store.StatusInvalid
		e.Status, e.LastError = &st, ptr("invalid key: "+res.Message)
		return p.Store.ApplyEffect(ctx, k.ID, e)
	}
	if res.QuotaLimit != nil {
		e.QuotaLimit = &res.QuotaLimit
	}
	if res.QuotaRemaining != nil {
		e.QuotaRemaining = &res.QuotaRemaining
	}
	if res.ResetAt != nil {
		e.QuotaResetAt = &res.ResetAt
	}
	if res.CooldownUntil != nil {
		e.CooldownUntil = res.CooldownUntil
	}
	switch {
	case res.QuotaRemaining != nil && *res.QuotaRemaining <= 0:
		st := store.StatusExhausted
		e.Status = &st
		if res.ResetAt == nil {
			// The provider gave no reset time: keep an earlier estimate rather
			// than pushing it forward on every check.
			t := time.Now().Add(24 * time.Hour)
			if k.QuotaResetAt != nil && k.QuotaResetAt.After(time.Now()) {
				t = *k.QuotaResetAt
			}
			tp := &t
			e.QuotaResetAt = &tp
		}
		e.LastError = ptr("quota exhausted")
	case k.Status == store.StatusExhausted || k.Status == store.StatusInvalid:
		// A good check revives keys that were marked bad. Disabled keys stay disabled.
		st := store.StatusActive
		zero := 0
		e.Status, e.ConsecutiveFails, e.LastError = &st, &zero, ptr("")
		if res.CooldownUntil == nil {
			e.ClearCooldown = true
		}
	case res.CooldownUntil != nil:
		e.LastError = ptr(res.Message)
	default:
		e.LastError = ptr("")
	}
	return p.Store.ApplyEffect(ctx, k.ID, e)
}

// stillTrusted reports whether svc, which may be a snapshot taken before a
// spec edit or a base URL change revoked its trust, is still trusted with
// the same target. The caller read the spec first, and trust is revoked
// before a new spec goes live, so the stored service vouches for that spec.
func (p *Pool) stillTrusted(ctx context.Context, svc *store.Service) bool {
	fresh, err := p.Store.GetService(ctx, svc.ID)
	return err == nil && fresh.TargetTrusted && fresh.Provider == svc.Provider && fresh.BaseURL == svc.BaseURL &&
		fresh.MCPURL == svc.MCPURL && fresh.AuthType == svc.AuthType && fresh.AuthName == svc.AuthName
}

func ptr[T any](v T) *T { return &v }

// scrubErr returns err with the secret removed from its text.
func scrubErr(err error, secret string) error {
	msg := crypto.Scrub(err.Error(), secret)
	var ue *url.Error
	if errors.As(err, &ue) && ue.Timeout() {
		return &scrubbedErr{msg: msg, timeout: true}
	}
	return &scrubbedErr{msg: msg}
}

type scrubbedErr struct {
	msg     string
	timeout bool
}

func (e *scrubbedErr) Error() string { return e.msg }
func (e *scrubbedErr) Timeout() bool { return e.timeout }

// ErrUntrustedTarget means a hidden key would be sent to a base URL that a
// superadmin has not confirmed.
var ErrUntrustedTarget = errors.New("hidden keys are not sent to this service until a superadmin confirms its target")

// ErrWrongService refuses to check a key against a service it does not belong to.
var ErrWrongService = errors.New("this key belongs to another service")

// ErrNoHealthCheck means the provider has no free endpoint to test keys, so
// validity is learned from real traffic instead.
var ErrNoHealthCheck = errors.New("This provider has no health check, so key validity is learned from real requests.")

// checkMCPKey validates a key against an upstream Streamable HTTP MCP server
// by running an initialize handshake and classifying any error response.
func checkMCPKey(ctx context.Context, client *http.Client, svc *store.Service, spec *providers.Spec, mcpURL, secret string) (*providers.CheckResult, error) {
	auth := providers.Auth{Type: svc.AuthType, Name: svc.AuthName}
	if spec.Auth.Type == svc.AuthType {
		auth.Prefix = spec.Auth.Prefix
		auth.Fields = spec.Auth.Fields
	}
	if (auth.Type == "bearer" || auth.Type == "basic") && auth.Name == "" {
		auth.Name = "Authorization"
	}
	apply := func(req *http.Request) {
		q := req.URL.Query()
		auth.Apply(req, q, secret)
		req.URL.RawQuery = q.Encode()
	}
	var hdrs map[string]string
	if spec.MCP != nil {
		hdrs = spec.MCP.Headers
	}
	_, hres, err := mcpclient.Initialize(ctx, client, mcpURL, apply, hdrs, "")
	if err == nil {
		return &providers.CheckResult{Valid: true, HTTPStatus: hres.HTTPStatus}, nil
	}
	if hres.HTTPStatus == 401 || hres.HTTPStatus == 403 {
		return &providers.CheckResult{Valid: false, HTTPStatus: hres.HTTPStatus, Message: err.Error()}, nil
	}
	if hres.HTTPStatus > 0 {
		cls := spec.Classify(hres.HTTPStatus, hres.Headers, hres.RawBody)
		switch cls.Outcome {
		case providers.Invalid, providers.Banned:
			return &providers.CheckResult{Valid: false, HTTPStatus: hres.HTTPStatus, Message: cls.Message}, nil
		case providers.QuotaExhausted:
			zero := int64(0)
			return &providers.CheckResult{Valid: true, HTTPStatus: hres.HTTPStatus, QuotaRemaining: &zero, ResetAt: cls.ResetAt, Message: cls.Message}, nil
		case providers.RateLimited, providers.Busy:
			wait := cls.RetryAfter
			if wait <= 0 {
				wait = time.Duration(max(svc.CooldownSec, 60)) * time.Second
			}
			until := time.Now().Add(wait)
			return &providers.CheckResult{Valid: true, HTTPStatus: hres.HTTPStatus, CooldownUntil: &until, Message: cls.Message}, nil
		}
	}
	return nil, err
}
