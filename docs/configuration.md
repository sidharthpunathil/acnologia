# Configuration

Acnologia reads its settings from environment variables when it starts. It
also loads a `.env` file from the working directory if there is one; a
variable already set in the environment wins over the file.
[`.env.example`](../.env.example) lists the common ones with comments.

Superadmins and admins can see what the server is running with under
Settings: every variable below with its effective value (the default when
unset), and for secrets only whether they are set, never the value. A few
settings live in the database instead and change there without a restart:
the AI models and prices, the offer refresh, and how often keys are health
checked (see [Health checks](#health-checks)).

Booleans take `true` or `false` (also `1`, `0`, `t`, `f`). A value that does
not parse falls back to the default.

## Server settings

### Network and URLs

| Variable | Default | What it does |
|---|---|---|
| `ACNOLOGIA_ADDR` | `:8080` | Listen address. When unset and the host sets `PORT` (Railway, Render, Fly), the server listens on `0.0.0.0:$PORT`. |
| `ACNOLOGIA_PUBLIC_URL` | empty | Base URL for links the server writes: the MCP endpoint shown on the Apps page and the `acn login` approval link. It is also the URL this server announces to other servers, in `/.well-known/acnologia` and in every share invite it makes. When empty, sharing uses the URL a superadmin saved on the Sharing page, else the request host. Set it on any server that shares, so invites never carry an internal address. |
| `ACNOLOGIA_SECURE_COOKIES` | `false` | Mark cookies `Secure`. Set `true` behind HTTPS. Requests that reach the server over TLS directly get `Secure` cookies either way. |
| `ACNOLOGIA_TRUST_PROXY_HEADERS` | `false` | Take the client IP from the proxy headers instead of the socket. It reads `X-Forwarded-For` from the right: the entry `ACNOLOGIA_TRUSTED_PROXY_HOPS` from the end, which your own proxy wrote. Entries further left, `True-Client-IP` and `X-Real-IP` come from the client and are ignored, so a client cannot pick its address to dodge the per address rate limits (sign in, lock screen, CLI sign in, invites, claim links). A value that is no IP address, or a chain shorter than the hop count, leaves the socket address. Turn it on only behind a proxy that appends to or overwrites `X-Forwarded-For`. Behind a proxy with it off, every client shares one budget; the server logs a warning when it sees `X-Forwarded-For` while the setting is off. |
| `ACNOLOGIA_TRUSTED_PROXY_HOPS` | `1` | How many proxies you run in front of the server, each appending to `X-Forwarded-For`. With one (Caddy, nginx, Railway's edge) the last entry is the client. With a CDN in front of that proxy, set `2`. Values below 1 read as 1. Only used with `ACNOLOGIA_TRUST_PROXY_HEADERS=true`. |
| `ACNOLOGIA_CLIENT_IP_HEADER` | empty | One header your edge sets to the client IP itself, such as `Fly-Client-IP` or `CF-Connecting-IP`. When set, that header alone is read and `X-Forwarded-For` is not. Name it only if the edge overwrites it on every request; a header the client can send would let it pick its address. Only used with `ACNOLOGIA_TRUST_PROXY_HEADERS=true`. |

### Data and encryption

| Variable | Default | What it does |
|---|---|---|
| `ACNOLOGIA_DATA_DIR` | `./data`; `%LocalAppData%\Acnologia` on Windows | Holds `acnologia.db` (plus WAL files), `master.key` when no env key is set, a generated `access-password`, and `acnologia.lock`, which the running server holds: a second server on the same data dir refuses to start. Created with mode 0700. Windows ignores the mode and relies on the folder's ACL, see [Windows](#windows). |
| `ACNOLOGIA_MIGRATION_BACKUP` | `true` | Before an upgrade changes the schema of an existing database, copy it to `acnologia.db.pre-v<from>-to-v<to>.bak` in the data dir (owner only) and keep the last three. A new database is never copied. `false` upgrades without a copy. See [Upgrading](#upgrading). |
| `ACNOLOGIA_MASTER_KEY` | empty | 32 bytes, base64 or hex, that encrypt stored keys. Generate one with `acnologia gen-master-key`. When empty, `master.key` in the data dir is used, or created on first boot. |
| `ACNOLOGIA_BOOTSTRAP_EMAIL`, `ACNOLOGIA_BOOTSTRAP_PASSWORD` | empty | Create the first superadmin on boot instead of through the setup screen. Used only while there are no users. |
| `ACNOLOGIA_BOOTSTRAP_TOKEN` | empty | An admin API token you make (`acnadm_` and at least 32 more characters, such as `acnadm_$(openssl rand -hex 24)`). When the bootstrap email and password create the first superadmin, its hash is stored as that user's admin scope token, so CI and agents can drive a fresh server with no browser (see [CLI, a fresh server](cli.md#a-fresh-server-with-no-browser)). A server that already has users ignores it and logs a notice; without the email and password it is ignored with a warning. A malformed token stops the server from starting. The token is never logged. |

### Locking a public deploy

Details in [Access password](#access-password) below.

| Variable | Default | What it does |
|---|---|---|
| `ACNOLOGIA_ACCESS_PASSWORD` | empty | Locks the whole site behind one shared password, in front of the user accounts. At least 12 characters; a shorter one stops the server from starting. Unset, nothing changes. |
| `ACNOLOGIA_REQUIRE_ACCESS_PASSWORD` | `false` | When `true`, a public deploy can never come up unlocked: with no password set, one is generated into `access-password` in the data dir (or read from there on later boots) and the log says where to find it. |
| `ACNOLOGIA_ACCESS_SIGNS_IN` | `true` | With an access password, that password is the whole login: unlocking signs the browser in as the owner (the first superadmin), with no email form, and signing out locks it again. Set `false` to keep separate accounts behind the lock. |
| `ACNOLOGIA_ACCESS_TTL` | `30d` | How long a browser stays unlocked before the lock screen asks again. Days (`7`, `7d`, `0.5d`) or a Go duration (`12h`). The lock screen states the value. Shortening it also cuts off browsers unlocked longer ago than the new value. Zero, negative or malformed values fall back to 30 days. |

### Keys and traffic

| Variable | Default | What it does |
|---|---|---|
| `ACNOLOGIA_HEALTH_INTERVAL` | `6h` | How often each key is re-checked with its provider, as a Go duration. `0` or `off` turns background checks off. An interval saved under Settings wins over it, see [Health checks](#health-checks). |
| `ACNOLOGIA_EVENT_RETENTION_DAYS` | `30` | How long request events are kept. `0` or less keeps them forever. |
| `ACNOLOGIA_MAX_BODY_MB` | `50` | Largest proxied request body. Bodies are buffered in memory up to this size. The bodies held at once are capped too: 8 times this value for the server (at least 256 MB) and 4 times for one app (at least 64 MB). Past that a request gets 503 `proxy_bodies_busy` before its body is read. |
| `ACNOLOGIA_CACHE_MB` | `64` | Memory for cached GET responses and idempotent replays. `0` turns caching off. |
| `ACNOLOGIA_DAILY_SPEND_CEILING_USD` | `0` (none) | Server-wide spend ceiling for one UTC day, in US dollars. Once every app together reaches it (by the estimated cost of their calls), every app is refused with 503 `server_spend_ceiling` until midnight UTC. A value saved under Settings wins over it, see [Daily spend ceiling](#daily-spend-ceiling). |
| `ACNOLOGIA_WEBHOOK_ALLOW_PRIVATE` | `false` | Let webhooks reach private, loopback and link-local addresses, for a receiver on your own network. |
| `ACNOLOGIA_EGRESS_ECHO_URL` | `https://www.cloudflare.com/cdn-cgi/trace` | URL the egress proxy test calls to learn the proxy's public IP. |

### Forward proxy

Apps can set Acnologia as their `HTTPS_PROXY` / `HTTP_PROXY` and call provider
URLs as they are; see [API](api.md#forward-proxy). Not to be confused with
two other things: an egress proxy (Settings, Egress) and the server's own
`HTTPS_PROXY` / `HTTP_PROXY` / `NO_PROXY` environment both carry
Acnologia's outbound calls to providers, while the forward proxy takes
calls in from apps. Proxy mode is the `/proxy/{service}` route.

| Variable | Default | What it does |
|---|---|---|
| `ACNOLOGIA_FORWARD_PROXY_ADDR` | empty | A second listener for the forward proxy, such as `:8888`. It speaks plain HTTP and TLS on the same port, so both `http://` and `https://` proxy URLs work (TLS uses a certificate from the proxy CA for the proxy's name or IP). Empty: the main port still answers `CONNECT` and absolute URL requests, which is enough when nothing sits in front of Acnologia (local, a VPS). Behind an HTTPS edge such as Railway's, `CONNECT` does not pass, so set this and expose the port (a Railway TCP proxy). Requests on this port keep the socket's address as the client IP even with `ACNOLOGIA_TRUST_PROXY_HEADERS` on, since a TCP proxy writes no `X-Forwarded-For` and the header there is the client's own. |
| `ACNOLOGIA_FORWARD_PROXY_URL` | empty | The proxy address apps should use, shown in the dashboard, `GET /api/v1/proxy` and `acn proxy env`, such as `http://x.proxy.rlwy.net:12345`. Empty: the host of `ACNOLOGIA_PUBLIC_URL` on the `ACNOLOGIA_FORWARD_PROXY_ADDR` port, else `ACNOLOGIA_PUBLIC_URL` itself. |
| `ACNOLOGIA_FORWARD_PASSTHROUGH` | `true` | Let the forward proxy carry HTTPS to hosts that are no service as a blind tunnel (no key, not opened), to public addresses on port 443 or 8443, so an app can send all its traffic through it. A share's token and a read-only token never get it. `false`: other hosts get 403 `not_a_service`, and apps list them in `NO_PROXY`. |

The forward proxy's CA is made on first use and stored encrypted with the
master key, so it survives restarts and is the same on every boot. Apps
download it from `GET /api/v1/proxy/ca.pem`; rotate it with
`POST /api/admin/forward-proxy/ca/rotate` (see
[security](security.md#the-forward-proxy)).

On Railway, for example:

```bash
ACNOLOGIA_FORWARD_PROXY_ADDR=:8888
# after adding a TCP proxy for port 8888 in the service's networking settings
ACNOLOGIA_FORWARD_PROXY_URL=https://x.proxy.rlwy.net:12345
```

Over the internet, prefer an `https://` proxy URL so the app token in it is
not sent in clear. Node, curl and Python `requests` support HTTPS proxies;
the client must trust the Acnologia CA for that connection too (curl:
`--proxy-cacert`).

### AI features

| Variable | Default | What it does |
|---|---|---|
| `ANTHROPIC_API_KEY` | empty | Turns on the AI features: the provider builder, Fill with AI, the Assistant and the offer refresh. Everything else works without it. |
| `ACNOLOGIA_AI_MODEL` | `claude-opus-5-5` | Fallback model for the AI features. The models a superadmin picks under Settings, AI (a default, plus optional per feature models for the Assistant, the provider builder, Fill with AI, chat summaries and offer refresh) win over it and need no restart. With neither set, Acnologia uses `claude-opus-5-5`. |
| `ACNOLOGIA_CHAT_COMPACT_TOKENS` | `0` | Prompt size, in tokens, at which an Assistant chat summarizes its older messages. `0` means 60% of the Assistant model's context window (600,000 tokens for current models, 120,000 for 200K models), so it follows the model when that changes. |
| `GITHUB_TOKEN` | empty | Lets the AI builder read GitHub with a higher rate limit. Use a fine grained, public read only token. |

### Landing page

| Variable | Default | What it does |
|---|---|---|
| `ACNOLOGIA_GITHUB_REPO` | `sidharthpunathil/acnologia` | The `owner/name` repository whose star count the landing page shows next to its GitHub link, so a fork can point at its own. A value that is not `owner/name` is ignored. The server asks GitHub anonymously and caches the answer for an hour (ten minutes when there is no count, such as for a private repository). |

### Health checks

Background checks run every `ACNOLOGIA_HEALTH_INTERVAL` unless a superadmin
saves another interval under Settings: `off`, `15m`, `30m`, `1h`, `6h`,
`12h`, `24h` or `7d`. The saved value is stored in the database, wins over
the environment, applies within a minute without a restart, and is audit
logged as `settings.health_interval`. Clearing it (an empty `interval`
through the API) goes back to the environment's value. Admins can see the
interval and where it comes from; only superadmins change it. The API is
`GET` and `PUT /api/admin/health/settings`.

While checks are on, exhausted keys are re-checked at least hourly so they
return as soon as their quota resets. Keys that are disabled or banned,
keys of providers without a health check, hidden keys of an untrusted
service are never checked in the background, and a key at its concurrency
limit waits for the next pass.

### Daily spend ceiling

The ceiling caps what the whole server spends in a UTC day, across every
app. Admission adds up the day's recorded cost of every app plus the
requests already admitted and still running, and refuses a request whose
estimated cost would take the total past the ceiling. The refusal is 503
`server_spend_ceiling` with `reset_at` (the next midnight UTC) and a
`Retry-After`. The estimate is the same one app budgets use: the service's
`cost_per_request` or its provider's price, so a service with no known
price counts as free.

`ACNOLOGIA_DAILY_SPEND_CEILING_USD` sets it. A superadmin can save another
value under Settings, which is stored in the database and wins over the
environment: a dollar amount, `0` to turn the ceiling off, or `null` to go
back to the environment's value. Changes apply at once and are audit
logged as `settings.spend_ceiling`. Admins can read the ceiling, where it
comes from and what the server spent today with
`GET /api/admin/settings/spend-ceiling`; only superadmins `PUT` it.

### Command line and tests

The command line tools, the installers and one test read these. The server
ignores them.

| Variable | Default | What it does |
|---|---|---|
| `ACNOLOGIA_URL`, `ACNOLOGIA_TOKEN` | empty | `acn` and `acnologia ctl`: with both set, use this server and admin token for one command instead of the saved one (for CI). `acnologia mcp` reads them too, as the base URL (default `http://localhost:8080`) and the token: an app token (`acn_...`) bridges to `/mcp`, an admin token (`acnadm_...`) to the control MCP at `/mcp/control`. `acn mcp` uses them the same way, else the saved server. See [Command line](cli.md#connect-claude). |
| `ACNOLOGIA_CTL_CONFIG` | `acnologia/ctl.json` in the user config folder | `acn`: where the saved servers live. |
| `ACNOLOGIA_ACCESS_PASSWORD` | empty | `acn` and `acnologia ctl` send it as `X-Acnologia-Access`, only to the server it belongs to (`ACNOLOGIA_ACCESS_URL`, or else `ACNOLOGIA_URL`) and never across a redirect to another origin. Rarely needed, since an admin token passes the lock on its own. |
| `ACNOLOGIA_ACCESS_URL` | `ACNOLOGIA_URL` | `acn` and `acnologia ctl`: the server `ACNOLOGIA_ACCESS_PASSWORD` is for, when that is a saved server rather than `ACNOLOGIA_URL`. With neither set, the password is not sent. |
| `ACN_APP_TOKEN` | empty | `acn run`: the app token for the forward proxy when `--token` is not given. |
| `ACN_APP_TOKEN_URL` | `ACNOLOGIA_URL` | `acn run`: the server `ACN_APP_TOKEN` belongs to. With neither set, the token goes only to the one saved server; with several saved, `acn run` asks for this or `--token`. |
| `ACN_VERSION`, `ACN_INSTALL_DIR` | newest `cli-v*` release; `/usr/local/bin` or `~/.local/bin` (`%LocalAppData%\Programs\acn` on Windows) | `install.sh` and `install.ps1`: pin a release and pick the install folder. |
| `ACNOLOGIA_LIVE_PROVIDERS` | empty | Set to `1` to let `go test ./internal/providers` call the real LLM provider APIs with no key (see [providers](providers.md)). |

## Per service settings

Set these in the dashboard (service settings) or with `PATCH
/api/admin/services/{id}`. A new service takes its defaults from the
provider spec.

| Field | Range | Meaning |
|---|---|---|
| `base_url` | http(s) URL | Where the proxy and health checks send requests. A change by anyone but a superadmin pauses hidden keys (see [security](security.md#hidden-keys-admins-operate-but-never-read-them)). |
| `auth_type`, `auth_name` | `query`, `header`, `bearer` | Where the key goes: a query parameter, a header, or `Authorization: Bearer`. |
| `strategy` | `round_robin`, `fill_first`, `least_used`, `most_quota`, `random`, `sequential` | How the next key is chosen. `sequential` uses one key until it is out of quota, banned or disabled, and never spreads requests over keys. Leases there are never exclusive and run at most 5 minutes at a time. The key in use is the service's, whatever the request: one tied to another key (a job created on it) gets 503 `key_unavailable_for_resource`, and an app that may not use the current key (restricted to other apps, or hidden from it) gets none until that key is done. |
| `cooldown_sec` | 1 to 86400 | Base cooldown after a rate limit, doubled per consecutive failure, capped at one hour. |
| `max_attempts` | 1 to 20 | Keys the proxy tries before giving up. |
| `max_concurrency` | 0 to 1000 | Default in-flight requests per key; 0 is unlimited. A key can override it. A key another service uses through its key source keeps the stricter of its owner's and the borrower's cap, and its owner's provider's published rate limits, whichever service picks it. |
| `queue_timeout_sec` | 0 to 300 | How long a proxied request waits for a free slot. |

## Webhook events

Webhooks are set up on the Webhooks page or with `POST
/api/admin/webhooks`. A webhook gets the events it lists, or every event
when it lists none, apart from `key.cooling` and `job.done`: those come
often, so a webhook gets them only when it lists them. Every event is also
kept in the event list (for `ACNOLOGIA_EVENT_RETENTION_DAYS`) and sent on the
[event streams](api.md#event-streams).

| Event | When |
|---|---|
| `key.invalid` | The provider rejected a key. |
| `key.banned` | The provider suspended the account behind a key. |
| `key.exhausted` | A key ran out of quota. |
| `key.recovered` | A bad or exhausted key works again. |
| `key.cooling` | A key started resting after a rate limit. `data.until` says until when. Once per rest; resting keys are looked for every 15 seconds, so a rest shorter than that may not be reported. |
| `quota.low` | A key has less than 10% of its quota left. |
| `pool.empty` | A request found no usable key in a service. |
| `service.down`, `service.up` | A provider kept failing and gets no traffic, or answers again. |
| `app.limit` | An app reached a request limit or budget. |
| `app.limit_near` | An app used 80% of a request limit or budget. Once per limit and day (daily limits) or month (monthly ones); `data` has `limit`, `period`, `used`, `max` and `percent`. |
| `share.expiring` | A share's timer ends within 24 hours, and again within 1 hour; `data.within` is `24h` or `1h` and `data.ends_at` the end. Once each per end time, so extending a share brings new warnings. |
| `share.created`, `share.redeemed`, `share.paused`, `share.resumed`, `share.revoked`, `share.updated`, `share.expired` | A share to another server or a person changed. |
| `share.handover`, `share.handover_wiped`, `share.revoke_push` | Keys were handed over to another server, deleted there, or the delete request's result. |
| `share.claim_link`, `share.claimed`, `share.revealed` | A share with a person: a new claim link, a claim, a key shown (ids only). |
| `peer.handover_received`, `peer.handover_wiped` | Another server handed keys over to this one, or they were deleted here. |
| `provider.offers_changed` | The provider refresh published new offers, prices or limits. |
| `job.done` | A background job finished, done or failed; `data` has `job_id`, `kind`, `status` and `status_url`. |

The same event about the same key, service or app is sent at most once per
10 minutes. Share, peer, provider and job events are never held back this
way. `app.limit_near` and `share.expiring` are remembered in the database,
so a restart does not send them again. Hidden keys never produce events.

## Running

```sh
# from source
make build
ACNOLOGIA_DATA_DIR=./data ./bin/acnologia

# Docker
cp .env.example .env
docker compose build
docker run --rm acnologia:latest gen-master-key   # paste into ACNOLOGIA_MASTER_KEY in .env
docker compose up -d
```

Open http://localhost:8080; the first visit creates the superadmin. The
container runs as a nonroot user and keeps its data in `/data`. Compose
mounts a named volume there; the image declares none, so hosts such as
Railway can mount their own. With `ACNOLOGIA_MASTER_KEY` unset, a key is
generated into `/data/master.key` on first boot.

Put it behind TLS (Caddy, Traefik, Cloudflare Tunnel) and set
`ACNOLOGIA_SECURE_COOKIES=true`. Behind a reverse proxy, also set
`ACNOLOGIA_TRUST_PROXY_HEADERS=true`, or every client shares one sign in
rate limit.

Acnologia keeps itself out of search results whether or not the access
password is set: every response carries `X-Robots-Tag: noindex, nofollow,
noarchive, nosnippet`, `/robots.txt` disallows everything, the page carries
a robots meta tag, and pages cannot be framed.

## Windows

The server is a single `acnologia.exe` with no runtime dependencies (the
SQLite driver is pure Go). Download `acnologia_windows_amd64.zip` or
`acnologia_windows_arm64.zip` from the
[releases](https://github.com/sidharthpunathil/acnologia/releases), or build
it with `.\scripts\build.ps1` (see [development](development.md#windows)).
Docker Desktop runs the Linux image as on any other host.

**Data dir.** Without `ACNOLOGIA_DATA_DIR`, the data lives in
`%LocalAppData%\Acnologia` (for example
`C:\Users\you\AppData\Local\Acnologia`), not in `.\data`, because a service
or a Scheduled Task starts in `C:\Windows\System32`. Windows ignores Unix
file modes, so the 0700 and 0600 the server asks for do nothing there: the
database, `master.key` and `access-password` are protected by the folder's
ACL. Keep the data dir inside the profile of the account that runs the
server (its `AppData` is readable only by that account, SYSTEM and
administrators), or lock a custom folder down yourself:

```powershell
icacls D:\acnologia /inheritance:r /grant:r "${env:USERNAME}:(OI)(CI)F" "SYSTEM:(OI)(CI)F" "Administrators:(OI)(CI)F"
```

Paths take backslashes as they are, in the environment or in `.env`, with
or without quotes: `ACNOLOGIA_DATA_DIR=D:\acnologia\data`. A `.env`,
`access-password` or `master.key` saved by Notepad (CRLF line endings, or a
byte order mark) reads the same as one written on Linux. Set a variable for
one PowerShell session with `$env:ACNOLOGIA_ADDR = "127.0.0.1:8080"`, or for
your account with `setx ACNOLOGIA_ADDR 127.0.0.1:8080`.

**Stopping.** Ctrl+C stops the server cleanly: it gives in flight requests
and background work up to 15 seconds, then closes the database. A second
Ctrl+C stops it at once. Closing the console window,
signing out and shutting down start the same shutdown, but Windows ends the
process after about 5 seconds.

**Running in the background.** `acnologia.exe` is a console program, not a
native Windows service, so `sc.exe create` on its own fails with error 1053.
Use one of these:

- **NSSM** ([nssm.cc](https://nssm.cc)) wraps it as a service and stops it
  with Ctrl+C:

  ```powershell
  nssm install Acnologia C:\Acnologia\acnologia.exe
  nssm set Acnologia AppDirectory C:\Acnologia
  nssm set Acnologia AppEnvironmentExtra ACNOLOGIA_DATA_DIR=C:\ProgramData\Acnologia ACNOLOGIA_ADDR=127.0.0.1:8080
  nssm start Acnologia
  ```

  A service runs as LocalSystem by default, whose `%LocalAppData%` is under
  `C:\Windows\System32\config\systemprofile`, so set `ACNOLOGIA_DATA_DIR`
  explicitly and restrict that folder with `icacls` as above (or run the
  service as a dedicated user with `nssm set Acnologia ObjectName`).

- **A Scheduled Task** that starts at logon, as your own user, with no extra
  tools:

  ```powershell
  $action = New-ScheduledTaskAction -Execute "C:\Acnologia\acnologia.exe" -WorkingDirectory "C:\Acnologia"
  $trigger = New-ScheduledTaskTrigger -AtLogOn -User $env:USERNAME
  $settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit 0 -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1)
  Register-ScheduledTask -TaskName Acnologia -Action $action -Trigger $trigger -Settings $settings
  ```

  Put settings in `C:\Acnologia\.env` (it is read from the working
  directory). The data goes to your `%LocalAppData%\Acnologia`.

- **sc.exe** works only through a wrapper that speaks the service protocol,
  such as NSSM or WinSW; point `sc.exe create ... binPath=` at the wrapper,
  not at `acnologia.exe`.

Allow the port through Windows Defender Firewall only if other machines
need to reach it. For local use, bind to `127.0.0.1:8080`.

## Access password

An instance reachable from the internet should set `ACNOLOGIA_ACCESS_PASSWORD`
(and `ACNOLOGIA_REQUIRE_ACCESS_PASSWORD=true`). Every visitor then sees a lock
screen before setup, sign in or any data. By default that password is the
whole login: unlocking signs you in as the owner. Set
`ACNOLOGIA_ACCESS_SIGNS_IN=false` to keep separate user accounts behind it, so
each person still signs in with an email and password after unlocking.

- **Locked:** the dashboard API (`/api/*`, including `/api/auth/*` setup and
  sign in), the docs markdown and images (`/docs/*.md`, `/docs/assets/*`),
  `/llms.txt`, `/llms-full.txt`, and any request that is not a GET or HEAD.
  A locked API call gets `401 {"error":{"code":"locked"}}`; a page navigation
  gets the app, which shows the lock screen. A route not listed as open is
  locked, including any added later.
- **Open:** the app shell and its static files (they carry no data),
  `/healthz`, `/robots.txt`, `/api/gate*`, `/api/public/github` (the landing
  page's star count), `/.well-known/acnologia` and the server to server
  routes under `/api/peer/v1/` (they need an invite or a share token, see
  [sharing](api.md#sharing-between-servers)), a person's claim link routes
  under `/api/claim/v1/` (they need a claim code), the CLI sign in's
  `POST /api/cli/device` and `POST /api/cli/device/token` (useless until a
  signed in person approves), and the consumer routes `/proxy/*`,
  `/api/v1/*` and `/mcp`, which need an app token of their own. Apps and MCP
  clients keep working unchanged. A path with `.` or `..` segments, or one
  whose escaped form differs from the open prefix, never counts as open.
- **Admin API tokens:** a request with a valid `Authorization: Bearer
  acnadm_...` passes the lock without the password, so `acn` and CI need
  only their token. A wrong, expired or revoked token does not, and an app
  token (`acn_`) never opens a dashboard route.
- **Browsers:** the lock screen posts the password to `POST /api/gate/unlock`
  and gets an `acnologia_gate` cookie (HttpOnly, SameSite=Lax, Secure under
  `ACNOLOGIA_SECURE_COOKIES` or TLS) that lasts `ACNOLOGIA_ACCESS_TTL` (30
  days by default). It holds an issue time and an HMAC keyed by the master
  key and the password, never the password, and the server refuses one
  older than the TTL whatever the browser keeps. Nothing is stored server
  side, so a restart signs nobody out; changing the password or the master
  key signs every browser out. "Lock this browser" in the account menu calls
  `POST /api/gate/lock`, which locks only that browser. `GET /api/gate`
  answers `{"required": bool, "locked": bool, "password_only": bool,
  "unlock_ttl_sec": int}`.
- **Wrong guesses:** 5 a minute and 50 a day per client address (an IPv6
  address counts by its /64), then `429` with `retry_after_sec`. A wrong
  `X-Acnologia-Access` header counts the same as a wrong lock screen guess,
  and a limited address is refused even with the right password. Across all
  addresses, 20 wrong guesses a minute pause guessing for the rest of that
  minute, which bounds a guesser that rotates addresses without locking the
  owner out for a day. A browser that unlocked before keeps an
  `acnologia_gate_known` cookie (a year, MACed like the gate cookie, and it
  opens nothing), and an unlock that carries a valid admin API token counts
  the same: both skip that global pause, so a flood cannot keep the owner
  out, but their own per address limit still applies. Lock and sign out
  leave the known cookie in place. Behind a reverse proxy set
  `ACNOLOGIA_TRUST_PROXY_HEADERS=true`, or every client shares the proxy's
  address and so one budget.
- **Scripts:** send the password in the `X-Acnologia-Access` header on every
  dashboard call. It is compared in constant time, and the right value never
  counts against the limit:

  ```sh
  curl -H "X-Acnologia-Access: $ACNOLOGIA_ACCESS_PASSWORD" \
       -H "Authorization: Bearer acnadm_..." https://key.example.com/api/admin/services
  ```

  `acnologia ctl` sends it for you when `ACNOLOGIA_ACCESS_PASSWORD` is set in
  its environment, only to the server in `ACNOLOGIA_ACCESS_URL` or
  `ACNOLOGIA_URL`. The proxy strips the header, so it never reaches a
  provider.

The password and the gate cookie are never logged, and the redactor scrubs
the password if it turns up in a log line, event or prompt.

## Backups

With Docker Compose, back up the data volume. Otherwise back up
`acnologia.db` (with its `-wal` file, or after a clean shutdown) **and** the
master key, separately. Without the master key the stored keys cannot be
decrypted, and Acnologia refuses to start against a database with a
different key.

A superadmin can also take a backup while the server runs, without stopping
it: **Settings, Version and backup, Download**, `acn backup [-o file]`, or
`POST /api/admin/backup`. The server copies the database in one consistent
step (SQLite `VACUUM INTO`, into a scratch file in the data directory that is
deleted once sent) and streams it as `acnologia-backup-<date and time>.db`.
The copy leaves out dashboard sessions. It never holds the master key: the
keys in it stay encrypted, so restoring it needs the same
`ACNOLOGIA_MASTER_KEY`. Keep the two apart. To restore, stop the server, put
the file in the data directory as `acnologia.db` (removing any old `-wal` and
`-shm` files), and start it with the same master key.

The control MCP's `acnologia_backup_database` tool cannot send a file, so it
writes the copy on the server under `<data dir>/backups/` and answers with its
path and size. Copy it off the server, and delete old copies there once you
have them elsewhere.

## Trash

Deleted keys, services and apps go to a trash for 7 days before the server
deletes them for good (it checks every 10 minutes). Restore them from
**Settings, Trash**, `acn trash restore <id>`, the control MCP's
`acnologia_restore_trash`, or `POST /api/admin/trash/{id}/restore`. A
superadmin can delete one for good sooner. Services and keys that came from
another server skip the trash, since that server owns them. See
[the API](api.md#dry-runs-idempotency-and-the-trash).

## Upgrading

Migrations run automatically on start, all in one transaction: an upgrade
that fails or is interrupted leaves the database as it was, and the next
start runs it again. The database records its schema version, shown by
`acn version --server` and `GET /api/admin/version`. Before an upgrade
changes the schema, the server copies the database to
`acnologia.db.pre-v<from>-to-v<to>.bak` in the data dir, logs the path and
keeps the last three copies (`ACNOLOGIA_MIGRATION_BACKUP=false` turns this
off).

An older binary refuses to start on a database a newer one upgraded, and
names both schema versions. Either run the newer release, or go back: stop
the server, put the matching `.bak` copy in place as `acnologia.db` (remove
the old `-wal` and `-shm` files) and start the older binary with the same
master key. Changes made since the upgrade are lost that way.

Notable behavior changes:

- **Hidden keys now need a grant.** Existing apps cannot lease or proxy hidden
  keys until a superadmin turns on **Lease hidden keys** for them. Existing
  services keep their trust; a service an admin edits afterwards pauses its
  hidden keys until a superadmin confirms it.
- **Behind a proxy**, set `ACNOLOGIA_TRUST_PROXY_HEADERS=true`. The server logs a
  warning when it sees `X-Forwarded-For` while the setting is off.
- **Event indexes.** The first start of a version with the per key and per
  app event indexes builds them and analyzes the events table before it
  serves requests, about a second per half million stored events.

## Upgrading from Cogito

Acnologia used to be called Cogito. An existing install keeps working without
changes:

- `COGITO_*` environment variables are read when the `ACNOLOGIA_*` name is
  not set, with a warning at startup.
- An existing `cogito.db` in the data directory is opened as is, and the
  Compose file keeps the `cogito-data` volume name so it finds your data.
- App tokens starting with `cog_` and admin tokens starting with `cogadm_`
  keep working. New tokens start with `acn_` and `acnadm_`.
- Requests may still send `X-Cogito-Token` or `?cogito_token=`. Responses and
  webhooks send each `X-Acnologia-*` header together with its `X-Cogito-*`
  twin for now.
- The `cogito_session` cookie, the `~/.config/cogito` ctl config and MCP
  resource URIs under `cogito://` are still accepted.
