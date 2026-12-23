package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/sidharthpunathil/acnologia/server/internal/breaker"
	"github.com/sidharthpunathil/acnologia/server/internal/catalog"
	"github.com/sidharthpunathil/acnologia/server/internal/egress"
	"github.com/sidharthpunathil/acnologia/server/internal/keyscrub"
	"github.com/sidharthpunathil/acnologia/server/internal/pool"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/respcache"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
	"github.com/sidharthpunathil/acnologia/server/internal/tokenmeter"
)

// proxyIdleTimeout ends a proxied response when the upstream sends nothing
// for this long, so a stalled stream cannot hold a key's slot forever. It
// covers streamed and buffered answers alike. A variable for tests.
var proxyIdleTimeout = 5 * time.Minute

// proxyMethods are the methods forwarded upstream. TRACE and CONNECT are
// refused: an echoing upstream would hand the injected key back to the app.
var proxyMethods = map[string]bool{
	http.MethodGet: true, http.MethodHead: true, http.MethodPost: true, http.MethodPut: true,
	http.MethodPatch: true, http.MethodDelete: true, http.MethodOptions: true,
}

// errBadProxyPath means the wildcard path could change the query or escape
// the service's base path.
var errBadProxyPath = errors.New("path may not contain a literal ?, #, or . and .. segments, also not written as ..%2F, ..%5C or ..;x")

// upstreamURL joins the service base URL with the proxied path and query.
// It works on parsed URLs, never by concatenation, so an encoded ? or # in
// the path cannot move or drop the injected query key.
func upstreamURL(base, rawPath string, q url.Values) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	if strings.ContainsAny(rawPath, "?#") {
		return "", errBadProxyPath
	}
	// An encoded ? or # is fine: the URL is built from parts, so it stays in
	// the path. Dot segments are refused so a base path prefix holds, also
	// the ones an upstream would still see after splitting on an encoded
	// / or \ or cutting a ;parameter (..%2F, ..%5C, ..;x).
	segs := strings.Split(strings.TrimPrefix(rawPath, "/"), "/")
	for _, sg := range segs {
		dec, err := url.PathUnescape(sg)
		if err != nil {
			return "", errBadProxyPath
		}
		for _, part := range strings.FieldsFunc(dec, func(c rune) bool { return c == '/' || c == '\\' }) {
			if part, _, _ = strings.Cut(part, ";"); part == "." || part == ".." {
				return "", errBadProxyPath
			}
		}
	}
	dec, err := url.PathUnescape(rawPath)
	if err != nil {
		return "", errBadProxyPath
	}
	basePath := strings.TrimRight(u.Path, "/")
	baseRaw := strings.TrimRight(u.EscapedPath(), "/")
	u.Path = basePath + "/" + strings.TrimPrefix(dec, "/")
	// RawPath keeps the client's escaping (%2F stays %2F). url.URL drops it
	// by itself when it does not match Path.
	u.RawPath = baseRaw + "/" + strings.TrimPrefix(rawPath, "/")
	// Keep query parameters baked into the base URL (api-version and the
	// like) unless the request sets them. The injected key is already in q.
	merged := url.Values{}
	for k, vs := range u.Query() {
		merged[k] = vs
	}
	for k, vs := range q {
		merged[k] = vs
	}
	u.RawQuery = merged.Encode()
	u.Fragment, u.RawFragment = "", ""
	return u.String(), nil
}

// serviceURL is the upstream URL of a proxied path on a service. A first
// segment of "~name" picks one of the provider's hosts (providers.Host);
// anything else goes to the service's base URL.
func serviceURL(sv *store.Service, path string, q url.Values) (string, error) {
	h, rest, ok, err := providers.Get(sv.Provider).ResolveHost(path)
	if err != nil {
		return "", err
	}
	if ok {
		return upstreamURL(h.Resolve(sv.BaseURL), rest, q)
	}
	return upstreamURL(sv.BaseURL, path, q)
}

// authPrefix is the provider's credential prefix when the service still
// places the key the way the provider spec says.
func authPrefix(sv *store.Service) string {
	a := providers.Get(sv.Provider).Auth
	if a.Type != sv.AuthType {
		return ""
	}
	name := a.Name
	if (a.Type == "bearer" || a.Type == "basic" || a.Type == providers.AuthOAuth2) && name == "" {
		name = "Authorization"
	}
	if name != sv.AuthName {
		return ""
	}
	return a.Prefix
}

// serviceAuth is how the service places a key: its own type and name, the
// provider's prefix while they match the provider's, and the provider's
// fields for a multi part (fields or basic) credential.
func serviceAuth(sv *store.Service) providers.Auth {
	a := providers.Auth{Type: sv.AuthType, Name: sv.AuthName, Prefix: authPrefix(sv)}
	if p := providers.Get(sv.Provider).Auth; p.Type == sv.AuthType {
		a.Fields = p.Fields
	}
	if a.Type == "basic" && a.Name == "" {
		a.Name = "Authorization"
	}
	return a
}

// newUpstreamClient connects to any address the base URL resolves to but
// link local and cloud metadata ones, checked on every connection. Loopback
// and private addresses stay allowed for model servers on the same network.
// An operator's HTTP(S)_PROXY still applies; the dialer then sees only the
// proxy, so a literal metadata address in the URL is refused before it.
func newUpstreamClient() *http.Client {
	return upstreamClientWith(catalog.NoMetadata, catalog.GuardProxy(http.ProxyFromEnvironment))
}

// newPublicUpstreamClient connects only to public addresses, checked on the
// resolved address of each connection. It never uses an environment proxy,
// which would hide the real target from the check.
func newPublicUpstreamClient() *http.Client { return upstreamClientWith(catalog.PublicOnly, nil) }

func upstreamClientWith(control func(network, address string, c syscall.RawConn) error, proxy func(*http.Request) (*url.URL, error)) *http.Client {
	t := egress.Tune(&http.Transport{
		Proxy:                 proxy,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Control: control}).DialContext,
		ForceAttemptHTTP2:     true,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 180 * time.Second,
	})
	return &http.Client{
		Transport: t,
		// Pass redirects through to the caller instead of following them with our key attached.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

var hopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade", "Host", "Cookie", "X-Acnologia-Token", "X-Cogito-Token", "X-Acnologia-Access",
	"X-Forwarded-For", "X-Real-Ip", "Content-Length",
	// The hop count goes only to another Acnologia, set in proxyService.
	hopHeader,
	// The caller's key affinity is Acnologia's (proxy_affinity.go).
	affinityHeader,
	// Let the Go transport negotiate gzip so error bodies can be classified.
	"Accept-Encoding",
}

// buildUpstream creates the upstream request for one attempt.
func buildUpstream(ctx context.Context, r *http.Request, sv *store.Service, path string, body []byte, secret string) (*http.Request, error) {
	own := requestToken(r)
	q := r.URL.Query()
	delTokenParams(q)
	auth := serviceAuth(sv)
	// The credential owns its names: a client value under one would ride
	// along with the key, as an optional part the key leaves empty does.
	for _, n := range auth.QueryNames() {
		q.Del(n)
	}
	for k, vs := range q {
		if kept := dropTokenValues(vs, false, own); len(kept) > 0 {
			q[k] = kept
		} else {
			delete(q, k)
		}
	}
	auth.ApplyQuery(q, secret)
	target, err := serviceURL(sv, path, q)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, vs := range r.Header {
		if kept := dropTokenValues(vs, http.CanonicalHeaderKey(k) == "Authorization", own); len(kept) > 0 {
			req.Header[k] = kept
		}
	}
	for _, h := range hopHeaders {
		req.Header.Del(h)
	}
	for _, n := range auth.HeaderNames() {
		req.Header.Del(n)
	}
	auth.ApplyHeaders(req.Header, secret)
	req.ContentLength = int64(len(body))
	return req, nil
}

// requestToken is the app or OAuth token the request authenticated with.
func requestToken(r *http.Request) string {
	if tok, ok := oauthBearer(r); ok {
		return tok
	}
	return appToken(r)
}

// dropTokenValues returns vs without the values that would hand an
// Acnologia token to the provider: any holding own, the token the request
// authenticated with, and for Authorization any value with an app or OAuth
// token in it, whatever its scheme, case or place among several values.
func dropTokenValues(vs []string, authorization bool, own string) []string {
	var kept []string
	for _, v := range vs {
		if len(own) >= 8 && strings.Contains(v, own) {
			continue
		}
		if authorization && holdsAppToken(v) {
			continue
		}
		kept = append(kept, v)
	}
	return kept
}

// holdsAppToken reports whether a header value has an app or OAuth access
// token among its words.
func holdsAppToken(v string) bool {
	for _, f := range strings.FieldsFunc(v, func(c rune) bool { return c == ' ' || c == ',' || c == '\t' }) {
		if store.IsAppToken(f) || strings.HasPrefix(f, oauthAccessPrefix) {
			return true
		}
	}
	return false
}

func (s *Server) proxy(w http.ResponseWriter, r *http.Request) {
	a := appFrom(r)
	if !a.AllowsProxy() {
		writeErr(w, 403, "proxy_not_allowed", "this app is lease only, use POST /api/v1/lease")
		return
	}
	if !proxyMethods[r.Method] {
		writeErr(w, 405, "method_not_allowed", "the proxy forwards GET, HEAD, POST, PUT, PATCH, DELETE and OPTIONS")
		return
	}
	if a.TokenReadOnly && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
		writeErr(w, 403, "read_only_token", "this token is read-only and may only make GET, HEAD or OPTIONS requests")
		return
	}
	slug := chi.URLParam(r, "service")
	hops := requestHops(r)
	if hops > maxPeerHops {
		writeErr(w, 508, "loop_detected", "this request already passed through too many Acnologia servers")
		return
	}
	svcs, group, ok := s.proxyTargets(w, r, slug)
	if !ok {
		return
	}
	for _, sv := range svcs {
		if sv.Provider == providers.PeerSlug && hops+1 > maxPeerHops {
			writeErr(w, 508, "loop_detected", "this request already passed through too many Acnologia servers")
			return
		}
	}
	body, releaseBody, ok := s.readProxyBody(w, r, a.ID)
	if !ok {
		return
	}
	defer releaseBody()
	// The escaped form keeps %2F and friends as the client sent them.
	path := r.URL.EscapedPath()
	if i := strings.Index(path, "/proxy/"+slug); i >= 0 {
		path = strings.TrimPrefix(path[i+len("/proxy/"+slug):], "/")
	} else {
		path = chi.URLParam(r, "*")
	}
	// An Idempotency-Key is answered from its stored response before any
	// limit applies: the request was paid for when it first ran, and a
	// replay records no usage. While the first request with the key is
	// still running, a second one gets 409 instead of a second upstream
	// call (proxy_idem.go).
	idemKey := idempotencyKey(r, a, slug, path)
	var idem *idemClaim
	if idemKey != "" {
		var answered bool
		if idem, answered = s.beginIdempotent(w, r, a, idemKey, bodyFingerprint(body)); answered {
			return
		}
		// Released last, after the answer is stored, and on a panic too: a
		// request that ends without an answer worth keeping frees the key.
		defer idem.release()
	}
	var targets []proxyTarget
	if group != nil {
		targets = singleTargets(s.orderGroup(r.Context(), group.Slug, group.Strategy, svcs, r.Method, path), path)
	} else {
		// One service: with provider rotation on, the services that serve
		// the same endpoint join it, each with the path in its own form.
		targets = s.rotationTargets(r, a, svcs[0], path)
	}
	targets = s.boundTargets(r, a, targets, body)
	for _, t := range targets {
		if _, err := serviceURL(t.sv, t.path, nil); err != nil {
			writeErr(w, 400, "bad_path", err.Error())
			return
		}
	}
	est := 0.0
	for _, t := range targets {
		est = max(est, costPerRequest(t.sv, providers.Get(t.sv.Provider), r.Method, "/"+t.path))
	}
	release, limited := s.appLimited(w, r, a, est)
	if limited {
		return
	}
	// Runs after the usage below is recorded.
	defer release()

	// ran is set once an upstream may have done the work (see
	// proxy_resend.go); from then on the request moves to another service
	// only when it may be repeated.
	resend := resendable(r.Method, r.Header)
	ran := false
	if rep, ok := r.Context().Value(proxyReportKey{}).(*proxyReport); ok {
		defer func() { rep.mayHaveRun = ran }()
	}
	var last *serviceResult
	var failErr error
	for i, t := range targets {
		sv := t.sv
		prov := providers.Get(sv.Provider)
		cacheKey, ttl := "", cacheTTL(sv, prov)
		if ttl > 0 && r.Method == http.MethodGet && !noCache(r) {
			cacheKey = responseCacheKey(sv, a, r, t.path, body)
			if e, ok := s.Cache.Get(cacheKey); ok {
				setHeader(w.Header(), "Service", sv.Slug)
				writeCached(w, e, "hit", hidesKey(a))
				s.Store.AddEvent(r.Context(), store.NewEvent{Kind: "cache_hit", ServiceID: sv.ID, AppID: a.ID, StatusCode: e.Status, Detail: r.Method + " /" + t.path})
				_ = s.Store.RecordAppUsage(r.Context(), a.ID, 0, true)
				return
			}
		}
		bcfg := breakerSettings(prov)
		if ok, ra := s.Breakers.Allow(sv.ID, a.ID, bcfg); !ok {
			failErr = &serviceDownError{Service: sv.Name, RetryAfter: ra}
			continue
		}
		res := s.proxyService(w, r, a, sv, prov, t.path, body, bcfg, capture{cacheKey: cacheKey, ttl: ttl, idemKey: idemKey, idem: idem}, resend)
		ran = ran || res.mayHaveRun
		if res.served {
			_ = s.Store.RecordAppUsage(r.Context(), a.ID, res.cost, false)
			return
		}
		// Another service re-sends the request: always fine while every
		// attempt was refused before any work, otherwise only for a request
		// that may be repeated.
		safe := resend || !ran
		if res.resp == nil {
			failErr = res.err
			if res.mayHaveRun && !resend {
				// This service may have done the work and lost the answer: an
				// earlier service's refusal no longer tells the caller the
				// truth, so the failure (a 502) goes back instead.
				last = nil
			}
			if safe {
				continue
			}
			break
		}
		last = res
		// In a group or a rotation, a failure that another account, region
		// or provider could avoid moves on to the next service. A request the provider rejected as
		// malformed would fail everywhere, so it is relayed as is.
		if i < len(targets)-1 && safe && (res.outcome.Rotates() || res.outcome.ProviderFault()) {
			continue
		}
		break
	}
	if last != nil {
		_ = s.Store.RecordAppUsage(r.Context(), a.ID, 0, false)
		setHeader(w.Header(), "Service", last.service)
		idem.settle(last.resp.StatusCode, last.resp.Header, last.kept, last.keyID)
		relay(w, last.resp, view(a, last.keyID, last.attempts), last.body)
		return
	}
	var down *serviceDownError
	switch {
	case errors.As(failErr, &down):
		retry := max(int(math.Ceil(down.RetryAfter.Seconds())), 1)
		w.Header().Set("Retry-After", itoa(retry))
		writeJSON(w, 503, map[string]any{"error": apiError{Code: "service_unavailable",
			Message: down.Service + " keeps failing, so Acnologia paused traffic to it"}, "retry_after_sec": retry})
	case errors.Is(failErr, errUpstreamBlocked):
		writeErr(w, 502, "upstream_blocked", "could not reach "+targets[len(targets)-1].sv.Name+": "+catalog.ErrMetadataAddr)
	case errors.Is(failErr, errUpstreamUnreachable):
		writeErr(w, 502, "upstream_unreachable", "could not reach "+targets[len(targets)-1].sv.Name)
	case failErr != nil:
		if !writeKeyUnavailable(w, failErr) && !writeNoKey(w, failErr) {
			writeStoreErr(w, failErr)
		}
	default:
		writeErr(w, 503, "no_key_available", "no service could take this request")
	}
}

// serviceResult is how one service handled a proxied request.
type serviceResult struct {
	served  bool // the response was already written to the client
	cost    float64
	service string
	resp    *http.Response // final upstream answer to relay, body already read
	body    []byte
	// kept is body with every form of the key replaced, whoever asked: what
	// an Idempotency-Key replay may later hand to the app.
	kept     []byte
	keyID    int64
	attempts int
	outcome  providers.Outcome
	err      error // why no upstream answer exists: no key, or unreachable
	// mayHaveRun is set once an upstream may have done the work: it
	// answered with anything but a refusal, or a request was lost after it
	// reached the wire.
	mayHaveRun bool
}

// capture says where a successful response should be stored: the response
// cache, and the request's Idempotency-Key record.
type capture struct {
	cacheKey string
	ttl      time.Duration
	idemKey  string
	idem     *idemClaim
}

var errUpstreamUnreachable = errors.New("upstream unreachable")

// maxErrorBody is the most of an upstream error answer that is read,
// classified and relayed.
const maxErrorBody = 2 << 20

// errUpstreamBlocked is a connection the dialer refused: the base URL
// resolves to a link local or cloud metadata address.
var errUpstreamBlocked = fmt.Errorf("%w: %s", errUpstreamUnreachable, catalog.ErrMetadataAddr)

// proxyService tries the request on one service, rotating keys on failures
// that are a key's fault: refusals, which never did any work, and a key's
// own egress proxy failing, under the resend rule (proxy_resend.go). A 5xx
// is the provider's and is never retried on another key here.
func (s *Server) proxyService(w http.ResponseWriter, r *http.Request, a *store.App, sv *store.Service, prov *providers.Spec,
	path string, body []byte, bcfg breaker.Settings, cap capture, resend bool) *serviceResult {
	out := &serviceResult{service: sv.Slug}
	verdict := false // whether the breaker heard about this service
	defer func() {
		if !verdict {
			s.Breakers.Abort(sv.ID, a.ID)
		}
	}()
	cost := costPerRequest(sv, prov, r.Method, "/"+path)
	// An Idempotency-Key pins the key, so a retry reaches the same vendor
	// account and the provider's own idempotency sees the same caller. A
	// resource created on one key, or the caller's affinity value, binds
	// the request to that key alone (proxy_affinity.go).
	aff := s.keyAffinityFor(r.Context(), r, a, sv, prov, path, body)
	pr := pool.Request{Method: r.Method, Path: "/" + path, Pin: cap.idemKey, Key: aff.key}
	if pr.Pin == "" && aff.header != "" {
		// The first requests with a new value agree on a key.
		pr.Pin = aff.header
	}
	tried := map[int64]bool{}
	queue := time.Duration(sv.QueueTimeoutSec) * time.Second
	for attempt := 1; attempt <= sv.MaxAttempts; attempt++ {
		waitStart := time.Now()
		// Upstreams can echo the key (account endpoints, redirects that keep
		// the query), so proxying can disclose it just like a lease. Hidden
		// keys therefore need the same superadmin grant as leasing them.
		// A service shared by another server holds its share token as a
		// hidden key, which any app may proxy through (never lease), and so
		// does a service holding keys another server handed over.
		allowHidden := a.LeaseHidden || sv.Provider == providers.PeerSlug || isHandoverService(sv)
		picked, err := s.Pool.PickFor(r.Context(), sv, a.ID, allowHidden, tried, queue, false, pr)
		waited := time.Since(waitStart)
		if err != nil && r.Context().Err() != nil {
			out.served = true // client went away while queued; nothing to write
			return out
		}
		if err != nil {
			if out.resp != nil || out.err != nil {
				return out // out of keys, relay the last upstream answer or failure
			}
			s.Store.AddEvent(r.Context(), store.NewEvent{Kind: "error", ServiceID: sv.ID, AppID: a.ID, StatusCode: 503, Detail: "proxy: " + err.Error()})
			var nk *pool.NoKeyError
			if errors.As(err, &nk) && !nk.Busy {
				s.Pool.EmitPoolEmpty(sv, err)
			}
			out.err = err
			return out
		}
		k := picked.Key
		tried[k.ID] = true
		// A proxy set on the key itself is the key's: when it fails, the key
		// steps aside and the next key tries, and the service is not blamed.
		ownEgress := k.EgressID != nil && s.Pool.Egress != nil
		client, err := s.upstreamClient(r.Context(), sv, k)
		if err != nil {
			picked.Release()
			s.Store.AddEvent(r.Context(), store.NewEvent{Kind: "error", ServiceID: sv.ID, KeyID: k.ID, AppID: a.ID, Detail: "egress: " + err.Error()})
			if out.resp == nil {
				out.err = errUpstreamUnreachable
			}
			if ownEgress {
				_ = s.Pool.EgressFailed(context.WithoutCancel(r.Context()), k, err.Error())
				continue // nothing was sent
			}
			return out
		}
		ctx, cancel := context.WithCancel(r.Context())
		trace := &sentTrace{}
		req, err := buildUpstream(trace.with(ctx), r, sv, path, body, picked.Secret)
		if err != nil {
			cancel()
			picked.Release()
			writeErr(w, 400, "bad_request", err.Error())
			out.served = true
			return out
		}
		if sv.Provider == providers.PeerSlug {
			req.Header.Set(hopHeader, itoa(requestHops(r)+1))
		}
		start := time.Now()
		resp, err := client.Do(req)
		if err == nil && resp.StatusCode == http.StatusUnauthorized && sv.AuthType == providers.AuthOAuth2 {
			// An OAuth access token may be revoked early: refresh once and retry
			// (oauth_tokens.go). The 401 was a refusal; from here the retry's
			// own trace says whether the request may have run.
			trace = &sentTrace{}
			resp, err = s.oauthRetryUnauthorized(trace.with(ctx), r, sv, picked, path, body, client, resp)
		}
		latency := time.Since(start).Milliseconds()
		if err != nil {
			cancel()
			picked.Release()
			msg := keyscrub.Text(transportErrText(err), picked.Secret)
			s.Store.AddEvent(r.Context(), store.NewEvent{Kind: "error", ServiceID: sv.ID, KeyID: k.ID, AppID: a.ID, LatencyMS: latency, Detail: "upstream: " + r.Method + " /" + path + ": " + msg})
			blocked := strings.Contains(msg, catalog.ErrMetadataAddr)
			// Once the headers were written the upstream may have acted on
			// the request; before that it saw nothing.
			sent := trace.sent()
			if sent {
				out.mayHaveRun = true
			}
			// An earlier refusal is relayed only while it is still true that
			// nothing ran. Once this attempt may have done the work, a request
			// that may not be repeated gets a 502: a 429 would tell the caller
			// it is safe to send it again.
			if out.resp == nil || (sent && !resend) {
				out.resp, out.body = nil, nil
				out.err = errUpstreamUnreachable
				if blocked {
					out.err = errUpstreamBlocked
				}
			}
			gone := r.Context().Err() != nil
			if ownEgress && !gone && !blocked {
				_ = s.Pool.EgressFailed(context.WithoutCancel(r.Context()), k, msg)
				if !sent || resend {
					continue
				}
				return out
			}
			if !gone && !blocked {
				s.Breakers.Failure(sv.ID, a.ID, bcfg, "could not connect: "+msg)
				verdict = true
			}
			return out // an earlier refusal, when it still holds, or the failure
		}
		// Headers lose the key and any Acnologia header a non-Acnologia
		// upstream made up, before anything reads or stores them.
		sanitizeUpstreamHeaders(resp.Header, picked.Secret, sv.Provider == providers.PeerSlug)
		detail := r.Method + " /" + path
		if waited >= 100*time.Millisecond {
			detail += " (queued " + waited.Round(10*time.Millisecond).String() + " for a free key)"
		}
		ev := store.NewEvent{Kind: "proxy", ServiceID: sv.ID, KeyID: k.ID, AppID: a.ID, StatusCode: resp.StatusCode, LatencyMS: latency, Detail: detail}
		if resp.StatusCode >= 400 {
			s.Store.AddEvent(r.Context(), ev)
		}

		if resp.StatusCode < 400 {
			ev.Cost = cost
			out.mayHaveRun = true
			s.Breakers.Success(sv.ID)
			verdict = true
			// The quota the answer reports lands on the key even if the client
			// hangs up now, as a refusal's verdict does below. The event goes
			// in the same commit as the key's OK mark.
			_ = s.Pool.ApplyProxiedEvent(context.WithoutCancel(r.Context()), sv, k, a.ID, a.ShareID != nil, providers.Result{Outcome: providers.OK, Quota: prov.ReadQuota(resp.Header)}, &ev)
			setHeader(w.Header(), "Service", sv.Slug)
			// The slot stays held until the (possibly streamed) body is fully
			// sent, or the upstream goes quiet for proxyIdleTimeout.
			var meter *tokenmeter.Meter
			if tokenmeter.Meterable(sv.Category, resp) {
				meter = tokenmeter.New(resp.Body)
				resp.Body = meter
			}
			grab := grabFor(&aff, resp)
			func() {
				defer picked.Release()
				defer cancel()
				s.deliver(w, resp, k, view(a, k.ID, attempt), cancel, picked.Secret, !mayReadKey(a, sv), cap)
			}()
			s.recordResources(r.Context(), sv, &aff, grab, k.ID)
			s.affinityAnswered(r.Context(), sv, &aff, k.ID)
			if meter != nil {
				// Settle: the request's price was the estimate; the tokens the
				// answer used are added once they are known, so a USD budget
				// sees what a token priced call really cost.
				in, outTok := meter.Counts()
				_ = s.Store.RecordTokens(context.WithoutCancel(r.Context()), a.ID, sv.ID, in, outTok)
				cost += tokenCost(prov, r.Method, "/"+path, body, meter, in, outTok)
			}
			out.served, out.cost = true, cost
			return out
		}
		// The error body is read under the idle timer a streamed answer has,
		// so a provider that goes quiet mid-body cannot hold the key's slot.
		idle := time.AfterFunc(proxyIdleTimeout, cancel)
		raw, rb := readErrorBody(idleReader{resp.Body, idle}, keyscrub.Forms(picked.Secret), maxErrorBody)
		idle.Stop()
		resp.Body.Close()
		cancel()
		picked.Release()
		// Classify sees the scrubbed body, so the message it cuts from it
		// cannot end in part of the key.
		res := prov.Classify(resp.StatusCode, resp.Header, rb)
		// rb is the scrubbed body: kept for idempotent replays whoever asked,
		// and relayed as is unless the caller may read the key.
		kept := rb
		if mayReadKey(a, sv) {
			rb = raw
		}
		if sv.Provider == providers.PeerSlug && sv.PeerLinkID != nil && resp.StatusCode == 403 {
			// The owner says the share is revoked, paused or expired: mark
			// the link and disable its services now, not at the next sync.
			// The owner's own refusal carries the matching error code too,
			// which an upstream answer relayed through the owner cannot.
			if st := resp.Header.Get("X-Acnologia-Share"); (st == "revoked" || st == "paused" || st == "expired") && errorCodeOf(rb) == "share_"+st {
				s.peers.MarkRemoteState(context.WithoutCancel(r.Context()), *sv.PeerLinkID, st)
			}
		}
		res.Message = keyscrub.Text(res.Message, picked.Secret)
		if !res.Outcome.Rotates() {
			out.mayHaveRun = true // anything but a refusal may have done the work
		}
		if res.Outcome.ProviderFault() {
			s.Breakers.Failure(sv.ID, a.ID, bcfg, fmt.Sprintf("%d: %s", resp.StatusCode, res.Message))
		} else {
			s.Breakers.Success(sv.ID)
		}
		verdict = true
		// The upstream has answered, so its verdict must land on the key even
		// if the client hangs up now: a lost 429 leaves the key in rotation.
		wctx := context.WithoutCancel(r.Context())
		_ = s.Pool.ApplyProxied(wctx, sv, k, a.ID, a.ShareID != nil, res)
		if res.Outcome != providers.OK {
			s.Store.AddEvent(wctx, store.NewEvent{Kind: string(res.Outcome), ServiceID: sv.ID, KeyID: k.ID, AppID: a.ID, StatusCode: resp.StatusCode, Detail: res.Message})
		}
		// rb was scrubbed above, unless the caller may read the key; kept
		// always was.
		out.resp, out.body, out.kept, out.keyID, out.attempts, out.outcome, out.err = resp, rb, kept, k.ID, len(tried), res.Outcome, nil
		if !res.Outcome.Rotates() {
			s.affinityAnswered(r.Context(), sv, &aff, k.ID)
			return out
		}
	}
	return out
}

// readErrorBody reads up to limit bytes of an error answer, as sent (raw)
// and with every form of the key replaced (scrubbed). It reads a key's
// length past the limit, so a key the limit would split is still replaced
// whole, and a read cut short (the upstream went quiet) loses any tail that
// could be the start of the key.
func readErrorBody(r io.Reader, forms [][]byte, limit int) (raw, scrubbed []byte) {
	raw, err := io.ReadAll(io.LimitReader(r, int64(limit+keyscrub.Longest(forms))))
	scrubbed = keyscrub.Clip(raw, forms, limit, err != nil || len(raw) > limit)
	return raw[:min(len(raw), limit)], scrubbed
}

// deliver sends a successful upstream response to the client. When the
// response may be cached it is buffered (up to maxCachedBody) and stored;
// an answer to a request with an Idempotency-Key is buffered up to
// idemMaxBody and stored for replay. Larger bodies stream through
// untouched. An event stream is never buffered: it is relayed as it arrives
// and not stored. An idempotent answer that is not stored is recorded as
// unreplayable, so a retry is refused rather than run twice. While
// buffering, an upstream that goes quiet for proxyIdleTimeout is cut off as
// it is when streaming.
//
// When scrubBody is set (the caller may not read the key), every form of the
// secret in the body is replaced, streamed or buffered.
func (s *Server) deliver(w http.ResponseWriter, resp *http.Response, k *store.Key, v relayView, cancel context.CancelFunc, secret string, scrubBody bool, cap capture) {
	if scrubBody {
		defer resp.Body.Close()
		resp.Body = readCloser{keyscrub.NewReader(resp.Body, secret), resp.Body}
	}
	useCache := cap.cacheKey != "" && s.Cache.Enabled()
	if (!useCache && cap.idem == nil) || isEventStream(resp) {
		if cap.idem != nil {
			cap.idem.unreplayable(resp.StatusCode, k.ID)
		}
		relayStream(w, resp, v, cancel, !scrubBody)
		return
	}
	limit := maxCachedBody
	if cap.idem != nil {
		limit = idemMaxBody
	}
	idle := time.AfterFunc(proxyIdleTimeout, cancel)
	buf, err := io.ReadAll(io.LimitReader(idleReader{resp.Body, idle}, int64(limit)+1))
	if stopped := idle.Stop(); err != nil && !stopped {
		// The upstream went quiet and the read was cut off. Nothing has
		// been written yet, so the caller gets a clear error, not half a body.
		resp.Body.Close()
		writeErr(w, 504, "upstream_idle", "the provider stopped sending its answer")
		return
	}
	if err != nil || len(buf) > limit {
		if cap.idem != nil {
			cap.idem.unreplayable(resp.StatusCode, k.ID)
		}
		resp.Body = readCloser{io.MultiReader(bytes.NewReader(buf), resp.Body), resp.Body}
		if useCache {
			setHeader(w.Header(), "Cache", "bypass")
		}
		relayStream(w, resp, v, cancel, !scrubBody)
		return
	}
	resp.Body.Close()
	// A scrubbed body may have had the key in it, which rules out sharing it.
	if useCache && len(buf) <= maxCachedBody && (!scrubBody || !bytes.Contains(buf, []byte(keyscrub.Mark))) && cacheable(resp, buf, k, secret) {
		s.Cache.Set(cap.cacheKey, &respcache.Entry{Status: resp.StatusCode, Header: resp.Header.Clone(), Body: buf, KeyID: k.ID}, cap.ttl)
		setHeader(w.Header(), "Cache", "miss")
	} else if useCache {
		setHeader(w.Header(), "Cache", "bypass")
	}
	if cap.idem != nil {
		// The app's mode may change before a replay, so the stored answer
		// never holds the key, even for an app that may read it now.
		kept := buf
		if !scrubBody {
			kept = keyscrub.Bytes(buf, keyscrub.Forms(secret))
		}
		cap.idem.settle(resp.StatusCode, resp.Header, kept, k.ID)
	}
	relay(w, resp, v, buf)
}

// droppedResponseHeaders never pass from an upstream to the client. Besides
// hop-by-hop headers this covers anything that would let an upstream act on
// the dashboard origin: cookies, CORS grants and Acnologia's own security headers.
var droppedResponseHeaders = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Transfer-Encoding": true, "Upgrade": true, "Content-Length": true,
	"Set-Cookie": true, "Set-Cookie2": true, "Proxy-Authenticate": true, "Trailer": true,
	"Content-Security-Policy": true, "Content-Security-Policy-Report-Only": true,
	"X-Content-Type-Options": true, "X-Frame-Options": true, "Referrer-Policy": true,
	"Access-Control-Allow-Origin": true, "Access-Control-Allow-Credentials": true,
	"Access-Control-Allow-Headers": true, "Access-Control-Allow-Methods": true,
	"Access-Control-Expose-Headers": true, "Access-Control-Max-Age": true,
	"Strict-Transport-Security": true, "Clear-Site-Data": true, "Refresh": true, "Link": true,
}

// proxyCSP sandboxes proxied responses: they are served from the dashboard
// origin, so an upstream returning HTML must not run script there.
const proxyCSP = "sandbox; default-src 'none'; frame-ancestors 'none'"

// relayView is what one caller learns about how its request was served.
type relayView struct {
	keyID    int64
	attempts int
	// hideKey leaves out which key served and how many were tried: a share
	// or person principal must not learn the owner's key ids or their count.
	hideKey bool
}

func view(a *store.App, keyID int64, attempts int) relayView {
	return relayView{keyID: keyID, attempts: attempts, hideKey: hidesKey(a)}
}

// hidesKey reports whether the app backs a share (with a server or a person).
func hidesKey(a *store.App) bool { return a.ShareID != nil }

// mayReadKey reports whether the caller could hold the key anyway by leasing
// it, so an echo of the key in a response body tells it nothing new. Share
// and proxy only apps cannot, a read-only token is refused every lease even
// on an app that may lease, and no app may lease another server's token or
// a handed over key.
func mayReadKey(a *store.App, sv *store.Service) bool {
	return a.ShareID == nil && !a.TokenReadOnly && a.AllowsLease() && sv.Provider != providers.PeerSlug && !isHandoverService(sv)
}

// keyHeaders name the key that served a request.
var keyHeaders = []string{"Key-Id", "Attempts"}

func copyResponseHeaders(w http.ResponseWriter, resp *http.Response, v relayView) {
	for k, vs := range resp.Header {
		ck := http.CanonicalHeaderKey(k)
		if droppedResponseHeaders[ck] {
			continue
		}
		// Another Acnologia upstream (a shared service) sends its own
		// X-Acnologia-* headers; this server's own ones win.
		if (strings.HasPrefix(ck, headerPrefix) || strings.HasPrefix(ck, legacyHeaderPrefix)) && w.Header().Get(ck) != "" {
			continue
		}
		w.Header()[k] = vs
	}
	h := w.Header()
	h.Set("Content-Security-Policy", proxyCSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	if v.hideKey {
		for _, n := range keyHeaders {
			h.Del(headerPrefix + n)
			h.Del(legacyHeaderPrefix + n)
		}
		return
	}
	setHeader(h, "Key-Id", itoa(int(v.keyID)))
	setHeader(h, "Attempts", itoa(v.attempts))
}

// relay writes a buffered upstream response to the client.
func relay(w http.ResponseWriter, resp *http.Response, v relayView, body []byte) {
	copyResponseHeaders(w, resp, v)
	w.WriteHeader(resp.StatusCode)
	cw := newClientWriter(w)
	defer cw.done()
	_, _ = cw.Write(body)
}

// clientWriter gives each piece of a relayed answer proxyIdleTimeout to
// reach the client. The key's concurrency slot is held until the relay
// returns, so without a write deadline a client that stops reading but
// keeps its socket open would hold the slot for as long as it likes.
type clientWriter struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func newClientWriter(w http.ResponseWriter) clientWriter {
	return clientWriter{w: w, rc: http.NewResponseController(w)}
}

// Write sends p in relayBufSize pieces with a fresh deadline each, so a
// slow client that keeps reading is never cut off, only a stalled one.
func (cw clientWriter) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		c := min(len(p), relayBufSize)
		// Not every writer supports deadlines; those just write as before.
		_ = cw.rc.SetWriteDeadline(time.Now().Add(proxyIdleTimeout))
		m, err := cw.w.Write(p[:c])
		n += m
		if err != nil {
			return n, err
		}
		p = p[c:]
	}
	return n, nil
}

// flush sends what is buffered, under the deadline of the last Write.
func (cw clientWriter) flush() { _ = cw.rc.Flush() }

// done lifts the deadline, so it does not carry over to the next request
// on a kept-alive connection.
func (cw clientWriter) done() { _ = cw.rc.SetWriteDeadline(time.Time{}) }

// relayBufSize is the copy buffer of a streamed relay.
const relayBufSize = 32 << 10

// relayBufs holds copy buffers for relays that pass the upstream body
// through unchanged, so a proxied request does not allocate one each time.
var relayBufs = sync.Pool{New: func() any { b := make([]byte, relayBufSize); return &b }}

// relayStream streams the upstream body to the client. If no bytes arrive for
// proxyIdleTimeout it calls cancel, which aborts the upstream read. A client
// that takes longer than that to accept a piece is cut off (clientWriter).
//
// pooled takes the copy buffer from relayBufs. Only the unscrubbed relay
// sets it; the buffer goes back, cleared, after the last Write has returned.
func relayStream(w http.ResponseWriter, resp *http.Response, v relayView, cancel context.CancelFunc, pooled bool) {
	defer resp.Body.Close()
	copyResponseHeaders(w, resp, v)
	w.WriteHeader(resp.StatusCode)
	cw := newClientWriter(w)
	defer cw.done()
	idle := time.AfterFunc(proxyIdleTimeout, cancel)
	defer idle.Stop()
	var buf []byte
	used := 0 // high water mark of buf, cleared before it is pooled again
	if pooled {
		bp := relayBufs.Get().(*[]byte)
		buf = *bp
		defer func() {
			clear(buf[:used])
			relayBufs.Put(bp)
		}()
	} else {
		buf = make([]byte, relayBufSize)
	}
	for {
		n, err := resp.Body.Read(buf)
		used = max(used, n)
		if n > 0 {
			idle.Reset(proxyIdleTimeout)
			if _, werr := cw.Write(buf[:n]); werr != nil {
				return
			}
			cw.flush()
		}
		if err != nil {
			return
		}
	}
}

// transportErrText is a failed upstream round trip's error without the
// request URL the client wraps it in: the URL carries the query string
// (the caller's parameters and a query key), which no event may hold.
func transportErrText(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return ue.Err.Error()
	}
	return err.Error()
}

// sanitizeUpstreamHeaders removes the secret from upstream response headers
// (a redirect that keeps the query string would otherwise hand a query-auth
// key to the app in Location), and drops a header whose name holds it. Unless the upstream is another Acnologia (the
// owner of a shared service), it also drops X-Acnologia-* and X-Cogito-*
// headers: a provider has no business stating share status or key ids, and
// a made up X-Acnologia-Share would make a receiving server drop its link.
func sanitizeUpstreamHeaders(h http.Header, secret string, fromPeer bool) {
	var forms [][]byte
	if secret != "" {
		forms = keyscrub.Forms(secret)
	}
	for k, vs := range h {
		ck := http.CanonicalHeaderKey(k)
		if !fromPeer && (strings.HasPrefix(ck, headerPrefix) || strings.HasPrefix(ck, legacyHeaderPrefix)) {
			delete(h, k)
			continue
		}
		if secret == "" {
			continue
		}
		if nameHoldsKey(ck, forms) {
			delete(h, k)
			continue
		}
		for i, v := range vs {
			vs[i] = keyscrub.Text(v, secret)
		}
		h[k] = vs
	}
}

// nameHoldsKey reports whether a header name holds a form of the key, in
// any case: names arrive canonicalized. Forms shorter than 8 bytes are
// left out, as they would match ordinary names ("a" is in X-Ratelimit-Limit).
func nameHoldsKey(name string, forms [][]byte) bool {
	lower := strings.ToLower(name)
	for _, f := range forms {
		if len(f) >= 8 && strings.Contains(lower, strings.ToLower(string(f))) {
			return true
		}
	}
	return false
}

// errorCodeOf returns error.code from an Acnologia error body, or "".
func errorCodeOf(body []byte) string {
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ""
	}
	return e.Error.Code
}

// hopHeader counts the Acnologia servers a proxied request passed through.
const hopHeader = "X-Acnologia-Hop"

// maxPeerHops is how many servers a request may pass through; a share
// cannot be shared onward, so more means a loop.
const maxPeerHops = 3

func requestHops(r *http.Request) int {
	n := 0
	for _, c := range strings.TrimSpace(r.Header.Get(hopHeader)) {
		if c < '0' || c > '9' {
			return maxPeerHops + 1
		}
		n = n*10 + int(c-'0')
		if n > 1000 {
			return n
		}
	}
	return n
}
