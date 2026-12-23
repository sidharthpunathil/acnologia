# Changelog

## Unreleased

### Faster

**go-tests**

- The server tests take about a quarter of the time: 55 seconds for every
  package run one after another, down from 237 (medians of three runs on a
  busy machine). The api tests went from 180 seconds to 20, the store tests
  from 22 to 11.
- Tests that share no process wide state run in parallel, each test store
  starts from a copy of one migrated and seeded database, and the api tests
  hash passwords at the lowest bcrypt cost. The server behaves the same.

**startup-build**

- The server reaches its first healthy `/healthz` in about 50 ms of CPU on
  a restart with 1,000 keys and 300,000 events (was about 160 ms), and in
  about 110 ms on an empty data dir (was about 200 ms).
- `acnologia version`, `ctl` and the `mcp` bridge start in a few
  milliseconds: loading the binary no longer runs bcrypt or rewrites the
  embedded docs (about 100 ms of CPU before).
- The catalog's start reads the providers in one query instead of four per
  built-in, and skips the per provider key counts: about 70% less CPU on a
  restart.
- The Docker build compiles the server while the dashboard builds, and a
  change to `web/` or `docs/` alone no longer recompiles it.
- `make build` skips the dashboard build when nothing under `web/` changed.
- CI: the `changes` job every other job waits for fetches about 1 MB
  instead of 390 MB, lint and the Windows cross compile run next to the
  tests, and the Go jobs keep a build cache per commit instead of one that
  went stale with every change since `go.sum` last did.

**store**

- The overview, each service's last day of requests, a share's per
  service counts and the usage report read their events from an index
  alone. Schema step 12 widens `events_ts` to (time, kind, key, service,
  app, cost) and `events_app` to (app, time, kind, service, key, cost), so
  an event in the range is no longer a lookup in the table. On 500,000
  events over 30 days the overview's reads take 24 ms of CPU instead of
  132 ms, and the 30 day spend 108 ms instead of 851 ms.
- The usage report reads its range once and sums by day, service and app
  as it goes, instead of running three `GROUP BY` queries, two of which
  sorted every event: 450 ms of CPU instead of 2.75 s for 30 days.
- The Getting started checklist asks only whether a request was made in
  the last 90 days and stops at the first, instead of building a 90 day
  usage report on every load (2.6 s of CPU on the same data).
- Step 12 rebuilds the two indexes once at startup, about 3 s of CPU per
  500,000 events. Each event insert then costs about 1 µs more CPU in a
  group commit.

**api-handlers**

Measured on a pool of 340 services, 4,000 keys and 40,000 events (CPU per
request, median of three interleaved runs):

- The Keys page reads every key in one query and finds twins in one pass
  over the keys, instead of a round of queries per service that joined keys
  to keys on an unindexed column: 1 s down to 56 ms.
- The shared keys report picks each keyless service's source from the list
  it already has, instead of listing and counting every service again for
  each one: 1 s down to 34 ms, and 488 MB down to 3.6 MB allocated.
- Key counts are made as the keys are read, and for one service only its
  own keys and its source's are read: a service page 19 ms down to 0.2 ms,
  the overview 27 ms down to 17 ms (its four day totals are now one query),
  the service list 36 ms down to 25 ms (one query for every family's
  distinct keys).
- `GET /api/v1/services` and the MCP `list_services`, `pool_status` and
  `whoami` count keys only for the services the app may use; `pool_status`
  only for the one asked about: 20 ms down to 5 ms.
- `GET /api/openapi.json` is encoded once per process and serves in 0.2 ms
  instead of 11 ms. The provider list counts services and keys in one pass
  and decodes a spec only when it changed: 11 ms down to 5 ms.
- Two regular expressions compiled on every call (offer currency checks,
  catalog host labels) are compiled once, and `llms-full.txt` is copied once
  per request instead of three times.

### Where the money went

- The Usage page explains spend: each line is one app calling one endpoint
  of a service, or one Claude feature and what it ran for (an Assistant
  conversation, a provider build, a refresh), with its cost and share,
  largest first. Pick the whole range or one day. Ids in paths fold into
  `{id}`, so one endpoint is one line, named by the offer that priced it.
- `GET /api/admin/usage/explain?days=30` or `?day=YYYY-MM-DD`, the
  `explain_spend` control MCP tool and `acn spend [--days n] [--day d]`
  give agents and scripts the same answer.

### One key at a time

- New `sequential` strategy: every request goes to one key, and the next
  key (by tier, priority, then id) takes over only once that key is out of
  quota, banned, disabled or cooling down for more than 5 minutes. A busy
  key makes requests wait or get `all_keys_busy`; they never spill onto a
  second key.
- ElevenLabs uses it by default, since it suspends free accounts it sees
  used together from one address. Schema step 4 moves ElevenLabs services
  still on `round_robin` to it.

### Faster

**dashboard**

- The main script is about a quarter smaller (200KB gzipped, down from
  271KB). Sign in, first run setup and the toast stack's animations load as
  their own chunks, so a signed in browser never downloads the sign in page.
  A cold load of the Keys page fetches 306KB gzipped instead of 371KB, and
  Activity 230KB instead of 299KB.
- The Usage page no longer waits for its chart library: the chart loads
  next to the usage request, behind a skeleton of the same size. A cold load
  of the page fetches 256KB gzipped before it can draw, down from 435KB.
- The Keys page, the service page and the key drawer stopped rendering the
  whole page every second. Times such as "4m ago" and cooldown countdowns
  update on their own, and a 4s poll that changed nothing renders nothing.
  Over two minutes with 60 keys, the Keys page went from 120 page renders to
  none, and a service page with the key drawer open from 180 page and 330
  drawer renders to none.
- The Activity page's 10s refresh asks only for events newer than the ones
  it shows, with a full read once a minute. An idle feed moves about 85KB in
  two minutes instead of 507KB.
- `pnpm typecheck` is one incremental pass instead of two full ones, and
  Vitest runs in worker threads.

### Security fixes

**gaps-leftover**

- `GET /services/{id}/oauth` blanks each connection's account for members,
  as the key lists do.
- The key lists and key insights leave out `revealed_to` and `handed_over`
  for members: who keys went to stays with admins, as on `/shares` and
  `/peers`.
- `GET /egress` counts hidden keys on each proxy for superadmins only.
- A new OAuth connect that someone other than a superadmin started never
  lands on a hidden key holding the same account. It makes a new key, and
  the page says "connected".
- A receiver refuses a handed over key whose parts (JSON fields, the
  password of `login:password`) are shorter than 16 characters or have
  spaces, and a share token that is not an app token as Acnologia mints it,
  so an owner cannot get words masked in the receiver's records.
- A builder run's test keys are replaced in its URLs and GitHub repo before
  the run is stored, named by Claude or shown to any role.
- The Assistant vault also catches keys in key named JSON fields
  (`app_key`, `api_token`) and in URL paths after a version segment, such as
  Infura's `/v3/<key>`.
- The Assistant asks for Confirm before it creates a service with its own
  base or MCP URL, starts a provider build with a pasted key, or changes an
  app's limits.
- After a Confirm, and in the compaction transcript, tool output reaches
  Claude as one quoted string marked as data, so it cannot pose as the user.
- For an app with `lease_hidden`, `GET /apps/{id}/usage` leaves out what
  hidden keys served for users below superadmin. `limit_hit` still counts
  everything.
- A server listening on loopback only with no access password takes first
  run setup only for a loopback host name or the `ACNOLOGIA_PUBLIC_URL`
  host (403 `misdirected_host`), so a DNS rebinding page cannot claim it.
- The cloud-init install log is root only, and the installer prints the
  access password only to a terminal.
- The Anthropic key no longer goes into cloud user data. `hetzner.sh` and
  `digitalocean.sh` set it over SSH once the server is up, and
  `user-data.sh --anthropic-key` stops with that advice.

**cli**

- `acn proxy env` quotes every value for the shell and refuses a proxy URL
  that is not a plain http(s) host and port, so a hostile server cannot run
  commands in a shell that evaluates the output.
- `acn proxy env` and `acn run` name the CA files from the fingerprint's hex
  digits only, so a server cannot write files outside the CLI's folder.
- `acn oauth connect` opens only http or https sign in links, and prints the
  link and the `acn proxy` setup with control characters escaped.
- `acn run` sends `ACN_APP_TOKEN` only to the server it belongs to
  (`ACN_APP_TOKEN_URL`, else `ACNOLOGIA_URL`, else the one saved server).
  With several servers saved and neither variable set, it asks for
  `ACN_APP_TOKEN_URL` or `--token`.
- The MCP bridge drops its extra headers, the site password among them, from
  a redirect to another origin, on the notification stream as well.

**target-trust**

- A provider spec edit by anyone but a superadmin in person that changes
  `mcp.url` or moves `base_url` to another site now clears `target_trusted`
  on the provider's services, like an auth, hosts or health check edit. The
  Assistant asks before a spec patch that touches `mcp`.
- Services in the trash now lose `target_trusted` like live ones when their
  provider's key target changes or the provider is deleted, and a trashed
  trusted service or hidden key still keeps an admin from changing its egress
  proxy, so a restore can't bring back trust in a target that moved.
- Handover syncs, reveal claims, share manifests and share key counts
  follow the service each shared slug was bound to. After an admin renames a
  shared service and gives its slug to another, they skip that slug instead
  of sealing or showing the other service's keys, hidden ones included.
- A receiver no longer takes keys added locally on a service another server
  owns (409 `peer_service`, on the add keys route and the MCP `add_keys`
  tool), and the service page hides Add keys there. A handover service that
  already holds a local key keeps its base URL and auth when the owner moves
  them, so the owner never collects keys it did not hand over.

**scrub-readonly**

- A read-only token on an app that may lease now gets a key the upstream
  echoes replaced by `[key]`, like any other caller that may not lease it,
  through `/proxy`, the forward proxy and MCP service tools.
- Token cost reads the request's `model` key exactly, so a `MODEL` the
  upstream ignores no longer sets the price, and when the answer names a
  dearer model than the request, the dearer one is charged.
- An upstream MCP server's error is scrubbed of the key before it is cut
  short, and its JSON escaped spellings are scrubbed too, so no piece of
  the key reaches the caller.
- An upstream MCP tool result is scrubbed one value at a time, so a key
  part shown as a bare number can no longer break the scrub and send the
  whole result out with the key in it.
- Each app, app token and OAuth grant gets its own upstream MCP session,
  so callers on the same key never share the state an upstream keeps per
  session (browser tabs, files, memory).

**forward-egress**

- The `ACNOLOGIA_FORWARD_PROXY_ADDR` listener and requests inside a
  `CONNECT` tunnel no longer take the client IP from `X-Forwarded-For` or
  `ACNOLOGIA_CLIENT_IP_HEADER`, even with `ACNOLOGIA_TRUST_PROXY_HEADERS` on.
  No HTTP proxy of the operator's writes those headers there, so a client
  could pick its address to dodge, or aim, the per address limits.
- Service upstreams, health checks and egress proxies also refuse the IPv6
  metadata endpoints of Google Cloud (`fd20:ce::254`) and Oracle Cloud
  (`fd00:c1::a9fe:a9fe`), and any IPv6 address ending in 169.254.169.254.
  Other `fc00::/7` addresses stay allowed.
- Proxied calls and health checks for a service on a peer link that is not
  on a private network no longer go through an egress proxy set on it or
  its keys. The proxy resolved the owner's host itself, so the check that
  keeps those calls on public addresses never saw where they went.
- An open forward proxy passthrough tunnel checks its token, app and deny
  rules again every minute and closes when one fails, so revoking the token,
  disabling the app or adding a deny rule ends it. It also closes after 10
  minutes with no traffic.
- Host deny rules on a passthrough tunnel also match the TLS server name the
  client sends, so a `CONNECT` to the host's address or an alias no longer
  slips past them.

**oauth-limiters**

- A flood of wrong access passwords from rotating addresses no longer keeps
  the owner out. An unlock now also sets an `acnologia_gate_known` cookie
  that opens nothing, and a browser holding it, or an unlock carrying a
  valid admin API token, skips the global 20 a minute ceiling while keeping
  its own per address limit.
- `/oauth/authorize` allows 10 new sign ins a minute and 100 a day per
  address. When 500 sign ins are already waiting on the consent page, a new
  one drops the oldest request of the address holding the most, so a flood
  from many addresses no longer blocks every MCP OAuth sign in.
- Fetching a client ID metadata document now counts against a limit of 10 a
  minute and 100 a day per address and 60 a minute across all addresses,
  and a `client_id` URL over 2048 bytes is refused. Anonymous callers can no
  longer make the server fetch any URL or store a client on every request.
- `/oauth/register` no longer has a global daily cap of 2000, which a flood
  could spend to block new MCP client registrations for a day.
- OAuth clients that no connection or code refers to are pruned a day after
  they registered or were last fetched, so registered and fetched clients no
  longer pile up in the database.

**accounts-lifecycle**

- A password change or reset now also revokes the user's admin API tokens
  (CLI sign ins included) and control MCP sign ins, so a stolen session can
  no longer mint a token that outlives the change. Resetting your own
  password keeps the token or session you send it with.
- An admin `Idempotency-Key` now belongs to one control MCP connection and
  the role it acts with. Before, all of a person's control MCP connections
  shared one scope, so a read connection sending an admin connection's key
  got its answer back, a new app token included.
- A new user never takes a deleted user's id. SQLite handed the newest
  deleted user's id out again, and the new user then saw the jobs the old
  one started (a superadmin's key checks list hidden keys). Deleting a user
  also drops the admin write answers kept for their Idempotency-Keys.
- Event streams check the caller again about once a second and end when
  access does: a revoked token or ended session, a person disabled, deleted
  or given another role, or an app disabled, trashed or limited to other
  services. Before, a demoted superadmin's open stream kept sending hidden
  keys' events for up to an hour.
- A request still running on a hidden key when the key is deleted (a
  handover wipe, a share revoke, a delete) no longer records an event
  admins and members can see. Schema step 5 adds a tombstone for each
  deleted hidden key, and events for it are not stored.

**pool-consumer**

- A service on the `sequential` strategy refuses exclusive leases (409
  `exclusive_not_allowed`) and caps each lease, new or renewed, at 5
  minutes. Every caller waits on its one key, so one app's lease could
  otherwise hold the whole service for a day. An app's MCP
  `exclusive_default` does not apply there.
- An admin who takes lease mode or a service from an app, turns it off,
  rotates its token away from a hidden key grant or deletes it ends the
  app's open leases right then, exclusive holds included, instead of
  waiting up to 24 hours for them to expire.
- An exclusive lease reserves its key inside the pick, so another app can
  no longer be handed the key before the lease is written. A lease whose
  exclusive mark cannot be stored is not handed out.
- A lease report of `invalid`, `banned` or `quota_exhausted` (through the
  API or MCP `report_key`) lands only once the health check or a second app
  agrees, as a proxied answer does. One app can no longer retire every key
  it may lease.
- Two share apps (peer or person shares) no longer confirm each other's
  verdict on a key. One of the two must be an app of the server's own, so a
  party holding several shares cannot retire keys or push a count key scope
  onto other keys.
- When every circuit breaker strike came from one app, the breaker holds
  back that app alone. Other apps keep going, and a failure from a second
  app still opens it for everyone.
- `available` on `/api/v1/services`, `/api/v1/me` and the MCP
  `list_services`, `pool_status` and `service_stats` tools counts a hidden
  key only for an app cleared for hidden keys on a confirmed target.
- The MCP insight and manage tools (`list_keys`, `key_details`,
  `check_keys`, `set_key_status`) reach only the keys the pool could hand
  the app, so one app cannot read or disable a key restricted to another.

**availability**

- A proxy client that stops reading an answer is cut off after 5 minutes
  without taking the next piece, so it no longer holds the key's
  concurrency slot until it hangs up.
- The proxied request bodies held in memory are capped: 8 times
  `ACNOLOGIA_MAX_BODY_MB` for the server (at least 256 MB) and 4 times for
  one app (at least 64 MB). Past that a request gets 503
  `proxy_bodies_busy` before its body is read. A proxied body must also
  arrive at 8 KB/s on average after the first 30 seconds.
- Every request body gets 30 seconds to arrive, on routes that read it
  outside the JSON decoder (the OAuth routes) and on routes that never read
  it, so slow bodies cannot hold connections open.
- An `Idempotency-Key` answer is kept only for POST, PUT, PATCH and DELETE,
  and one app keeps at most 256 MB of them. Past that an answer is
  delivered once and a retry gets 422 `idempotency_unreplayable`. Schema
  step 5 indexes the idempotency table by app.
- The spend explanation reads at most the 5000 costliest request lines and
  sums the traffic of the rest in Other, so apps sending unique paths
  cannot make it load every event into memory. The totals still count
  every request.

### Invariant fixes

**key-state**

- A health check of a hidden key reads its service again right before
  sending the key, so a worker pass that started before a spec edit or a
  base URL change revoked the service's trust no longer sends the key to
  the new target.
- One app's proxied answer with a quota header saying 0 left no longer
  exhausts a shared key for everyone. It needs a second app (not two
  share apps) or the health check to agree, as invalid and exhausted
  verdicts already did; until then the key keeps serving and its last
  error reads `unconfirmed quota exhausted`.
- A key whose per request count reaches zero turns `exhausted` with a
  reset 24 hours out, instead of staying `active` and out of rotation for
  good. The reset brings it back with its quota limit, or with no count
  when the limit is unknown or 0. An admin enabling a key with a spent
  count clears the count too.
- A late short cooldown (a busy answer, an egress proxy failure, a failed
  token refresh) no longer cuts a longer one that has not ended. Only an
  admin reset, a good health check or a new secret ends a cooldown early.
- Rate limits that arrive together on one key all count toward its
  backoff; they used to count once.
- Negative or huge quota numbers from a health check or quota headers are
  stored as counts from 0 to 2^62, the same on every platform.
- On upgrade, a schema step repairs keys stored before these rules:
  negative quota numbers become 0, and a key left `active` with nothing
  left (or `exhausted` with no reset time) turns `exhausted` with a reset
  24 hours out.
- A trashed key keeps the state it was trashed with: answers to requests
  already running, usage marks and the reactivation sweep skip it, so a
  restore brings it back as it was.

**slots-leases**

- A key another service borrows through its key source keeps its
  concurrency cap and exclusive holds across both services. The pick
  checks and takes the slot in one step, and the cap is the stricter of
  the owner's and the borrower's, so a pick through each service no longer
  puts two requests on a key capped at one, or two exclusive holders on it.
- A borrowed key is paced by its owner's provider offers too: a `generic`
  borrower on the same site can no longer send past the owner's published
  rate limit. An offer both providers share counts each request once.
- A sweep that ran between a lease and its exclusive mark no longer leaves
  the key held by a lease that is gone, which kept it busy until a restart.
  The mark is set with the lease, and a mark naming no lease is dropped.
- A `sequential` service no longer uses a second key when a request is tied
  to another key (a job created on it): that request gets 503
  `key_unavailable_for_resource`. The key in use is the service's, so an app
  that may not use it gets none until it is done.
- Lease rows and the slots they hold stay in step. A report refused because
  the app lost access now ends the lease row too, a renewal of a lease
  whose slot is gone answers 404 and ends the row, the daily prune keeps
  open leases that were renewed past a week, and deleting a key or a
  service ends its open leases.
- A lease report needs the access a new lease on the key would, as a
  renewal does: an app that lost its hidden key grant (or lease mode, the
  service, its share scope) gets 403 and its verdict, a ban included, is
  dropped.
- Every request takes a place in the app's admission count, limited or
  not, so a request limit set while requests are in flight counts them. A
  lease whose usage cannot be recorded is not handed out.
- An OAuth key whose token cannot be resolved is no longer counted as used.
- A lease report is scrubbed of the secret the lease handed out, not only
  the stored one: an OAuth access token (kept encrypted on the lease, so a
  refresh since does not matter) and Basic or JSON escaped forms. A new
  schema step adds the lease column.

**proxy-relay**

- No Acnologia token reaches a provider: the proxy drops every
  `Authorization` value that holds an app or OAuth token (not only the
  first, and with `bearer` in any case), plus any header or query value
  holding the request's own token. Client headers and query params under the names a
  key's credential uses are dropped too, so a caller cannot fill in an
  optional part (an OAuth `login-customer-id`, say) that the key leaves
  empty. `Authorization: bearer acn_...` now authenticates like `Bearer`.
- A proxy path with a dot segment behind an encoded slash or backslash or a
  `;parameter` (`..%2F`, `..%5C`, `..;x`) gets 400 `bad_path`, so a lenient
  upstream cannot read it as a step out of the service's base path.
- When the retry after an OAuth key's 401 is lost after it reached the
  provider, a request that may not be repeated ends with 502 instead of
  being sent again on the next key. The stale 401 is closed without being
  read.
- Once an attempt may have run and its answer was lost, a request that may
  not be repeated gets 502 `upstream_unreachable`, never an earlier key's or
  member's 429 that would invite a resend.
- Upstream error bodies are read under the proxy idle timeout, so a
  provider that goes quiet mid-answer no longer holds the key's slot.
- An error body is scrubbed before it is cut to 2 MB and before its
  message is classified, so neither the relayed body nor the stored message
  ends in part of the key.
- The quota a successful answer reports is stored on the key even when the
  client hangs up first.
- A request bound to a key (a recorded resource id or
  `X-Acnologia-Key-Affinity`) stays on the group member or rotation peer
  holding the binding; when that key cannot serve, the answer is 503
  `key_unavailable_for_resource`, never another member's key.

**scrub-redact**

- A key echoed in a streamed answer is replaced exactly as in a buffered
  one, also when one part of a multi part key extends another and a read
  ends between them.
- The redactor and the proxy's key scrub catch the Basic auth value of a
  secret whose password holds `://` or whose login starts with `{`.
- A scrub that starts after a key was added waits for a reload that sees
  it, instead of using the old list while another reload runs.
- Notification data and job results are scrubbed value by value (object
  keys too), so a key with `<`, `>`, `&` or `"` is caught in its JSON
  escaped form, and the pattern pass never breaks a JSON escape.
- Provider refresh notes and review summaries are scrubbed before they are
  cut to 4000 bytes, so a key across the cut leaves no piece behind. Refresh
  stop reasons, egress check errors and MCP sync errors are scrubbed too.
- Scrubbing never runs inside a write transaction, and a redactor reload
  reads through the read pool, so a reload can no longer wait forever on
  the one writer connection and stall every write.
- An `Idempotency-Key` replay never carries the key that served it, even
  after an app that could read the key became proxy only. Response headers
  whose name holds the key are dropped.

**accounts-auth**

- OAuth token and revoke, invites, claim links and revoke pushes count a
  guess before the secret is looked up and give it back when it was right.
  A parallel burst from one address used to get every guess checked past
  `allow`; it now gets no more lookups than its budget.
- The last active superadmin can no longer be removed by a delete that read
  its target before a promotion and a demotion landed. The store refuses a
  role change, disable or delete that would leave no active superadmin in
  the write's own transaction (400 `last_superadmin`), and `DELETE
  /users/{id}` reads its target under the user lock.
- A sign in with the old password that was still running when the password
  changed no longer gets a session: the session is created only while the
  password hash it checked is still the user's, else 401
  `bad_credentials`.
- A token an admin adds to an app, or an MCP connection an admin approves,
  clears `lease_hidden` in the same transaction as the token or the
  redeemed code, so a superadmin turning it on in the meantime cannot leave
  it on with an admin's credential.
- A running Assistant turn checks before each tool call that its session or
  token still lets the user in. A user who is disabled, deleted or signed
  out mid turn gets no further calls and the turn stops; after a demotion,
  tools above the new role are refused.
- An admin write repeated with the same `Idempotency-Key` still returns the
  token the first answer minted (so a retry never mints a second one); the
  docs now say so, instead of only "shown once".

**sharing-peer**

- Saving a share edit no longer writes the status from the copy the
  dashboard read. A revoke, redeem or claim that landed in between stays:
  a revoked share answers 409 `share_revoked`, a redeemed one never goes
  back to pending, and a claimed reveal share's app stays off.
- A peer sync's resume turns on only the keys its pause turned off. A share
  token key a person disabled, or the provider banned, stays so, and an
  owner rotating a handed over key no longer turns on one a person disabled.
  Schema step 7 adds `keys.peer_paused` and marks keys a sync already
  paused.
- A manifest that says revoked deletes the link's token and keys at once,
  as a refused proxied call already did.
- Handed over keys never outlive their link: a disconnect, pause or revoke
  that cannot delete them fails and changes nothing (a disconnect no longer
  tells the owner "left"), removing a link deletes any key still tied to it,
  trashing a service deletes its handed over keys instead of trashing them,
  a service holding one cannot be shared, and link ids are never used twice.
- An up to N handover scope counts trashed keys: trashing a handed over key
  and restoring it no longer lets the receiver collect N+1 keys. Only
  deleting a key for good frees its place.
- The owner's record of a handed over key's lease only moves later, so two
  overlapping syncs cannot leave it ending before the receiver's lease.
- Calls to another server (preview, redeem, sync, leave, logos, reports and
  revoke pushes) never follow a redirect, so the share token and signed
  bodies cannot be sent on to another port or host.
- A share token key's secret, hidden flag and egress cannot be changed
  (403 `share_token`), so it can never be unhidden to admins. A handed over
  key's secret can no longer be replaced through `parts` either.

**store-infra**

- Schema step 7 repairs databases an older numbering of the schema steps
  left behind: a database made by a build whose step 2 was "oauth grant
  usage" gets the OAuth client `tenant` column, and one from a build whose
  step 5 was "idempotency by app" gets the hidden key tombstones. A test
  pins the order of the shipped steps.
- Event ids are never handed out twice. Schema step 8 rebuilds the events
  table with `AUTOINCREMENT`, so deleting the newest events (a hidden key
  takes its events with it) no longer lets the next event reuse their ids,
  and a reader polling with `after_id` no longer misses it.
- A server holds a lock on `acnologia.lock` in its data dir while it
  runs, and a second server on the same data dir refuses to start. Key
  slots, the pacer and the breakers live in memory, so two servers on one
  database would both hand out a key capped at one request at a time.
- Jobs a stopped server left queued or running are failed on every start
  again. Since schema step 2 they were failed only on databases still at
  the baseline, so on the rest a dead job stayed running and every new
  request for the same work joined it.
- A group write of several statements that runs alone is all or nothing,
  as it already was inside a batch: a failing statement no longer leaves
  the ones before it committed.
- On a database from before the master key check value, startup decrypts
  a secret from every table that holds them, trashed keys, webhooks,
  egress proxies, share tokens, OAuth secrets and build test keys
  included, not only a live key. A database with no live key used to
  accept any master key and store it. A failed read of the check value
  now stops startup instead of reading as no value.
- The daily usage reset moves the `usage_day` mark in the same
  transaction as the reset and only when the day changed, so a failed
  write or a failed read of the mark can no longer zero usage today twice
  in one day.
- `key.cooling` goes out once per rest across restarts too: each reported
  rest is recorded with its end time, so a server restarted during a rest
  no longer reports it again.
- A service edit that decides nothing about trust, a rotation switch and a
  handover sync no longer write back `target_trusted` from the copy of
  the service they read first. A provider spec edit that untrusted the
  service in between stays in force, so hidden keys keep waiting for a
  superadmin.

**agent-refresh-netguard**

- The address guards drop an IPv6 zone before checking, so
  `http://[::1%25lo0]/` and other zoned private, loopback or metadata
  addresses are refused like the plain ones. IPv4-compatible (`::/96`),
  local use NAT64 (`64:ff9b:1::/48`) and Teredo addresses are checked as
  the IPv4 they carry.
- A failed read of the provider refresh settings no longer falls back to
  the defaults (apply on their own, monthly) and keeps them until restart.
  That call sees no schedule and review only, and the next read tries
  again. Saved settings that cannot be decoded mean no schedule and review
  only until they are saved again.
- A failed read of the AI price overrides no longer caches the built in
  table, so the next price check or edit cannot save it over the
  overrides. Price edits, resets, applied price reviews and price checks
  are serialized, so two at once both keep their change.
- The offers refresh publishes only over the provider version it read. An
  edit saved during a check (a new description, the provider disabled) is
  no longer reverted: the change is published over it when the offers are
  unchanged, and waits for review when they changed. Applying a review
  checks the version in the same transaction as the save.
- Refresh publishes keep top level spec fields the server does not know,
  byte for byte, instead of dropping them.
- Applying a refresh review claims it first, so a review superseded or
  dismissed meanwhile never applies, and none applies twice. A Claude price
  review whose model's price changed since it was filed answers 409
  `stale`, and a price check never overwrites a price edited during it.
- A run resumed after a restart counts what the interrupted provider check
  already spent (from the AI usage ledger) toward the run's cap.
- Pruning the refresh history keeps the newest run of each trigger, so
  100 runs by hand no longer make the weekly schedule fire again at once.
- AI provider runs change status only from the status they are in. Cancel
  can no longer mark a run cancelled after it started publishing (leaving
  the provider and its service with the test keys live), and a late finish
  or failure no longer moves a cancelled run. An auto publish claims the
  run as `publishing` first.
- A run the server stopped while publishing no longer stays `publishing`
  forever (undeletable, with its test keys): at boot it goes back to
  `needs_review` with a step saying so. Boot also wipes the live check key
  of every run and the test keys of every run not waiting for review.
- Two create runs for the same slug published at once no longer both
  publish: a create publishes insert only, so the second answers that the
  slug is taken and waits for review.
- Breaker changes reach the activity feed and webhooks in order, one at a
  time per service: a stale `service_down` can no longer arrive after the
  `service_up` that followed it, and the last event always matches the
  breaker. A lowered threshold also trims the failures counted to it.
- Provider specs are validated again when loaded at startup. One that
  fails (say a rule with an unknown outcome or a negative price, written
  straight to the database) is left out and logged, so the provider runs on
  the standard rules with no offers until it is published again. A rule
  outcome outside the known set classifies as `error`, and a negative price
  counts as 0.

### Faster

**proxy**

- A proxied request or lease no longer reads its app token, admission
  limits or service from SQLite each time. They are cached in memory, and
  any write to the apps, app_tokens, users, services or peer_links tables
  makes the next request read them again, so a revoked token or disabled
  app is still refused on the very next request.
- A key's use count and a lease report's claim are group committed instead
  of holding the writer connection. A successful proxied request commits
  its event with the key's OK mark, and a lease commits its row, usage and
  event in one job.
- Picks read candidate keys before taking the service lock, and the read
  pool has one connection per CPU (at least four).
- A proxied request now makes 1 SQLite read and 3 commits instead of 4 and
  4, and a lease with its report 4 reads and 4 commits instead of 9 and 6.
  In process, with 80 concurrent callers, CPU per proxied request fell
  from about 310-370 to 210-240 µs and per lease cycle from about 515-585
  to 300-345 µs. `BenchmarkPerfProxySeq/Par` and
  `BenchmarkPerfLeaseSeq/Par` measure throughput, latency and CPU per call.

### Errors and discovery for agents

- Every API error keeps `code` and `message` and adds `hint`, `fix`
  (a tool, command or URL), `doc_url`, `request_id` and, when a retry
  helps, `retry_after_sec`. Every code is listed in `docs/errors.md`,
  generated from the same registry so the two can't drift. MCP tool errors
  carry the same fields.
- `GET /api/v1` and `/.well-known/acnologia` are an index for agents:
  version, setup state, every endpoint URL and where to start.
  `GET /api/openapi.json` is an OpenAPI 3.1 spec of every route.
- On a server behind the access password, the docs and `llms.txt` open to
  any valid app, OAuth or admin token. The dashboard stays locked.
- `/api/v1/me` and the new `acnologia_whoami` tool describe the token, its
  limits and what is left. Service logos only come with `?logos=1`.

### Control MCP and acn

- The control MCP has a tool for every dashboard feature: capabilities,
  rotation, shared keys, AI rules and prices, share analytics, logos, the
  Assistant, access controls, jobs, demo data and Try it. Results are capped
  at 64 KB, list tools take `summary: true`, and errors keep their code.
- `acn api`, `acn tool <name>` (every control tool), `acn apps`,
  `acn tokens`, `acn limits`, `acn deny`, `acn tags`, `acn ceiling`,
  `acn events --follow`, `acn audit`, `acn jobs`, `acn peers sync`,
  `acn mcp sync`, `acn demo`, `acn try`,
  `acn trash`, `acn backup`, `acn oauth`, `acn run -- <cmd>` (one command
  through the forward proxy) and `acn scan` (find keys in env and agent
  config files, preview, then import). With `--json` an error prints as
  JSON and the exit code says what happened: 2 usage, 3 auth, 4 not found,
  5 retry later.
- `ACNOLOGIA_BOOTSTRAP_TOKEN` gives a fresh server an admin API token on
  first boot, so CI and agents can set it up without a browser.
  `GET /api/admin/checklist` and the `quickstart` tool set up a service,
  keys, an app and a token in one step.

### Observability

- Audit rows record the token, the channel (dashboard, api, cli,
  control_mcp, app_mcp, assistant, oauth) and the client (the MCP client
  name, or the User-Agent).
- Events and the audit log take `after_id`, `since`, `app_id` and other
  filters and return `next_cursor`. `GET /api/admin/events/stream` and
  `GET /api/v1/events/stream` send events as they happen.
- New notifications: `key.cooling`, `app.limit_near` and `share.expiring`.
- Check-all, service checks, peer sync and MCP sync take `?async=1` and
  return a job to poll at `GET /api/admin/jobs/{id}`.

### Keys and calls

- Idempotency answers are stored encrypted in the database for 24 hours and
  survive a restart. An answer over 4 MB or a stream can't be replayed
  (422 `idempotency_unreplayable`).
- Key affinity: a job or file created on one key is used with that key.
  Specs declare `affinity` rules; OpenAI files, batches and fine tuning
  jobs have them built in. `X-Acnologia-Key-Affinity` pins a run of
  requests to one key.
- A busy service shares freed slots fairly between apps, and a request
  waits for a key whose cooldown ends before the queue timeout.
- Measured evidence: success rate and latency per endpoint over 7 days,
  shown in search results and guides, and a `reliable` routing strategy.
- The built-in LLM offers carry per-model token prices, so budgets count
  their token spend. A verified example keeps a short sample of its answer
  for agents to read.

### Limits and access

- Limits per token, and a per-token default for each app.
- Caller tags: `X-Acnologia-Meta: customer=...` records use per tag value,
  tag budgets are enforced before the call, and a token can be pinned to
  a tag value.
- Deny rules per app by method, service or host, and path prefix, on the
  proxy, the forward proxy, capabilities, rotation and upstream MCP tools.
- `ACNOLOGIA_DAILY_SPEND_CEILING_USD` stops every app once the server's
  estimated spend for the day reaches it.
- Each MCP client signed in with OAuth gets the app's per-token default as
  a cap of its own, and `X-Acnologia-Meta` works on `/mcp` too, tagging
  every tool call of the request.
- Caller tag and token usage older than a year and a day is pruned.

### Provider sign in

- Services can use OAuth accounts instead of API keys: Google (Search
  Console, GA4, YouTube, Sheets), Google Ads and Microsoft Graph are built
  in, and custom specs can use `auth: oauth2`. Each connected account is a
  pooled key whose access token refreshes itself; a lease hands out only
  the access token.

### Safer admin changes

- Admin writes take `Idempotency-Key` and `?dry_run=1`, the control MCP's
  `api_request` included (`idempotency_key`, `dry_run`).
- Deleting a key, service or app moves it to the trash for 7 days, from
  where it can be restored (Settings, `acn trash`, control MCP). The
  dashboard's delete dialogs say so, and the toast after a delete has Undo.
- `GET /api/admin/version` and `POST /api/admin/backup`.
- The database records a schema version. An older binary refuses to start
  on a database a newer one upgraded, and an upgrade that changes the schema
  first copies the database to `acnologia.db.pre-v<from>-to-v<to>.bak`
  (the last three are kept; `ACNOLOGIA_MIGRATION_BACKUP=false` turns it off).

### Getting started

- Load demo data from the Getting started card for a first call with no
  real key, and try any service from its Integrate tab.
- Every SDK's forward proxy env points `SSL_CERT_FILE` at a bundle with the
  system roots and sets `NO_PROXY`.

### Development

- CI adds golangci-lint, a gofmt check, web unit tests and a secret scan;
  dependabot opens weekly updates against `stage`. `make check` runs the
  same checks locally.

### Sign in to MCP with OAuth

- `/mcp` is an OAuth 2.1 authorization server for MCP clients: claude.ai and
  ChatGPT connectors, Claude Code and Cursor can sign in instead of taking a
  pasted token. PKCE S256 is required, clients register themselves or use a
  client ID metadata document, and the server needs a public HTTPS URL.
- Approving shows a consent page where you pick the app the connection acts
  as, or make a new one, and can make it read only. Access tokens last an
  hour and refresh tokens rotate on every use; a spent refresh token coming
  back revokes the whole connection. Connections are listed under the app's
  tokens and can be revoked there.

### Agents

- `acn mcp install` adds Acnologia to Claude Code, Cursor and Codex in one
  step, through the `acn mcp` bridge so no token is written into their files.
  It backs up each file first, and `--dry-run` shows the change.
- The repository is a Claude Code plugin marketplace: `/plugin marketplace
  add sidharthpunathil/acnologia`, then `/plugin install acnologia@acnologia`
  for the MCP server and a skill that teaches agents how to use it.
- A Getting started card on the catalog walks a new admin through adding a
  key, making an app token, connecting an agent and making a first call.
- MCP tools refuse argument names they don't know and list the accepted
  ones. An unknown tool name gets up to three close names.
- Proxied results carry `served_by`, `attempts`, `tried`, `cache` and
  `retry_after_sec`, and a cut body says `truncated` with `bytes_total`.
  `idempotency_key` is an argument on proxy and service tools.
- `search_tools` results say whether each tool's keys are free, resting or
  down, and rank available tools first. A capability shows up next to the
  provider tools it rotates across, and capabilities whose routes are all
  GET are read only.
- Each tool synced from an upstream MCP server can be set to follow the
  server's read-only hint, always read, or always write, on the service's
  MCP tab.

### Safer calls and budgets

- A POST, PUT, PATCH or DELETE without an Idempotency-Key is no longer sent
  to another provider after a 5xx or a lost connection, since the first one
  may have done the work. Refusals (429, 401, 402, 403, no free key) still
  move on.
- Idempotency keys are scoped to the token, reject a different body with
  422, answer a retry in flight with 409, never replay a 408, 425, 429 or
  5xx, replay before limits are checked, and send the retry to the same key.
- Budgets count token spend for offers that carry a token price
  (`model`, `price.amount`, `price.output_amount`). The `cheapest` strategy
  puts routes with no known price last.
- Limits refuse calls (503 `limits_unavailable`) when they can't be read,
  and a call that would pass a budget with its own estimate is refused.
- A key whose own egress proxy fails rests for 30 seconds and the next key is
  tried, without counting against the service. Buffered answers get the
  same idle timeout as streamed ones, and event streams are never buffered.
  Breaker failures less than a second apart count once.

### Access and security

- Read-only tokens can no longer renew or report a lease, which could hand
  them a raw key, and can't use the forward proxy's passthrough.
- A key reveal is refused (503 `audit_unavailable`) when its audit row
  can't be stored.
- `acn proxy env` writes a CA bundle with the system roots, so tools that
  read `SSL_CERT_FILE` still trust other hosts, and sets `NO_PROXY`.
  `acn proxy ca --bundle` writes the same file.
- With `ACNOLOGIA_TRUST_PROXY_HEADERS=true` the client IP comes from
  `X-Forwarded-For` counted from the right (`ACNOLOGIA_TRUSTED_PROXY_HOPS`,
  default 1), or from one header named in `ACNOLOGIA_CLIENT_IP_HEADER`.
  `True-Client-IP` and `X-Real-IP` are no longer trusted.

### Provider rotation

- Requests can move between providers as they move between keys. A service
  with rotation on shares its requests with the other services, also with
  rotation on, that serve the same endpoint: services of the same provider,
  or of providers whose catalog lists an entry of the same name (Omkar
  Cloud's `amazon-scraper` and a self-hosted server's). Each service gets
  the path in its own form.
- Two modes: `fallback` tries the service the request names first, and
  `round_robin` starts each request at the next service.
- Settings on the service page has a Provider rotation card that lists the
  matching services and turns rotation on for all of them in one click.
  New routes: `GET /api/admin/services/{id}/rotation` and
  `POST /api/admin/services/rotation`; `PATCH /services/{id}` takes
  `rotation`.

### Catalogs on self-hosted servers

- A catalog entry's `url` can be a path on the service's base URL, such as
  `/api/scrapers/amazon-scraper/call`, so a server that runs many scrapers
  under one host gets the same `/~name/...` calls as Omkar Cloud. Path
  entries send keys nowhere new and need no named domain.
- A spec with a catalog may document up to 1500 guide endpoints.

### Assistant

- Every service page has an Ask AI button that opens the Assistant in a
  drawer, with the service as the chat's context.
- `call_service` calls a service's endpoint through the proxy and pages a
  long JSON answer with `offset`, `limit`, `select` and `where`, so the
  Assistant can read what a self-hosted server serves and write its catalog
  from it.
- `update_catalog` takes an `offer` per entry and asks for Confirm only
  when an entry gets a host of its own.
- `service_rotation` and `set_rotation` read and set provider rotation;
  `update_service` takes `rotation`.
- A turn may take 40 steps and each reply up to 16,000 tokens, enough to
  write a long catalog in batches.

### Action needed

- Clients that saved per tool permission rules for the app MCP (`POST /mcp`)
  must update them to the new names. A Claude Code allow rule for `get_key`,
  for example, now needs `acnologia_get_key`. Until the rule is updated, the
  client asks again before each call.

### App MCP

- Built in tools are listed as `acnologia_<name>`: `acnologia_get_key`,
  `acnologia_list_services`, `acnologia_search_tools` and so on, so they no
  longer clash with another server's tools. Generated service tools such as
  `serpapi_google_search` keep their names.
- The old names still work when called, and `disabled_tools` accepts either
  form.
- The dashboard's MCP panel on the Apps page shows the names agents see.
- Every built in tool and every service tool declares an `outputSchema` that
  matches its `structuredContent`.
- `initialize` answers with the client's protocol version when the server
  speaks it (`2025-11-25`, `2025-06-18`, `2025-03-26`, `2024-11-05`), else
  `2025-06-18`.
- Every built in tool has a `title` and states `readOnlyHint`,
  `destructiveHint` and `openWorldHint`.
- `acnologia_list_services` and `acnologia_list_keys` page their results:
  pass `limit` and `offset`, and read `has_more` and `next_offset` (pass it as
  `offset` for the next page).
- Errors name the tool to call next, such as `acnologia_list_services` for an
  unknown service.
- The agent instructions say that apps built by agents call the provider's
  own URL with Acnologia as their `HTTPS_PROXY`, and keep Acnologia out of
  their UI, copy, page titles and user facing errors.

### Control MCP

- Tools are listed as `acnologia_<name>` (`acnologia_list_keys`,
  `acnologia_delete_service`). The old names still work when called, and
  `exclude=` and `batch` accept either form. Instructions, descriptions,
  prompts and errors use the new names, and per tool permission rules saved
  in a client need the new names too.
- The list tools (`list_keys`, `list_services`, `list_events`, `list_apps`,
  `list_providers`, `search` and the other lists) return one page, 100 items
  by default, with `total`, `count`, `offset`, `has_more` and `next_offset`.
  Pass `limit` and `offset` for more. `list_events` and `list_audit` page
  through the newest 500 and 1,000 entries, and their `limit` is now the page
  size.
- `whoami`, `search` and most list tools declare an `outputSchema` that
  matches their `structuredContent`, and every tool states all four hints.
