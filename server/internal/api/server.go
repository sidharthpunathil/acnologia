// Package api exposes the dashboard API, the consumer API, the proxy and MCP.
package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/sidharthpunathil/acnologia/server/internal/agent"
	"github.com/sidharthpunathil/acnologia/server/internal/apierr"
	"github.com/sidharthpunathil/acnologia/server/internal/breaker"
	"github.com/sidharthpunathil/acnologia/server/internal/catalog"
	"github.com/sidharthpunathil/acnologia/server/internal/clientip"
	"github.com/sidharthpunathil/acnologia/server/internal/config"
	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/egress"
	"github.com/sidharthpunathil/acnologia/server/internal/llmstxt"
	"github.com/sidharthpunathil/acnologia/server/internal/notify"
	"github.com/sidharthpunathil/acnologia/server/internal/peer"
	"github.com/sidharthpunathil/acnologia/server/internal/pool"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/redact"
	"github.com/sidharthpunathil/acnologia/server/internal/refresh"
	"github.com/sidharthpunathil/acnologia/server/internal/respcache"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

type Server struct {
	Cfg      config.Config
	Store    *store.Store
	Pool     *pool.Pool
	Catalog  *catalog.Catalog
	Agent    *agent.Agent
	UpClient *http.Client
	// PublicUpClient is UpClient restricted to public addresses, for services
	// of a share whose link is not on a private network.
	PublicUpClient *http.Client
	// Breakers pause traffic to services whose provider keeps failing.
	Breakers *breaker.Set
	// breakerQ records breaker changes off the request path, in order.
	breakerQ changeQueue
	// Cache holds cached GET responses and idempotent replays.
	Cache   *respcache.Cache
	WebFS   fs.FS
	LLMsTxt []byte
	limiter *loginLimiter
	// admitted counts each app's admitted requests not yet in its usage
	// (proxy_extras.go), keyed by app id.
	admitted sync.Map
	// The Assistant's state in memory, keyed by thread id (assistant.go):
	// the running turns, the one time app tokens waiting for their owner,
	// and the locks that serialize a thread's requests.
	chatTurns  sync.Map // thread id -> *turnState
	chatTokens sync.Map // thread id -> *tokenBox
	chatLocks  sync.Map // thread id -> *sync.Mutex
	// bodies counts the proxied request bodies held in memory (proxy_body.go).
	bodies bodyBudget
	// devices holds pending CLI sign ins (clidevice.go).
	devices *deviceStore
	// gate is the site-wide access password lock (gate.go); off when
	// ACNOLOGIA_ACCESS_PASSWORD is unset.
	gate *accessGate
	// ghStars caches the landing page's GitHub star count.
	ghStars githubStarsCache
	// userMu serializes check-then-write user changes (first setup, keeping
	// one superadmin) so concurrent requests cannot both pass the check.
	userMu sync.Mutex
	// openAPIOnce encodes GET /api/openapi.json once (openapi.go): the
	// routes and their docs never change while the server runs.
	openAPIOnce sync.Once
	openAPIDoc  []byte
	// routerOnce builds the router used by the assistant's in-process calls.
	routerOnce sync.Once
	routerH    http.Handler
	// The forward proxy (forward.go, forward_ca.go).
	caMu         sync.Mutex
	fwdCA        *forwardCA
	fwdMu        sync.Mutex
	fwdSvcs      []*store.Service
	fwdAt        time.Time
	fwdInnerOnce sync.Once
	fwdInnerLn   *chanListener
	// catMu and catCh wake the open MCP notification streams (mcp_notify.go).
	catMu sync.Mutex
	catCh chan struct{}
	// catGen counts catalog changes; toolCat is the built MCP tool catalog
	// (mcp_cache.go).
	catGen      atomic.Int64
	toolCatMu   sync.Mutex
	toolCat     *toolCatalog
	toolBuildMu sync.Mutex
	// chatModel replaces the Claude call in tests.
	chatModel func(ctx context.Context, system string, msgs []anthropic.BetaMessageParam, tools []anthropic.BetaToolUnionParam) (*anthropic.BetaMessage, error)
	// chatSummary replaces the compaction summary call in tests.
	chatSummary func(ctx context.Context, system, transcript string) (*anthropic.BetaMessage, error)
	// chatWaitFor overrides how long a chat request waits for its turn (tests).
	chatWaitFor time.Duration
	// buildPoll overrides how often wait_for_build polls a run (tests).
	buildPoll time.Duration
	// peers is the receiver side of sharing between servers (peer.Syncer).
	peers *peer.Syncer
	// peerLimit bounds invite preview and redeem calls (peer_public.go).
	peerLimit *secretLimit
	// revokeLimit bounds revoke pushes from other servers (handover.go).
	revokeLimit *secretLimit
	// claimLimit bounds claim link preview and redeem calls (people.go).
	claimLimit *secretLimit
	// Refresh keeps providers' offers current (refresh.go).
	Refresh *refresh.Refresher
	// ctlAppMu makes the control MCP create its app once (mcp_control.go).
	ctlAppMu sync.Mutex
	// keyCounts caches free keys per service for routing (routing.go).
	keyCounts keyCounts
	// rotating caches the services with provider rotation on.
	rotating rotating
	// mcpSessions caches upstream Streamable HTTP MCP sessions per service+key.
	mcpSessions mcpSessionCache
	// static serves WebFS (serveWeb); Router builds it.
	static atomic.Pointer[staticSite]
	// oauth is the MCP authorization server's state (oauth.go).
	oauth oauthState
}

func New(cfg config.Config, st *store.Store, p *pool.Pool, cat *catalog.Catalog, ag *agent.Agent, web fs.FS, llms []byte) *Server {
	s := &Server{
		Cfg: cfg, Store: st, Pool: p, Catalog: cat, Agent: ag, WebFS: web, LLMsTxt: llms,
		UpClient:       newUpstreamClient(),
		PublicUpClient: newPublicUpstreamClient(),
		Breakers:       breaker.New(),
		Cache:          respcache.New(cfg.CacheBytes),
		limiter:        newLoginLimiter(),
		devices:        newDeviceStore(),
	}
	s.peerLimit = newSecretLimit()
	s.revokeLimit = newSecretLimit()
	s.claimLimit = newSecretLimit()
	s.peers = &peer.Syncer{Store: st, Box: p.Box, Catalog: cat, FetchSiteLogo: peer.SiteLogo}
	s.peers.OnHandover = s.onHandover
	s.Refresh = &refresh.Refresher{Store: st, Catalog: cat, AI: serverAI{s}}
	s.Breakers.OnChange = func(id int64, down bool, reason string) {
		s.breakerQ.push(func() { s.onBreakerChange(id, down, reason) })
	}
	// main wires these up with their workers; tests and embedders get working defaults.
	if p.Egress == nil {
		p.Egress = egress.New(st, p.Box, egress.NewTransport(nil))
	}
	if p.Notify == nil {
		p.Notify = notify.New(st, p.Box, catalog.SafeClient(15*time.Second))
	}
	s.Refresh.Notify = p.Notify
	if st.Redactor() == nil {
		st.SetRedactor(NewRedactor(st, p.Box))
	}
	s.setAccessPassword(cfg.AccessPassword)
	return s
}

// NewRedactor returns a Redactor that knows every secret the store holds:
// pool keys, webhook URLs and secrets, egress proxy URLs. It decrypts them
// once and again only after the store reports a change.
func NewRedactor(st *store.Store, box *crypto.Box) *redact.Redactor {
	return redact.New(func(ctx context.Context) ([]string, error) {
		blobs, err := st.SecretBlobs(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]string, 0, len(blobs))
		for _, b := range blobs {
			if sec, err := box.Decrypt(b); err == nil {
				// A multi part key also travels as its parts and as a
				// Basic auth value.
				out = append(out, providers.SecretVariants(sec)...)
			}
		}
		return out, nil
	})
}

// proxyClientIP sets RemoteAddr to the client IP the trusted proxy headers
// name (clientAddr).
func (s *Server) proxyClientIP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = s.clientAddr(r)
		next.ServeHTTP(w, r)
	})
}

// clientAddr is the client address the router gives r: with
// ACNOLOGIA_TRUST_PROXY_HEADERS, the one the operator's proxies wrote
// (clientip), except on a request marked untrustedIP, whose headers no such
// proxy wrote.
func (s *Server) clientAddr(r *http.Request) string {
	if s.Cfg.TrustProxyHeaders && !untrustedIP(r.Context()) {
		if ip := clientip.Forwarded(r.Header, s.Cfg.TrustedProxyHops, s.Cfg.ClientIPHeader); ip != "" {
			return ip
		}
	}
	return r.RemoteAddr
}

func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	s.static.Store(newStaticSite(s.WebFS))
	// Client IP headers are attacker controlled unless a proxy sets them, and
	// the login limiter keys on the client IP. clientAddr reads only what the
	// operator's own proxies wrote.
	if s.Cfg.TrustProxyHeaders {
		r.Use(s.proxyClientIP)
	}
	// privateSite runs before the gate so a locked answer is no-index too.
	r.Use(middleware.Recoverer, requestLog, bodyDeadline, s.privateSite, s.gateRequests)

	r.Get("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("User-agent: *\nDisallow: /\n"))
	})

	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "version": s.Cfg.Version})
	})
	r.Get("/llms.txt", s.serveLLMs)
	// Sharing between servers (peer_public.go): who this server is, and the
	// server to server routes. Open in the access gate; preview and redeem
	// need an invite, manifest and leave a share token.
	r.Get("/.well-known/acnologia", s.wellKnown)
	r.Route("/api/peer/v1", func(r chi.Router) {
		r.Post("/preview", s.peerPreview)
		r.Post("/redeem", s.peerRedeem)
		r.With(s.requireApp).Get("/manifest", s.peerManifest)
		r.With(s.requireApp).Post("/leave", s.peerLeave)
		r.With(s.requireApp).Get("/providers/{slug}/logo", s.peerProviderLogo)
		// Key handover: sealed keys and the receiver's report need the
		// share token; a revoke push is signed by the owner.
		r.With(s.requireApp).Get("/keys", s.peerKeys)
		r.With(s.requireApp).Post("/report", s.peerReport)
		r.Post("/revoke", s.peerRevoke)
	})
	// Sharing with people (people.go): a claim link's page calls these.
	// Open in the access gate; they need the claim code.
	r.Route("/api/claim/v1", func(r chi.Router) {
		r.Post("/preview", s.claimPreview)
		r.Post("/redeem", s.claimRedeem)
	})
	r.Get("/llms-full.txt", s.serveLLMsFull)
	// The landing page's GitHub star count (github_stars.go). Open in the gate.
	r.Get("/api/public/github", s.githubStars)
	s.mountDocs(r)

	// The access gate's own routes: the lock screen must reach them before
	// it holds the cookie (gateRequests lets them through).
	r.Route("/api/gate", func(r chi.Router) {
		r.Use(jsonOnly)
		r.Get("/", s.gateState)
		r.Post("/unlock", s.gateUnlock)
		r.Post("/lock", s.gateLock)
	})

	// CLI sign in (clidevice.go). Create and poll are open in the gate and
	// need no account; looking up, approving and denying a code need a
	// dashboard session, not an API token.
	r.Route("/api/cli/device", func(r chi.Router) {
		r.Use(jsonOnly)
		r.Post("/", s.cliDeviceCreate)
		r.Post("/token", s.cliDeviceToken)
		r.Group(func(r chi.Router) {
			r.Use(s.requireUser, s.sessionOnly)
			r.Get("/lookup", s.cliDeviceLookup)
			r.Post("/approve", s.cliDeviceApprove)
			r.Post("/deny", s.cliDeviceDeny)
		})
	})

	r.Route("/api/auth", func(r chi.Router) {
		r.Use(jsonOnly)
		r.Get("/state", s.authState)
		r.Post("/setup", s.setup)
		r.Post("/login", s.login)
		r.Post("/logout", s.logout)
	})

	r.Route("/api/admin", func(r chi.Router) {
		// Idempotency-Key (admin_idem.go), then the dry run gate, which must
		// come last (dryrun.go).
		r.Use(jsonOnly, s.requireUser, s.catalogNotify, s.adminIdempotency, s.adminDryRun)
		r.Get("/me", s.me)
		r.Get("/version", s.adminVersion) // server_admin.go
		// Account and token management need a real sign-in, not an API token.
		r.With(s.sessionOnly).Patch("/me", s.updateMe)
		r.With(s.sessionOnly).Get("/tokens", s.listTokens)
		r.With(s.sessionOnly).Post("/tokens", s.createToken)
		// A token may revoke itself (acn logout), and nothing else.
		r.With(s.sessionOrSelfToken).Delete("/tokens/{id}", s.deleteToken)
		r.Get("/webhooks", s.listWebhooks)
		r.Get("/egress", s.listEgress)
		r.Get("/groups", s.listGroups)
		r.Get("/capabilities", s.listCapabilities)
		r.Get("/capabilities/{id}", s.getCapability)
		r.Get("/apps/{id}/usage", s.appUsage)
		r.Get("/services/{id}/breaker", s.serviceBreaker)
		r.Get("/cache", s.cacheStats)
		r.Get("/overview", s.overview)
		r.Get("/usage", s.usageReport)
		r.Get("/usage/explain", s.explainSpend)
		r.Get("/providers", s.listProviders)
		r.Get("/services", s.listServices)
		r.Get("/services/{id}", s.getService)
		r.Get("/services/{id}/keys", s.listKeys)
		r.Get("/keys", s.listAllKeys)
		r.Get("/keys/shared", s.sharedKeysReport)
		r.Get("/keys/{id}/insights", s.keyInsights)
		r.Get("/events", s.listEvents)
		r.Get("/events/stream", s.adminEventStream)
		r.Get("/jobs", s.listJobs)
		r.Get("/jobs/{id}", s.getJob)
		r.Get("/apps", s.listApps)
		r.Get("/apps/{id}/mcp", s.getAppMCP)
		r.Get("/apps/{id}/tokens", s.listAppTokens)
		// Per-token defaults, tag budgets, deny rules (app_controls.go).
		r.Get("/apps/{id}/controls", s.appControls)
		r.Get("/apps/{id}/deny-rules", s.listDenyRules)
		r.Get("/apps/{id}/usage/tags", s.appTagUsage)
		r.Get("/providers/{slug}", s.getProvider)
		r.Get("/providers/{slug}/guide", s.providerGuide)
		r.Get("/services/{id}/guide", s.adminServiceGuide)
		r.Get("/services/{id}/mcp", s.getServiceMCP)
		r.Get("/services/{id}/rotation", s.serviceRotation)
		r.Post("/providers/validate", s.validateProvider)
		r.Get("/ai/status", s.aiStatus)
		r.Get("/ai/rules", s.aiGetRules)
		r.Get("/ai/runs", s.aiListRuns)
		r.Get("/ai/runs/{id}", s.aiGetRun)
		// The control MCP's endpoint and tools, for the Connect Claude card.
		r.Get("/mcp/control", s.mcpControlInfo)
		// Assistant chat: every user has their own threads. Tools inside run
		// with the user's own role.
		r.Get("/chat/threads", s.chatList)
		r.Post("/chat/threads", s.chatCreate)
		r.Get("/chat/threads/{id}", s.chatGet)
		r.Get("/chat/threads/{id}/images/{image}", s.chatImageGet)
		r.Get("/chat/threads/{id}/logos/{logo}", s.chatLogoGet)
		r.Delete("/chat/threads/{id}", s.chatDelete)
		r.Post("/chat/threads/{id}/messages", s.chatSend)
		r.Post("/chat/threads/{id}/confirm", s.chatConfirm)
		r.Post("/chat/threads/{id}/answer", s.chatAnswer)
		r.Post("/chat/threads/{id}/compact", s.chatCompactNow)
		r.Post("/chat/threads/{id}/stop", s.chatStop)
		r.Post("/chat/threads/{id}/steer", s.chatSteer)

		r.Group(func(r chi.Router) {
			r.Use(s.requireRole(store.RoleAdmin))
			r.Post("/services", s.createService)
			r.Patch("/services/{id}", s.updateService)
			r.Post("/services/{id}/mcp/sync", s.asyncable("service.mcp_sync", s.syncServiceMCP))
			r.Patch("/services/{id}/mcp/tools", s.setServiceMCPToolAccess)
			r.Post("/services/rotation", s.setServicesRotation)
			r.Delete("/services/{id}", s.deleteService)
			r.Post("/services/{id}/keys", s.createKeys)
			r.Patch("/keys/{id}", s.updateKey)
			r.Delete("/keys/{id}", s.deleteKey)
			r.Post("/keys/{id}/check", s.checkKey)
			r.Post("/keys/{id}/reset", s.resetKey)
			r.Post("/keys/check-all", s.checkAllKeys)
			r.Post("/services/{id}/check", s.checkServiceKeys)
			r.Post("/apps", s.createApp)
			// Apps backing a share are managed on the Sharing page.
			r.With(s.notShareApp).Patch("/apps/{id}", s.updateApp)
			r.With(s.notShareApp).Delete("/apps/{id}", s.deleteApp)
			r.With(s.notShareApp).Post("/apps/{id}/rotate-token", s.rotateAppToken)
			r.With(s.notShareApp).Post("/apps/{id}/tokens", s.createAppToken)
			r.With(s.notShareApp).Patch("/apps/{id}/tokens/{tokenId}", s.renameAppToken)
			r.With(s.notShareApp).Delete("/apps/{id}/tokens/{tokenId}", s.revokeAppToken)
			r.With(s.notShareApp).Put("/apps/{id}/mcp", s.putAppMCP)
			// A share app takes these too: they cap each claimant's token.
			r.Put("/apps/{id}/token-limits", s.putAppTokenLimits)
			r.Put("/apps/{id}/tag-budgets", s.putAppTagBudgets)
			r.Post("/apps/{id}/deny-rules", s.createDenyRule)
			r.Delete("/apps/{id}/deny-rules/{ruleId}", s.deleteDenyRule)
			r.Get("/settings/spend-ceiling", s.getSpendCeiling)
			// Settings: the read only configuration the environment sets.
			r.Get("/settings", s.settingsSummary)
			r.Get("/ai/models", s.aiModels)
			// Provider offers refresh (refresh.go): admins read.
			r.Get("/providers/refresh/settings", s.getRefreshSettings)
			r.Get("/health/settings", s.getHealthSettings)
			r.Get("/providers/refresh/runs", s.listRefreshRuns)
			r.Get("/providers/refresh/runs/{id}", s.getRefreshRun)
			r.Get("/providers/refresh/reviews", s.listRefreshReviews)
			// Sharing: admins may look.
			r.Get("/identity", s.getIdentity)
			r.Get("/shares", s.listShares)
			r.Get("/shares/analytics", s.shareAnalytics)
			r.Get("/shares/{id}", s.getShare)
			r.Get("/peers", s.listPeers)
			r.Get("/peers/{id}/providers", s.listPeerProviders)
			r.Put("/services/{id}/logo", s.putServiceLogo)
			r.Delete("/services/{id}/logo", s.deleteServiceLogo)
			r.Post("/providers", s.createProvider)
			r.Put("/providers/{slug}", s.updateProvider)
			r.Delete("/providers/{slug}", s.deleteProvider)
			r.Post("/providers/{slug}/rollback", s.rollbackProvider)
			r.Post("/providers/{slug}/guide/generate", s.generateProviderGuide)
			r.Post("/providers/{slug}/live-check", s.liveCheckProvider)
			r.Put("/providers/{slug}/logo", s.putProviderLogo)
			r.Delete("/providers/{slug}/logo", s.deleteProviderLogo)
			r.Post("/providers/{slug}/logo/fetch", s.fetchProviderLogo)
			r.Post("/ai/assist", s.aiAssist)
			r.Post("/ai/runs", s.aiCreateRun)
			r.Post("/ai/runs/{id}/cancel", s.aiCancelRun)
			r.Post("/ai/runs/{id}/publish", s.aiPublishRun)
			r.Delete("/ai/runs", s.aiClearRuns)
			r.Delete("/ai/runs/{id}", s.aiDeleteRun)
			r.Post("/webhooks", s.createWebhook)
			r.Patch("/webhooks/{id}", s.updateWebhook)
			r.Delete("/webhooks/{id}", s.deleteWebhook)
			r.Post("/webhooks/{id}/test", s.testWebhook)
			r.Post("/egress", s.createEgress)
			r.Patch("/egress/{id}", s.updateEgress)
			r.Delete("/egress/{id}", s.deleteEgress)
			r.Post("/egress/{id}/test", s.testEgress)
			r.Post("/groups", s.createGroup)
			r.Patch("/groups/{id}", s.updateGroup)
			r.Delete("/groups/{id}", s.deleteGroup)
			r.Post("/capabilities", s.createCapability)
			r.Put("/services/{id}/key-source", s.setKeySource)
			r.Post("/services/{id}/logo/fetch", s.fetchServiceLogo)
			r.Post("/services/logos/fill", s.fillServiceLogos)
			r.Get("/forward-proxy", s.adminForwardProxy)
			r.Post("/forward-proxy/ca/rotate", s.rotateForwardCA)
			r.Post("/services/families/link", s.linkFamily)
			r.Post("/keys/shared/link", s.linkAllKeySources)
			r.Patch("/capabilities/{id}", s.updateCapability)
			r.Delete("/capabilities/{id}", s.deleteCapability)
			r.Post("/services/{id}/breaker/reset", s.resetServiceBreaker)
			r.Post("/services/{id}/cache/purge", s.purgeServiceCache)
			r.Post("/services/{id}/try", s.tryService) // the service page's Try it panel (tryit.go)
			// The trash (trash.go): deleted keys, services and apps.
			r.Get("/trash", s.listTrash)
			r.Post("/trash/{id}/restore", s.restoreTrash)
		})
		r.Group(func(r chi.Router) {
			r.Use(s.requireRole(store.RoleSuperadmin))
			r.Post("/keys/{id}/reveal", s.revealKey)
			r.Get("/users", s.listUsers)
			r.Post("/users", s.createUser)
			r.Patch("/users/{id}", s.updateUser)
			r.Delete("/users/{id}", s.deleteUser)
			r.Get("/audit", s.listAudit)
			r.Put("/ai/rules", s.aiSetRules)
			r.Put("/ai/models", s.aiSetModels)
			r.Put("/ai/prices/{model}", s.aiSetPrice)
			r.Delete("/ai/prices/{model}", s.aiResetPrice)
			// Provider offers refresh: only a superadmin changes anything.
			r.Put("/providers/refresh/settings", s.putRefreshSettings)
			r.Put("/health/settings", s.putHealthSettings)
			r.Put("/settings/spend-ceiling", s.putSpendCeiling)
			r.Post("/providers/refresh/run", s.runRefresh)
			r.Post("/providers/refresh/reviews/{id}/apply", s.applyRefreshReview)
			r.Post("/providers/refresh/reviews/{id}/dismiss", s.dismissRefreshReview)
			r.Post("/providers/{slug}/refresh", s.checkProviderOffers)
			// Sharing: only a superadmin changes anything.
			r.Patch("/identity", s.patchIdentity)
			r.Post("/shares", s.createShare)
			r.Patch("/shares/{id}", s.updateShare)
			r.Post("/shares/{id}/pause", s.shareStatusHandler(store.SharePaused, notify.SharePaused, "paused"))
			r.Post("/shares/{id}/resume", s.shareStatusHandler(store.ShareActive, notify.ShareResumed, "resumed"))
			r.Post("/shares/{id}/revoke", s.shareStatusHandler(store.ShareRevoked, notify.ShareRevoked, "revoked"))
			r.Post("/shares/{id}/invite", s.newShareInvite)
			r.Post("/shares/{id}/claim-link", s.shareClaimLink)
			r.Post("/shares/{id}/extend", s.extendShare)
			r.Post("/peers/preview", s.previewPeer)
			r.Post("/peers", s.connectPeer)
			r.Post("/peers/{id}/sync", s.asyncable("peer.sync", s.syncPeer))
			r.Post("/peers/{id}/providers/{slug}/pull", s.pullPeerProvider)
			r.Delete("/peers/{id}", s.disconnectPeer)
			r.HandleFunc("/demo", s.demo)         // GET, POST and DELETE: sample data (demo.go)
			r.Delete("/trash/{id}", s.purgeTrash) // delete for good now (trash.go)
			r.Post("/backup", s.adminBackup)      // a copy of the database (server_admin.go)
		})
	})

	r.Route("/api/logos", func(r chi.Router) {
		r.Use(s.requireUser)
		r.Get("/providers/{slug}", s.providerLogo)
		r.Get("/services/{id}", s.serviceLogo)
	})

	r.Route("/api/v1", func(r chi.Router) {
		r.Get("/", s.v1Index) // the agent index (agent_index.go), open to anyone
		// me checks the token itself, so a share token whose share stopped
		// still learns why.
		r.Get("/me", s.v1Me)
		// The forward proxy's CA certificate is public: apps download it to
		// trust the proxy.
		r.Get("/proxy/ca.pem", s.v1ProxyCA)
		r.HandleFunc("/demo/upstream/*", s.demoUpstreamHandler) // the demo service's fake provider (demo.go)
		r.Group(func(r chi.Router) {
			r.Use(s.requireApp)
			r.Get("/proxy", s.v1ProxySetup)
			r.Get("/services", s.v1Services)
			r.Get("/services/{slug}/guide", s.v1ServiceGuide)
			r.Get("/capabilities", s.v1Capabilities)
			r.Get("/events/stream", s.appEventStream)
			r.Get("/usage/tags", s.v1TagUsage)
			r.Post("/lease", s.v1Lease)
			r.Post("/leases/{id}/report", s.v1Report)
			r.Post("/leases/{id}/renew", s.v1Renew)
		})
	})

	r.With(s.requireApp).HandleFunc("/proxy/{service}/*", s.proxy)
	r.With(s.requireApp).HandleFunc("/proxy/{service}", s.proxy)
	r.HandleFunc("/mcp", s.mcp)
	// The control MCP (mcp_control.go): the dashboard's features for an
	// admin API token. Behind the access gate like /api/admin.
	r.HandleFunc("/mcp/control", s.mcpControl)
	// OAuth sign in for /mcp (oauth.go).
	s.mountOAuth(r)
	s.mountAgentAPI(r) // GET /api/openapi.json and /api/admin/checklist (quickstart.go)
	// OAuth credentials: connect, callback and token refresh (oauth_connect.go).
	s.mountOAuthCredentials(r)

	r.NotFound(s.serveWeb)
	return r
}

func requestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r)
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			return
		}
		// Never log query strings: they may carry provider keys or app tokens.
		// A claim page's path carries its code: log the route, not the code.
		path := r.URL.Path
		if strings.HasPrefix(path, "/claim/") {
			path = "/claim/[code]"
		}
		slog.Info("http", "method", r.Method, "path", path, "status", ww.Status(), "ms", time.Since(start).Milliseconds())
	})
}

// privateSite keeps every page out of search engines and AI crawlers, and
// sets baseline security headers. Acnologia is a private tool.
func (s *Server) privateSite(next http.Handler) http.Handler {
	csp := dashboardCSP(inlineScriptHashes(s.WebFS))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Robots-Tag", "noindex, nofollow, noarchive, nosnippet, noimageindex, noai, noimageai")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		if !strings.HasPrefix(r.URL.Path, "/proxy/") {
			// The dashboard loads only its own scripts and styles plus Google
			// Fonts. Proxied responses get their own sandbox policy in relay.
			h.Set("Content-Security-Policy", csp)
		}
		next.ServeHTTP(w, r)
	})
}

// dashboardCSP allows the bundle from 'self' plus the exact inline scripts
// shipped in index.html (the pre-paint theme script), by hash.
func dashboardCSP(hashes []string) string {
	script := "script-src 'self'"
	for _, h := range hashes {
		script += " 'sha256-" + h + "'"
	}
	return "default-src 'self'; " + script + "; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; " +
		"font-src 'self' https://fonts.gstatic.com data:; img-src 'self' data: blob:; media-src 'self'; connect-src 'self'; " +
		"object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"
}

var inlineScriptRe = regexp.MustCompile(`(?is)<script(\s[^>]*)?>(.*?)</script>`)

// inlineScriptHashes returns base64 SHA-256 hashes of index.html's inline
// scripts, computed from the file actually served so they always match.
func inlineScriptHashes(web fs.FS) []string {
	if web == nil {
		return nil
	}
	b, err := fs.ReadFile(web, "index.html")
	if err != nil {
		return nil
	}
	var out []string
	for _, m := range inlineScriptRe.FindAllSubmatch(b, -1) {
		if bytes.Contains(bytes.ToLower(m[1]), []byte("src=")) || len(bytes.TrimSpace(m[2])) == 0 {
			continue
		}
		sum := sha256.Sum256(m[2])
		out = append(out, base64.StdEncoding.EncodeToString(sum[:]))
	}
	return out
}

func jsonOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		// Mutating dashboard calls must carry a header a cross-site form or
		// simple request cannot set: X-Requested-With or a JSON content type.
		// Either forces a CORS preflight, which blocks CSRF with the session
		// cookie. This holds for bodyless calls too (rotate, reveal, publish).
		json := strings.HasPrefix(r.Header.Get("Content-Type"), "application/json")
		if r.ContentLength != 0 && !json {
			writeErr(w, http.StatusUnsupportedMediaType, "bad_content_type", "use application/json")
			return
		}
		if !json && r.Header.Get("X-Requested-With") == "" {
			writeErr(w, http.StatusBadRequest, "csrf", "missing X-Requested-With header")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) serveLLMsFull(w http.ResponseWriter, r *http.Request) {
	s.writeLLMs(w, r, llmstxt.Full)
}

func (s *Server) serveLLMs(w http.ResponseWriter, r *http.Request) {
	s.writeLLMs(w, r, s.LLMsTxt)
}

func (s *Server) writeLLMs(w http.ResponseWriter, r *http.Request, text []byte) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	// One copy of the document (llms-full.txt is hundreds of kilobytes),
	// not three.
	_, _ = w.Write(bytes.ReplaceAll(text, []byte("{{BASE_URL}}"), []byte(s.baseURL(r))))
}

func (s *Server) serveWeb(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeErr(w, 404, "not_found", "no such endpoint")
		return
	}
	site := s.static.Load()
	if site == nil {
		site = newStaticSite(s.WebFS)
	}
	if site.fsys == nil {
		http.Error(w, "UI not built", 404)
		return
	}
	// index.html by name is the shell too, served below with no-cache.
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path != "" && path != "index.html" {
		if f := site.file(path); f != nil {
			site.serveFile(w, r, path, f)
			return
		}
	}
	// SPA fallback
	shell := site.file("index.html")
	if shell == nil {
		http.Error(w, "UI not built", 404)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	setCacheControl(h, "no-cache")
	h.Set("ETag", shell.etag)
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && etagMatches(r.Header.Get("If-None-Match"), shell.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	b, err := fs.ReadFile(site.fsys, "index.html")
	if err != nil {
		http.Error(w, "UI not built", 404)
		return
	}
	_, _ = w.Write(b)
}

// staticSite serves the embedded web build. Each file gets a strong ETag
// from its content, computed on first use and kept, so a browser
// revalidating a file it has gets a 304. Hashed files under assets/ may
// have .br and .gz siblings written at build time (web/scripts).
type staticSite struct {
	fsys  fs.FS
	files sync.Map // path -> *staticFile
}

// staticFile is what the site knows about one file.
type staticFile struct {
	etag   string // quoted SHA-256 prefix of the identity bytes
	br, gz bool   // a precompressed sibling exists
}

func newStaticSite(fsys fs.FS) *staticSite {
	return &staticSite{fsys: fsys}
}

// file returns the regular file at path, or nil when there is none. Only
// files that exist are remembered, so the map stays the size of the build
// whatever paths clients ask for.
func (s *staticSite) file(path string) *staticFile {
	if v, ok := s.files.Load(path); ok {
		return v.(*staticFile)
	}
	f := s.describe(path)
	if f != nil {
		s.files.Store(path, f)
	}
	return f
}

func (s *staticSite) describe(path string) *staticFile {
	if !fs.ValidPath(path) {
		return nil
	}
	fh, err := s.fsys.Open(path)
	if err != nil {
		return nil
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return nil
	}
	sum := sha256.New()
	if _, err := io.Copy(sum, fh); err != nil {
		return nil
	}
	f := &staticFile{etag: `"` + base64.RawURLEncoding.EncodeToString(sum.Sum(nil)[:18]) + `"`}
	if strings.HasPrefix(path, "assets/") && compressibleType(path) != "" {
		f.br = s.regular(path + ".br")
		f.gz = s.regular(path + ".gz")
	}
	return f
}

func (s *staticSite) regular(path string) bool {
	st, err := fs.Stat(s.fsys, path)
	return err == nil && st.Mode().IsRegular()
}

// serveFile answers with the file at path. Hashed assets are cached for a
// year; other files (the mark, icons, the video) for an hour, then
// revalidated by ETag. A no-store already set (the locked gate) wins.
// A precompressed sibling is served when the client accepts it and asked
// for the whole file; a Range request always gets the identity bytes.
func (s *staticSite) serveFile(w http.ResponseWriter, r *http.Request, path string, f *staticFile) {
	h := w.Header()
	if strings.HasPrefix(path, "assets/") {
		setCacheControl(h, "public, max-age=31536000, immutable")
	} else {
		setCacheControl(h, "public, max-age=3600")
	}
	name, etag := path, f.etag
	if f.br || f.gz {
		h.Add("Vary", "Accept-Encoding")
		// The type comes from the uncompressed name, never from sniffing
		// compressed bytes.
		h.Set("Content-Type", compressibleType(path))
		if r.Header.Get("Range") == "" {
			ae := r.Header.Get("Accept-Encoding")
			switch {
			case f.br && acceptsEncoding(ae, "br"):
				name, etag = path+".br", strings.TrimSuffix(f.etag, `"`)+`-br"`
				h.Set("Content-Encoding", "br")
			case f.gz && acceptsEncoding(ae, "gzip"):
				name, etag = path+".gz", strings.TrimSuffix(f.etag, `"`)+`-gz"`
				h.Set("Content-Encoding", "gzip")
			}
		}
	}
	h.Set("ETag", etag)
	fh, err := s.fsys.Open(name)
	if err != nil {
		h.Del("Content-Encoding")
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer fh.Close()
	if h.Get("Content-Encoding") != "" {
		// ServeContent leaves the length out of an encoded answer; the
		// encoded file is sent whole, so its size is the length.
		if st, err := fh.Stat(); err == nil {
			h.Set("Content-Length", strconv.FormatInt(st.Size(), 10))
		}
	}
	rs, ok := fh.(io.ReadSeeker)
	if !ok {
		b, err := io.ReadAll(fh)
		if err != nil {
			h.Del("Content-Encoding")
			http.Error(w, "read error", http.StatusInternalServerError)
			return
		}
		rs = bytes.NewReader(b)
	}
	// ServeContent answers If-None-Match with a 304 and Range with a 206.
	http.ServeContent(w, r, path, time.Time{}, rs)
}

// setCacheControl sets Cache-Control unless the response is already
// no-store, which the access gate sets on everything it answers locked.
func setCacheControl(h http.Header, v string) {
	if strings.Contains(h.Get("Cache-Control"), "no-store") {
		return
	}
	h.Set("Cache-Control", v)
}

// compressibleType is the Content-Type of a file the build may precompress,
// by its uncompressed name, or "" for any other file.
func compressibleType(path string) string {
	switch {
	case strings.HasSuffix(path, ".js"), strings.HasSuffix(path, ".mjs"):
		return "text/javascript; charset=utf-8"
	case strings.HasSuffix(path, ".css"):
		return "text/css; charset=utf-8"
	case strings.HasSuffix(path, ".svg"):
		return "image/svg+xml"
	case strings.HasSuffix(path, ".json"):
		return "application/json"
	case strings.HasSuffix(path, ".webmanifest"):
		return "application/manifest+json"
	case strings.HasSuffix(path, ".txt"):
		return "text/plain; charset=utf-8"
	}
	return ""
}

// acceptsEncoding reports whether an Accept-Encoding header allows enc: it
// is listed with a q above zero, or "*" is and enc is not listed at q=0.
func acceptsEncoding(header, enc string) bool {
	star := false
	for _, part := range strings.Split(header, ",") {
		name, params, _ := strings.Cut(part, ";")
		name = strings.TrimSpace(name)
		ok := qAboveZero(params)
		switch {
		case strings.EqualFold(name, enc):
			return ok
		case name == "*":
			star = ok
		}
	}
	return star
}

// qAboveZero reads the q parameter of one Accept-Encoding entry; no q
// means 1.
func qAboveZero(params string) bool {
	for _, p := range strings.Split(params, ";") {
		k, v, found := strings.Cut(strings.TrimSpace(p), "=")
		if !found || !strings.EqualFold(strings.TrimSpace(k), "q") {
			continue
		}
		q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return err == nil && q > 0
	}
	return true
}

// etagMatches reports whether an If-None-Match header names etag.
func etagMatches(header, etag string) bool {
	for _, t := range strings.Split(header, ",") {
		t = strings.TrimPrefix(strings.TrimSpace(t), "W/")
		if t == "*" || t == etag {
			return true
		}
	}
	return false
}

// helpers

// apiError, the error envelope, is apierr.Error (errors.go).

func writeJSON(w http.ResponseWriter, status int, v any) {
	// An error envelope written directly (not through writeErr) still gets
	// the response's request id and Retry-After.
	if m, ok := v.(map[string]any); ok {
		if e, ok := m["error"].(apiError); ok {
			m["error"] = apierr.WithResponse(w, e)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeErr writes {"error": {code, message, hint, fix, doc_url, request_id,
// retry_after_sec}}. Set a Retry-After header first to fill retry_after_sec.
func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": apierr.Envelope(w, code, msg)})
}

func writeStoreErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, 404, "not_found", "not found")
	case errors.Is(err, store.ErrDuplicate):
		writeErr(w, 409, "duplicate", "that key already exists in this service")
	case errors.Is(err, store.ErrLastSuperadmin):
		writeErr(w, 400, "last_superadmin", "keep at least one active superadmin")
	case errors.Is(err, store.ErrShareRevoked):
		writeErr(w, 409, "share_revoked", "a revoked share cannot change")
	case err != nil && strings.Contains(err.Error(), "UNIQUE"):
		writeErr(w, 409, "duplicate", "already exists")
	default:
		slog.Error("internal error", "err", err, "request_id", apierr.RequestID(w))
		writeErr(w, 500, "internal", "internal error")
	}
}

// bodyReadTimeout bounds how long decode, and bodyDeadline for every other
// body, waits for a request body, so a client that sends its body a byte at
// a time cannot hold a connection open. The
// server has no ReadTimeout because that would cancel long streaming
// responses (chat, MCP, proxied streams) when it passes.
var bodyReadTimeout = 30 * time.Second

// decode reads one JSON value from the body under a read deadline. It reads
// whatever trails the value under the same deadline, so the server's own
// discard of an unread body cannot wait on a slow client either, then lifts
// the deadline so the response may take as long as it needs. On an error
// the deadline stays, and the connection closes once it passes.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(bodyReadTimeout)) // not supported in-process: no socket to bound
	body := http.MaxBytesReader(w, r.Body, 4<<20)
	if err := json.NewDecoder(body).Decode(v); err != nil {
		writeErr(w, 400, "bad_json", err.Error())
		return false
	}
	if _, err := io.Copy(io.Discard, body); err != nil {
		writeErr(w, 400, "bad_json", err.Error())
		return false
	}
	_ = rc.SetReadDeadline(time.Time{})
	return true
}

func idParam(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeErr(w, 400, "bad_id", "id must be a number")
		return 0, false
	}
	return id, true
}
