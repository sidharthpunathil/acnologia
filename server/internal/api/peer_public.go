package api

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/notify"
	"github.com/sidharthpunathil/acnologia/server/internal/peer"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// Sharing between servers, the public side (server to server). The
// well-known identity is open; preview and redeem need an invite secret and
// are rate limited (secretLimit); manifest and leave need the share token.
// All are open in the access gate.

// Limits on the open routes that take a secret: invite preview and redeem,
// claim link preview and redeem, and revoke pushes, each with its own
// budget. The secrets are 24 or 32 random bytes, so the limits only bound
// load. Only misses count: a valid secret never spends the budget, so
// nobody can spend it to lock out the person holding a real link. A client
// address gets 10 misses a minute and 100 a day, and all clients together
// 20 a minute and 500 a day; past that a miss answers 429.
const (
	secretClientLimit = 10
	secretClientDaily = 100
	peerInviteLimit   = 20
	peerInviteDaily   = 500
)

// secretLimit counts failed secrets per client address and globally.
type secretLimit struct{ c *clientLimit }

func newSecretLimit() *secretLimit {
	return &secretLimit{newClientLimit(secretClientLimit, secretClientDaily, peerInviteLimit, peerInviteDaily)}
}

// reserve counts a guess from r's address before the secret is looked up
// (clientLimit.reserve), so a parallel burst gets no more lookups than the
// budget. false means answer 429 unseen, even to a valid secret; a miss
// answers 429 when g.all is false. refund gives a right guess back.
func (l *secretLimit) reserve(r *http.Request) (guess, bool) {
	return l.c.reserve(clientKey(r), time.Now())
}

func (l *secretLimit) refund(g guess) { l.c.refund(g) }

func writeRateLimited(w http.ResponseWriter, what string) {
	w.Header().Set("Retry-After", "60")
	writeErr(w, 429, "rate_limited", "too many "+what+" attempts, try again in a minute")
}

// publicURL is how this server names itself to others: ACNOLOGIA_PUBLIC_URL,
// else the URL a superadmin saved, else the request origin.
func (s *Server) publicURL(r *http.Request) string {
	if s.Cfg.PublicURL != "" {
		return strings.TrimRight(s.Cfg.PublicURL, "/")
	}
	if u := peer.SavedURL(r.Context(), s.Store); u != "" {
		return u
	}
	return s.baseURL(r)
}

func (s *Server) selfIdentity(r *http.Request) (peer.Identity, []byte, error) {
	id, priv, err := peer.Self(r.Context(), s.Store, s.Pool.Box, s.Cfg.Version, s.publicURL(r))
	return id, priv, err
}

func (s *Server) wellKnown(w http.ResponseWriter, r *http.Request) {
	id, _, err := s.selfIdentity(r)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	// The identity's fields stay at the top level, as peers read them.
	writeJSON(w, 200, wellKnownDoc{Identity: id, Agent: s.agentIndex(r)})
}

// shareGate refuses a share token whose share is not active. Expiry is
// checked here, on every request.
func (s *Server) shareGate(ctx context.Context, shareID string) *authFail {
	sh, err := s.Store.GetShare(ctx, shareID)
	if err != nil {
		return &authFail{Status: 401, Code: "unauthenticated", Message: "invalid app token"}
	}
	if sh.Status == store.ShareActive && sh.Expired(time.Now()) {
		// The timer ended between worker ticks: apply its end action now.
		// A revoke push may follow; it runs in the background.
		if sh.EndAction == store.EndRevoke {
			if n, err := s.Store.SetShareStatus(ctx, sh.ID, store.ShareRevoked); err == nil {
				s.Store.AddAudit(ctx, nil, "share.revoked", n.Name, "timer ended")
				s.emitShareData(notify.ShareRevoked, n, "share "+n.Name+" was revoked: its timer ended", map[string]any{"reason": "timer"})
				selfURL := s.Cfg.PublicURL
				if selfURL == "" {
					selfURL = peer.SavedURL(ctx, s.Store)
				}
				go s.pushRevoke(context.WithoutCancel(ctx), n, selfURL)
				sh = n
			}
		} else if n, err := s.endShare(ctx, sh, ""); err == nil {
			sh = n
		}
	}
	switch sh.Status {
	case store.ShareActive:
		return nil
	case store.ShareRevoked:
		return &authFail{Status: 403, Code: "share_revoked", Message: "the owner revoked this share", Share: "revoked"}
	case store.SharePaused:
		return &authFail{Status: 403, Code: "share_paused", Message: "the owner paused this share", Share: "paused"}
	case store.ShareExpired:
		return &authFail{Status: 403, Code: "share_expired", Message: "this share expired", Share: "expired"}
	}
	return &authFail{Status: 401, Code: "unauthenticated", Message: "invalid app token"}
}

// inviteShare finds the pending share an invite secret opens, writing the
// error when there is none. It never burns the invite.
func (s *Server) inviteShare(w http.ResponseWriter, r *http.Request, shareID, secret string) (*store.Share, bool) {
	g, ok := s.peerLimit.reserve(r)
	if !ok {
		writeRateLimited(w, "invite")
		return nil, false
	}
	fail := func(status int, code, msg string) (*store.Share, bool) {
		if !g.all {
			writeRateLimited(w, "invite")
		} else {
			writeErr(w, status, code, msg)
		}
		return nil, false
	}
	sh, err := s.Store.GetShare(r.Context(), shareID)
	if err != nil || secret == "" {
		return fail(404, "invite_invalid", "that invite is not valid")
	}
	if sh.Status != store.SharePending || !sh.HasInvite() {
		return fail(409, "invite_used", "that invite was already used")
	}
	if !s.Store.ShareInviteMatches(r.Context(), sh.ID, peer.InviteHash(secret)) {
		return fail(404, "invite_invalid", "that invite is not valid")
	}
	if sh.InviteExpires != nil && !sh.InviteExpires.After(time.Now()) {
		return fail(410, "invite_expired", "that invite expired; ask for a new one")
	}
	s.peerLimit.refund(g)
	return sh, true
}

func (s *Server) peerPreview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var in peer.PreviewRequest
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if !decode(w, r, &in) {
		return
	}
	sh, ok := s.inviteShare(w, r, in.ShareID, in.Invite)
	if !ok {
		return
	}
	m := s.buildManifest(r.Context(), sh)
	var exp *string
	if sh.InviteExpires != nil {
		v := sh.InviteExpires.Format(time.RFC3339)
		exp = &v
	}
	pv := peer.PreviewResponse{Name: sh.Name, Services: m.Services, Providers: sh.Providers, ExpiresAt: exp, Mode: m.Mode, LeaseSec: m.LeaseSec, EndsAt: m.ExpiresAt}
	if !sh.IsHandover() {
		pv.LeaseSec = 0
	}
	writeJSON(w, 200, pv)
}

func (s *Server) peerRedeem(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var in peer.RedeemRequest
	r.Body = http.MaxBytesReader(w, r.Body, 16384)
	if !decode(w, r, &in) {
		return
	}
	pending, ok := s.inviteShare(w, r, in.ShareID, in.Invite)
	if !ok {
		return
	}
	pub, err := peer.ParsePublicKey(in.PublicKey)
	if err != nil || peer.ServerID(pub) != in.ID {
		writeErr(w, 400, "bad_identity", "the server id does not match its public key")
		return
	}
	self, _, err := s.selfIdentity(r)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	signed := false
	if len(in.Nonce) >= 16 && len(in.Nonce) <= 128 {
		switch {
		case in.OwnerID != "":
			// The receiver signed for one owner; a redeem meant for another
			// server and passed on here is refused.
			signed = in.OwnerID == self.ID &&
				peer.VerifyRedeemV3(pub, in.Signature, in.OwnerID, in.ShareID, peer.InviteHash(in.Invite), in.Nonce, in.ID, in.BoxPublicKey)
		case in.BoxPublicKey != "":
			// Older receivers sign without the owner; they still redeem.
			signed = peer.VerifyRedeemBox(pub, in.Signature, in.ShareID, peer.InviteHash(in.Invite), in.Nonce, in.ID, in.BoxPublicKey)
		default:
			signed = peer.VerifyRedeem(pub, in.Signature, in.ShareID, peer.InviteHash(in.Invite), in.Nonce, in.ID)
		}
	}
	if !signed {
		writeErr(w, 401, "bad_signature", "the redeem request is not signed by that server")
		return
	}
	if in.BoxPublicKey != "" {
		if _, err := peer.ParseBoxPublicKey(in.BoxPublicKey); err != nil {
			writeErr(w, 400, "bad_box_key", err.Error())
			return
		}
	}
	if pending.IsHandover() && in.BoxPublicKey == "" {
		writeErr(w, 400, "box_key_required", "this share hands keys over; the other server must be upgraded to a version that can take them")
		return
	}
	if in.ID == self.ID {
		writeErr(w, 400, "self_redeem", "a server cannot redeem its own invite")
		return
	}
	name := peer.CleanName(in.Name)
	url := strings.TrimRight(crypto.Truncate(in.URL, 500), "/")
	tok, prefix, hash := newAppToken()
	sh, err := s.Store.RedeemShare(r.Context(), in.ShareID, peer.InviteHash(in.Invite),
		store.PeerBinding{ID: in.ID, Name: name, URL: url, PublicKey: in.PublicKey, BoxPublicKey: in.BoxPublicKey}, prefix, hash)
	switch {
	case errors.Is(err, store.ErrInviteUsed):
		writeErr(w, 409, "invite_used", "that invite was already used")
		return
	case errors.Is(err, store.ErrInviteExpired):
		writeErr(w, 410, "invite_expired", "that invite expired; ask for a new one")
		return
	case errors.Is(err, store.ErrInviteInvalid):
		writeErr(w, 404, "invite_invalid", "that invite is not valid")
		return
	case err != nil:
		writeStoreErr(w, err)
		return
	}
	s.Store.AddAudit(r.Context(), nil, "share.redeemed", sh.Name, "by "+in.ID+" ("+name+")")
	s.emitShare(notify.ShareRedeemed, sh, "share "+sh.Name+" was redeemed by "+name)
	writeJSON(w, 200, peer.RedeemResponse{Token: tok, Owner: self, Manifest: s.buildManifest(r.Context(), sh)})
}

// shareFromApp loads the share behind the requesting app token.
func (s *Server) shareFromApp(w http.ResponseWriter, r *http.Request) (*store.Share, bool) {
	a := appFrom(r)
	if a == nil || a.ShareID == nil {
		writeErr(w, 403, "not_a_share", "this token is not a share token")
		return nil, false
	}
	sh, err := s.Store.GetShare(r.Context(), *a.ShareID)
	if err != nil {
		writeStoreErr(w, err)
		return nil, false
	}
	// A person's token is for /proxy, /api/v1 and /mcp; the server to
	// server routes are not theirs.
	if sh.IsPerson() {
		writeErr(w, 403, "not_a_share", "this token belongs to a share with a person, not another server")
		return nil, false
	}
	return sh, true
}

func (s *Server) peerManifest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	sh, ok := s.shareFromApp(w, r)
	if !ok {
		return
	}
	writeJSON(w, 200, s.buildManifest(r.Context(), sh))
}

func (s *Server) peerLeave(w http.ResponseWriter, r *http.Request) {
	sh, ok := s.shareFromApp(w, r)
	if !ok {
		return
	}
	sh, err := s.Store.MarkShareLeft(r.Context(), sh.ID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	s.Store.AddAudit(r.Context(), nil, "share.revoked", sh.Name, "left by peer "+sh.PeerID)
	s.emitShare(notify.ShareRevoked, sh, "share "+sh.Name+" was left by "+sh.PeerName)
	if sh.IsHandover() {
		// A receiver that disconnects deletes the handed over keys first.
		gone, _ := s.Store.MarkHandoversWiped(r.Context(), sh.ID, nil, "the other server disconnected", time.Now())
		s.recordWiped(r.Context(), sh, gone, "the other server disconnected and deleted them")
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// buildManifest describes a share: services with availability and provider
// specs. It never carries key data.
func (s *Server) buildManifest(ctx context.Context, sh *store.Share) peer.Manifest {
	m := peer.Manifest{ShareID: sh.ID, Name: sh.Name, Status: sh.Status, Limits: sh.Limits,
		Services: []peer.ManifestService{}, Providers: []peer.ManifestProvider{}, Mode: sh.Mode, EndAction: sh.EndAction}
	if sh.IsHandover() {
		m.LeaseSec = sh.LeaseSec
	}
	if sh.ExpiresAt != nil {
		v := sh.ExpiresAt.Format(time.RFC3339)
		m.ExpiresAt = &v
	}
	svcs, err := s.Store.ListServices(ctx)
	if err == nil {
		err = s.Store.FillStats(ctx, svcs, sh.IncludeHidden, s.Pool.InFlight())
	}
	if err != nil {
		return m
	}
	want := map[string]bool{}
	for _, slug := range sh.Services {
		want[slug] = true
	}
	provs := map[string]bool{}
	inflight := s.Pool.InFlight()
	for _, sv := range svcs {
		if !want[sv.Slug] || !sh.SharedAs(sv.Slug, sv.ID) || sv.Provider == providers.PeerSlug {
			continue
		}
		avail := max(sv.KeyCounts.Available-sv.KeyCounts.Busy, 0)
		if sc, ok := sh.KeyScopes[sv.Slug]; ok && !sc.IsAll() {
			avail = s.scopedAvailable(ctx, sh, sv, &sc, inflight)
		}
		m.Services = append(m.Services, peer.ManifestService{
			Slug: sv.Slug, Name: sv.Name, Provider: sv.Provider, Category: sv.Category, Description: sv.Description,
			Available: avail,
		})
		if _, ok := provs[sv.Provider]; !ok {
			provs[sv.Provider] = false
		}
	}
	for _, p := range sh.Providers {
		provs[p] = true
	}
	slugs := make([]string, 0, len(provs))
	for slug := range provs {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)
	for _, slug := range slugs {
		shared := provs[slug]
		if slug == providers.PeerSlug {
			continue
		}
		p, err := s.Store.GetProvider(ctx, slug)
		if err != nil {
			continue
		}
		m.Providers = append(m.Providers, peer.ManifestProvider{
			Slug: p.Slug, Name: p.Name, Category: p.Category, Description: p.Description, Website: p.Website,
			DocsURL: p.DocsURL, Color: p.Color, Version: p.Version, Shared: shared, Spec: p.Spec,
		})
	}
	return m
}

// scopedAvailable counts the keys of a share's key scope that could serve a
// request right now: available and not at their concurrency limit.
func (s *Server) scopedAvailable(ctx context.Context, sh *store.Share, sv *store.Service, sc *store.KeyScope, inflight map[int64]int) int {
	keys, err := s.Store.ListKeys(ctx, sv.ID, true)
	if err != nil {
		return 0
	}
	var appID int64
	if sh.AppID != nil {
		appID = *sh.AppID
	}
	res := store.ResolveScope(sc, keys, appID, sh.IncludeHidden && sv.TargetTrusted)
	now, n := time.Now(), 0
	for _, k := range keys {
		if !res.IDs[k.ID] || !k.Available(now) {
			continue
		}
		if lim := k.ConcurrencyLimit(sv); lim > 0 && inflight[k.ID] >= lim {
			continue
		}
		n++
	}
	return n
}

func (s *Server) emitShare(typ string, sh *store.Share, msg string) {
	if s.Pool.Notify == nil {
		return
	}
	var appID int64
	if sh.AppID != nil {
		appID = *sh.AppID
	}
	s.Pool.Notify.Emit(notify.Event{Type: typ, AppID: appID, App: sh.Name, Message: msg,
		Data: map[string]any{"share_id": sh.ID, "peer_id": sh.PeerID, "status": sh.Status, "recipient": sh.Recipient}})
}
