# Server architecture

Acnologia is one Go binary backed by one SQLite file. A single process serves
the React dashboard, the dashboard API, the consumer API, the HTTP proxy, the
app and control MCP endpoints and the routes other servers use for sharing.
There is no queue, cache server or second service to run.

```mermaid
flowchart LR
    subgraph Clients
        UI["Dashboard<br/>(React SPA)"]
        App["Your apps<br/>(SDKs, curl)"]
        Agent["AI agents<br/>(MCP clients)"]
        Peer["Other Acnologia servers"]
    end

    subgraph Acnologia["acnologia (one process)"]
        Router["chi router<br/>+ middleware"]
        Gate["access lock<br/>/api/gate"]
        Auth["auth<br/>sessions, app tokens,<br/>admin and share tokens"]
        Admin["dashboard API<br/>/api/admin, /api/auth"]
        Consumer["consumer API<br/>/api/v1"]
        Proxy["proxy<br/>/proxy/{service}/*"]
        MCP["MCP<br/>/mcp, /mcp/control"]
        PeerAPI["sharing<br/>/.well-known/acnologia,<br/>/api/peer/v1, /api/claim/v1"]
        PeerPkg["peer<br/>identity, invites, sync"]
        Pool["pool<br/>pick, slots, outcomes"]
        Engine["providers engine<br/>classify, health check"]
        Catalog["catalog<br/>provider specs, logos"]
        AIB["AI provider builder<br/>(agent runs)"]
        Chat["assistant chat<br/>tools call the dashboard API"]
        Refresh["provider refresh<br/>offers and Claude prices"]
        Worker["worker<br/>housekeeping, health,<br/>peer sync, sharing, refresh"]
        Store[("SQLite<br/>acnologia.db")]
        Box["crypto box<br/>AES-256-GCM"]
    end

    Upstream["Provider APIs"]
    Claude["Claude API"]

    UI -->|session cookie| Router
    App -->|acn_ token| Router
    Agent -->|acn_ token| Router
    Peer -->|"invite or share token"| Router
    Router --> Gate
    Gate --> Auth
    Auth --> Admin & Consumer & Proxy & MCP & PeerAPI
    Admin --> Catalog & Pool & Store & AIB
    Consumer --> Pool
    Proxy --> Pool
    MCP --> Consumer & Proxy
    Pool --> Engine & Store & Box
    Pool -->|key injected| Upstream
    Proxy -->|"share token, shared service"| Peer
    PeerAPI --> Pool & Catalog
    Admin --> PeerPkg
    PeerPkg -->|"redeem, manifest"| Peer
    PeerPkg --> Catalog & Store
    Engine -->|health checks| Upstream
    Worker --> Pool & Store & PeerPkg & Refresh
    Admin --> Refresh
    Refresh --> Claude
    Refresh --> Catalog
    AIB --> Claude
    Admin --> Chat
    Chat -->|"in-process calls<br/>as the user"| Admin
    Chat --> Claude
    AIB --> Catalog
    Catalog --> Store
```

## Packages

All server code lives under `server/`. The HTTP handlers are listed file by
file in the next section.

| Package | Responsibility |
|---|---|
| `cmd/acnologia` | Entry point and boot sequence. Subcommands: `acnologia version`, `acnologia gen-master-key`, `acnologia mcp` (a stdio bridge to `/mcp`, or to `/mcp/control` with `--control` or an `acnadm_` token) and `acnologia ctl`. |
| `cmd/acn` | The `acn` command line client. |
| `internal/config` | Reads `ACNOLOGIA_*` environment variables and an optional `.env` file, picks the default data directory per OS and manages the generated `access-password` file. See [configuration](configuration.md). |
| `internal/api` | Every HTTP handler, the router and its middleware. See [Inside internal/api](#inside-internalapi). |
| `internal/pool` | Picks a key for a request, holds per key concurrency slots (`slots.go`), shares a busy service's wait queue fairly between apps (`fair.go`), paces keys under the limits their provider publishes (`pacer.go`), applies outcomes (cooldown, exhausted, invalid, banned) and runs health checks. `corroborate.go` stops one caller's request shape from marking a working key as rejected. |
| `internal/providers` | The provider spec format and engine: classifying upstream responses into outcomes, reading quota headers, running health checks, auth placement, offers, usage guides, fixture tests and the 27 built in specs (`builtin*.go`). |
| `internal/catalog` | Provider records on top of the store: validation, publishing with version history, service defaults, live checks, logo discovery and the SSRF safe HTTP client (`SafeClient`, with the address rules in `netguard.go`). |
| `internal/agent` | The shared Claude client and everything that calls it: the AI provider builder (a background run that drives Claude with tools to research a provider and produce a spec), Fill with AI (`assist.go`), the Assistant and its compaction summaries (`chat.go`), usage guide writing (`guide.go`), and the offers and Claude price research the refresh calls (`refresh.go`). Also the model per feature and price overrides (`models.go`, `pricing.go`, `prices.go`). |
| `internal/refresh` | The provider offers refresh: settings and schedule (`settings.go`, `schedule.go`), runs that re-check each provider's offers and Claude's prices within a budget (`refresher.go`), and the offers diff that decides between publishing and a review (`diff.go`). See [flows](flows.md#keeping-provider-offers-fresh). |
| `internal/peer` | Sharing between servers: the server identity (Ed25519, `identity.go`), invites and the signed redeem message (`invite.go`), the server to server client (`client.go`), the receiver's sync that turns a share's manifest into local services and imports the provider specs they need (`sync.go`, `providers.go`), and key handover: sealing keys to the receiver with HPKE (`box.go`) and the owner and receiver sides (`handover.go`, `handover_sync.go`). See [flows](flows.md#sharing-between-servers). |
| `internal/store` | SQLite persistence: schema, migrations and one file per entity. |
| `internal/crypto` | The master key, AES-256-GCM encryption of secrets (`Box`), keyed fingerprints for duplicate detection, token hashing and secret scrubbing (`Scrub`). |
| `internal/redact` | Keeps secrets out of everything that is not the key store: requests to Claude, agent steps, events, the audit log, webhook payloads and log lines. See [security](security.md#what-the-model-can-and-cannot-see). |
| `internal/keyparse` | Pulls keys out of pasted or dropped text: JSON arrays, CSV with a header row, `.env` files and free form lists. |
| `internal/breaker` | The per service circuit breaker that pauses traffic to a provider that keeps failing. Failures less than a second apart count as one strike, so one burst of concurrent failures is one strike. Strikes from one app alone hold back only that app. |
| `internal/respcache` | The in-memory response cache: a byte bounded LRU with per entry expiry, plus the in-process claims that mark an `Idempotency-Key` whose request runs now. |
| `internal/egress` | Routes upstream traffic through HTTP, HTTPS or SOCKS5 proxies, per key or per service. Upstream transports keep up to 256 idle connections per host and resume TLS sessions, so a burst to one provider reuses connections instead of redialing. |
| `internal/notify` | Delivers pool and sharing events to webhooks: Slack, Discord, Telegram or signed JSON. |
| `internal/worker` | The background loops. See [Background work](#background-work). |
| `internal/storetest` | Test only: a fresh store and catalog for each test, copied from one database the schema steps and the built-in providers were written to once per test binary. See [development](development.md#keeping-the-server-tests-fast). |
| `internal/ctl` | The admin API command line client, built as `acn` and as `acnologia ctl`. |
| `internal/mcpbridge` | The stdio to HTTP MCP loop shared by `acnologia mcp` and `acn mcp`, plus the control MCP tool filters (`--groups`, `--exclude`, `--read-only`, `--confirm`). |
| `internal/apierr`, `internal/clientip`, `internal/keyscrub`, `internal/tokenmeter` | Leaf code taken out of `internal/api`: the error registry and envelope, client IP parsing, key scrubbing and token metering. See [Package layout](#package-layout). |
| `internal/webui`, `internal/llmstxt`, `internal/docsmd` | Embedded assets: the built dashboard, `llms.txt` and `llms-full.txt`, and the Markdown docs with their images. |

### Package layout

`internal/api` holds the handlers, and nearly all of it is methods on `*Server`. Code that needs no server state lives outside it, in small packages a reviewer can read alone:

- `internal/apierr`: the error code registry and the error envelope (hint, fix, doc link, request id, `retry_after_sec`). `writeErr` in `api` wraps it, and `docs/errors.md` is generated from it.
- `internal/clientip`: the client IP behind a reverse proxy, read from the right of `X-Forwarded-For` or from one named header.
- `internal/keyscrub`: every spelling of a key an upstream may echo, and the buffered and streamed scrubbers the proxy runs over relayed headers and bodies.
- `internal/tokenmeter`: reads the tokens an LLM answer used as it streams through the proxy.

These packages and the ones on the key handling path (`store`, `pool`, `crypto`, `providers`, `catalog`, `egress`, `redact`, `respcache`, `breaker`) never import `internal/api`, `internal/agent` or `net/http/httptest` outside tests, even indirectly, so the proxy path never pulls in the Assistant. The test in `internal/boundary` checks this. New code that needs no `*Server` goes in a package like these, not in `api`.

### Inside internal/api

| Area | Files |
|---|---|
| Router, middleware, request log, security headers | `server.go` |
| Access lock and password only sign in | `gate.go`, `solo.go` |
| Sessions, login, admin API tokens | `auth.go`, `tokens_auth.go` |
| CLI browser sign in (device flow) | `clidevice.go` |
| Dashboard API | `admin.go`, `admin_v2.go`, `providers.go`, `insights.go`, `usage.go`, `app_tokens.go`, `settings.go`, `health_settings.go` |
| Usage guides, and writing them with AI | `guide.go`, `guide_ai.go` |
| AI status, models and model switching | `ai.go` |
| Provider refresh routes | `refresh.go` |
| Assistant chat: tools, key vault, compaction | `assistant*.go` |
| Sharing with servers: owner side, public routes, provider export | `sharing.go`, `peer_public.go`, `peer_providers.go` |
| Share modes, timers and key handover | `handover.go` |
| Sharing with people (claim links) | `people.go` |
| Consumer API | `consumer.go` |
| Proxy: retries and resends, idempotency, key affinity | `proxy.go`, `proxy_resend.go`, `proxy_idem.go`, `proxy_affinity.go` |
| Proxy, and scrubbing keys an upstream echoes back (with `internal/keyscrub`) | `proxy.go`, `proxy_extras.go` |
| Forward proxy (apps set Acnologia as `HTTPS_PROXY`): routing by host, its CA, setup routes | `forward.go`, `forward_ca.go`, `forward_api.go` |
| App MCP | `mcp.go`, `mcp_v2.go` (tools, resources, prompts), `mcp_catalog.go` (service tools from provider examples and guide endpoints, tool modes, `acnologia_search_tools` and `acnologia_call_tool`), `mcp_notify.go` (the `GET /mcp` list changed stream), `mcp_admin.go` |
| Control MCP for admin tokens | `mcp_control.go`, `mcp_control_tools.go` (tool table), `mcp_control_flex.go` (search, batch, result shaping) |
| Per client and global rate limits | `ratelimit.go` |
| `COGITO_*` era compatibility | `compat.go` |
| Markdown docs and the landing page's star count | `docs.go`, `github_stars.go` |

## Request pipeline

Every request passes the same middleware before it reaches a handler.

```mermaid
flowchart TD
    Req([HTTP request]) --> RealIP{"ACNOLOGIA_TRUST_PROXY_HEADERS?"}
    RealIP -->|yes| SetIP["RealIP: client IP from<br/>X-Forwarded-For / X-Real-IP"]
    RealIP -->|no| Keep["keep socket address"]
    SetIP --> Rec[Recoverer]
    Keep --> Rec
    Rec --> Log["requestLog<br/>(path only, never the query)"]
    Log --> Priv["privateSite<br/>noindex, nosniff, DENY framing,<br/>dashboard CSP"]
    Priv --> GateMW{"gateRequests<br/>access password set?"}
    GateMW -->|"no, or unlocked,<br/>or an open route"| Route{route}
    GateMW -->|locked| Locked["401 locked,<br/>or the lock screen"]
    Route -->|/api/auth, /api/admin| JSON["jsonOnly<br/>(CSRF guard)"]
    JSON --> User["requireUser<br/>session cookie or admin token"]
    User --> Role["requireRole<br/>admin / superadmin"]
    Role --> H1[dashboard handler]
    Route -->|/api/v1, /proxy| App["requireApp<br/>acn_ token"]
    App --> H2[consumer or proxy handler]
    Route -->|"/mcp, /mcp/control"| H3["MCP handler<br/>(authenticates the token itself)"]
    Route -->|/api/logos| User2[requireUser] --> H4[logo handler]
    Route -->|"/api/peer/v1, /api/claim/v1"| H5["sharing handlers<br/>(invite, claim code, or<br/>requireApp with a share token)"]
    Route -->|anything else| SPA["embedded SPA<br/>or static asset"]
```

The request log records the path only, and replaces a claim link's code with
`/claim/[code]`.

Forward proxy requests (`CONNECT`, or an absolute URL in the request line)
are caught before all of this, by `forwardEntry` in `forward.go`, on the main
port and on the `ACNOLOGIA_FORWARD_PROXY_ADDR` listener. The entry checks the
app token in `Proxy-Authorization`, matches the host and path to a service,
and replays the request into the router as `/proxy/{service}/{path}` with the
token in `X-Acnologia-Token`. From there it takes the `/proxy` path above, so
it is logged, limited and keyed like any proxy call. For `CONNECT` to a
service's host, the entry ends TLS with a certificate from the server's CA
and serves the tunnel's requests the same way; a `CONNECT` to another host is
a plain TCP tunnel (see [flows](flows.md#forward-proxy-request)).

### Who authenticates where

| Routes | Credential | Open while locked |
|---|---|---|
| `/api/admin/*`, `/api/auth/*` | Session cookie, or an admin API token (`acnadm_`) on `/api/admin` | No (an admin token passes the lock on its own) |
| `/api/v1/*`, `/proxy/{service}/*` | App token (`acn_`), including a share token | Yes |
| `/mcp` | App token, checked by the handler | Yes |
| Forward proxy (`CONNECT`, absolute URL requests) | App token in `Proxy-Authorization`, checked before the router | Yes (never reaches the gate) |
| `/api/v1/proxy/ca.pem` | None: the forward proxy's public CA certificate | Yes |
| `/mcp/control` | Admin API token, checked by the handler | No |
| `/api/peer/v1/*` | An invite, a share token, or a signed message from the owner | Yes |
| `/api/claim/v1/*` | A claim code | Yes |
| `/.well-known/acnologia` | None: the server's public identity | Yes |
| `/api/cli/device`, `/api/cli/device/token` | None: a code is useless until a signed in user approves it | Yes |
| `/api/gate/*` | None: the lock screen itself | Yes |
| `/healthz`, `/robots.txt`, `/api/public/github` | None | Yes |
| `/llms.txt`, `/llms-full.txt`, `/api/docs`, `/docs/*.md` | None | No |

The open list lives in `gateOpenPrefixes` and `gateOpenExact` in `gate.go`. A
route added later is locked unless it is listed there.

## Data model

```mermaid
erDiagram
    users ||--o{ sessions : "signs in with"
    services ||--o{ keys : holds
    providers ||--o{ services : "configures"
    providers ||--o{ provider_versions : "has history"
    keys ||--o{ key_apps : "restricted to"
    apps ||--o{ key_apps : "allowed on"
    apps ||--o{ app_tokens : "authenticates with"
    keys ||--o{ leases : "lent as"
    apps ||--o{ leases : "borrows"
    services ||--o{ events : logs
    agent_runs ||--o{ agent_steps : records
    users ||--o{ chat_threads : owns
    shares |o--o| apps : "served through"
    peer_links ||--o{ services : "creates"
    peer_links ||--o{ peer_link_providers : "imported"
    refresh_runs ||--o{ refresh_items : "checks"
    refresh_runs ||--o{ refresh_reviews : "proposes"
    providers ||--o| provider_refresh : "last checked"

    users {
        int id
        string email
        string role
        bool disabled
    }
    sessions {
        string token_hash
        int user_id
        int expires_at
    }
    providers {
        string slug
        string name
        json spec
        int version
        string source
    }
    services {
        int id
        string slug
        string provider
        string base_url
        string auth_type
        bool target_trusted
        int peer_link_id
        string peer_remote_slug
        string peer_provider
    }
    keys {
        int id
        int service_id
        blob secret_enc
        string secret_fp
        bool hidden
        bool restricted
        string status
        string account_email
    }
    apps {
        int id
        string mode
        json allowed_services
        bool lease_hidden
        string share_id
    }
    app_tokens {
        int id
        int app_id
        string hash
        int expires_at
        int revoked_at
    }
    leases {
        string id
        int key_id
        int app_id
        int expires_at
        string outcome
    }
    events {
        int id
        string kind
        int key_id
        int app_id
        string detail
    }
    chat_threads {
        int id
        int user_id
        string title
        blob data
    }
    agent_runs {
        int id
        string kind
        string status
        string model
        blob test_key_enc
    }
    shares {
        string id
        string name
        string status
        json services
        json providers
        json key_scopes
        bool include_hidden
        int app_id
        string peer_id
        string invite_hash
        int expires_at
    }
    peer_links {
        int id
        string peer_id
        string peer_url
        string peer_public_key
        string remote_share_id
        blob token_enc
        string status
        json manifest
        string prefix
        bool trusted
    }
    peer_link_providers {
        int link_id
        string provider
        string kind
        int imported_version
        int remote_version
        int local_version
    }
    refresh_runs {
        int id
        string trigger
        string status
        string model
        json skipped
    }
    refresh_items {
        int id
        int run_id
        string slug
        string status
        string diff
        float cost_usd
    }
    refresh_reviews {
        int id
        string slug
        int run_id
        string status
        int base_version
        json offers
        json diff
    }
    provider_refresh {
        string slug
        int checked_at
        string outcome
        int changed_version
    }
```

The diagram shows the main columns only. Notes on what it does not make
obvious:

- **Secrets** are stored only as `secret_enc` (AES-256-GCM, random nonce) and
  `secret_fp`, a keyed HMAC that rejects duplicates without decrypting.
  Session, app and admin tokens are stored as SHA-256 hashes.
- **Key, app, service and app token ids are never reused.** High water
  marks in `meta.keys_seq`, `meta.apps_seq`, `meta.services_seq` and
  `meta.app_tokens_seq` (and the ids the events still carry) keep a new key,
  app, service or token from inheriting a deleted one's events, leases,
  counts or slots. A trigger on `app_tokens` keeps its counter for every
  insert.
- **Key account fields** (`account_name`, `account_email`, `account_phone`,
  `account_ref`) record who each key belongs to.
- **`app_tokens`** holds each app's named tokens. Requests, spend and limits
  count per app in `app_usage`, whichever token made the call.
- **`chat_threads`** holds Assistant conversations, one owner each. The
  transcript is encrypted with the master key.
- **`agent_runs.model`** keeps the model a builder run was queued with, so a
  model switch never changes a run in flight. **`ai_usage`** is the ledger of
  Claude calls that the Usage page prices.
- **Shares** are what this server gives. Each is backed by a hidden app
  (`apps.share_id`) whose token the recipient holds. `key_scopes` limits which
  keys each shared service may use, and `service_ids` pins each shared slug
  to the service it meant when shared, so a later rename cannot redirect it.
  `recipient` is `server` or `person`. `mode` is `proxy` (keys stay here),
  `handover` (keys sealed to a receiving server) or `reveal` (keys shown once
  to a person). Person shares carry a claim link (only `claim_hash` is
  stored); a `reusable` one is the "anyone with the link" kind, proxy only.
- **Handover and reveal records.** `share_handovers` is the owner's exposure
  record per handed over key: first handed over, last renewed, lease length
  and when it is known to be gone. `share_reveals` records each key shown
  through a person's claim. `peer_nonces` blocks replayed signed messages.
- **Peer links** are what this server received: the share token
  (encrypted), the last manifest and the local services made from it
  (`services.peer_link_id`, `peer_remote_slug`, and `peer_provider`, the
  owner's provider slug). Handed over keys are stored as hidden keys tied to
  the link (`keys.peer_link_id`) with the end of their lease
  (`keys.peer_valid_until`). `peer_link_providers` records the provider specs
  imported through a link and their versions on both sides.
- **Measured evidence.** `endpoint_stats` holds per service, method, path
  template and UTC day the proxied calls that counted, successes, failures,
  the last success and failure, and a latency histogram (bucket counts as
  text). The worker fills it from the events table past the cursor in
  `meta.endpoint_stats_cursor` and drops days past the window and rows of
  deleted services. `example_responses` keeps one scrubbed sample answer per
  provider and example, outside the spec. See
  [Measured evidence](providers.md#measured-evidence).
- **Provider refresh.** `refresh_runs` and their `refresh_items` record each
  run, `refresh_reviews` the proposals waiting for a superadmin, and
  `provider_refresh` when each provider was last checked and last changed.
- **Proxy records.** `idempotency` holds one row per `Idempotency-Key`
  (the SHA-256 of the key scoped to app, token, target and request line):
  pending while its request runs, then the stored answer, encrypted with
  the master key. `key_affinity` binds a resource a provider keeps on one
  account (or a caller's affinity value) to the key that must serve it.
  Both expire, and the prune deletes them.
- **Other tables:** `admin_tokens` (dashboard API tokens), `service_groups`
  (several services behind one `/proxy` slug), `webhooks`, `egress_proxies`,
  `app_mcp` (what each app's MCP server exposes), `lease_exclusive`, `audit`
  (every dashboard change and sign in) and `meta`.
- **`meta`** holds small settings: `master_key_check`, `usage_day`,
  `keys_seq`, the server identity (`server_identity_key`, encrypted, plus
  `server_name` and `server_url`), the handover key pair (`server_box_key`),
  the model choice (`ai_models`), price overrides (`ai_prices`), the refresh
  settings (`provider_refresh`) and the health check interval chosen in
  Settings (`health_interval`).
- **Foreign keys are on.** Deleting a service removes its keys and leases;
  deleting a user removes their sessions.
- **One writer, a read pool.** Every write and every transaction goes through
  a single connection in WAL mode with a 5 second busy timeout, so writes
  never meet `SQLITE_BUSY`. Reads that need no transaction use a separate
  pool of four `query_only` connections, so a slow Usage or overview query
  never holds up the requests behind it. In WAL mode a read sees every
  commit made before it starts, so a revoked token, paused share or disabled
  key is refused on the very next request. Hot queries keep their prepared
  statements per pool.
- **Group commit.** The small writes each request makes (its event, the
  app's usage counters, the key's OK mark, the token's last use) queue for
  the writer: those that arrive while a commit runs share the next
  transaction, each under its own `SAVEPOINT`. Every caller waits for the
  commit that holds its write, so nothing is buffered in memory and a crash
  loses no counted usage. A served request is counted even when its client
  has hung up. Rate limits, bans and other key status changes are written
  directly.
- **Range reads come from the index.** `events_ts` holds every column the
  aggregates over a time range read (time, kind, key, service, app, cost),
  and `events_app` what a share's per service counts and an app's hidden
  key usage read. The overview's 24 hour counts and spend, each service's
  last day of requests, the usage report and the spend explanation read
  the index instead of looking up each event in the table. The usage
  report reads its range once and sums by day, service and app as it
  goes, so it no longer sorts every event of the range. The Getting
  started checklist asks only whether there was a request in 90 days and
  stops at the first.

  pool of `query_only` connections, one per CPU the process may use and at
  least four, so a slow Usage or overview query never holds up the requests
  behind it. In WAL mode a read sees every commit made before it starts, so
  a revoked token, paused share or disabled key is refused on the very next
  request. Hot queries keep their prepared statements per pool.
- **Cached hot reads, kept exact by the writer.** Every request reads its
  app token (with the app), its admission limits and its service. Those
  rows rarely change, so the store keeps them in memory
  (`internal/store/authcache.go`). Nothing in the cache expires on a timer:
  SQLite tells the store what the writer changes (`watch.go`). Its
  pre-update hook sees every row any statement, trigger or cascade inserts,
  updates or deletes. When a transaction that touched `apps`, `app_tokens`
  or `users` commits, the generation of the token and admission entries
  moves on; `services` or `peer_links` do the same for the service entries.
  The generation moves after the commit and before the write returns, and
  an entry keeps the generation taken before its read. So a request that
  starts after a revoke, a disable, a trash or a limit change reads the
  database again, whichever code path made the change. Callers get copies,
  unknown tokens are never cached, and an app's token count, which changes
  as its tokens expire, is kept only until the next expiry.
- **Group commit.** The small writes each request makes (the key's use
  count, its event, the app's usage counters, the key's OK mark, the token's
  last use, a lease's row and the claim of its outcome) queue for the
  writer: those that arrive while a commit runs share the next transaction,
  each under its own `SAVEPOINT`. The writes of one request that belong
  together are one job, committed or rolled back as a whole: a proxied
  request's event and the key's OK mark, and a lease's row, exclusive mark,
  usage and event. A lease report's claim is a compare and set: when it
  changes no row the job fails and the report gets 409. Every caller waits
  for the commit that holds its write, so nothing is buffered in memory and
  a crash loses no counted usage. A served request is counted even when its
  client has hung up. Rate limits, bans and other key status changes are
  written directly.
- **Picks read keys outside the service lock.** A pick reads its candidate
  keys before taking the service's lock, so picks on one service do not
  queue behind each other's reads; slots, pacing and the choice still run
  under it. `least_used` orders by stored usage and still reads under the
  lock.
- **Housekeeping writes in batches.** The prune deletes old events and leases
  1000 rows at a time, so requests get the writer between batches, then runs
  `PRAGMA optimize` to keep planner statistics current.
- **List pages read in bulk.** A dashboard or agent list makes the same few
  queries however many services and keys there are. The Keys page reads
  every key in one query (without the encrypted secrets) and fills in-flight
  counts, handovers and reveals (1000 keys a query) and twins for all of
  them at once. `secret_fp` has no index of its own, so twins come from one
  read of the keys whose secret more than one key holds, matched in memory.
  Key counts (`FillStats`) count each key as it is read; for up to 50
  services (one service's page, an app's `pool_status`) they read only those
  services' keys, their key sources' keys and their events. The service list
  counts every family's distinct keys in one query, the shared keys report
  picks each keyless service's source from the list it already read, the
  overview's day totals are one pass over the day's events, and the provider
  list counts services and keys in one pass instead of two subqueries per
  provider. `GET /api/v1/services` and the MCP `list_services`,
  `pool_status` and `whoami` fill stats only for the services the app may
  use.

## In memory state

Almost all state is in SQLite. The exception is **concurrency slots**
(`internal/pool/slots.go`): how many requests are in flight on each key and
each app, which leases hold a slot, and the wait queue of each busy service
(`fair.go`). Acnologia runs as a single instance, and on boot it rebuilds
lease slots from the open leases in the database (`RestoreLeases`). The
response cache (`internal/respcache`) and the circuit breakers also live in
memory and start empty, and so do the Assistant's running turns, the one time
app tokens waiting for their owner and the per thread request locks, which
are fields of the `Server` (`assistant.go`). Idempotency records and key affinities are in the

memory and start empty. Two caches hold no secret and no access decision:
`GET /api/openapi.json` is encoded once per process (the routes and their
docs never change while it runs) and each request swaps in its base URL, and
the provider list keeps what it shows of each spec (base URL, auth, defaults)
by a hash of the spec, so a spec is decoded again only when it changed. Idempotency records and key affinities are in the
database, so they survive a restart and do not depend on the cache.

## Waiting for a key

A service with a queue timeout (`queue_timeout_sec`) lets a request wait
when no key can take it now, instead of answering 503 at once. It waits
when every usable key is busy (at its concurrency limit, or at a rate limit
the provider publishes), and when a key is cooling down but its cooldown
ends before the queue timeout does: that key counts as soon free. A key
cooling down for longer, or exhausted, disabled or banned, is not waited
for, and the answer is 503 `no_key_available` with `Retry-After`.

The wait queue is per service and fair between apps. A freed slot wakes one
waiter, not all of them: the waiter of the app with the fewest requests in
flight on the service, then of the app woken longest ago, then the earliest
arrival; within one app, first in, first out. While anyone waits, a new
request queues behind them rather than taking the slot a wake is on its way
to, so one app's swarm cannot starve another app that sends a request now
and then. A woken waiter that still cannot use a key (it is bound to
another key, or a request without a queue timeout got there first) passes
the wake on, and each waiter tries once per freed slot, so a slot nobody can
use ends the chain. Waiters also wake on a timer: when a cooldown or a
published rate limit ends, and once a second to free the slots of expired
leases.

## Idempotency

A proxied POST, PUT, PATCH or DELETE with an `Idempotency-Key` header (or
the MCP `proxy_request` tool's `idempotency_key`) runs once. Its key is
scoped to the app, the token, the target and the request line, and stored
as a SHA-256 hash in the `idempotency` table. A GET, HEAD or OPTIONS ignores
the header: running it again does no harm, so nothing is stored for it.

1. Before any upstream call, the request inserts a pending row. Losing that
   insert means another request owns the key: 409 `idempotency_in_progress`
   with `Retry-After: 1`.
2. The owner stores its final answer (status, headers and body, encrypted)
   for 24 hours. A retry with the same body gets it back with
   `Idempotent-Replayed: true`, before the app's limits and without
   recording usage; another body gets 422 `idempotency_key_reused`.
3. A 408, 425, 429 or 5xx says nothing about the request, so it is not
   stored: the owner deletes its pending row and a retry runs again. So does
   a request that ends without an answer: the client hung up, no key was
   free, or the handler panicked.
4. An answer that ran but cannot be kept (an event stream, a body over
   4 MB, or any answer once the app's stored answers that have not expired
   reach 256 MB) is delivered once, and the row records that. A retry gets
   422 `idempotency_unreplayable` instead of running the request a second
   time.
5. A pending row left by a server that stopped mid request is taken over
   once it is older than 5 minutes, longer than the proxy waits for an
   upstream's answer headers. Within one process, an in-memory claim tells a
   request that runs now from such a leftover.

The key also pins the API key the pool picks, so a retry reaches the same
vendor account and the provider's own idempotency sees the same caller. All
of this works with the response cache off, and the cache's traffic never
evicts an idempotent answer.

## Key affinity

Some providers keep what a request creates (a prediction, an actor run, a
batch, an uploaded file) on the account that created it, and answer 404 to
any other account. A provider spec's `affinity` rules (see
[providers](providers.md#key-affinity)) say which requests create such a
resource, where its id is in the answer, and which later requests name it.
When a create succeeds, the proxy reads the ids from the answer while it
relays it and records each one against the key that served it, for 7 days.
A later request that names a recorded id must use that key: the pool picks
it alone (`pool.Request.Key`), waiting for its slot like any request. When
it cannot serve (cooling down past the queue timeout, disabled, deleted or
not allowed for the app), the answer is 503 `key_unavailable_for_resource`
rather than a 404 from another key. A refusal from that key (a 429) is
relayed as is. In a group or with provider rotation, a bound request goes
only to the member service that holds the binding, never on to another
member, whose keys are other accounts.

A caller can bind its own requests too: every request on a service that
carries the same `X-Acnologia-Key-Affinity` value (per app) uses one key,
for 30 minutes after the last answer. The header never reaches the
provider.

## Boot sequence

```mermaid
sequenceDiagram
    autonumber
    participant M as main
    participant C as config
    participant K as crypto
    participant S as store
    participant Cat as catalog
    participant P as pool
    participant W as worker
    participant H as HTTP server

    M->>C: load env (+ .env)
    M->>M: create data dir, chmod 0700
    M->>M: access password from env, or access-password file when required
    M->>K: master key from ACNOLOGIA_MASTER_KEY or data/master.key
    Note over K: generated only if the file does not exist
    M->>S: lock the data dir, open acnologia.db, apply schema and migrations, chmod 0600
    M->>S: fail jobs a stop left queued or running
    M->>S: compare meta.master_key_check
    alt key does not match the database
        M-->>M: refuse to start
    end
    M->>S: bootstrap superadmin from env (only if no users)
    M->>Cat: seed built in providers, load all specs
    M->>M: start AI builder (fail runs left over from a crash)
    M->>P: restore slots for open leases
    M->>W: start housekeeping, health, peer sync, sharing and refresh loops
    M->>H: listen on ACNOLOGIA_ADDR
    M->>H: and on ACNOLOGIA_FORWARD_PROXY_ADDR, when set
```

A restart costs little past opening the database. The catalog reads every
stored provider in one query without the service and key counts
(`ListProviderSpecs`), runs the backfills on those rows, and reads a
provider again only after a backfill wrote to it. Nothing slow runs as the
binary loads either: the embedded docs are rewritten on the first docs
request (`docsmd`), and the login timing equalizer is a fixed bcrypt hash
(`dummyHash` in `api/auth.go`), so `acnologia version`, `ctl` and `mcp`
start at once too.

Two checks stop the boot before anything opens: an access password shorter
than 12 characters, and `ACNOLOGIA_REQUIRE_ACCESS_PASSWORD=true` with no
password and no `access-password` file to fall back on. With no
`ACNOLOGIA_ADDR`, the server listens on `0.0.0.0:$PORT` when the host sets
`PORT`, and on `:8080` otherwise.

## Background work

`internal/worker` runs six loops, each in its own goroutine so a slow one
never holds up another.

| Loop | Interval | Does |
|---|---|---|
| Housekeeping | 30 s | Resets daily usage at UTC midnight, frees the slots of expired leases and reactivates exhausted keys whose quota reset time has passed. Every 10 minutes it also prunes expired sessions, leases older than 7 days that were reported or expired a week ago (a renewed lease still open keeps its row), events past `ACNOLOGIA_EVENT_RETENTION_DAYS`, and expired idempotency records and key affinities. |
| Health | 1 min tick | Re-checks keys whose last check is older than the interval (the one set in Settings, else `ACNOLOGIA_HEALTH_INTERVAL`); exhausted keys hourly. Skips disabled and banned keys, keys at their concurrency cap, providers without a health check, and hidden keys on services whose target is not trusted. |
| Peers | 10 min | Reads the manifest of every share another server gave this one: imports the providers of shared services this server lacks, adds new services, disables removed ones, and for handover links fetches, renews or deletes the sealed keys (`internal/peer`). |
| Sharing | 1 min | Deletes handed over keys whose lease ended without renewal (no network needed), ends shares whose timer ran out, and records lapsed handovers on the owner's side. |
| Refresh | 1 min tick | Asks the provider refresh whether a scheduled run is due and starts it in the background (`internal/refresh`). A run checks providers one by one and stops at its budget. |
| Endpoint stats | 1 min | Folds the proxy events written since the last pass into `endpoint_stats`, matching each path to the catalog's templates, at most 100,000 events a pass (a backlog catches up over the next passes). One transaction per batch of 2,000 holds the writer briefly. Readers cache the 7 day view for 30 seconds. |

Webhook delivery runs on its own goroutine too (`internal/notify`), started at
boot next to the worker. Each webhook gets its own delivery goroutine and a
queue of 64 events, so a receiver that fails or hangs delays only its own
alerts; a full queue drops new events for that webhook with a log line. A
delivery that fails with a network error, a 5xx or a 429 is retried after 2
and then 10 seconds. When a webhook is deleted or turned off, its worker
stops at the next event and drops what it had queued.

On SIGINT or SIGTERM the server stops accepting connections, lets requests in
flight finish (so their usage and events commit), waits for the worker loops,
webhook delivery and a running provider refresh, and only then closes the
database. All of this shares one 15 second budget; requests still open when
it runs out are closed. A second signal ends the process at once. The
platform's stop timeout must be longer than the drain, 20 seconds or more:
see [Stop timeout](deploy.md#stop-timeout).

## Build and packaging

```mermaid
flowchart LR
    Web["web/ (Vite build)"] -->|"server/internal/webui/dist"| Embed["go:embed"]
    LLMS["docs/llms.txt,<br/>llms-full.txt"] -->|"make llms"| Embed2["internal/llmstxt"]
    MD["README.md, docs/*.md,<br/>screenshots"] -->|"make llms"| Embed3["internal/docsmd"]
    Embed --> Bin["bin/acnologia<br/>(static, CGO off)"]
    Embed2 --> Bin
    Embed3 --> Bin
    Bin --> Img["Docker image<br/>distroless, nonroot"]
```

`make build` runs `make web` and `make llms`, then builds `bin/acnologia` with
`CGO_ENABLED=0` (the SQLite driver is pure Go). The Dockerfile does the same
in stages: the dashboard with Node, the binary with Go, then a distroless
nonroot image with `ACNOLOGIA_DATA_DIR=/data`. The image declares no volume:
Compose and hosts such as Railway mount their own at `/data`. On Windows,
`scripts/build.ps1` does the same build without make (see
[development](development.md#windows)).

After the Vite build, `web/scripts/precompress.mjs` writes `.br` and `.gz`
copies of the hashed scripts and styles under `assets/`, and they are
embedded with them. The server sends the copy the browser accepts, or the
plain file for a Range request or a browser that accepts neither, with
`Vary: Accept-Encoding`. Caching follows the file:

| File | `Cache-Control` | Revalidation |
|---|---|---|
| `assets/*` (content hashed names) | `public, max-age=31536000, immutable` | none needed |
| other static files (the mark, icons, the video) | `public, max-age=3600` | strong `ETag` from the content, `304` on a match |
| the app shell (`index.html`, every page route) | `no-cache` | strong `ETag`, `304` on a match |

While the access password lock is on, a locked browser gets `no-store` on all
of them instead.

### What the dashboard loads and polls

The main chunk holds the shell every page needs (React, React Aria, the
layout, the access gate, not found). Each page is its own chunk
(`web/src/lazyPage.tsx`), and `main.tsx` fetches the one for the address
being opened before the first render. Code most visits never use stays out
of the main chunk:

- Sign in and first run setup are page chunks too, so a signed in browser
  never downloads them. `/login` is preloaded like any other page.
- The toast stack's view (cards and `motion`) is a chunk the app's
  `Toaster` loads right after the first render. `toast()` only writes to the
  store in `components/base/toast/toast.tsx`, so toasts fired before it
  arrives wait in the store and show when it does. If the chunk fails to
  load, toasts stay silent rather than the page showing the update screen.
- The Usage page starts fetching its spend chart (recharts) when its own code
  loads and draws a skeleton of the same height until it lands, so the tiles
  and tables never wait on the chart.

Pages that stay open poll, and the stores keep what did not change:

- The key lists (Keys page, service page) and the key drawer poll every 4s.
  The stores swap a fresh row for the object they already hold when the two
  are equal field for field (`web/src/lib/reuse.ts`), and keep the list
  itself when nothing changed, so a poll that changed nothing renders
  nothing. What is shown is always exactly the latest answer.
- The Activity feed reads the newest 200 events in full when it opens or its
  filter changes. Its 10s refresh then asks only for events after the newest
  one it holds (`after_id`, oldest first) and puts them on top. It reads in
  full again when a refresh returns a full page (more arrived than it holds)
  and at least once a minute, which also picks up what the server now says
  about events already shown: a key hidden since, a renamed key, events
  retention removed. Each request is still filtered and masked for the
  caller by `listEvents`.
- Times shown relative to now ("4m ago", a cooldown countdown) read a shared
  clock (`liveClock` in `web/src/hooks/useNow.ts`) through `useNowText`, so
  each tick renders only the text that changed. The Keys page, the service
  page and the key drawer render again on a tick only when their own logic
  changes: a cooldown ending, or a key turning "unused 7 days".

## Deployment shape

```mermaid
flowchart LR
    Internet((clients)) --> TLS["reverse proxy<br/>(TLS)"]
    TLS --> C["acnologia :8080"]
    C --> V[("/data volume<br/>acnologia.db, master.key")]
    C --> Up["provider APIs"]
```

Run one instance per data directory: the concurrency slots are in memory, so a
second replica would not see the first one's in-flight requests. Put it
behind TLS, set `ACNOLOGIA_SECURE_COOKIES=true` and
`ACNOLOGIA_TRUST_PROXY_HEADERS=true`, and keep the master key out of the data
volume (set `ACNOLOGIA_MASTER_KEY` from a secret store) so a copy of the
volume alone does not reveal stored keys. Any server reachable from the
internet should also set `ACNOLOGIA_ACCESS_PASSWORD`.

See also: [request flows](flows.md), [security model](security.md),
[provider specs](providers.md).
