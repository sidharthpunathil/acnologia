package api

import (
	"context"
	"errors"
	"math"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/keyscrub"
	"github.com/sidharthpunathil/acnologia/server/internal/pool"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

func contextTimeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

type leaseDTO struct {
	LeaseID   string    `json:"lease_id"`
	KeyID     int64     `json:"key_id"`
	Service   string    `json:"service"`
	Secret    string    `json:"secret"`
	Auth      authDTO   `json:"auth"`
	BaseURL   string    `json:"base_url"`
	ExpiresAt time.Time `json:"expires_at"`
	Exclusive bool      `json:"exclusive"`
}

type authDTO struct {
	Type string `json:"type"`
	Name string `json:"name"`
	// Prefix goes before the secret, for example "Token ". Empty means the
	// usual form for the type ("Bearer " for bearer, nothing otherwise).
	Prefix string `json:"prefix,omitempty"`
}

// fillAppStats fills the key counts of svcs as the app sees them: hidden
// keys count only where a pick for the app could hand them out, so an app
// without the hidden key grant cannot tell from "available" whether a
// hidden key exists.
func (s *Server) fillAppStats(ctx context.Context, a *store.App, svcs []*store.Service) error {
	var withHidden, visible []*store.Service
	for _, sv := range svcs {
		// The rule the proxy's pick applies (allowHidden in proxy.go, then
		// the target check in pool.pick).
		if (a.LeaseHidden || sv.Provider == providers.PeerSlug || isHandoverService(sv)) && sv.TargetTrusted {
			withHidden = append(withHidden, sv)
		} else {
			visible = append(visible, sv)
		}
	}
	inflight := s.Pool.InFlight()
	if len(withHidden) > 0 {
		if err := s.Store.FillStats(ctx, withHidden, true, inflight); err != nil {
			return err
		}
	}
	if len(visible) > 0 {
		return s.Store.FillStats(ctx, visible, false, inflight)
	}
	return nil
}

// usableServices keeps the services a may use, in order, and only the one
// named slug when slug is set: stats are filled for those alone.
func usableServices(a *store.App, svcs []*store.Service, slug string) []*store.Service {
	out := svcs[:0:0]
	for _, sv := range svcs {
		if a.CanUse(sv.Slug) && (slug == "" || sv.Slug == slug) {
			out = append(out, sv)
		}
	}
	return out
}

func (s *Server) v1Services(w http.ResponseWriter, r *http.Request) {
	a := appFrom(r)
	svcs, err := s.Store.ListServices(r.Context())
	if err == nil {
		svcs = usableServices(a, svcs, "")
		err = s.fillAppStats(r.Context(), a, svcs)
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	out := []map[string]any{}
	base := s.publicURL(r)
	for _, sv := range svcs {
		if !a.CanUse(sv.Slug) {
			continue
		}
		// Apps learn only whether a key is available, never how many exist.
		out = append(out, map[string]any{
			"slug": sv.Slug, "name": sv.Name, "provider": sv.Provider, "category": sv.Category,
			"available": sv.KeyCounts.Available > sv.KeyCounts.Busy, "base_url": sv.BaseURL,
			"auth":      authDTO{Type: sv.AuthType, Name: sv.AuthName, Prefix: authPrefix(sv)},
			"guide_url": guideURL(base, sv.Slug),
		})
	}
	writeJSON(w, 200, map[string]any{"services": out})
}

// v1Capabilities lists the capabilities the app may call, with their params:
// one call each, served by whichever provider can.
func (s *Server) v1Capabilities(w http.ResponseWriter, r *http.Request) {
	a := appFrom(r)
	out := []map[string]any{}
	if a.ShareID == nil {
		cs, err := s.Store.ListCapabilities(r.Context())
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		base := s.publicURL(r)
		for _, c := range cs {
			if a.CanUse(c.Slug) {
				out = append(out, capabilityDoc(c, base))
			}
		}
	}
	writeJSON(w, 200, map[string]any{"capabilities": out})
}

func (s *Server) serviceForApp(w http.ResponseWriter, r *http.Request, slug string) (*store.Service, bool) {
	a := appFrom(r)
	if !a.CanUse(slug) {
		writeErr(w, 403, "service_not_allowed", s.notAllowedMsg(r.Context(), a, slug))
		return nil, false
	}
	sv, err := s.Store.GetServiceBySlug(r.Context(), slug)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "unknown_service", s.unknownServiceMsg(r.Context(), a, slug))
		} else {
			writeStoreErr(w, err)
		}
		return nil, false
	}
	if !s.sharedAs(r.Context(), a, sv) {
		writeErr(w, 403, "service_not_allowed", s.notAllowedMsg(r.Context(), a, slug))
		return nil, false
	}
	return sv, true
}

func writeNoKey(w http.ResponseWriter, err error) bool {
	var nk *pool.NoKeyError
	if !errors.As(err, &nk) {
		return false
	}
	retry := int(math.Ceil(nk.RetryAfter.Seconds()))
	if retry > 0 {
		w.Header().Set("Retry-After", itoa(retry))
	}
	e := apiError{Code: "no_key_available", Message: "every key for this service is cooling down, exhausted or disabled"}
	if nk.Busy {
		e = apiError{Code: "all_keys_busy", Message: "every usable key is at its concurrency limit, retry shortly"}
		if nk.Paced {
			e.Message = "every usable key is at its concurrency limit or at a rate limit its provider publishes, retry shortly"
		}
	}
	writeJSON(w, 503, map[string]any{"error": e, "retry_after_sec": retry})
	return true
}

// errPeerLease refuses a lease on a service shared by another server: a
// lease would hand out the share token. Those services are proxy only.
var errPeerLease = errors.New("this service is shared by another Acnologia server and is proxy only, use /proxy/{service}/...")

// errHandoverLease refuses a lease on keys another server handed over: a
// lease hands out the raw key, and those keys never leave this server.
var errHandoverLease = errors.New("this service holds keys another Acnologia server handed over and is proxy only, use /proxy/{service}/...")

// peerServiceKeysProblem refuses keys added on this server to a service of
// another server (a share's token or handed over keys). The other server
// decides where that service sends keys and may move it, so a key added
// here would follow it there.
func peerServiceKeysProblem(sv *store.Service) string {
	if sv.PeerLinkID == nil && sv.Provider != providers.PeerSlug {
		return ""
	}
	return "this service belongs to another server, which decides where it sends keys; add keys to a service of your own"
}

// errSequentialExclusive refuses an exclusive lease on a service using the
// sequential strategy. Every request there waits on one key, so holding that
// key alone would hold the whole service from every other caller.
var errSequentialExclusive = errors.New("this service uses the sequential strategy, which keeps every caller on one key, so an exclusive lease would hold the whole service; lease without exclusive")

// isHandoverService reports whether a service holds keys another server
// handed over (made for a handover link, with the owner's provider).
func isHandoverService(sv *store.Service) bool {
	return sv.PeerLinkID != nil && sv.Provider != providers.PeerSlug
}

// issueLeaseOpts picks a key and creates a lease. On keys with a concurrency
// limit the lease holds a slot until it is reported or expires, so set a
// ttl close to how long you need the key. It can also reserve the key
// exclusively: Acnologia then hands it to no one else, through leases or the
// proxy, until the lease ends.
func (s *Server) issueLeaseOpts(ctx context.Context, a *store.App, sv *store.Service, exclude []int64, ttl, wait time.Duration, exclusive bool) (*leaseDTO, error) {
	if sv.Provider == providers.PeerSlug {
		return nil, errPeerLease
	}
	// A lease hands out the raw key; keys another server handed over stay
	// inside this server's proxy.
	if isHandoverService(sv) {
		return nil, errHandoverLease
	}
	if exclusive && sv.Strategy == pool.Sequential {
		return nil, errSequentialExclusive
	}
	ex := map[int64]bool{}
	for _, id := range exclude {
		ex[id] = true
	}
	// A lease returns the plaintext secret, so hidden keys go only to apps a
	// superadmin cleared for them.
	p, err := s.Pool.PickWaitOpts(ctx, sv, a.ID, a.LeaseHidden, ex, wait, exclusive)
	if err != nil {
		s.Store.AddEvent(ctx, store.NewEvent{Kind: "error", ServiceID: sv.ID, AppID: a.ID, StatusCode: 503, Detail: "lease: " + err.Error()})
		var nk *pool.NoKeyError
		if errors.As(err, &nk) && !nk.Busy {
			s.Pool.EmitPoolEmpty(sv, err)
		}
		return nil, err
	}
	if p.Key.IsHandedOver() {
		p.Release()
		return nil, errHandoverLease
	}
	if ttl <= 0 || ttl > 24*time.Hour {
		ttl = 5 * time.Minute
		if pool.ConcurrencyLimit(p.Key, sv, providers.Get(sv.Provider)) > 0 {
			// A forgotten lease blocks a slot, so default to a shorter hold.
			ttl = 2 * time.Minute
		}
	}
	ttl = capLeaseTTL(sv, ttl)
	now := time.Now().UTC()
	l := &store.Lease{ID: crypto.RandomToken("lse_", 16), KeyID: p.Key.ID, AppID: a.ID, ServiceID: sv.ID, CreatedAt: now, ExpiresAt: now.Add(ttl)}
	if sv.AuthType == providers.AuthOAuth2 {
		// The app gets an access token, not the stored secret, and a refresh
		// may replace it before the app reports: keep it, encrypted, so the
		// report's message can be scrubbed of it.
		enc, err := s.Pool.Box.Encrypt(p.Secret)
		if err != nil {
			p.Release()
			return nil, err
		}
		l.WireEnc = enc
	}
	// A lease is charged as one request: Acnologia cannot see what the app
	// does with the key. The lease row, its exclusive mark, its charge and
	// its event commit together: a lease whose charge is not recorded is not
	// handed out, or it would not count toward the app's limits, and
	// without the mark a restart would bring an exclusive lease back shared.
	cost := costPerRequest(sv, providers.Get(sv.Provider), "", "")
	ev := store.NewEvent{Kind: "lease", ServiceID: sv.ID, KeyID: p.Key.ID, AppID: a.ID, Cost: cost}
	if err := s.Store.CreateLeaseRecorded(ctx, l, exclusive, cost, ev); err != nil {
		p.Release()
		return nil, err
	}
	s.Pool.HoldLease(p, l.ID, l.ExpiresAt)
	return &leaseDTO{
		LeaseID: l.ID, KeyID: p.Key.ID, Service: sv.Slug, Secret: p.Secret,
		Auth: authDTO{Type: sv.AuthType, Name: sv.AuthName, Prefix: authPrefix(sv)}, BaseURL: sv.BaseURL, ExpiresAt: l.ExpiresAt,
		Exclusive: exclusive,
	}, nil
}

var (
	errLeaseNotFound = errors.New("lease not found, already reported, or expired")
	// errLeaseRevoked ends a lease the app may no longer hold.
	errLeaseRevoked = errors.New("this app may no longer hold this key; the lease has ended")
	// errReadOnlyLease refuses lease calls from a read-only token. Leases
	// belong to the app, not the token, so a read-only token could otherwise
	// renew, end or rotate a lease a sibling token holds, and a rotation
	// hands back a new raw key.
	errReadOnlyLease = errors.New("read-only tokens cannot lease, renew or report raw API keys; use read-only /proxy or /mcp calls instead")
)

// renewLease extends an open lease so long jobs keep their key. Access is
// checked again as for a new lease: an app whose mode, services, share scope
// or hidden key grant changed, or whose key an admin disabled, cannot keep
// a key (and an exclusive hold on it) by renewing. Such a lease ends.
func (s *Server) renewLease(ctx context.Context, a *store.App, id string, ttl time.Duration) (time.Time, error) {
	// Refused before the lease is read: a read-only token must not end a
	// lease another token of the same app holds, either.
	if a.TokenReadOnly {
		return time.Time{}, errReadOnlyLease
	}
	l, err := s.Store.GetLease(ctx, id)
	if err == nil && l.AppID == a.ID && l.Outcome == "revoked" {
		// An admin's change to the app ended it (endLostLeases).
		return time.Time{}, errLeaseRevoked
	}
	if err != nil || l.AppID != a.ID || l.Outcome != "" || !time.Now().Before(l.ExpiresAt) {
		return time.Time{}, errLeaseNotFound
	}
	sv := s.leaseService(ctx, a, l)
	if sv == nil {
		s.revokeLease(ctx, l.ID)
		return time.Time{}, errLeaseRevoked
	}
	if ttl <= 0 {
		ttl = 2 * time.Minute
	}
	if ttl > 24*time.Hour {
		ttl = 24 * time.Hour
	}
	ttl = capLeaseTTL(sv, ttl)
	exp := time.Now().UTC().Add(ttl)
	if err := s.Store.RenewLease(ctx, id, a.ID, exp); err != nil {
		return time.Time{}, errLeaseNotFound
	}
	if !s.Pool.RenewLease(id, exp) {
		// The slot is gone (swept or freed) while the row was open: end the
		// row too, rather than let the app hold a key no slot counts.
		_ = s.Store.ClaimLeaseOutcome(ctx, id, "expired")
		return time.Time{}, errLeaseNotFound
	}
	return exp, nil
}

// leaseService checks an open lease against the app's access now, as for a
// new lease, and returns the lease's service, or nil when the app may no
// longer hold the lease.
func (s *Server) leaseService(ctx context.Context, a *store.App, l *store.Lease) *store.Service {
	sv, err := s.Store.GetService(ctx, l.ServiceID)
	k, kerr := s.Store.GetKey(ctx, l.KeyID)
	if err == nil && kerr == nil && k.Status != store.StatusDisabled && k.Status != store.StatusBanned && s.leaseAccess(ctx, a, sv, k) {
		return sv
	}
	return nil
}

// leaseAccess is the access a lease needs on the service and key, checked
// as for a new lease: the app may lease the service (mode, services, share),
// the service is neither another server's nor a handover's, and the pool
// would hand the app this key (its service, app restriction, share scope,
// and for a hidden key the app's grant and a trusted target). Renewals and
// reports run it again, so an app that lost access cannot keep a key or
// pass a verdict on it.
func (s *Server) leaseAccess(ctx context.Context, a *store.App, sv *store.Service, k *store.Key) bool {
	return a.Active && a.AllowsLease() && a.CanUse(sv.Slug) && s.sharedAs(ctx, a, sv) && sv.Provider != providers.PeerSlug &&
		!isHandoverService(sv) && s.Pool.MayUse(ctx, sv, a.ID, a.LeaseHidden, k)
}

// capLeaseTTL keeps a lease on a sequential service, new or renewed, within
// pool.SequentialLeaseMax: there its slot holds the one key every caller
// waits on.
func capLeaseTTL(sv *store.Service, ttl time.Duration) time.Duration {
	if sv.Strategy == pool.Sequential && ttl > pool.SequentialLeaseMax {
		return pool.SequentialLeaseMax
	}
	return ttl
}

func (s *Server) revokeLease(ctx context.Context, id string) {
	if s.Store.ClaimLeaseOutcome(ctx, id, "revoked") == nil {
		s.Pool.ReleaseLease(id)
	}
}

// endOrphanLeases ends the open leases whose key or service is gone, after
// an admin removed one: their slots, and an exclusive hold, would otherwise
// stay taken until they expire (up to 24 hours).
func (s *Server) endOrphanLeases(ctx context.Context) {
	ls, err := s.Store.OpenLeases(ctx)
	if err != nil {
		return
	}
	for _, l := range ls {
		_, kerr := s.Store.GetKey(ctx, l.KeyID)
		_, serr := s.Store.GetService(ctx, l.ServiceID)
		if errors.Is(kerr, store.ErrNotFound) || errors.Is(serr, store.ErrNotFound) {
			s.revokeLease(ctx, l.ID)
		}
	}
}

// endLostLeases ends the open leases of an app that an admin just changed or
// removed, where the app may no longer hold them. Otherwise the app would
// keep the key's slot, and an exclusive hold on it, until the lease expires
// (up to 24 hours), and an admin could not take a key back from it.
func (s *Server) endLostLeases(ctx context.Context, appID int64) {
	a, err := s.Store.GetApp(ctx, appID)
	gone := errors.Is(err, store.ErrNotFound)
	if err != nil && !gone {
		return
	}
	ls, err := s.Store.OpenLeases(ctx)
	if err != nil {
		return
	}
	for _, l := range ls {
		if l.AppID == appID && (gone || s.leaseService(ctx, a, l) == nil) {
			s.revokeLease(ctx, l.ID)
		}
	}
}

func (s *Server) v1Renew(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TTLSec int `json:"ttl_sec"`
	}
	if !decode(w, r, &body) {
		return
	}
	exp, err := s.renewLease(r.Context(), appFrom(r), chi.URLParam(r, "id"), ttlSeconds(body.TTLSec))
	if errors.Is(err, errReadOnlyLease) {
		writeErr(w, 403, "read_only_token", err.Error())
		return
	}
	if errors.Is(err, errLeaseRevoked) {
		writeErr(w, 403, "lease_revoked", err.Error())
		return
	}
	if err != nil {
		writeErr(w, 404, "lease_not_found", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "expires_at": exp})
}

func (s *Server) v1Lease(w http.ResponseWriter, r *http.Request) {
	a := appFrom(r)
	if !a.AllowsLease() {
		writeErr(w, 403, "lease_not_allowed", "this app is proxy only, use /proxy/{service}/...")
		return
	}
	if a.TokenReadOnly {
		writeErr(w, 403, "read_only_token", errReadOnlyLease.Error())
		return
	}
	var body struct {
		Service       string  `json:"service"`
		ExcludeKeyIDs []int64 `json:"exclude_key_ids"`
		TTLSec        int     `json:"ttl_sec"`
		WaitSec       int     `json:"wait_sec"`
		Exclusive     bool    `json:"exclusive"`
	}
	if !decode(w, r, &body) {
		return
	}
	sv, ok := s.serviceForApp(w, r, body.Service)
	if !ok {
		return
	}
	release, limited := s.appLimited(w, r, a, costPerRequest(sv, providers.Get(sv.Provider), "", ""))
	if limited {
		return
	}
	defer release()
	wait := time.Duration(min(max(body.WaitSec, 0), 60)) * time.Second
	l, err := s.issueLeaseOpts(r.Context(), a, sv, body.ExcludeKeyIDs, ttlSeconds(body.TTLSec), wait, body.Exclusive)
	if errors.Is(err, errPeerLease) || errors.Is(err, errHandoverLease) {
		writeErr(w, 403, "lease_not_allowed", err.Error())
		return
	}
	if errors.Is(err, errSequentialExclusive) {
		writeErr(w, 409, "exclusive_not_allowed", err.Error())
		return
	}
	if err != nil {
		if !writeNoKey(w, err) {
			writeStoreErr(w, err)
		}
		return
	}
	writeJSON(w, 200, l)
}

type reportInput struct {
	Outcome       string `json:"outcome"`
	StatusCode    int    `json:"status_code"`
	RetryAfterSec int    `json:"retry_after_sec"`
	Message       string `json:"message"`
	Rotate        bool   `json:"rotate"`
}

// ttlSeconds turns a ttl_sec input into a duration. A value past a day
// stays past a day, rather than overflowing into some other duration (a
// huge ttl_sec once came out as a lease of a fraction of a second), so the
// callers' clamps and defaults apply to it.
func ttlSeconds(n int) time.Duration {
	return time.Duration(min(max(n, -1), 24*60*60+1)) * time.Second
}

// leaseReportGrace is how long after expiry a lease can still be reported.
// Later reports are refused: the key may have been replaced or reassigned.
const leaseReportGrace = 10 * time.Minute

// maxReportRetryAfter caps the cooldown one app can put on a shared key.
const maxReportRetryAfter = 24 * 60 * 60

// report applies an outcome to a lease and optionally issues the next lease.
func (s *Server) report(ctx context.Context, a *store.App, leaseID string, in reportInput) (*leaseDTO, int, error) {
	out, ok := providers.ParseOutcome(in.Outcome)
	if !ok {
		return nil, 400, errors.New("outcome must be ok, rate_limited, busy, quota_exhausted, invalid, banned or error")
	}
	// A report changes the key's state and can rotate to a new raw key, and
	// the lease may be a sibling token's: a read-only token does neither.
	if a.TokenReadOnly {
		return nil, 403, errReadOnlyLease
	}
	l, err := s.Store.GetLease(ctx, leaseID)
	if err != nil || l.AppID != a.ID {
		return nil, 404, errors.New("unknown lease")
	}
	if l.Outcome != "" {
		return nil, 409, errors.New("lease already reported")
	}
	if time.Now().After(l.ExpiresAt.Add(leaseReportGrace)) {
		s.Pool.ReleaseLease(l.ID)
		return nil, 410, errors.New("lease expired, report within 10 minutes of expiry")
	}
	// A lease that can no longer apply ends here, row and slot together:
	// freeing only the slot would leave an open row a renewal brings back
	// with no slot behind it.
	sv, err := s.Store.GetService(ctx, l.ServiceID)
	if err != nil {
		s.revokeLease(ctx, l.ID)
		return nil, 404, errors.New("service no longer exists")
	}
	k, err := s.Store.GetKey(ctx, l.KeyID)
	if err != nil {
		s.revokeLease(ctx, l.ID)
		return nil, 404, errors.New("key no longer exists")
	}
	// Access may have been revoked since the lease was issued: the report
	// needs what a new lease on this key would. A key an admin disabled
	// still takes the report (its state does not move, below).
	if !s.leaseAccess(ctx, a, sv, k) {
		s.revokeLease(ctx, l.ID)
		return nil, 403, errors.New("this app can no longer use this key on service " + sv.Slug)
	}
	// Claim the lease first so two concurrent reports cannot both apply.
	if err := s.Store.ClaimLeaseOutcome(ctx, l.ID, string(out)); err != nil {
		if errors.Is(err, store.ErrLeaseReported) {
			return nil, 409, errors.New("lease already reported")
		}
		return nil, 500, err
	}
	// Reporting ends the lease and frees its concurrency slot.
	s.Pool.ReleaseLease(l.ID)
	// The claim has committed, so a retried report gets 409: the verdict must
	// land even if the caller hangs up from here on.
	wctx := context.WithoutCancel(ctx)
	// Client errors often quote the request URL, which carries query-auth
	// keys. The message is shown to every dashboard user, so drop the secret
	// in every form the app may quote it.
	msg := crypto.Truncate(s.scrubLeaseMessage(in.Message, k, l), 500)
	retry := min(max(in.RetryAfterSec, 0), maxReportRetryAfter)
	res := providers.Result{Outcome: out, RetryAfter: time.Duration(retry) * time.Second, Message: msg}
	// A key an admin disabled (or a suspended one) keeps its state until a
	// person changes it; the store also refuses to move its status.
	// The verdict is the caller's word, like a proxied answer it shaped: a
	// lasting one (invalid, banned, exhausted) lands only once the health
	// check or another app agrees, so one app cannot take a key every app
	// shares out of rotation.
	if k.Status != store.StatusDisabled && k.Status != store.StatusBanned {
		if err := s.Pool.ApplyProxied(wctx, sv, k, a.ID, a.ShareID != nil, res); err != nil {
			return nil, 500, err
		}
	}
	if out != providers.OK {
		s.Store.AddEvent(wctx, store.NewEvent{Kind: string(out), ServiceID: sv.ID, KeyID: k.ID, AppID: a.ID, StatusCode: in.StatusCode, Detail: msg})
	}
	if !in.Rotate || out == providers.OK {
		return nil, 200, nil
	}
	// The next lease is a new lease: an app at its request or budget limit
	// gets none, as on /lease and get_key. The report itself still counts.
	hit, release := s.admitApp(ctx, a, costPerRequest(sv, providers.Get(sv.Provider), "", ""))
	if hit != nil {
		return nil, 200, nil
	}
	defer release()
	// A rotated exclusive lease hands over an exclusive key too, so the caller
	// keeps owning its key outright across rotations.
	exclusive, _ := s.Store.IsLeaseExclusive(ctx, l.ID)
	next, err := s.issueLeaseOpts(ctx, a, sv, []int64{k.ID}, 0, 0, exclusive)
	if err != nil {
		// No next key, or an exclusive lease that predates a switch to the
		// sequential strategy: the report stands, without a new lease.
		var nk *pool.NoKeyError
		if errors.As(err, &nk) || errors.Is(err, errSequentialExclusive) {
			return nil, 200, nil
		}
		return nil, 500, err
	}
	return next, 200, nil
}

// scrubLeaseMessage drops from an app's lease report every form of the key
// the app may quote: the stored secret, and the wire secret the lease handed
// out (an OAuth key's access token, which a refresh may have replaced
// since), raw, as Basic base64, and query, path and JSON escaped.
func (s *Server) scrubLeaseMessage(msg string, k *store.Key, l *store.Lease) string {
	if msg == "" {
		// Nothing to scrub: the secrets are not decrypted for it.
		return ""
	}
	var forms [][]byte
	for _, enc := range [][]byte{k.SecretEnc, l.WireEnc} {
		if len(enc) == 0 {
			continue
		}
		if secret, err := s.Pool.Box.Decrypt(enc); err == nil {
			forms = append(forms, keyscrub.Forms(secret)...)
		}
	}
	return string(keyscrub.Bytes([]byte(msg), forms))
}

func (s *Server) v1Report(w http.ResponseWriter, r *http.Request) {
	var in reportInput
	if !decode(w, r, &in) {
		return
	}
	next, code, err := s.report(r.Context(), appFrom(r), chi.URLParam(r, "id"), in)
	if errors.Is(err, errReadOnlyLease) {
		writeErr(w, code, "read_only_token", err.Error())
		return
	}
	if err != nil {
		writeErr(w, code, "report_failed", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "next": next})
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	b := []byte{}
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}
