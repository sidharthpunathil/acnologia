# HTTP API

Every route Acnologia serves, grouped by who calls it. Bodies are JSON, and
every error has the shape below, with a matching HTTP status:

```json
{"error": {"code": "string", "message": "string", "hint": "string",
           "fix": {"tool": "string", "command": "string", "url": "string"},
           "doc_url": "/docs/errors.md#code", "request_id": "req_...", "retry_after_sec": 30}}
```

`code` and `message` are the original fields. The rest were added for
agents and appear when they apply: `hint` says what to do next; `fix` names
an MCP tool, a CLI command or a URL for the next step (each optional, and
`fix` is left out when there is none); `doc_url` links the code's entry in
[Error codes](errors.md); `request_id` repeats the `X-Request-Id` response
header; `retry_after_sec` is set when the response has a `Retry-After`
header. [Error codes](errors.md) lists every code with its meaning and
whether a retry can help. Ignore fields you do not know: more may come.

Each surface takes its own kind of credential:

| Surface | Prefix | Auth |
|---|---|---|
| Public | `/healthz`, `/api/v1` (the agent index), `/llms.txt`, `/llms-full.txt`, `/docs/{slug}.md`, `/docs/assets/{name}`, `/api/docs`, `/api/openapi.json`, `/robots.txt`, `/.well-known/acnologia`, `/api/gate`, `/api/public/github`, `/api/v1/proxy/ca.pem` | none (behind the [access password](configuration.md#access-password) only `/healthz`, `/api/v1`, `/robots.txt`, `/.well-known/acnologia`, `/api/gate` and `/api/public/github` stay open; the llms files, `/docs/*` and `/api/docs` also open to any valid app token, MCP access token or admin token) |
| Server to server | `/api/peer/v1` | an invite (`preview`, `redeem`), a share token (`manifest`, `leave`, `providers/{slug}/logo`, `keys`, `report`) or the owner's signature (`revoke`); see [Sharing between servers](#sharing-between-servers) |
| Claim links | `/api/claim/v1` | a claim code (`acnclaim_...`) from a share with a person; see [Sharing with people](#sharing-with-people) |
| Consumer | `/api/v1`, `/proxy`, `/mcp` | app token: `Authorization: Bearer acn_...`, `X-Acnologia-Token`, or `?acn_token=` (proxy only) |
| Forward proxy | `CONNECT host:443`, or a request line with an absolute URL (`GET https://serpapi.com/...`) | app token in the proxy URL: `Proxy-Authorization: Basic` with the token as password (or user name), or `Proxy-Authorization: Bearer acn_...`; see [Forward proxy](#forward-proxy) |
| Dashboard | `/api/auth`, `/api/admin`, `/api/logos`, `/api/cli/device` | `acnologia_session` cookie, or an admin API token `Authorization: Bearer acnadm_...` for `/api/admin` |
| Control MCP | `/mcp/control` | admin API token only: `Authorization: Bearer acnadm_...`; see [Control MCP](#control-mcp-mcpcontrol) |

App and agent authors get a fuller guide to the consumer API in
[llms-full.txt](llms-full.txt), served at `/llms-full.txt` with a summary at
`/llms.txt`. This page is the reference: the consumer routes and the status
codes an app should handle, then the dashboard API.

`GET /api/openapi.json` describes every route as OpenAPI 3.1, with no auth
needed (behind the access password, like the docs). The `/api/admin` routes
carry the control MCP tool that calls them (`x-mcp-tool`), the role they
need (`x-role`) and their typed request bodies, and the consumer, proxy, MCP
and OAuth routes are there too. A test walks the router, so a route missing
from the spec fails the build.

## Consumer API

What an app, script, agent or share token calls with its `acn_` token. The
proxy and MCP keep the key on the server; a lease hands it to the app for a
limited time.

| Method and path | Purpose |
|---|---|
| `GET /api/v1` | The agent index, open to anyone and behind the access password too: `{name, version, base_url, setup_required, gated, auth: {app_token, admin_token, oauth, access_header, docs_need_token}, endpoints: {mcp, mcp_control, oauth_metadata, llms, llms_full, docs, errors_doc, openapi, device_login, me, services, index, well_known, health}, start_here}`. Endpoints are absolute URLs. `setup_required` is null for a caller the access password keeps out. `GET /.well-known/acnologia` carries the same object as `agent`. |
| `GET /api/v1/services` | Services the token may use, with `available`, `base_url`, `auth` `{type, name, prefix}` and `guide_url`. |
| `GET /api/v1/services/{slug}/guide` | The service's usage guide, only for a service the token may use (403 `service_not_allowed` otherwise). `Accept: text/markdown` or `?format=md` returns raw Markdown; otherwise `{markdown, guide, generated}` (see [usage guides](providers.md#usage-guides)). |
| `GET /api/v1/me` | The token's own access: `{app: {id, name, mode, read_only}, mode, read_only, token: {kind, id, name, prefix, read_only, expires_at, client}, mcp: {tool_sets, tool_mode, read_only, resources, prompts}, limits: {daily_requests, monthly_requests, daily_budget, monthly_budget}, remaining: {daily_requests, monthly_requests, daily_budget, monthly_budget}, usage: {today_requests, today_cost, month_requests, month_cost, last_used_at, limit_hit}, limit_hit, services: [{slug, name, provider, category, available, logo_url}], share}`. `token.kind` is `app` or `oauth`; `remaining` is what is left of each limit, null where there is none. `logo_url` is null unless the request asks for `?logos=1`; then it is the service logo inlined as a `data:` image URI of at most 48 KB, or null. The `acnologia_whoami` MCP tool returns the same object. `share` is null for an ordinary app; for a share's token it is `{id, name, owner: {name, id}, owner_name, owner_id, recipient, label, status, mode, ends_at}`. A share token whose share is paused, expired or revoked still gets 200 here with that `status` and no services. `available` counts keys free right now for a share's token; for an ordinary app it is 1 or 0, since apps never learn pool sizes. |
| `POST /api/v1/lease` | Borrow a key: `{service, exclude_key_ids, ttl_sec, wait_sec, exclusive}`. Apps in mode `lease` or `both`. `exclusive: true` keeps the key from every other caller until you report or the lease expires. On a service with the `sequential` strategy every caller waits on one key, so `exclusive: true` gets 409 `exclusive_not_allowed` there, and a lease runs at most 5 minutes (renew to keep it longer). |
| `POST /api/v1/leases/{id}/report` | Report the outcome: `{outcome, status_code, retry_after_sec, message, rotate}`. With `rotate`, `next` is null once the app reached a request or budget limit. A report never changes a key an admin disabled or a suspended (banned) key. A reported `invalid`, `banned` or `quota_exhausted` is one app's word, like a proxied answer: it lands only once the health check or a second app agrees (see [security](security.md#what-a-proxied-caller-sees-and-can-change)). A report needs the access a new lease on the key would: when the app lost it (lease mode, the service, its hidden key grant or share scope), the report gets 403, ends the lease and changes nothing. |
| `POST /api/v1/leases/{id}/renew` | Extend an open lease: `{ttl_sec}`, returns `{ok, expires_at}`, at most 5 minutes ahead on a `sequential` service. 404 `lease_not_found` when it is not yours or no longer open. 403 `lease_revoked` ends the lease when the app may no longer hold the key: lease mode or the service was taken away, its hidden key grant or share scope no longer covers the key, or the key was disabled. |
| `GET /api/v1/capabilities` | The capabilities the app may call: `{capabilities: [{slug, name, description, strategy, params, routes: [{service, mapped}], url}]}`. Empty for a share's token. |
| `GET /api/v1/events/stream` | The app's events as server sent events, instead of polling: its own requests, leases and errors, its `app.limit` and `app.limit_near` notices, and `key.cooling`, `key.exhausted`, `key.recovered`, `pool.empty`, `service.down` and `service.up` for the services it may use. Never another app's events, key labels or share news; a notice about a service has no key and no message, only `data` (`until` for `key.cooling`). See [event streams](#event-streams). |
| `GET /api/v1/usage/tags?days=30` | The app's own use per [caller tag](#limits-caller-tags-and-deny-rules) value: `{days, tags: [{key, value, today_requests, today_cost, month_requests, month_cost, requests, cost}], tag_budgets, truncated}`, the most expensive first, at most 500 rows. `requests` and `cost` cover the last `days` days (1 to 366). |
| `ANY /proxy/{service}/{path}` | Call the provider through Acnologia with a key injected. Apps in mode `proxy` or `both`. `{service}` may also be a service group or a capability (see llms-full.txt, Capabilities). Honors `Cache-Control: no-cache` and, on POST, PUT, PATCH and DELETE, `Idempotency-Key`; answers carry `X-Acnologia-Key-Id` and `X-Acnologia-Attempts` (not for a share's or a person's token), `X-Acnologia-Service` and, when caching applies, `X-Acnologia-Cache`, plus `Idempotent-Replayed: true` on a replay. A caller that may not lease the key (a share's token, a read-only token, a proxy only app) gets bodies with the key replaced by `[key]`. An `Idempotency-Key` replay has the key replaced by `[key]` for every app, since the app's mode can change before the replay. A share's token reaches only the services it was made with: a slug that now names another service or a group answers 403 `service_not_allowed`. |
| `GET /api/v1/proxy` | How to use the [forward proxy](#forward-proxy): `{proxy_url, proxy_url_with_token, ca_url, ca_fingerprint, passthrough, hosts: [{host, service, name, path}], env: {HTTPS_PROXY, HTTP_PROXY, NO_PROXY, no_proxy, NODE_USE_ENV_PROXY, NODE_EXTRA_CA_CERTS, REQUESTS_CA_BUNDLE, SSL_CERT_FILE}, env_notes, ca_bundle: {file, build, note}, service_header}`. `hosts` lists the hosts of the services the token may use; `proxy_url_with_token` has `<app token>` where the token goes. `NODE_EXTRA_CA_CERTS` names the CA alone (`acnologia-ca.pem`), since Node adds it to its own roots. `SSL_CERT_FILE` and `REQUESTS_CA_BUNDLE` replace the whole trust store, so they name a bundle of the system roots plus the CA (`acnologia-ca-bundle.pem`); `ca_bundle.build` shows how to make it, and `acn proxy env` makes it for you. `passthrough` is false for a share's token and a read-only token. |
| `GET /api/v1/proxy/ca.pem` | The forward proxy's CA certificate (PEM, `acnologia-ca.pem`). Public: no token, and open behind the access password. |
| `CONNECT`, or any method with an absolute URL | The forward proxy itself: the app sets Acnologia as its `HTTPS_PROXY` / `HTTP_PROXY` and calls provider URLs as they are. A request to a service's host runs exactly as `/proxy/{service}/...`. Apps in mode `proxy` or `both`. |
| `POST /mcp` | MCP over JSON-RPC (streamable HTTP, JSON responses). Built in tools are listed as `acnologia_<name>` (old names still work) with an `outputSchema`. Tools depend on the app's tool sets: core (`acnologia_whoami`, `acnologia_list_services`, `acnologia_pool_status`, `acnologia_service_guide`, `acnologia_get_key`, `acnologia_renew_key`, `acnologia_report_key`, `acnologia_proxy_request`), service tools generated from every provider example and every usage guide endpoint no example covers (named `<service slug>_<group>_<endpoint name>`; a new provider or guide adds its tools without a restart), with `acnologia_search_tools` and `acnologia_call_tool` to find and call them, insights (`acnologia_list_keys`, `acnologia_key_details`, `acnologia_service_stats`) and manage (`acnologia_check_keys`, `acnologia_set_key_status`, `acnologia_add_keys`). The app's `tool_mode` decides what `tools/list` shows: `auto` (default) lists every tool while there are 30 or fewer service tools, else works as `search`; `all` lists every tool; `search` lists the other tools plus `acnologia_search_tools` and `acnologia_call_tool`, and unlisted service tools stay callable by name. `initialize` advertises `tools.listChanged`. Also resources (including `acnologia://services/{slug}/guide`, the usage guide as Markdown) and prompts. Tools synced from a service's upstream MCP server are listed by name too; `acnologia_call_tool` returns their result exactly as calling them by name does (`isError` included), and declares no `outputSchema` for that reason. A generated service tool or capability tool rejects an argument its input schema does not have with an `isError` result that lists the ones it takes, before anything is sent (upstream MCP tools pass their arguments through). An unknown tool name gets up to three close names: a `-32602` error from `tools/call`, an `isError` result from `acnologia_call_tool`. Each `acnologia_search_tools` hit for a service or capability carries `available: {state, free_keys, breaker, resting_until, retry_after_sec}`, where `state` is `available`, `resting` (every key cools down) or `down`; equal matches sort available first, then by measured success rate. A service tool with at least 20 counted calls in 7 days also carries `evidence: {success_rate, p50_ms, last_ok, calls}` (see providers.md, Measured evidence). A capability whose route calls a matched tool's endpoint shows up next to it with `served_by` (its services). A capability whose routes are all GET or HEAD is read-only. Proxied results (`acnologia_proxy_request` and generated tools) add, when known, `served_by`, `attempts`, `tried` (capabilities), `cache` (`hit`, `miss`, `replay`, `bypass`) and `retry_after_sec`; a body over the app's `max_result_kb` comes back as text marked `truncated: true` with `bytes_total`. Both take an optional `idempotency_key`, sent as the `Idempotency-Key` header. |
| `GET /mcp` | With `Accept: text/event-stream`: the MCP notification stream (server sent events). Sends `notifications/tools/list_changed` and `notifications/resources/list_changed` when what the app sees changes; an admin write wakes it at once and a check runs every 60 seconds. Keepalive comment every 25 seconds; closes after an hour (reconnect) or when the token stops working. Without that `Accept`: 405. |

A tool that fails on `/mcp` returns `isError: true`, with the message and
the hint as text and `{code, message, hint, fix, doc_url, retry_after_sec}`
under `_meta["acnologia/error"]`. Tools without an output schema that
requires fields (`acnologia_call_tool`, `acnologia_search_tools`, upstream
MCP tools) also return that object as `structuredContent`; the others leave
it out there, since clients check `structuredContent` against the schema
even on an error.

Status codes an app should handle (every code is in [Error codes](errors.md)):

| Status | Code | Meaning |
|---|---|---|
| 401 | `unauthenticated` | Token missing or wrong. |
| 401 | `locked` | The server is behind its access password. Send `X-Acnologia-Access`, or a token where one is accepted. |
| 403 | `unauthenticated`, `service_not_allowed`, `proxy_not_allowed`, `lease_not_allowed` | App disabled, or not allowed this service or mode. `service_not_allowed` lists the services the app may use. |
| 403 | `read_only_token` | A read-only token tried to lease, renew, report or write. |
| 407 | `proxy_auth_required` | Forward proxy only: the proxy URL has no app token, or a wrong one. Carries `Proxy-Authenticate: Basic realm="Acnologia"`. |
| 403 | `not_a_service` | Forward proxy only: plain HTTP to a host that is no service, or HTTPS to one when passthrough is off (or the token is a share's or read-only). Call that host directly or list it in `NO_PROXY`. |
| 403 | `port_not_allowed` | Forward proxy only: a passthrough tunnel to a port other than 443 or 8443. |
| 400 | `bad_path` | Proxy path with a literal `?`, `#`, or a `.` / `..` segment, also one behind an encoded slash or backslash or a `;parameter` (`..%2F`, `..%5C`, `..;x`). |
| 400 | `bad_body` | The proxy could not read the request body. |
| 405 | `method_not_allowed` | Proxy method other than GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS. |
| 413 | `body_too_large` | Proxy body over `ACNOLOGIA_MAX_BODY_MB`. |
| 503 | `proxy_bodies_busy` | The proxy already holds as many request bodies in memory as it allows, for the server or for this app. Retry after `retry_after_sec`. |
| 503 | `no_key_available` | Every usable key is cooling down, exhausted or disabled. Wait `retry_after_sec`. |
| 503 | `all_keys_busy` | Usable keys exist but all are at their concurrency limit or at a rate limit their provider publishes in `offers`. Retry after `retry_after_sec` or lease with `wait_sec`. |
| 503 | `service_unavailable` | The provider keeps failing and its circuit breaker is open. Wait `retry_after_sec`. |
| 503 | `empty_group` | The group has no services left. |
| 400 | `bad_params` | A capability call is missing a required param, or one has the wrong type. |
| 503 | `no_route` | No route of the capability can take these params (or `_service` names none). |
| 503 | `no_route_worked` | Every route of the capability failed before reaching a provider. |
| 429 | `app_limit_reached` | The app used up a daily or monthly request or budget limit; `limit` and `reset_at` say which and until when. |
| 429 | `token_limit_reached` | The token used up a limit of its own; `limit` is `token_daily_requests`, `token_monthly_requests`, `token_daily_budget` or `token_monthly_budget`. |
| 429 | `tag_limit_reached` | A caller tag value used up its tag budget; `limit` is `tag_daily_budget` and the like, and `tag` names the value (`customer=cust_A`). |
| 503 | `server_spend_ceiling` | The server reached its daily spend ceiling. Every app waits until `reset_at` (midnight UTC). |
| 400 | `bad_meta` | `X-Acnologia-Meta` is malformed: more than 5 pairs, a repeated key, or a key or value outside the allowed characters. |
| 400 | `tag_pinned` | The token is pinned to a value of the tag key in `tag`, and the request sent another one. |
| 403 | `denied_by_rule` | One of the app's deny rules covers the request. `rule` carries the rule (`id`, `method`, `service`, `host`, `path_prefix`, `note`). |
| 503 | `limits_unavailable` | The app's limits or usage could not be read. Nothing is sent; retry after `retry_after_sec`. |
| 404 | `unknown_service` | No service (or, for the proxy, service group or capability) has that slug. `/api/v1` and MCP answers suggest close slugs the app may use. |
| 404 | `lease_not_found` | Renewing a lease that is not open. |
| 409 | `report_failed` | Lease already reported. |
| 410 | `report_failed` | Lease expired more than 10 minutes ago. |
| 502 | `upstream_unreachable` | The provider could not be reached on the first attempt. |
| 403 | `share_revoked`, `share_paused`, `share_expired` | Only for a share token (another server's, or a person's from a claim link): the owner revoked, paused or let the share expire. The answer also carries `X-Acnologia-Share: revoked`, `paused` or `expired`. |
| 403 | `lease_not_allowed` | Leasing a service another server shares with this one, or one holding keys another server handed over. Those are proxy only. |
| 508 | `loop_detected` | The request already passed through more than 3 Acnologia servers (`X-Acnologia-Hop`). |

Hidden keys serve only apps a superadmin marked `lease_hidden`. Other apps
never see them, so on a service with only hidden keys those apps get 503
`no_key_available`.

### Limits, caller tags and deny rules

Every request through `/proxy`, the forward proxy, a capability, a lease or
an MCP tool is admitted against each limit it falls under, in one step:

- the app's limits (`limits` on the app);
- the token's limits: the token's own, with any field it leaves unset taken
  from the app's per-token default (`PUT /api/admin/apps/{id}/token-limits`).
  An OAuth access token (`acno_`) has no app token, so its grant (one MCP
  client's sign in) gets the per-token default as its own cap;
- a tag budget for each caller tag value the request carries;
- the server's daily spend ceiling (see
  [configuration](configuration.md#daily-spend-ceiling)).

Each limit is a daily or monthly request count or USD budget, with days and
months in UTC. An admitted request holds one request and its estimated cost
under every one of them until its usage is recorded, so a burst of
concurrent requests cannot pass a cap that had room for fewer of them, and
the request that would cross a budget is refused rather than let through.
The hold is released however the request ends. The per-token default gives
each token its own cap inside the app's: each person who claimed a reusable
share link, or each agent that got its own token, or each MCP client signed
in with OAuth. Over it, the answer is 429 `token_limit_reached`, the same as
for an app token.

**Caller tags.** A caller may label a request with
`X-Acnologia-Meta: customer=cust_A,workspace=w1`: up to 5 pairs, keys of
`a-z 0-9 _ - .` up to 32 characters (lowercased), values of letters, digits
and `_ - . : @ / +` up to 64 characters. The header is read on `/proxy`, the
forward proxy, capabilities, leases and `/mcp`, and never reaches the
provider. On `/mcp` the tags label every tool call of that request, so a
proxied tool call counts under them and their tag budgets.
Usage is recorded per tag value, so an app can bill its own customers.

A tag budget caps each value of one key on its own: `{key: "customer",
daily_budget: 2}` gives every customer $2 a day. Admission reserves against
it like the app's limits, so concurrent calls cannot overshoot it. A request
without that key is not under
the budget, so to make a caller unable to skip or change its tag, pin the
token: a token with `pinned_tags: {"customer": "cust_A"}` carries that value
on every call, MCP tool calls included, and a request that sends another
value for a pinned key gets 400 `tag_pinned` (on `/mcp`, a tool result with
`isError` and the code `tag_pinned`).

**Deny rules.** A rule blocks an app's matching requests with 403
`denied_by_rule`, whatever its other access allows. A rule has a `method`
(or `*`), a target and a `path_prefix`:

- `service`: a service, group or capability slug. The path is the one after
  `/proxy/{service}`, with a leading `~host` segment also tried without it.
- `host`: an upstream hostname, matched against the full path on that host.
  This covers the forward proxy, and `/proxy` calls whose service lives on
  that host. A rule for a whole host (path `/`, method `*` or `CONNECT`) also
  blocks a passthrough tunnel to it, matched against the `CONNECT` name and
  the TLS server name the client sends, so an address or an alias of the
  host is refused too. An open tunnel runs these checks again every minute
  and closes once one fails; inside a blind tunnel nothing else can be seen.
- neither: every target.

The path prefix matches itself and everything under it on whole segments
(`/v1/files` covers `/v1/files/abc`, not `/v1/filesystem`); a trailing `*`
makes it a plain string prefix (`/v1/file*`). Paths are compared after
percent decoding (repeated, so `%252F` counts as `/`), with backslashes read
as slashes, dot segments and repeated slashes cleaned, `;parameters`
tried both kept and dropped, and case ignored. Provider rotation skips a
service a rule covers. A group drops the members a
rule covers and is refused only when none are left. A capability is checked
by its own slug, and each route again as it runs. An upstream MCP tool is
matched as `POST /tools/<tool name>` on its service. Leases hand the key to
the app, so a rule cannot cover what the app does with a leased key.

### Forward proxy

An app can set Acnologia as its HTTP(S) proxy and call provider URLs as they
are, with no SDK and no change to its code:

```bash
curl -o acnologia-ca.pem https://acnologia.example.com/api/v1/proxy/ca.pem
HTTPS_PROXY=http://app:acn_...@acnologia.example.com:8888 \
NODE_EXTRA_CA_CERTS=acnologia-ca.pem node --use-env-proxy app.js
```

- **Routing.** Acnologia finds the service by the request's host and path:
  the service whose base URL, or a provider host from its spec's `hosts`
  list (such as `tiktok-scraper.omkar.cloud`, which becomes the `/~name`
  path), matches with the longest base path. The request then runs exactly
  as `/proxy/{service}/...`: the pool key is injected (a key the app sent in
  the service's auth header or query param is replaced), with rotation, app
  limits, caching, groups, breakers, events and the `X-Acnologia-*` answer
  headers. When several services match (two accounts of one provider), the
  first one the app may use wins; `X-Acnologia-Service: <service or group
  slug>` on the request picks one, or a group to spread across providers.
- **HTTPS.** The client sends `CONNECT host:443`. For a service's host,
  Acnologia answers the TLS handshake itself with a certificate for that
  host signed by the server's own CA, so the app must trust
  `GET /api/v1/proxy/ca.pem` (`NODE_EXTRA_CA_CERTS`, `curl --cacert`).
  `REQUESTS_CA_BUNDLE` and `SSL_CERT_FILE` replace the whole trust store, so
  point them at a bundle of the system roots plus the CA, never the CA
  alone, or TLS to every other host fails.
- **Plain HTTP.** An absolute URL in the request line is routed the same
  way, and an `http://` URL on port 80 also matches a service whose base
  URL is `https://` on the same host. The upstream call always uses the
  service's own base URL, so it still goes out over TLS.
- **Other hosts.** Plain HTTP to a host that is no service is refused (403
  `not_a_service`), so the proxy is never open and a key only goes to its
  service's base URL. HTTPS to another host is a blind tunnel (no keys, no
  interception) to public addresses on port 443 or 8443, when
  `ACNOLOGIA_FORWARD_PASSTHROUGH` is on (the default). A share's token and a
  read-only token never get passthrough. Without it, list other hosts in
  `NO_PROXY`.
- **Where it listens.** The main port answers `CONNECT` and absolute URL
  requests. Behind an HTTPS edge (Railway, most PaaS) `CONNECT` does not
  pass, so set `ACNOLOGIA_FORWARD_PROXY_ADDR` and expose that port; see
  [configuration](configuration.md#forward-proxy).

The control MCP has `forward_proxy_setup` (admin, read) with the same answer
as `GET /forward-proxy` and `rotate_forward_proxy_ca` (admin, confirmed), and
`acn proxy ca` / `acn proxy env` save the CA and print the environment for an
app.

## Dashboard API

What the dashboard, the `acn` CLI and admin scripts call, with a session
cookie or an admin API token. Every call that changes something (any method
but GET, HEAD and OPTIONS) must send `Content-Type: application/json` or
`X-Requested-With`. The dashboard sends both.

### Access lock (`/api/gate`)

These routes stay open while the site is locked, so the lock screen can
reach them. See [Access password](configuration.md#access-password).

| Route | Role | Purpose |
|---|---|---|
| `GET /api/gate` | public | `{required, locked, password_only, unlock_ttl_sec}`. `password_only` is true when the access password is the whole login (`ACNOLOGIA_ACCESS_SIGNS_IN`). `unlock_ttl_sec` is how long an unlock lasts (`ACNOLOGIA_ACCESS_TTL`). |
| `POST /api/gate/unlock` | public | `{password}`. Sets the `acnologia_gate` cookie and returns `{required, locked: false}`. 401 `wrong_password`; 429 `too_many_attempts` with `retry_after_sec` after 5 wrong guesses a minute or 50 a day from one address, or 20 a minute from all addresses. A browser holding the `acnologia_gate_known` cookie from an earlier unlock, or a request with a valid admin API token, skips the 20 a minute ceiling but keeps its own limit; a successful unlock sets that cookie too. Wrong `X-Acnologia-Access` headers count too. |
| `POST /api/gate/lock` | public | Drops this browser's gate cookie. |

### Auth (`/api/auth`)

First setup and dashboard sign in. The flow is in
[flows.md](flows.md#dashboard-sign-in).

| Route | Role | Purpose |
|---|---|---|
| `GET /state` | public | `{setup_required, user}` |
| `POST /setup` | public, once | Create the first superadmin `{email, name, password}` and sign in. |
| `POST /login` | public | `{email, password}`. 429 after 10 failures in 10 minutes. |
| `POST /logout` | any | End the session. |

### CLI sign in (`/api/cli/device`)

The device flow behind `acn login` ([Command line](cli.md#how-the-sign-in-works)).
The CLI creates a request and polls for its token; both calls need no
account and stay open behind the site lock. Looking up, approving and denying
a code need a dashboard session (an API token is refused).

| Route | Role | Purpose |
|---|---|---|
| `POST /api/cli/device` | public | `{client, hostname, os}` returns `{device_code, user_code, verification_uri, verification_uri_complete, expires_in, interval}`. 5 a minute and 50 a day per client address, 30 a minute across all, and 10 waiting at once per address. |
| `POST /api/cli/device/token` | public | `{device_code}`. 400 `authorization_pending`, `slow_down` (with `interval`), `access_denied` or `expired_token`; 429 `slow_down` past 60 unknown codes a minute from one address or 600 from all; 200 `{token, token_id, user, scope, expires_at}` once after approval. |
| `GET /api/cli/device/lookup?user_code=` | m, session | `{request: {user_code, client, hostname, os, created_at, expires_at, state}}`. Wrong codes: 10 a minute, 200 a day per user, then 429. |
| `POST /api/cli/device/approve` | m, session | `{user_code, scope, label}`. Creates a 90 day admin token named `acn on <hostname>` (or `label`), scope capped at your role. |
| `POST /api/cli/device/deny` | m, session | `{user_code}`. The CLI's next poll gets `access_denied`. |

### Admin (`/api/admin`)

Everything the dashboard does. The Role column gives the minimum role:
**m** member, **a** admin, **s** superadmin. An admin API token acts with the
lower of its owner's role and its scope.

| Route | Role | Purpose |
|---|:-:|---|
| `GET /me`, `PATCH /me` | m | Own profile; changing the password needs `current_password`, ends other sessions and revokes your admin API tokens and control MCP sign ins. A sign in with the old password that is still running when it changes gets 401 `bad_credentials`. `PATCH` needs a dashboard session, not an API token. |
| `GET /checklist` | m | The first run checklist the dashboard's Getting started card shows: `{steps: [{id, title, done, next: {tool, command, url}}], done, total, complete}`. The steps are `service` (a service with a key), `app_token` (an app other than the control MCP's own), `agent` (one of your admin tokens or apps was used) and `first_call` (requests in the last 90 days). `next` names the control MCP tool, the `acn` command and the dashboard page for the step. |
| `GET /overview` | m | Key totals (including `banned`), in-flight count, 24 h requests, rate limits, cache hits and spend, cache stats, recent events. |
| `GET /tokens`, `POST /tokens`, `DELETE /tokens/{id}` | m | Your admin API tokens: `{name, scope: read\|write\|admin, expires_in_days}`, scope capped at your role. Create returns the token once. Session only, except that a token may `DELETE` itself (`acn logout`). Superadmins can list everyone's with `?all=1`. |
| `GET /webhooks` | m | Webhooks (URL shown only as a host hint), event types and formats. |
| `POST /webhooks`, `PATCH /webhooks/{id}`, `DELETE /webhooks/{id}` | a | `{name, url, format: json\|slack\|discord\|telegram, events, active}`. Create returns the JSON signing secret once. |
| `POST /webhooks/{id}/test` | a | Send a test event now and report the receiver's answer. |
| `GET /egress` | m | Egress proxies with how many services and keys use each (hidden keys count for superadmins only). |
| `POST /egress`, `PATCH /egress/{id}`, `DELETE /egress/{id}` | a | `{name, url, region, notes}`; `http`, `https`, `socks5` or `socks5h` URLs. Changing or deleting a proxy used by a trusted service or a hidden key, in the trash or not, needs a superadmin. |
| `POST /egress/{id}/test` | a | Request the echo URL through the proxy and report the public IP. |
| `GET /forward-proxy` | a | The [forward proxy](#forward-proxy) setup for every service: what `GET /api/v1/proxy` returns, plus `listen_addr` (`ACNOLOGIA_FORWARD_PROXY_ADDR`), `main_port` and `configured_url` (whether `ACNOLOGIA_FORWARD_PROXY_URL` is set). |
| `POST /forward-proxy/ca/rotate` | a | Replace the forward proxy CA with a new one. Returns `{ca_fingerprint}`. Every app must download and trust the new certificate. |
| `GET /groups`, `POST /groups`, `PATCH /groups/{id}`, `DELETE /groups/{id}` | m / a | Service groups `{slug, name, description, members, strategy}` with 2 to 20 member slugs. `strategy` is `priority` (the member order, default), `round_robin`, `random`, `cheapest`, `most_keys` or `reliable` (highest measured success rate over 7 days first, unknown last). Slugs share the namespace with services and capabilities. |
| `PUT /services/{id}/key-source` | a | `{source: "<slug or id>"}` lets the service use another service's keys as well as its own (behind its own keys, as backup); `{source: null}` stops it. Both must send the key to the same site (the base URL host without its first label, such as `omkar.cloud`; the exact host and port for an IP or a name without a dot) with the same auth type and name, and the source must not have a source itself. Hidden and app restricted keys are never shared. A service created with no keys is linked on its own to the service of that site and placement with the most keys. |
| `POST /services/families/link` | a | `{key}`: every service of a family uses the keys of the family's main service (the source most members already use, else the one with the most keys of its own). `GET /services` also returns `families: [{key, name, main_id, service_ids, keys, available, unlinked}]`: services on one site with one auth placement, two or more, with `keys` and `available` counting each secret once. |
| `POST /services/{id}/logo/fetch`, `POST /services/logos/fill` | a | Set a service's own logo from `{url}` (an image, or a website to find the icon on; empty takes the `logo_url` of the provider host the service calls), or fill every service without one from its host. A service with its own logo carries `provider_logo_url` too, shown as a badge. |
| `GET /keys/shared`, `POST /keys/shared/link` | m / a | `{duplicates: [[{key_id, label, service_id, service_slug, service_name}]], suggestions: [{service, service_name, source, source_name, source_keys}]}`: secrets stored in more than one service, and services with no keys that could use a service's keys. The POST links every suggestion and returns `{linked}`. Key lists carry `twins` (the same secret in other services), and a service's key list carries `shared` (the source's keys it uses). Services carry `key_source_id`, `key_source_slug`, `key_source_name` and `key_counts.shared`. |
| `GET /capabilities`, `GET /capabilities/{id}`, `POST /capabilities`, `PATCH /capabilities/{id}`, `DELETE /capabilities/{id}` | m / a | Capabilities `{slug, name, description, strategy, params: [{name, type, required, description, default}], routes: [{service, method, path, query, body, weight, disabled, output: {items, fields}}]}`, up to 30 params and 20 routes. `strategy` adds `weighted` to the group strategies. Placeholders `{{param}}` must name a declared param. The slug cannot change. |
| `GET /services/{id}/breaker`, `POST /services/{id}/breaker/reset` | m / a | Circuit breaker state and settings; close it by hand. |
| `GET /services/{id}/mcp`, `POST /services/{id}/mcp/sync`, `PATCH /services/{id}/mcp/tools` | m / a / a | A service's upstream MCP server and its synced tools. Each tool has `read_only` (what `/mcp` enforces), `upstream_read_only` (the server's own `readOnlyHint`) and `access`. The PATCH takes `{name, access}`: `""` follows the server, `"read"` or `"write"` overrides it for read-only apps and tokens, and a sync keeps the choice. 404 `not_found` for a tool the service does not have. An upstream answer over the app's max result size is an error, logged as an error event and not billed. The sync takes `?async=1` (or `Prefer: respond-async`) to answer 202 with a [job](#jobs). |
| `GET /services/{id}/rotation` | m | `{service, rotation, matches: [{id, slug, name, provider, rotation, keys, shared, entries}]}`: the services that serve the same endpoints, whatever their mode. `shared` counts the catalog entries they share (or the plain base URL of one provider, shown as `""` in `entries`), and `entries` lists up to 12. |
| `POST /services/rotation` | a | `{services: [id or slug], rotation: "off" | "fallback" | "round_robin"}` sets one mode on up to 500 services. Returns `{ok, rotation, changed}`. |
| `POST /services/{id}/cache/purge`, `GET /cache` | a / m | Drop a service's cached responses; cache totals. |
| `GET /usage?days=30` | m | The Usage page: requests, provider spend and cache hits, plus Claude calls, tokens, web searches and cost, for today, 7 and 30 days and the requested range (1 to 366 days). Hidden key traffic only for superadmins. Also `ai_enabled`, `ai_model`, `ai_price` and `event_retention_days`. |
| `GET /usage/explain?days=30` or `?day=YYYY-MM-DD` | m | Why the money was spent, largest first: `{since, until, total_usd, provider_usd, ai_usd, requests, unpriced_requests, reasons, other, event_retention_days}`. Each reason has `kind` (`provider` or `ai`), a one sentence `why`, `cost_usd`, `share` of the total, `first_at` and `last_at`. Provider reasons group one app, one service and one endpoint: `app`, `service`, `operation` (method and path, with ids such as numbers, UUIDs and voice ids folded to `{id}`, or `lease`), `offer` (the offer that priced it), `requests` and up to 5 `keys`. Claude reasons group one feature, what it ran for, the user and the model: `feature`, `for` (an Assistant conversation, whose title only its owner or a superadmin sees, a provider build, a refresh or a form), `user`, `model`, `calls`. At most 100 reasons; the rest are summed in `other`. Hidden key traffic only for superadmins. |
| `GET /apps/{id}/usage?days=30` | m | Today's and this month's requests, spend and cache hits, limits, the limit currently hit, and daily history. For an app with `lease_hidden`, users below superadmin get the numbers without what hidden keys served (read from events, so as far back as their retention), while `limit_hit` still counts everything. |
| `GET /services`, `GET /services/{id}` | m | Services with key counts, request totals, `target_trusted`. A service another server shares also has `peer_link_id`, `peer_name`, `peer_remote_slug` and `peer_provider` (the owner's provider slug, which names, describes and gives the logo of the service while `provider` stays `acnologia-peer`). |
| `POST /services` | a | Create from a provider's defaults. |
| `PATCH /services/{id}` | a | Edit. Also takes `egress_id` (0 for direct), `cache_ttl_sec` and `cost_per_request` (-1 for the provider default), and `rotation` (`off`, `fallback` or `round_robin`; see providers, Provider rotation). Changing `base_url`, auth, provider or egress proxy sets `target_trusted=false` unless the request also sends `target_trusted: true`, which only a superadmin may send (403 otherwise, and always 403 from an Assistant tool call). Anyone may send `target_trusted: false`. On a service holding keys another server handed over, those fields follow the owner and a change is refused (409 `handover_service`). |
| `DELETE /services/{id}` | a | Move the service and its keys to the [trash](#dry-runs-idempotency-and-the-trash) for 7 days; answers `{ok, restore_id, expires_at, trash}`. Admins cannot delete a service holding hidden keys. A service from another server is deleted at once, as before, and answers `{ok}`. |
| `POST /services/{id}/check` | a | Health check every key in the service. With `?async=1` (or `Prefer: respond-async`) it answers 202 with a [job](#jobs) instead of waiting. |
| `GET /services/{id}/keys` | m | Keys (hidden ones only for superadmins). Never includes secrets. A key this server handed over to another server has `handed_over: [{share_id, share_name, peer_id, peer_name, live, handed_at, valid_until, wiped_at, reported_status}]`; a key a reveal share showed to a person has `revealed_to: [{share_id, share_name, label, revealed_at}]` (for good: revoke cannot take it back). Members get neither: like `/shares` and `/peers`, who keys went to is for admins and up. A key another server handed over to this one has `peer_link_id`, `peer_valid_until` (deleted then unless renewed) and `peer_remote_key_id`. |
| `POST /services/{id}/keys` | a | Add up to 5000 keys: `{keys: [{secret, label, tier, hidden, restricted, app_ids, weight, priority, notes, quota_limit, max_concurrency, account_name, account_email, account_phone, account_ref}]}`, or `{text}` with pasted keys for the server to parse. Returns 201 `{keys, skipped}`; keys already in the service are skipped. New keys are health checked in the background, as a [job](#jobs): the answer carries `check_job_id` and `check_status_url` when the provider has a way to check keys. `hidden` needs a superadmin. |
| `GET /keys` | m | All keys across services, with filters `q`, `service_id`, `validity` and `sort`. |
| `GET /keys/{id}/insights` | m | One key with recent events and 14 days of activity. |
| `PATCH /keys/{id}` | a | Edit a key (including its account fields) or replace its secret. `egress_id` routes it through a proxy (0 falls back to the service's); only a superadmin can set it on hidden keys. On a key another server handed over, `secret`, `parts`, `hidden` and `egress_id` are refused (403 `handed_over`), and on a share token the same fields are refused (403 `share_token`). |
| `DELETE /keys/{id}` | a | Move a key to the [trash](#dry-runs-idempotency-and-the-trash) for 7 days; answers `{ok, restore_id, expires_at, trash}`. A key another server handed over, or a share token, is deleted at once and answers `{ok}`. |
| `POST /keys/{id}/check`, `POST /keys/{id}/reset` | a | Health check now; reset to active and clear errors. |
| `POST /keys/check-all` | a | Health check every key. It waits up to 3 minutes; with `?async=1` (or `Prefer: respond-async`) it answers 202 with a [job](#jobs) at once and the job runs for up to 15 minutes. |
| `POST /keys/{id}/reveal` | s | Return the secret. Audited: the secret is returned only once the audit row is stored, else 503 `audit_unavailable`. Refused (403) for a share token (`share_token`) and for a key another server handed over (`handed_over`). |
| `GET /events` | m | Request and health events and notifications, newest first: `{events, next_cursor}`. Filters `service_id`, `key_id`, `app_id`, `token_id`, `kind`, `since`, `limit` (max 500). `after_id` reads forward from a cursor, oldest first, and `before_id` pages back; see [reading events and the audit log](#reading-events-and-the-audit-log). |
| `GET /events/stream` | m | The same events as server sent events, with the same filters. See [event streams](#event-streams). |
| `GET /jobs`, `GET /jobs/{id}` | m | Background [jobs](#jobs): yours, or everyone's for a superadmin. |
| `GET /apps` | m | Apps (not those backing a share; their changes answer 409 `share_app`). Each carries `token_count` (tokens neither revoked nor expired) and `last_used_at` (the latest use by any of its tokens). Token values are never returned. |
| `POST /apps`, `PATCH /apps/{id}` | a | `{name, description, mode, allowed_services, active, lease_hidden, limits}`. `limits` is `{daily_requests, monthly_requests, daily_budget, monthly_budget}`, null meaning none. Only a superadmin may set `lease_hidden: true`. Create returns the first token once as `token`, with its record (named `Default`) as `app_token`. |
| `GET /mcp/control` | m | The control MCP for the Connect Claude card: `{url, groups: [{id, label, default}], tools: [{name, title, description, group, kind, available}]}`. `kind` is `read`, `write` or `destructive`; `available` is false when your role cannot use the tool. `url` uses `ACNOLOGIA_PUBLIC_URL`, else the request host. See [Control MCP](#control-mcp-mcpcontrol). |
| `GET /apps/{id}/mcp`, `PUT /apps/{id}/mcp` | m / a | An app's MCP settings: `{core, service_tools, insights, manage, resources, prompts, exclusive_default, max_result_kb, instructions, disabled_tools, tool_mode}`, with the tool list (each tool has `enabled` and `listed`) and `listing: {mode, listed, total, auto_max}`, where `mode` is the effective `all` or `search`. `max_result_kb` defaults to 200, at most 2048; `instructions` under 8,000 characters; `tool_mode` is `auto` (default), `all` or `search`, else 400 `invalid`. The control MCP's `update_app_mcp` takes the same fields. |
| `GET /apps/{id}/tokens` | m | The app's tokens, revoked ones included: `{id, name, prefix, created_at, created_by, created_by_email, last_used_at, expires_at, revoked_at, read_only, limits, pinned_tags}`. `prefix` is the first 8 characters plus `...`. `last_used_at` is written at most once a minute per token. |
| `POST /apps/{id}/tokens` | a | Add a token: `{name, expires_in_days?, read_only?, limits?, pinned_tags?}` (name up to 64 characters, expiry 1 to 3650 days, omitted means never). `limits` is the token's own `{daily_requests, monthly_requests, daily_budget, monthly_budget}`; `pinned_tags` is up to 5 caller tags, such as `{"customer": "cust_A"}` (see [Limits, caller tags and deny rules](#limits-caller-tags-and-deny-rules)). Returns `{token, app_token}`; the token is shown once. The app's other tokens keep working. Clears `lease_hidden` unless a superadmin creates it. |
| `PATCH /apps/{id}/tokens/{tokenId}` | a | `{name?, limits?, pinned_tags?}`: each field sent replaces the old value, `null` clears `limits` or `pinned_tags`. Audited as `app.token_rename` for a rename alone, else `app.token_update`. |
| `GET /apps/{id}/controls` | m | `{token_limits, tag_budgets, deny_rules}`: the per-token default, the tag budgets and the deny rules. |
| `PUT /apps/{id}/token-limits` | a | `{limits}`: the limits every token of the app gets unless it sets its own field. Works on a share's backing app too, to cap each claimant. Audited as `app.token_limits`. |
| `PUT /apps/{id}/tag-budgets` | a | `{budgets: [{key, daily_requests, monthly_requests, daily_budget, monthly_budget}]}` replaces the tag budgets: one per key, at most 10, each with at least one limit. Audited as `app.tag_budgets`. |
| `GET /apps/{id}/deny-rules`, `POST /apps/{id}/deny-rules`, `DELETE /apps/{id}/deny-rules/{ruleId}` | m / a / a | List, add or remove deny rules. Add takes `{method, service, host, path_prefix, note}` (one of `service` or `host`, or neither; `method` defaults to `*`) and returns the rule as stored: method in capitals, host lowercased, path decoded and cleaned. At most 100 rules an app. Audited as `app.deny_rule_add` and `app.deny_rule_delete`. |
| `GET /apps/{id}/usage/tags?days=30` | m | Use per caller tag value, the same answer as `GET /api/v1/usage/tags`. |
| `GET /settings/spend-ceiling`, `PUT /settings/spend-ceiling` | a / s | The server's daily spend ceiling: `{ceiling_usd, source (env or saved), env_usd, saved_usd, spent_today_usd, reset_at}`. PUT takes `{usd}`: a dollar amount, `0` for none, or `null` to go back to `ACNOLOGIA_DAILY_SPEND_CEILING_USD`. |
| `DELETE /apps/{id}/tokens/{tokenId}` | a | Revoke the token at once. It stays listed with `revoked_at` set. Token changes are audited as `app.token_create`, `app.token_rename`, `app.token_revoke` and `app.rotate_token`. |
| `POST /apps/{id}/rotate-token` | a | Kept for compatibility: creates one new token and revokes all the app's other tokens. Returns `{app, token, app_token}`; the token is shown once. Clears `lease_hidden` unless a superadmin rotates. |
| `DELETE /apps/{id}` | a | Move the app to the [trash](#dry-runs-idempotency-and-the-trash) for 7 days; its tokens stop working until it is restored. Answers `{ok, restore_id, expires_at, trash}`. |
| `GET /providers`, `GET /providers/{slug}` | m | Provider specs, versions and metadata. Specs may carry `offers` (prices, free allowances and limits per endpoint; see [providers.md](providers.md#offers)). `refresh` (absent when never checked) is `{checked_at, trigger, outcome, run_id, changed_at, changed_version, pending_review}` from the provider refresh. |
| `GET /providers/{slug}/guide` | m | The provider's usage guide: `{markdown, guide, generated}`. `guide` is the JSON form `{provider, name, service, summary, generated, proxy_base, docs_url, website, endpoints, examples: [{name, method, path, query, body, curl}], limits, errors, notes, markdown}`; `generated` is true when the spec has no `guide` and one was assembled from its examples and offers. `?service=<slug>` fills the proxy URL for a service built on this provider (400 otherwise). `?format=md` or `Accept: text/markdown` returns the Markdown alone. |
| `GET /services/{id}/guide` | m | The same for one service, with its real proxy URL (for a service another server shares, the owner's provider describes it). |
| `POST /providers/validate` | m | Validate a spec and run its fixture tests without saving. |
| `POST /providers`, `PUT /providers/{slug}` | a | Create or publish a new version of a provider. |
| `DELETE /providers/{slug}` | a | Delete an unused, non built-in provider. |
| `POST /providers/{slug}/rollback` | a | Publish an earlier version again. |
| `POST /providers/{slug}/guide/generate` | a | Write or rewrite the provider's usage guide with AI from its docs URL, examples and offers, and save it as a new version (source `ai`). Optional body `{instruction}` (up to 4,000 characters). Synchronous, up to 5 minutes. Answers `{provider, updated, verified, summary, guide, markdown, model, cost_usd}`; `updated: false` when nothing changed. 503 `ai_disabled` without AI, 422 `invalid_spec`, 400 `ai_error`. |
| `POST /providers/{slug}/live-check` | a | Run the health check and safe GET examples with a key you supply. |
| `PUT`, `DELETE /providers/{slug}/logo`, `POST /providers/{slug}/logo/fetch` | a | Upload, remove, or discover a logo from the website. |
| `PUT`, `DELETE /services/{id}/logo` | a | Service logo. |
| `GET /ai/status`, `GET /ai/rules` | m | Whether AI is enabled, the effective default `model` and each feature's model in `models`; operator rules for the AI builder. |
| `PUT /ai/rules` | s | Set the rules (max 20,000 characters). |
| `GET /ai/models` | a | Models to pick from: `{models: [{id, display_name, context_window, input_price, output_price, pricing_known, builtin}], source, note, settings, effective, env_model, builtin_model, compact_tokens, compact_from_env, ai_enabled, can_edit}`. Prices are USD per million tokens. `source` is `api` when the list comes from Anthropic's Models API (cached for an hour and merged with Acnologia's built in table for prices and context windows; a model only the API knows has `pricing_known: false`), or `builtin` when there is no API key or the call failed, with `note` saying which. `effective` maps `default`, `assistant`, `builder`, `fill`, `summary` and `refresh` to `{model, source, context_window}`, where `source` is `override`, `saved`, `env` or `builtin`. `compact_tokens` is the chat compaction threshold for the Assistant's model. |
| `PUT /ai/models` | s | Save the model choice: `{default, assistant, builder, fill, summary, refresh}`, each a model id or `""` for "use the default". Per call, a feature's own model wins, then the saved default, then `ACNOLOGIA_AI_MODEL`, then `claude-opus-5-5`. Ids must be in the list above (or already in use); one the Models API lists but Acnologia has no price for saves with a `warnings` entry. 400 `invalid_model` otherwise. Takes effect on the next AI call with no restart; a builder run keeps the model it was queued with, an Assistant turn the model it started with. Returns the `GET` fields without `models`, plus `warnings`. Audited as `ai.models` with old and new values. |
| `PUT /ai/prices/{model}` | s | Override a model's price: `{input, output, cache_write, cache_read, context_window, source_url, checked_at}`, USD per million tokens (cache prices 0 mean 1.25x and 0.1x of input; `context_window` 0 keeps the built in one). Applies to cost accounting on the next call. Returns the `GET /ai/models` body, whose models now also carry `cache_write_price`, `cache_read_price`, `price_source` (`builtin`, `manual` or `refresh`), `price_url`, `price_checked` and `override`. 400 `invalid_price`. Audited as `ai.prices` with old and new values. |
| `DELETE /ai/prices/{model}` | s | Reset a model to the built in price. Audited as `ai.prices`. |
| `GET /providers/refresh/settings` | a | The provider refresh: `{settings, defaults, ai_enabled, model: {model, source, input_price, output_price, pricing_known}, next_run, last_run, running, month_spend_usd, pending_reviews, can_edit}`. `settings` is `{schedule: off\|weekly\|biweekly\|monthly\|days, every_days, hour, scope: with_keys\|with_services\|all, include, exclude, include_peer, claude_prices, apply: auto\|review, max_run_usd, max_month_usd, max_providers, stale_days}`. See [Keeping provider offers fresh](flows.md#keeping-provider-offers-fresh). |
| `PUT /providers/refresh/settings` | s | Save those settings (400 `invalid` on a bad value). Audited as `provider.refresh.settings` with old and new values. |
| `POST /providers/refresh/run` | s | Start a run over the scope now. 202 `{run}`; 409 `refresh_busy` while a run goes, `refresh_budget` when the month's cap is spent, `nothing_due` when every provider was skipped; 503 `ai_disabled`. Audited as `provider.refresh.run`. |
| `POST /providers/{slug}/refresh` | s | Check now: re-check one provider whatever the scope and staleness. 202 `{run}`, same errors. Audited as `provider.refresh.check`. |
| `GET /providers/refresh/runs`, `GET /providers/refresh/runs/{id}` | a | Recent runs `{id, trigger: schedule\|manual\|provider, status: running\|done\|stopped\|failed, started_by, model, skipped: [{slug, reason}], stop_reason, providers, checked, changed, reviews, failed, pending, cost_usd}`; one run adds `items: [{slug, status: pending\|running\|unchanged\|applied\|review\|failed\|skipped, progress, detail, diff, version, review_id, cost_usd}]`. The slug `_claude_prices` is Anthropic's model prices. |
| `GET /providers/refresh/reviews?status=pending\|all` | a | Proposals waiting for review: `{reviews: [{id, slug, run_id, status, base_version, offers, diff: {added, removed, changed: [{name, fields: [{field, from, to}], source_url}]}, summary, reason}]}`. |
| `POST /providers/refresh/reviews/{id}/apply`, `.../dismiss` | s | Apply (publishes a version with source `refresh`, or saves Claude prices as overrides) or drop a proposal. 409 `stale` when the provider (or, for `_claude_prices`, a proposed model's price) changed since, `not_pending` when already decided or superseded. Audited as `provider.refresh.apply` and `provider.refresh.dismiss`. |
| `GET /health/settings` | a | Background key health checks: `{interval, interval_sec, source: saved\|env, saved, env, choices}`. `interval` is the one in effect (`off`, `15m`, `30m`, `1h`, `6h`, `12h`, `24h`, `7d`, or another duration from the environment); `source` says whether it was set on the Settings page or comes from `ACNOLOGIA_HEALTH_INTERVAL`. |
| `PUT /health/settings` | s | `{interval}`: one of `choices`, or `""` to go back to `ACNOLOGIA_HEALTH_INTERVAL`. Saved on this server and read by the worker on every pass, so it applies within a minute without a restart. 400 `invalid` otherwise. Audited as `settings.health_interval`. |
| `GET /settings` | a | The configuration only the environment sets, for the Settings page: `{version, access_gate_on, env: [{name, set, secret, value}]}`. `value` is the effective value (the default when the variable is unset). Secrets such as `ACNOLOGIA_MASTER_KEY`, `ACNOLOGIA_BOOTSTRAP_TOKEN` and `ANTHROPIC_API_KEY` report only `set`. |
| `GET /ai/runs`, `GET /ai/runs/{id}?after=n` | m | Runs and their live steps. |
| `POST /ai/runs` | a | Start a run: `{kind, provider_slug, context, urls, test_key, auto_publish, create_service}`. |
| `POST /ai/runs/{id}/cancel`, `POST /ai/runs/{id}/publish` | a | Cancel; publish a run waiting for review. |
| `DELETE /ai/runs/{id}` | a | Delete a finished run and its steps. 409 `run_busy` while it is queued, running, testing or publishing. Audited. Spend already recorded stays in Usage. |
| `DELETE /ai/runs` | a | Clear finished runs: deletes every failed, cancelled and published run and returns `{deleted}`. Runs waiting for review are kept. |
| `POST /ai/assist` | a | "Fill with AI" for dashboard forms. `form: "guide"` with `current: {provider: <slug>, ...guide}` drafts a provider's usage guide fields. |
| `GET /chat/threads`, `POST /chat/threads` | m | Your assistant conversations (never other users'), and whether AI is enabled. |
| `GET /chat/threads/{id}`, `DELETE /chat/threads/{id}` | m | One conversation's transcript; delete it. |
| `GET /chat/threads/{id}/images/{image_id}` | m | One image of your own chat, as its media type. User items name theirs in `images: [{id, media_type}]`. |
| `GET /chat/threads/{id}/logos/{logo_id}` | m | One candidate logo `find_logo` found in your own chat, served sandboxed. `find_logo` rows and `ask` items of kind `logo` name theirs in `logos: [{id, label}]`; answer a logo question with `{ask_id, choice}`, the logo id or `none`. |
| `POST /chat/threads/{id}/messages` | m | `{text, images}`, text up to 1 MB, and up to 4 images `[{media_type, data}]` (base64, PNG, JPEG, GIF or WebP, 700 KB each; the bytes decide the type), text or images or both. Images go to Claude as they are, so keys in a screenshot are not vaulted; the latest 6 images of a chat ride along with each call. Keys in the text go to the thread's vault before anything reaches Claude. Runs the assistant until it answers; returns the new transcript items. 409 while a previous message is still running, 503 when AI is off. |
| `POST /chat/threads/{id}/confirm` | m | `{pending_id, approve}`. Runs or cancels an action waiting for confirmation, then lets the assistant reply. |
| `POST /chat/threads/{id}/answer` | m | `{ask_id, names, choice, auto}`. Answers an `ask` item (label pasted keys, pick a choice, or let the assistant pick names) and continues the turn. |
| `POST /chat/threads/{id}/stop` | m | Stop the thread's running turn: cancels the model call and the tool calls not yet started, cancels the provider builds the turn started, waits for it to wrap up (up to 15 seconds), and answers like `GET /chat/threads/{id}` with a `stopped` item. With nothing running it only returns the thread. |
| `POST /chat/threads/{id}/compact` | m | Compact now: Claude summarizes the older messages and the summary replaces them in what the model is sent; the last 6 messages stay verbatim and the transcript keeps everything. Returns the new `compact` item. 400 `nothing_to_compact` when the chat is too short, 409 while a turn runs, 502 `compact_failed` when the summary call fails (nothing changes), 503 when AI is off. |
| `GET /identity` | a | This server's identity: `{id, name, url, url_source: env\|saved\|request, version, public_key, fingerprint}`. |
| `PATCH /identity` | s | `{name, url}`. `url` is ignored when `ACNOLOGIA_PUBLIC_URL` is set; `""` clears the saved one. |
| `GET /shares`, `GET /shares/{id}` | a | Shares this server gives, each with `mode`, `lease` (`1h`, `6h`, `24h`, `72h` or `7d`) and `lease_sec`, `ends_at` (the timer, the same value as `expires_at`), `end_action`, `private_network`, `key_scopes`, `service_keys {slug: {keys_shared, keys_total}}` (the keys each shared service's scope resolves to now, of the keys the share could use without a scope) and `usage {today_requests, today_cost, month_requests, month_cost, last_used_at, history (14 days), limit_hit}`; one share adds `per_service` request counts. A handover share adds `handover {keys: [{key_id, service, label, provider, live, handed_at, renewed_at, valid_until, wiped_at, wipe_reason, reported_requests, reported_status, reported_at}], last_revoke_push: {at, ok, detail} or null}` (`reported_*` is what the other server says, not measured here), and once revoked `rotate_checklist: [{key_id, service, label, provider, provider_name, provider_url, handed_at, wiped_at, key_exists}]`, every key the other server ever held. Every share also has `recipient` (`server` or `person`), `label`, `email`, `claimed_at`, `claim_expires_at` and `revealed_keys: [{key_id, service, label, provider, revealed_at}]` (empty unless a reveal share was claimed); a reveal share that ended (revoked or expired) after its claim has `rotate_checklist` in the same shape, `handed_at` being when the key was revealed. Never carries the invite, the claim code, the token, a key or a sealed key. |
| `GET /shares/analytics` | a | Sharing analytics over `?days=` (1 to 90, default 30): `{days, since, retention_days, totals {shares, live_shares, recipients, requests, errors, cost, input_tokens, output_tokens, live_seconds}, series [{day, requests, errors, cost, input_tokens, output_tokens}], shares [...]}`. Each share has `recipient` (`server`, `person` or `link`), `who`, `mode`, `status`, `tracking` (`measured` for proxy shares; `reported` for handover shares, where `requests` is the lifetime count the other server reported and `cost` an estimate at the provider's per request price, with `cost_estimate: true`; `none` for reveal shares, which only have `keys_revealed`), `started_at`, `ended_at`, `live_seconds`, `requests`, `cache_hits`, `errors`, `cost`, `avg_latency_ms`, `input_tokens`, `output_tokens`, `token_calls`, `first_used_at`, `last_used_at`, `active_days`, `services [{slug, requests, errors, cost, input_tokens, output_tokens}]`, `claimants [{token_id, name, requests, cost, last_used_at, revoked}]` (one per token, so one per claim of a reusable link) and `days`. Requests, errors, latency and cost come from events, so they reach back only as far as `ACNOLOGIA_EVENT_RETENTION_DAYS`. Tokens are what LLM services report in their answers (`input_tokens`, `prompt_tokens` or `promptTokenCount`, and the output counterparts), read as the answer passes through the proxy, and kept per app, service and day. |
| `POST /shares` | s | `{name, note, recipient: server\|person, label, email, mode: proxy\|handover\|reveal, lease, services, providers, key_scopes, limits, ends_at, end_action: expire\|revoke, include_hidden, private_network, invite_valid: 1h\|24h\|7d, claim_valid: 1h\|24h\|7d\|30d, reusable, max_claims}`. For `recipient: person` see [Sharing with people](#sharing-with-people): it needs a `label`, takes `mode` proxy or reveal, and returns `{share, claim_url}` instead of an invite. `ends_at` is RFC 3339 or `""` for no end; `expires_at` is still accepted as its alias (`ends_at` wins when both are sent). `lease` (default `24h`) is how long a handed over key stays valid without renewal. A handover share refuses any request or budget limit with 400 (the other server calls the provider itself, so this server cannot count); send the limits as null or leave them out. A handover share that includes an OAuth service is refused with 400 `oauth_handover_refused` (handing its accounts over would send their refresh tokens to the other server); share it in proxy mode instead. `private_network` lets the revoke push reach a receiver on a private address (otherwise the push uses the public only client). Returns `{share, invite}`; the invite is shown once. Services from another server (provider `acnologia-peer`, or holding keys handed over to this server) are refused. Audited as `share.created` with the services, providers and key scope modes. |
| `PATCH /shares/{id}` | s | Same fields but `invite_valid`. `mode` changes only while the share is pending (400 after redeem: create a new share). The status is never taken from the edit: an edit saved after a revoke gets 409 `share_revoked`, and one saved after a redeem or claim leaves the share active. Changes reach the receiver at its next sync; a new key scope applies to the very next request. `ends_at: ""` clears the timer; an expired share moved into the future turns active again. Audited as `share.updated`. |
| `POST /shares/{id}/extend` | s | `{ends_at}`: move the timer later (RFC 3339, in the future and after the current end) or `""` for no end. An expired share turns active again; a handover share's keys are handed over again at the receiver's next sync. 409 on a revoked share. Audited as `share.extended`. |
| `POST /shares/{id}/pause`, `/resume`, `/revoke` | s | Pause (reversible) or revoke (final). Both refuse the very next request. Revoking a handover share also sends the signed revoke push and records the result in `handover.last_revoke_push` (`wiped 1 key(s) at ...`, or `not reached (...); the keys are deleted by <time> when their lease ends`). Audited as `share.paused`, `share.resumed`, `share.revoked` and `share.revoke_push`. |
| `POST /shares/{id}/invite` | s | A new invite for a share not redeemed yet: `{invite_valid}`. The old invite stops working. 409 `person_share` for a share with a person. |
| `POST /shares/{id}/claim-link` | s | A new claim link for a share with a person not claimed yet: `{valid: 1h\|24h\|7d}` (default 24h). Returns `{share, claim_url, claim_expires_at}`, shown once; the old link stops working. 409 `already_claimed` once claimed or ended, 409 `not_person_share` for a share with a server. Audited as `share.claim_link`. |
| `GET /peers` | a | Shares other servers gave this one: status, `mode`, `local_services`, imported `providers`, `last_sync_at`, `last_error`, the owner's `fingerprint`. A handover link adds `handover {keys: [{key_id, remote_key_id, service, label, valid_until, status}]}`: the keys held here and when each is deleted unless renewed. Never carries the token or a key. |
| `POST /peers/preview` | s | `{invite, trusted}`: fetch the owner's identity and what the invite shares, without redeeming it. |
| `POST /peers` | s | `{invite, prefix, trusted, owner_id}`: redeem the invite and create the local services. `owner_id` makes the call fail if the server at the URL is not the one previewed. |
| `POST /peers/{id}/sync` | s | Read the owner's manifest now. With `?async=1` (or `Prefer: respond-async`) it answers 202 with a [job](#jobs). |
| `GET /peers/{id}/providers` | a | Provider specs imported through the link: `{providers: [{provider, name, kind: shared\|dependency, for_services, services (remote slug to local id), imported_version, remote_version, local_version, imported_at, edited_here, update_available, base_url, remote_base_url, missing}]}`. Versions named `imported` and `remote` are the owner's; `local_version` is this server's right after the import. |
| `POST /peers/{id}/providers/{slug}/pull` | s | Update an imported provider to the owner's current spec: `{allow_base_url_change}`. 409 `base_url_changes` (with `from` and `to`) when the new spec moves the base URL and `allow_base_url_change` is not set; 409 `edited_here` when the provider was edited on this server since the import. Audited as `provider.pulled`. Returns the same list as the GET. |
| `DELETE /peers/{id}` | s | Disconnect: delete any handed over keys, tell the owner, delete the token and the local services' key. If the handed over keys cannot be deleted, nothing changes and the owner is not told (500; try again). On a link already disconnected or revoked, remove it from the list, deleting any handed over key still tied to it. |
| `GET /users`, `POST /users`, `PATCH /users/{id}`, `DELETE /users/{id}` | s | User management. A password reset ends that user's sessions and revokes their admin API tokens and control MCP sign ins (resetting your own keeps the session or token you send it with); the last active superadmin cannot be removed. |
| `GET /version` | m | `{current, latest, release_url, update_available, upgrade_command, upgrade_doc, checked_at, schema_version}`. `schema_version` is the database schema version. `latest` is the newest GitHub release, checked every few hours; `null` when GitHub does not answer. `update_available` is `null` for a build that is not a release number. |
| `GET /trash` | a | Deleted keys, services and apps: `{items: [{id, kind, target_id, name, service, hint, keys, hidden, deleted_by, deleted_at, expires_at}], ttl_days}`. Items that are or hold a hidden key are listed for superadmins only. |
| `POST /trash/{id}/restore` | a | Bring an item back as it was. 409 `restore_conflict` when its slug or secret was taken meanwhile, 409 `restore_blocked` when its service is in the trash too or its provider is gone. Audited as `trash.restore`. |
| `DELETE /trash/{id}` | s | Delete an item for good now. Audited as `trash.purge`. |
| `POST /backup` | s | Download a copy of the database (`application/vnd.sqlite3`, `acnologia-backup-<time>.db`). Keys in it stay encrypted; see [Backups](configuration.md#backups). |
| `GET /audit` | s | Audit log, newest first: `{audit, next_cursor}` (max 1000 rows). Each row has `user_email`, `action`, `target`, `detail` and who acted beyond the person: `via`, `token_id`, `app_id` and `client`. Filters `via`, `token_id`, `app_id`, `client` (a part of it, any case), `action`, `service_id` (the service and its keys), `since`, `after_id`, `before_id` and `limit`. |

### Dry runs, idempotency and the trash

Agents and scripts can drive the admin API without fear of doing a thing twice or by mistake.

**Dry run.** Add `?dry_run=1` to any `POST`, `PUT`, `PATCH` or `DELETE` under `/api/admin` and nothing changes. The route's own checks run (the role it needs, session only routes, apps that back a share), then, instead of the handler, a description: `{dry_run: true, method, path, would, ...}`. Creating and deleting services, adding and deleting keys, creating and deleting apps, creating and revoking admin and app tokens, and creating and revoking shares check the body as the real call would and name their target, for example `"would": "add 3 keys to service serpapi and skip 1 already there"`. Any other write checks that its body parses and its target exists. A body that would fail gets the same error the real call gives.

**Idempotency-Key.** Send `Idempotency-Key: <your key>` with any admin write and a retry with the same key within 24 hours gets the first answer back, marked `Idempotent-Replayed: true`, instead of running again. It works like the proxy's: 2xx and 4xx answers are kept except 408, 425 and 429, and a 5xx is not. A key belongs to the user, the API token, control MCP connection or the user's dashboard sessions, and the role it acts with, so another connection or a lower role never gets the answer. The same key with another method, path or body gets 422 `idempotency_key_reused`, and a retry while the first request still runs gets 409 `idempotency_in_progress` with `Retry-After`. Kept answers are stored encrypted with the master key, since some hold a new token: a retry with the same key gets that same token again, so a client that lost the answer does not mint a second one, and no other key or connection ever gets it. That encrypted answer is the only place a token's plaintext is kept, for 24 hours or until the user is deleted. A key reveal and a backup are never kept. Keys are at most 255 characters.

**The trash.** Deleting a key, a service or an app moves it to the trash for 7 days. The answer carries `restore_id` and `expires_at`. While it is there it is gone from every list, the proxy, leases, MCP and counts; a trashed service gives up its slug and a trashed key its secret, so you can add new ones in their place. `POST /api/admin/trash/{id}/restore` brings it back as it was: a key rejoins its pool with the status, cooldown, quota and usage it was trashed with, a service comes back with the keys it took along (and services that used its keys use them again), an app's tokens work again (tokens revoked before stay revoked). After 7 days the server deletes it for good; a superadmin can do that sooner with `DELETE /api/admin/trash/{id}`. Hidden keys stay hidden: an item that is or holds one is seen, restored and purged only by a superadmin. Every delete, restore and purge is audited.

In the control MCP, every write tool that is one admin route takes `dry_run` and `idempotency_key`, and `acnologia_list_trash`, `acnologia_restore_trash`, `acnologia_purge_trash`, `acnologia_server_version` and `acnologia_backup_database` cover the rest. In `acn`, `--dry-run` and `--idempotency-key <key>` work on every command, with `acn trash [restore|purge <id>]`, `acn backup [-o file]` and `acn version --server`.

### Reading events and the audit log

`GET /events` and `GET /audit` answer the newest rows first, as they always
did, plus `next_cursor`. To read new rows as they come, pass `next_cursor`
back as `after_id`: the answer then holds the rows after it, oldest first,
and a new `next_cursor`. When nothing is new the answer is empty and
`next_cursor` stays the same. `after_id=0` reads from the oldest row kept.
`before_id` pages back through older rows, newest first. `since` takes RFC
3339, Unix seconds, or a duration back from now such as `15m` or `24h`. A
bad `since`, `after_id` or `before_id` answers 400 `invalid`.

Events are also where notifications are kept. A notification's kind has a
dot (`key.cooling`, `app.limit_near`, `job.done`; see
[webhook events](configuration.md#webhook-events)), its `detail` is the
message and its `data` holds the structured fields. Plain events (`proxy`,
`lease`, `rate_limited`, `health` and the rest) have none. Events of an app
carry `token_id`, the app token that made the call. Members and admins
never see the events of hidden keys.

Every audit row says how the change came in:

| `via` | Meaning | `token_id` |
|---|---|---|
| `dashboard` | A signed in browser session. | none |
| `assistant` | The dashboard's Assistant, during a chat turn. | none |
| `api` | An admin API token, or an app token outside MCP. | the admin token, or the app token |
| `cli` | The `acn` command line (it sends `X-Requested-With: acnologia-ctl` and `User-Agent: acn/<version>`; either one is enough). | the admin token |
| `control_mcp` | The control MCP. | the admin token |
| `app_mcp` | An app's MCP with an app token. | the app token |
| `oauth` | An app's MCP with an OAuth access token. | none; the grant is in `client` |

`client` is the MCP client's `name/version` from `initialize` (remembered
for the calls after it), else the `User-Agent`, cut to 120 characters. A
call made with an OAuth access token has no app token id, so its `client`
starts with `oauth-grant/<grant id>` and a space, then the client name
(`oauth-grant/Xy12... claude-ai/1.0`). The grant id is the connection's
`id` in `GET /api/oauth/apps/{id}/connections`, and
`?client=oauth-grant/<grant id>` finds that connection's rows.
`app_id` is set for app calls. Rows the server writes on its own (timers,
background work) have an empty `via`.

### Event streams

`GET /api/admin/events/stream` (a session or an admin API token) and `GET
/api/v1/events/stream` (an app token) send events as server sent events, so
an agent can wait for them instead of polling. Each message is one event:

```text
id: 4182
data: {"id":4182,"ts":"2026-11-25T10:00:00Z","kind":"key.cooling","service_id":1,"service_slug":"serpapi","data":{"until":"2026-11-25T10:01:00Z","reason":"rate_limited"}}
```

The admin stream sends the same JSON as `GET /events` and takes its filters
(`service_id`, `key_id`, `app_id`, `token_id`, `kind`). A new stream starts
after the newest event; `?after_id=` starts it after a cursor. On reconnect
the client sends `Last-Event-ID` (EventSource does this on its own) and gets
every event it missed, as far back as event retention keeps them. A comment
line (`: ping`) comes every 25 seconds to keep proxies from closing the
connection, and the server closes a stream after an hour, so the client
reconnects with its cursor. Notifications arrive as soon as they are
recorded; other events within about a second. A server holds at most 64
open streams and 4 per person or app; past that it answers 503
`too_many_streams` with `Retry-After`. Streams end when the server shuts
down, and within about a second of the caller losing access: a session that
ended, a revoked token, a person disabled, deleted or given another role, or
an app that was disabled, trashed or given other services. A reconnect then
gets what the caller may see now.

### Jobs

Slow admin operations can run in the background: `POST /keys/check-all`,
`POST /services/{id}/check`, `POST /peers/{id}/sync` and `POST
/services/{id}/mcp/sync` take `?async=1` or the header `Prefer:
respond-async`. They answer 202 at once:

```json
{"job_id": 12, "status": "queued", "status_url": "/api/admin/jobs/12", "job": {...}}
```

with `Location` set to `status_url`. Without the flag they wait and answer
as before. `GET /api/admin/jobs/{id}` answers `{job, status_url}`, where the
job is `{id, kind, target, status, done, total, result, error, created_by,
created_by_email, via, created_at, started_at, finished_at}`. `status` is
`queued`, `running`, `done` or `failed`. `done` and `total` count keys for
the key checks. `result` is what the call would have answered without the
flag; a call that would have failed makes a failed job with its message in
`error`. Kinds are `keys.check_all`, `keys.check`, `keys.check_new` (the
check after adding keys, through the admin route or the app MCP's
`add_keys`, whose result carries `check_job_id`), `peer.sync` and
`service.mcp_sync`.

A second request for the same work while yours is queued or running joins
it and gets the same job. Two jobs run at a time and the rest wait. A job
cut off by a restart is marked failed. `GET /api/admin/jobs` lists jobs
newest first without their results, with filters `kind`, `status`, `limit`
(max 200) and, for a superadmin, `mine=1`. Each person sees their own jobs;
a superadmin sees every job. Finished jobs are kept for a week. When a job
ends, a `job.done` event with `{job_id, kind, target, status, status_url}`
reaches the event streams and the webhooks that list it.

### Control MCP (`/mcp/control`)

`POST /mcp/control` is a second MCP server, for people operating Acnologia
from an MCP client (Claude Code, Claude Desktop, claude.ai, Cursor). Apps use
`/mcp` instead. It speaks the same JSON-RPC as `/mcp` (streamable HTTP, JSON
responses, protocol `2025-06-18`, or the client's own when it is one of
`2025-11-25`, `2025-06-18`, `2025-03-26` or `2024-11-05`); `DELETE` answers 204 and other methods
405. The flow is in [flows.md](flows.md#control-mcp).

- **Auth.** Only an admin API token, `Authorization: Bearer acnadm_...`. The
  call acts as the token's owner with the lower of the owner's role and the
  token scope, as on `/api/admin`. An app token, a dashboard session or no
  token gets 401 with `WWW-Authenticate: Bearer realm="acnologia"`, and the
  message points app tokens to `/mcp`. Behind the access password the admin
  token opens it, as it does `/api/admin`.
- **How tools run.** Each tool is an in process request to the matching
  `/api/admin` route with the same token and client address (and
  `X-Requested-With: acnologia-mcp`). The route's role check, session only
  rule, share app rule, validation and audit all apply. Service inputs take
  an id, slug or name.
- **Listing.** Tools the caller's role cannot use are left out. Members see
  reads; admins add writes and `call`; superadmins add sharing and refresh
  writes and the `admin` group.
- **Names.** Tools are listed as `acnologia_<name>` (`acnologia_list_keys`,
  `acnologia_delete_service`), so they do not clash with another server's
  tools; this section names them without the prefix. A call by the old name
  still works, and `exclude` and `batch` take either form. The instructions,
  descriptions, prompts and errors use the prefixed names. Every tool has a
  `title` and states `readOnlyHint`, `destructiveHint`, `idempotentHint` and
  `openWorldHint`.
- **Confirm step.** Destructive tools (deletes, revokes, rotate, disconnect,
  a raw `DELETE`) take `confirm`. Without `confirm: true` nothing changes and
  the result says what would happen, for example the service and its key
  count. `confirm=off` turns the step off for clients that ask the user
  themselves.
- **Results.** The route's JSON as text, plus `structuredContent` when it is
  an object. Results are capped at 64 KB, so they fit in an agent's context.
  A list tool's page is cut to the items that fit, with `trimmed` saying so
  and `next_offset` set; any other result over the cap is cut with a note
  that suggests `fields`, `filter`, `limit` or `summary`.
- **Errors.** A failed call has `isError: true`. The text starts `HTTP
  <status> <code>: <message>` (then `Hint: ...` when the route gave one),
  and `structuredContent` holds every field of the route's error object
  (`code`, `message`, and `hint` or `fix` where the route sets them) plus
  `status`, so an agent can branch on `code`. A problem found before the
  route runs has `{code, message}` too: `invalid` for a missing input,
  `forbidden` when the role or connection cannot use the tool. Tools that
  declare an `outputSchema` keep these fields in the text only, since
  clients check `structuredContent` against the schema.
- **Shaping.** Every read tool, `api_request` and each `batch` call take:
  - `fields`: dot paths to keep, from the top. Lists pass through, so
    `services.slug` keeps every service's slug.
  - `filter`: `{field: value}` on the top level lists. Text matches as a
    case insensitive substring, numbers and booleans exactly, and dot paths
    reach nested fields.
  - `limit` and `offset` on the top level lists.

  A filtered or paged result adds `_matched: {list: count}`, the matches
  before paging. List tools page instead (below). Shaping runs before the
  64 KB cap, so it can bring a big result under it. `provider_guide` and
  `service_guide` take `format: markdown` for the Markdown alone.
- **Paging.** The list tools (`list_services`, `list_keys`, `list_events`,
  `list_apps`, `list_app_tokens`, `list_providers`, `list_ai_runs`,
  `list_webhooks`, `list_egress`, `list_groups`, `list_shares`,
  `list_peers`, `list_users`, `list_audit`, `list_refresh_runs`,
  `list_refresh_reviews`, `list_capabilities`, `assistant_threads`,
  `list_routes` and `search`) return one page of their list with
  `total`, `count`, `offset`, `has_more` and, when more follow,
  `next_offset`: pass it as `offset` for the next page. `limit` is the page
  size, 100 by default and at most 500; `list_providers` pages 25 (at most
  50), `list_audit` 200, `list_ai_runs` 50, and the refresh lists and
  `search` 50 (at most 200). `filter` runs before paging, so `total` counts
  the matches, and `fields` keeps the paging fields. `list_events` pages
  through up to 500 events and `list_audit` through up to 1,000 entries,
  and both pass their route's cursors and filters through (see
  [Reading events and the audit log](#reading-events-and-the-audit-log)):
  `list_events` takes `service`, `key_id`, `app_id`, `token_id`, `kind`,
  `after_id`, `before_id` and `since`; `list_audit` takes `via`,
  `token_id`, `app_id`, `client`, `action`, `service`, `after_id`,
  `before_id` and `since`. Their `next_cursor` covers the rows up to the
  end of the page returned, so calling again with `after_id` set to it
  skips nothing the page left out. `summary: true` returns counts instead of the whole list:
  `summarized: true`, `counts` by fields such as `status`, `kind`, `mode`
  and `provider` over every match, and only the first 5 rows (or `limit`
  rows), with the paging fields.
- **Output schemas.** `whoami`, `search` and the list tools except
  `list_ai_runs`, `list_peers` and the refresh lists declare an
  `outputSchema` that their `structuredContent` matches: the paging fields,
  and each item's id, name and a few other fields. Only the paging fields
  are required, since `fields` can drop the rest.
- **Search, batch and routes** (the `power` group, on by default).
  - `search` `{query, types, limit, offset}` looks through services, keys,
    apps, providers, shares, connected servers, webhooks, egress proxies,
    groups and users, and returns `{results: [{type, id, name, matched,
    value, details_tool}], searched, skipped}` with the paging fields;
    `details_tool` is the public name. Lists the role cannot read are
    skipped and named, and secret bearing fields (keys, webhook URLs) are
    never searched.
  - `batch` `{calls: [{tool, arguments}], stop_on_error}` runs up to 20
    tools in order and returns `{results: [{index, tool, ok, result,
    structured}], ran, failed}`. Each call is checked as if made alone
    (role, groups, read only and the confirm step), and a batch cannot
    contain `batch`.
  - `list_routes` `{contains}` lists every `/api/admin` route with the tool
    that covers it, the role it needs, its query parameters and its JSON
    body schema, for `api_request`. It reads the same descriptions as
    `/api/openapi.json` and pages like a list tool.
- **Calling providers.** `call_service` `{service, method, path, query,
  body, headers}` runs the request through the proxy as an app named
  `Control MCP`, created on first use (mode proxy, all services). Key
  rotation, retries, the breaker, the cache, usage and that app's limits all
  apply, and the key never reaches the client. It needs the admin role. Turn
  the app off or limit it on the Apps page. `list_service_examples` returns
  a service's documented calls as ready `call_service` arguments.
  `try_service` `{service, method, path, query, body, app_id, read_only}`
  is the [Try it](#try-it) panel: it runs as `app_id` or the internal Try it
  app and returns status, headers, latency and body. An object `body` is
  sent as JSON text.
- **Background jobs.** `check_all_keys`, `check_service_keys`,
  `sync_service_mcp` and `sync_peer` take `async: true` and answer at once
  with `{job_id, status, status_url, job}` (see [Jobs](#jobs)). `get_job`
  `{job_id}` reads one job and `list_jobs` `{kind, status, limit, mine}`
  lists them.
- **Access controls** (the `apps` group). `app_controls` reads an app's
  per-token default, tag budgets and deny rules in one call.
  `set_token_limits` `{app_id, limits}` and `set_tag_budgets` `{app_id,
  budgets}` replace them (`{}` and `[]` remove them), and `tag_usage`
  `{app_id, days}` is the use per caller tag value. `list_deny_rules`,
  `add_deny_rule` `{app_id, method, service, host, path_prefix, note}` and
  `delete_deny_rule` `{app_id, rule_id}` manage deny rules; the delete asks
  first. `create_app_token` takes `limits` and `pinned_tags`, and
  `update_app_token` `{app_id, token_id, name, limits, pinned_tags}`
  changes a token (`{}` clears limits or pinned tags). `get_spend_ceiling`
  reads the server's daily spend ceiling and `set_spend_ceiling` `{usd}` or
  `{reset: true}` saves it (superadmin).
- **Demo data** (the `services` group, superadmin). `demo_status`,
  `load_demo` `{force}` and `remove_demo` (asks first) call
  [`/api/admin/demo`](#demo-data).

Options go in the endpoint URL's query or in headers. The header wins when
both are set:

| Query | Header | Effect |
|---|---|---|
| `groups=services,keys` | `X-Acnologia-MCP-Groups` | Only these groups; `all` is every group. Default: every group except `admin`, `secrets` and `raw`. |
| `exclude=delete_service` | `X-Acnologia-MCP-Exclude` | Drop tools by name, with or without the `acnologia_` prefix. |
| `read_only=1` | `X-Acnologia-MCP-Read-Only` | List only read tools and refuse the others. |
| `confirm=off` | `X-Acnologia-MCP-Confirm` | No confirm step. Default `on`. |

| Group | Tools |
|---|---|
| `overview` | `overview`, `checklist`, `usage_report`, `explain_spend`, `list_events`, `settings_summary`, `whoami`, `health_settings`, `update_health_settings`, `list_jobs`, `get_job` |
| `services` | `list_services`, `get_service`, `create_service`, `update_service`, `delete_service`, `quickstart`, `service_breaker`, `reset_breaker`, `cache_stats`, `purge_cache`, `check_service_keys`, `get_service_mcp`, `sync_service_mcp`, `set_service_mcp_tool_access`, `service_rotation`, `set_rotation`, `fetch_service_logo`, `set_service_logo`, `delete_service_logo`, `fill_service_logos`, `demo_status`, `load_demo`, `remove_demo` |
| `keys` | `list_keys`, `key_details`, `add_keys`, `update_key`, `delete_key`, `check_key`, `check_all_keys`, `reset_key`, `shared_keys`, `link_service_keys`, `link_all_shared_keys`, `link_service_family` |
| `apps` | `list_apps`, `create_app`, `update_app`, `delete_app`, `rotate_app_token`, `list_app_tokens`, `create_app_token`, `rename_app_token`, `revoke_app_token`, `app_usage`, `get_app_mcp`, `update_app_mcp`, `update_app_token`, `app_controls`, `set_token_limits`, `set_tag_budgets`, `tag_usage`, `list_deny_rules`, `add_deny_rule`, `delete_deny_rule`, `get_spend_ceiling`, `set_spend_ceiling` |
| `providers` | `list_providers`, `get_provider`, `provider_guide`, `write_provider_guide`, `validate_provider`, `create_provider`, `update_provider`, `delete_provider`, `rollback_provider`, `live_check_provider`, `fetch_provider_logo`, `set_provider_logo`, `delete_provider_logo`, `check_provider_offers` |
| `call` | `call_service`, `service_guide`, `list_service_examples`, `forward_proxy_setup`, `rotate_forward_proxy_ca`, `try_service` |
| `ai` | `ai_status`, `ai_models`, `update_ai_models`, `set_ai_price`, `reset_ai_price`, `ai_rules`, `update_ai_rules`, `ai_assist`, `start_provider_build`, `list_ai_runs`, `get_ai_run`, `cancel_ai_run`, `publish_ai_run`, `delete_ai_run`, `clear_ai_runs`, and the Assistant: `assistant_threads`, `assistant_thread`, `assistant_new_thread`, `assistant_send`, `assistant_confirm`, `assistant_answer`, `assistant_steer`, `assistant_stop`, `assistant_compact`, `delete_assistant_thread` |
| `routing` | `list_webhooks`, `create_webhook`, `update_webhook`, `delete_webhook`, `test_webhook`, `list_egress`, `create_egress`, `update_egress`, `delete_egress`, `test_egress`, `list_groups`, `create_group`, `update_group`, `delete_group`, `list_capabilities`, `get_capability`, `create_capability`, `update_capability`, `delete_capability`, `try_capability` |
| `sharing` | `get_identity`, `update_identity`, `list_shares`, `get_share`, `share_analytics`, `create_share`, `update_share`, `pause_share`, `resume_share`, `revoke_share`, `extend_share`, `share_invite`, `share_claim_link`, `list_peers`, `preview_peer`, `connect_peer`, `sync_peer`, `disconnect_peer`, `list_peer_providers`, `pull_peer_provider` |
| `refresh` | `refresh_settings`, `update_refresh_settings`, `run_refresh`, `list_refresh_runs`, `get_refresh_run`, `list_refresh_reviews`, `apply_refresh_review`, `dismiss_refresh_review` |
| `admin` (off by default) | `list_users`, `create_user`, `update_user`, `delete_user`, `list_audit` |
| `secrets` (off by default) | `reveal_key` |
| `raw` (off by default) | `api_request` `{method, path, query, body, dry_run, idempotency_key}` for any `/api/admin/...` route not covered above |

`api_request` refuses paths outside `/api/admin/`, and also refuses
`/api/admin/tokens`, `PATCH /api/admin/me` and the Assistant's chat routes,
which have their own tools. On a write it takes `dry_run` and
`idempotency_key` like the other write tools: the key is sent as the
`Idempotency-Key` header, and a dry run DELETE needs no `confirm`.

Some of the tools in more detail:

- `quickstart` `{provider, slug, keys, text, app_name, mode}` (admin,
  destructive) sets up a catalog provider in one call. It creates the
  service, or uses the one with that slug when it is for the same provider,
  adds the keys (strings or `{secret, label}` objects, or pasted `text`),
  creates an app allowed to use the service, and returns `{service, keys:
  {added, skipped}, app, token, proxy_url, mcp: {url, claude_code, config}}`.
  The token is shown once. Each step goes through its route, and a failed
  step returns the error with `step` and what was already `done`.
- `checklist` reads `GET /api/admin/checklist`.
- `try_capability` `{slug, params, service, raw}` calls a capability through
  the proxy as the `Control MCP` app and returns the status, the service that
  answered, the services tried and the body.
- `assistant_send` `{thread_id, text, wait_sec}` sends a message to the
  dashboard Assistant (a new chat when `thread_id` is empty) and waits up to
  `wait_sec` (default 60, at most 240) for its answer. It returns
  `{thread_id, done, turn, items}` with the items added since the message.
  When the Assistant asks to confirm an action (an item with `kind:
  confirm`) or asks a question (`kind: ask`), `next` says to answer with
  `assistant_confirm` or `assistant_answer`, which wait the same way. The
  Assistant runs as you, with the same token, so its own tool calls have
  your role and scope.
- `set_service_mcp_tool_access` `{service, name, access}` marks one synced
  upstream MCP tool as read only (`read`), as a write (`write`), or back to
  the upstream's own hint (`""`).

**Resources:** `acnologia://overview`, `acnologia://services`,
`acnologia://llms-full.txt`, and `acnologia://docs/{slug}` for each page under
`/docs/{slug}.md` (also offered as a resource template).
**Prompts:** `onboard_provider`, `health_report`, `set_up_app` and
`share_with_person`.

### Sharing between servers

The routes one Acnologia server calls on another. An owner can let a
receiver use some of its services through its proxy, or give it provider
specs. In proxy mode (the default) keys never leave the owner. In handover
mode they are sealed to the receiver, which can then keep them, so revoke
only makes a cooperating server delete them. The flow is in
[flows.md](flows.md#sharing-between-servers) and the security model in
[security.md](security.md#sharing-between-servers).

| Route | Auth | Purpose |
|---|---|---|
| `GET /.well-known/acnologia` | none | `{id, name, version, public_key (base64 Ed25519), url, box_public_key (base64 X25519, what handed over keys are sealed to), redeem (the newest redeem message version it checks, 3)}`. The id is `acn_srv_` and the first 20 characters of the lowercase base32 SHA-256 of the key. |
| `POST /api/peer/v1/preview` | invite | `{invite, share_id}`: the share's name, services and providers. Does not use the invite up. |
| `POST /api/peer/v1/redeem` | invite and signature | `{invite, share_id, id, name, url, public_key, nonce, signature, box_public_key, owner_id}`. Current receivers send `owner_id` and sign `acnologia-redeem-v3\n<owner id>\n<share id>\n<sha256 hex of the invite secret>\n<nonce>\n<receiver id>\n<box public key or empty>`; the owner refuses an `owner_id` that is not its own. Without `owner_id` the older messages still redeem: Ed25519 over `acnologia-redeem-v1\n<share id>\n<sha256 hex of the invite secret>\n<nonce>\n<receiver id>`, or, when `box_public_key` is sent, over `acnologia-redeem-v2\n...\n<receiver id>\n<box public key>`. A handover share needs `box_public_key` (400 `box_key_required`). Returns `{token, owner, manifest}` once. 409 `invite_used`, 410 `invite_expired`, 404 `invite_invalid`, 401 `bad_signature`, 400 `bad_identity`, 400 `self_redeem` when a server redeems its own invite. |
| `GET /api/peer/v1/manifest` | share token | `{share_id, name, status, mode, lease_sec, end_action, limits, expires_at, services: [{slug, name, provider, category, description, logo_url, available}], providers: [{slug, name, version, shared, spec, ...}]}`. No key data. |
| `POST /api/peer/v1/leave` | share token | The receiver disconnected; the share is revoked and shows as left by the peer. |
| `GET /api/peer/v1/providers/{slug}/logo` | share token | The logo of a provider in this share's manifest (shared, or used by a shared service). 404 for any other provider or when it has none. |
| `GET /api/peer/v1/keys` | share token | Handover shares only (409 `not_handover` for a proxy share; 403 while paused, expired or revoked): `{share_id, lease_sec, services: [{slug, name, provider, base_url, auth_type, auth_name}], keys: [{id, service, label, tier, sealed_secret, valid_until}]}`. Each `sealed_secret` is `acnseal1_` + base64url(HPKE enc and ciphertext), sealed to the receiver's box key. Every call renews the lease (`valid_until = now + lease`). |
| `POST /api/peer/v1/report` | share token | `{keys: [{id, requests, status}]}`: the receiver says which handed over keys it holds, requests made with each and its pool status. The owner stores it as reported; a key missing from the list is recorded as deleted there. |
| `POST /api/peer/v1/revoke` | owner signature | `{share_id, owner_id, receiver_id, ts, nonce, signature}`, sent by the owner to the receiver. The signature is Ed25519 over `acnologia-revoke-v1\n<share id>\n<receiver id>\n<ts>\n<nonce>`, checked against the owner key pinned on the link. Deletes every key handed over through that link and marks it revoked: `{ok, wiped}`. 401 `bad_signature`, 400 `stale` (more than 5 minutes off), 409 `replay`, 404 `unknown_share`, 429 `rate_limited` (too many failed attempts from one address). |

**Key scopes.** `key_scopes` maps a shared service's slug to the keys the
share may use. A service without an entry uses every key.

| Mode | Shape | Meaning |
|---|---|---|
| `all` | `{"mode": "all"}` | Every key the share could use. Sending it removes the scope. |
| `count` | `{"mode": "count", "count": 3}` | At most N keys (N 1 or more): the first N still in rotation, by priority then id. Invalid, banned and disabled keys are out of rotation and the next key takes their place; a key cooling down or out of quota still counts, so the share does not spread onto every key. |
| `pick` | `{"mode": "pick", "key_ids": [4, 9]}` | Only the listed keys. Each must be a key of that service (400 otherwise), and a hidden key needs `include_hidden` (400 otherwise). A deleted key drops out. |

The rules for restricted and hidden keys still apply in every mode. Sending
`key_scopes` replaces all of them. A scope for a service the share does not
include is a 400, and a service removed from the share loses its scope. The
pool applies the scope on every pick, so a scope that leaves no usable key
answers 503 `no_key_available`, and the manifest's `available` counts only
keys in the scope.

**Rate limits and errors.** Preview and redeem count only refused invites:
after 10 a minute and 100 a day from one client address, or 20 a minute and
500 a day from all addresses, they answer 429 `rate_limited`. A valid invite
never spends the budget, so a flood of junk cannot block a real one. Revoke
pushes have their own budget of the same size, spent only by refused pushes.
A share token route called with an ordinary app token gets 403
`not_a_share`. With the token of a revoked, paused or expired share it gets
403 `share_revoked`, `share_paused` or `share_expired`. All these routes, and
the well-known identity, stay open behind the access password lock.

### Sharing with people

A share whose `recipient` is `person` is for someone who does not run
Acnologia. Creating one returns `claim_url`,
`<public url>/claim/acnclaim_...`, shown once; only its hash is stored. The
person opens it, the page previews the share, and "Get my access" redeems the
code, which works once. The flow is in
[flows.md](flows.md#sharing-with-people) and the threat model in
[security.md](security.md#sharing-with-people).

**Rules on create and edit** (400 `invalid` otherwise):

- `label` is 1 to 80 characters.
- `email` is optional and only a label: loosely checked, never mailed.
- `mode` is `proxy` (default) or `reveal`. `handover` is for servers only and
  `reveal` for people only.
- `recipient` cannot change.
- A reveal share takes no request or budget limits, and its key scopes must
  resolve to at least one key it can show (400 `no_revealable_keys`). Hidden
  keys are never revealed, even with `include_hidden`, and neither are
  restricted, disabled, invalid, banned or handed over keys.

Timers, pause, resume, extend, revoke, audit and webhooks work as for a
server share.

**Links anyone can claim.** Send `reusable: true` (it implies
`recipient: person`) for a link meant for a team or a group. The same
`claim_url` can be redeemed again and again, and each claim mints its own
token on the share's one backing app. The link works until one of these
happens:

- it expires (`claim_valid` `1h`, `24h`, `7d` (the default) or `30d`);
- it is replaced with `POST /shares/{id}/claim-link`, allowed while the share
  is pending or active (tokens already claimed keep working);
- the share ends;
- `max_claims` claims were made (`0` or unset means no cap; it can be changed
  on edit).

Limits, pause and revoke cover everyone who claimed it at once. Each claim
gets its own token, so the backing app's per-token limits
(`PUT /api/admin/apps/{id}/token-limits`) give each claimant a cap of its
own inside the share's. A reusable
share is proxy only, so a forwarded link never shows raw keys. It takes no
`email`, its `label` defaults to "Anyone with the link", and `reusable`
cannot change. Shares carry `reusable`, `max_claims` and `claim_count`, the
preview adds `share.reusable`, and a full link answers 410 `claim_full`.

| Route | Auth | Purpose |
|---|---|---|
| `POST /api/claim/v1/preview` | claim code | `{code}` (the code, or the whole link). `{owner: {name, id, url}, share: {name, label, mode, ends_at, limits, services: [{slug, name, provider, category, description, logo_url}], providers: [{slug, name}], key_count}, claim_expires_at}`. `key_count` is how many keys a reveal share would show (0 for proxy); `logo_url` is the logo inlined as a `data:` image URI of at most 48 KB, or null (the logo routes need a dashboard session). No secret; does not use the link up. |
| `POST /api/claim/v1/redeem` | claim code | `{code}`. Burns the link and answers once. Proxy: `{token, base_url (the origin plus /proxy), mcp_url, limits, ends_at, services: [{slug, name, provider, category, proxy_url, auth: {type, name, prefix}, examples: [{name, method, path, query, body}], guide}]}`, where `guide` is the service's usage guide as Markdown (the same one `/api/v1/services/{slug}/guide` serves), which the claim page shows and offers as a `.md` download; the token is an app token on the share's backing app, proxy only, for the shared services. Reveal: `{keys: [{service, label, secret, provider, base_url, auth: {type, name, prefix}}], ends_at}`; each key is recorded as revealed. 409 `nothing_to_reveal` (the link is not used up) when the scope has no key to show right now. |

**Errors and limits.** Both routes answer:

- 404 `claim_invalid` for an unknown code;
- 409 `already_claimed` once redeemed;
- 410 `claim_expired` when the link ran out, or the share ended (revoked, or
  its timer passed), before the claim;
- 429 `rate_limited` past 10 refused codes a minute or 100 a day from one
  address, or 20 a minute or 500 a day from all addresses. This budget is
  their own, sized like the invite routes'. A code that opens a link never
  counts, and a malformed one is rejected without a lookup and not counted.

Both send `Cache-Control: no-store`. These two routes, the `/claim/<code>`
and `/me` pages, and the person's own calls with the token (`/proxy`,
`/api/v1`, `/mcp`) work through the access password lock. Nothing else does.

**What a person's token can do.** It works on `/proxy/{service}`,
`/api/v1/services`, `/api/v1/me` and `/mcp`, only for the shared services and
within the key scopes, limits and timer. It cannot lease (403
`lease_not_allowed`). On MCP it sees only the core and service tools, never
`acnologia_get_key`, insights or manage tools, whatever the app's MCP settings say. It
gets 401 on every dashboard route and 403 `not_a_share` on the server to
server routes. Pause, revoke and an ended timer refuse the very next call.

**Events.** Audit and webhook events: `share.created`, `share.claim_link`,
`share.claimed`, `share.revealed` (one per key, key id and service only),
`share.paused`, `share.resumed`, `share.revoked` and `share.expired`. When a
claimed reveal share ends, the audit log also gets `share.rotate_keys`.

### Logos (`/api/logos`)

| Route | Role | Purpose |
|---|:-:|---|
| `GET /providers/{slug}`, `GET /services/{id}` | m | Logo bytes, served with `nosniff` and a sandbox CSP. A service falls back to its provider's logo (for a shared service, the owner's provider's logo when this server has it). |

### Key account fields

Every key can record who it belongs to: `account_name`, `account_email`,
`account_phone` and `account_ref` (any other identifier, such as a username
or account id). All are optional strings of at most 200, 254, 40 and 200
characters, and the email must contain `@`. They count as personal data:
members receive them empty, and only admins and superadmins can search by
them on the Keys page.

### Assistant transcript items

`messages` and `confirm` return `{thread, items, all}`. `items` holds the
entries this request created or changed, and `all` the full transcript. Each
item has these fields:

| Field | Meaning |
|---|---|
| `kind` | `user`, `assistant`, `tool`, `confirm`, `ask`, `build` or `error` |
| `text` | message text, or what a confirmation will do. For a user message with keys, the prose without the keys |
| `keys`, `key_list` | for user messages with keys: how many, and `[{label, hint}]` in paste order (hint is the last four characters, never the secret) |
| `tool`, `input`, `ok`, `summary`, `detail` | for tool calls: name, input (secrets redacted), success, one line summary, result JSON |
| `pending` | for confirmations: `{id, status}` with status `waiting`, `approved`, `cancelled` or `expired` |
| `secret` | a new app token, present only in the response that created it |
| `link` | an in-app path to what the tool touched |
| `ask` | for `ask` items: `{id, kind: names\|choice, question, rows, choices, status, answer}` |
| `build` | for `build` items: a provider build the turn follows, `{run_id, title, status, phase, step, ...}` |
| `card`, `entities` | a rich result (keys added, a service, a provider) and the services, keys, apps and providers a tool named, with ids |
| `suggestions` | short follow ups proposed at the end of a turn |

## Demo data

A new server can load sample data so the first call works before anyone owns
a real key. A superadmin loads it from the Getting started card, or:

| Route | What it does |
|---|---|
| `GET /api/admin/demo` | `{loaded, service_id, service_slug, app_id}` |
| `POST /api/admin/demo` `{force?}` | Makes a service `demo` (Demo provider (sample data)), two keys, and an app `Demo app` that may use only that service. Returns `201 {service, app, token, try: {method, path, curl}}`. The token is shown once. Refused with `409 has_services` when the server already has services, unless `force` is true, and with `409 demo_loaded` when the demo is there already. |
| `DELETE /api/admin/demo` | Removes exactly what POST made: the service, its keys and the app. |

The demo service's provider is a fake API this server answers itself, at
`/api/v1/demo/upstream` on the listen port over loopback. It answers only
requests that carry one of the two demo keys, and nothing while no demo is
loaded:

- `GET /v1/hello`: a greeting and which demo key served it
- `GET /v1/models`: two fake models
- `POST /v1/echo`: the JSON body back

```sh
curl -H "X-Acnologia-Token: acn_..." https://key.example.com/proxy/demo/v1/hello
```

The base URL is fixed when the demo is loaded. If the server later listens on
another port, remove the demo and load it again.

## Try it

`POST /api/admin/services/{id}/try` (admin) sends one request through the
proxy, the same path an app's request takes, and returns what came back. The
service page's Try it panel uses it.

```json
{"method": "GET", "path": "/v1/hello?lang=en", "query": {"limit": "5"}, "body": "", "app_id": 0, "read_only": false}
```

- `path` may carry a query string; `query` adds to it.
- `body` is text and must be JSON when set.
- `app_id` runs the request as that app: its allowed services apply, and it
  is read-only when its only working tokens are. `0` runs it as the internal
  `Try it` app, a plain proxy app made on first use (no hidden keys, no
  lease), which you can limit or turn off on the Apps page.
- `read_only` runs it as a read-only token would: only GET reaches the
  provider.

The answer is `{status, latency_ms, headers, content_type, body,
body_truncated, app: {id, name, read_only}}`. The proxy scrubs keys from the
headers and body as usual, and the body is cut at 256 KB. A refusal from the
proxy (`service_not_allowed`, `read_only_token`, `no_key_available`) comes
back as the status and body of the try, not as an error of this route. Each
try is recorded as an event of kind `try`.
