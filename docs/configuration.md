# Configuration

All settings live in one YAML file. The default is
`~/.git-cdn/config.yaml`; override it with a command-line argument:

```sh
./bin/git-cdn serve --config ./config.yaml
```

The configuration path and `cache_dir` expand `~/` to the current user's
home directory. Explicit relative paths resolve against the process's
startup working directory. Changes take effect after a restart, except
for the reloadable subset the operations endpoint applies live (see
[Operations endpoint](#operations-endpoint)). Mixing
`upstream` and `upstreams`, unknown fields, duplicate keys and multiple
YAML documents are rejected at startup.

See [config.example.yaml](../config.example.yaml) (single site),
[config.multi.example.yaml](../config.multi.example.yaml) (multi site) and
[config.ssh.example.yaml](../config.ssh.example.yaml) (with the SSH
frontend) for complete commented examples.

## Modes

Single-site mode maps repository paths directly to one fixed host:

```yaml
mode: single
upstream:
  url: https://gitlab.com
```

```text
https://git-cdn.example/group/repo[.git]
    → https://gitlab.com/group/repo.git
```

Multi-site mode selects the host by the first path segment:

```yaml
mode: multi
upstreams:
  gitlab:
    url: https://gitlab.com
    credential_host: git-cdn-gitlab.example
  github:
    url: https://github.com
    credential_host: git-cdn-github.example
```

```text
https://git-cdn-gitlab.example/gitlab/group/repo[.git]
    → https://gitlab.com/group/repo.git
https://git-cdn-github.example/github/owner/repo[.git]
    → https://github.com/owner/repo.git
```

When `mode` is omitted, `upstream` selects single-site mode and `upstreams`
selects multi-site mode; a one-entry `upstreams` map still uses a site
prefix. Both modes preserve path case and normalize URLs with or without
`.git` to the same upstream path and cache identity. Upstream URLs may
include a base path. Discovery, ls-refs, fetch, push and standard
`info/lfs` routes normalize the suffix before forwarding POST requests.
Redirects retain the direct repository path in single-site mode and the
site prefix in multi-site mode.

## Settings

| Setting | Default | Purpose |
| --- | --- | --- |
| `listen` | `127.0.0.1:8080` | HTTP listener; off loopback it needs TLS, `trusted_proxy_cidrs` or `allow_insecure_http`, see [Transport and TLS](#transport-and-tls) |
| `admin_listen` | `127.0.0.1:8081` | Loopback operations endpoint; an empty value disables it, see [Operations endpoint](#operations-endpoint) |
| `ssh` | none | The SSH frontend: its listener, host key and upstreams; see [ssh.md](ssh.md) |
| `git_binary` | `git` | Git executable the service runs; a bare name is searched on `PATH` |
| `cache_dir` | `~/.git-cdn/caches` | Persistent objects, staging, response files, and the process lock |
| `max_cache_bytes` | 20 GiB | Total logical file bytes across persistent repository cache scopes; idle scopes are evicted by LRU |
| `repack_pack_threshold` | 32 | Queue idle repositories at or above this pack count; minimum 2 |
| `repack_timeout` | 2m | Deadline for a background geometric repack |
| `gc_interval` | 24h | Interval between successful garbage collections, independent of pack count |
| `gc_timeout` | 30m | Deadline for a background garbage collection; a cruft repack rewrites every pack |
| `gc_retention` | 336h | Minimum 14-day window for recent unreachable objects and removed-root histories |
| `mode` | Inferred from upstream/upstreams | Direct paths for single; site-prefixed paths for multi |
| `upstream` | Required for single | One fixed host with a `url` field |
| `upstreams` | Required for multi | Site ID to upstream mapping; with two or more, each needs its own `credential_host` |
| `upstream_proxy` | none | Proxy for origin connections: `http`, `https`, `socks5` or `socks5h` URL; see [Outbound proxy and private CA](#outbound-proxy-and-private-ca) |
| `upstream_ca_file` | system roots | PEM bundle that replaces the system roots for HTTPS upstream verification |
| `auth_headers` | `[Authorization]` | Request headers forwarded upstream as the client's credentials; see [Client credentials](#client-credentials) |
| `allow_shared_credential_host` | `false` | Lets upstreams share one CDN hostname instead of a distinct `credential_host` each |
| `max_request_bytes` | 8 MiB | Compressed and decompressed v2 upload-pack POST limit |
| `max_refs_bytes` | 16 MiB | Internal ls-refs response limit; a larger advertisement sends the fetch upstream |
| `max_response_bytes` | 1 GiB | Local response spool limit; a larger response passes through and is not attempted again until its backoff passes |
| `max_concurrent_git` | 4 | Native Git process concurrency |
| `max_concurrent_requests` | 64 | Active Git requests, held through parsing, passthrough and response transfer |
| `max_requests_per_second` | 256 | Instance-wide rate, with an initial burst of the same size; requests over it queue for up to five seconds, four bursts at most |
| `max_temp_response_bytes` | 4 GiB | Total bytes in unfinished local responses, released after file deletion |
| `max_pack_cache_bytes` | 1 GiB | Per-repository budget for verbatim response-pack reuse; `0` applies the default, a negative value disables it |
| `min_free_disk_bytes` | 0 (off) | Free space the cache volume must keep; below it the node stops hydrating, storing response packs and rewriting packs, and passes requests upstream until space returns |
| `write_idle_timeout` | 30s | Deadline for each write/flush — each 64 KiB slice of a stored pack that the connection sends itself included — and for each read of a request body; progressing transfers refresh it |
| `request_timeout` | 10m | Total Git request deadline over HTTP, including input, origin access and transfer. Over SSH it is the time without traffic or local work |
| `fetch_timeout` | 2m | Deadline for each hydration operation; a hydration that fails or runs out of time backs the repository off before the next attempt |
| `git_timeout` | 5m | Total local deadline, including queueing, validation, hydration, and packing |
| `upstream_timeout` | 30s | Deadline for the live ref probe. Above 30s it also lengthens the wait for an origin's response headers; below, that wait stays 30s |
| `auth_probe_cache_ttl` | 0s (disabled) | Lifetime for reusing a successful authorization probe; see [Authorization probes](#authorization-probes) |
| `memory_limit_bytes` | 0 (disabled) | Go soft memory limit for the service process; the collector works harder near the limit instead of growing toward an out-of-memory kill. Bounds this process only — the on-disk budgets are unaffected, and Git processes are bounded by their control groups |
| `git_cgroup_count` | 0 (off) | Repository control groups for the Git processes on Linux; a positive count turns the isolation on, see [Git resource isolation](#git-resource-isolation) |
| `git_cgroup_parent` | the service's own cgroup | The cgroup the Git groups are built below; an absolute path from the root of the cgroup v2 filesystem |
| `git_cgroup_memory_bytes` | 0 (unlimited) | Memory each repository group may use |
| `git_cgroup_cpu_quota_us` | 0 (unlimited) | CPU each repository group may use, in microseconds per 100 ms; `100000` is one core |
| `git_cgroup_total_memory_bytes` | 0 (unlimited) | Memory all Git processes may use together |
| `git_cgroup_total_cpu_quota_us` | 0 (unlimited) | CPU all Git processes may use together, in the same unit |
| `tls_cert`, `tls_key` | none | Certificate and private key for serving HTTPS directly; configured together |
| `trusted_proxy_cidrs` | none | CIDRs of the TLS proxy in front, whose `X-Forwarded-Proto: https` is trusted |
| `allow_insecure_http` | `false` | Permit plaintext listeners and upstreams on a controlled internal network |

```yaml
max_cache_bytes: 21474836480 # 20 GiB
```

The cache budget is a persistent-cache admission limit, not a filesystem
quota: it counts regular-file lengths under managed `repos/` scopes
(including Git metadata) and excludes directory/block overhead, the process
lock and `tmp/`. Concurrent staging and response files need additional
disk space. Run one service process per cache directory, and do not prune
or delete objects while it runs. Cache eviction, maintenance and retention
details: [cache-policy.md](cache-policy.md).

## Authorization probes

Every local fetch authorizes through a live upstream ls-refs probe carrying
the caller's credentials. Two mechanisms bound probe traffic without
touching the object cache's authorization boundary:

Concurrent probes for the same repository and credential always merge into
one upstream request. Waiters reuse the leader's fresh result, so merging
is semantically transparent and always enabled: a clone storm of identical
requests costs one probe. Merged and cached outcomes are observable through
`gitcdn_auth_probes_merged_total` and `gitcdn_auth_probe_cache_hits_total`
on `/metrics`.

`auth_probe_cache_ttl` additionally reuses a successful probe for a short
lifetime, keyed by repository and a hash of the forwarded credential
headers (in memory only, never persisted). This is an explicit tradeoff:
authorization degrades from live to near-live, and a revoked credential
stays readable for at most the configured lifetime — 30–60s keeps origin
probe rates at roughly one per repository and credential per interval.
Only successful probes are reused; denials always re-probe, and a probe
that has not yet completed still merges concurrent waiters. When enabled,
`X-GitCDN-Auth-Cache: HIT|LIVE` on local responses reports the outcome.
Entries expire on a timer once per lifetime — without waiting to be looked
up again — and are bounded by count (8192) and by the total number of refs
they hold (about one million), since each entry keeps a whole ref snapshot.
The default `0s` keeps authorization fully live. For fleet-scale probe
convergence across CDN nodes, see the edge/shield design discussion in the
project's scaling notes.

## Request limits

Each v2 command is classified for at most 65536 pkt-lines without
materializing a packet array. A longer command is forwarded upstream
unparsed instead of being rejected: a default `git clone` sends one want per
advertised ref, and repositories with more refs than that still clone, only
without the cache. There is no smaller cap on wants, haves or tags — within
the packet budget a fetch for every branch and tag of a large repository is
served locally, and haves or tags that the cache cannot place inside the
authorized history are dropped from the request rather than sent upstream.
Gzip v2 requests are decoded for inspection and forwarded with their
original compressed body; other encodings forward as-is. Canonical
redirects within the trusted upstream base path are rewritten to the CDN.
Git requests over the concurrency or rate limits queue for up to five
seconds — Git does not retry a 503, so a burst that lasts a few seconds
would otherwise fail clones and CI jobs — and return 503 with
`Retry-After: 1` when capacity has not freed up by then. The queue holds
four bursts of waiting requests; requests beyond it are rejected at once.
Health and metrics requests do not consume Git request slots. A client that stops sending its request body is disconnected after
`write_idle_timeout`; there is no absolute limit on how long an upload may
take while it keeps making progress.

## Response pack cache

Clone-shaped requests — v2 fetches with wants, `done` and no haves, the
shape CI clone storms produce — additionally reuse the generated response
verbatim. The entry key binds the repository identity, the decoded request
bytes and the live ref snapshot: a new tip, a new tag or different
capabilities produce a different key and a fresh generation. The `agent`
line is left out of the key, because the client's Git version does not
change the response; clients on different versions or operating systems
share one entry, and a fleet-wide Git upgrade no longer empties the cache.
Requests with client haves never enter the cache. Reuse skips hydration,
ref views and upload-pack entirely; the live upstream authorization probe
still runs for every request, and hits are served without taking the
repository lock, so concurrent warm clones of one repository stream in
parallel. Entries are self-contained files under the repository scope
(`repos/<hash>/packcache/`): they count toward the persistent cache budget
as soon as they are stored, survive restarts, and disappear with
whole-scope LRU eviction. Within a scope, `max_pack_cache_bytes` (1 GiB by
default, per repository) evicts the least recently served entries first —
in memory, so a long-lived hot entry outlives a freshly generated cold
one; after a restart the publish order stands in until entries are served
again. Responses larger than the budget are never retained.
`X-GitCDN-Pack-Cache: HIT|MISS` on local responses reports the outcome, and
`gitcdn_pack_cache_hits_total` / `gitcdn_pack_cache_stores_total` are
exported on `/metrics`.

A response that cannot be produced — larger than `max_response_bytes`, or
slower than `git_timeout` — is not generated again for thirty seconds,
doubling up to an hour for as long as it keeps failing. Requests for it
pass through meanwhile instead of each repeating the failed packing.

## Git resource isolation

`max_concurrent_git` bounds how many Git processes run at once, and
`memory_limit_bytes` bounds the service's own memory. Neither bounds one
Git process. The hydration, repack or pack generation of a large
repository is a single process that can take the node's memory and CPU,
and every other repository on the node waits for it. On Linux with cgroup
v2 the service confines each repository's Git processes to a control group
with limits of its own:

```yaml
git_cgroup_count: 64
git_cgroup_memory_bytes: 4294967296
git_cgroup_cpu_quota_us: 200000
```

Every Git process the service starts then runs in the group of its
repository: hydration, validation, pack generation and maintenance alike,
over HTTP and SSH. The groups are a fixed number, and a repository always
lands in the same one, chosen by a hash of its cache key. A group holds one
repository or a few together, and its limits bound them as a whole, so
count more groups than the repositories active at once. Commands that
belong to no repository share a group of their own. Gitaly confines
repositories the same way, and its guidance is worth reading: give the
groups more between them than the node has, since not every repository is
busy at the same moment.

The limits are the kernel's. A Git process over `git_cgroup_memory_bytes`
is killed, not slowed. Its request passes through to the origin — for
maintenance, a later pass retries — the failure is logged with
`error_reason=memory_killed`, and `gitcdn_git_memory_kills_total` counts
it. A limit that keeps being hit on one repository is too small for its
packing. A CPU quota throttles instead: a process over
`git_cgroup_cpu_quota_us` runs slower and may reach `git_timeout`. A memory
limit also bars the Git processes from swap, because with swap available
the kernel swaps a process out rather than killing it, and it thrashes on
instead of ending.

### What the service needs from its host

The groups are built below the service's own control group by default, and
the kernel lets a process move another one into a group only inside the
subtree delegated to its user. The service therefore needs a control group
of its own that it may manage:

- Under systemd, give the service its own unit with `Delegate=yes`. A
  service that shares its supervisor's group with other processes cannot
  use the isolation.

  ```ini
  [Service]
  User=gitcdn
  ExecStart=/usr/local/bin/git-cdn serve --config /etc/git-cdn/config.yaml
  Delegate=yes
  ```

- `git_cgroup_parent` names another group instead. It has to be delegated
  to the service's user and to hold no process.
- Docker gives a writable cgroup filesystem to privileged containers
  alone; [docker.md](docker.md#git-control-groups) has the opt-in override.

A group that hands the cpu and memory controllers down to its children
cannot hold processes. When the service starts directly in its parent, it
moves itself into a child group, `daemon/`, before the parent hands the
controllers down; the unit's own limits still cover everything below it.
From then on that parent takes no process that is moved into it, only one
that is born into it. systemd removes a unit's group when the unit stops
and creates it afresh, so a restart starts over; a supervisor that moves a
restarted service into a group that survives the stop cannot, and the
service needs one created for each start.

Configured but unusable is a failure to start. The service reports which
step the kernel refused and why — the group is not delegated to its user,
it still holds other processes, or its filesystem is read-only — rather
than run with Git processes that look confined and are not.
`git_cgroup_count` needs Linux with cgroup v2; on another system, or on
Linux with the controllers on a v1 hierarchy, the service does not start
with it set. All six `git_cgroup_*` settings are read at start: a reload
reports a change to any of them as restart-required.

### Reading the state

`git-cdn status` names the parent group, the number of groups, the limits
and how processes reach their group. `/status` on the operations endpoint
carries the same in its `cgroup` object, together with the number of
memory kills, and the service logs `Git cgroups ready` when it starts.
The kernel's accounting is in the groups' files below the parent:
`cpu.stat` of a group says how long its quota throttled it, and
`memory.events` how often it reached its limit.

## Transport and TLS

The listener defaults to `127.0.0.1:8080`. Run behind a TLS reverse proxy
for the CDN domain, or configure both `tls_cert` and `tls_key` to serve
HTTPS directly. A front proxy must forward `Git-Protocol` and the configured
authentication headers, and allow Git request and response bodies.

Non-loopback HTTP listeners require TLS or `trusted_proxy_cidrs`; a
trusted proxy must overwrite `X-Forwarded-Proto: https`, and untrusted
peers cannot bypass the check by supplying this header. Non-loopback
upstreams require HTTPS. Use `allow_insecure_http: true` only on a
controlled internal network. Full transport requirements and migration
notes: [http-security.md](http-security.md).

## Operations endpoint

`admin_listen` serves the local operations API — status, cache scopes,
drain control and configuration reload — used by the `git-cdn` operation
subcommands. It defaults to `127.0.0.1:8081`, an explicit empty string
disables it, and any other value must be a loopback host:port: the
endpoint carries no authentication yet, so the configuration refuses to
expose it off-loopback. Remote operations go through an SSH tunnel or a
login on the node itself. A request still has to come with a loopback
`Host`, without an `Origin` header, and — for anything but GET and HEAD
— with an `X-GitCDN-Admin` header, which keeps a web page from reaching
it; [cli.md](cli.md) lists the paths, the rules and the reloadable
setting subset.

## Outbound proxy and private CA

Connections to origins ignore proxy variables from the environment
(`http_proxy`, `https_proxy`, `all_proxy`, `no_proxy`); egress follows the
configuration only. `upstream_proxy` routes every origin connection through
one proxy — HTTP and HTTPS upstreams, the Git child processes that hydrate
objects, and SSH upstreams alike:

```yaml
upstream_proxy: http://proxy.example:3128
# Credentials may be embedded: socks5://gitcdn:secret@proxy.example:1080
upstream_ca_file: /etc/git-cdn/origin-ca.pem
```

HTTP proxies are crossed with `CONNECT` and SOCKS5 proxies with the
standard handshake, with or without username/password authentication. A
loopback origin is never sent through the proxy, SSH upstreams included, as
with proxy variables from the environment, so a local test origin keeps
working. `upstream_ca_file` is a PEM bundle that replaces the system roots
when an HTTPS upstream, or an `https` proxy, presents a certificate from a
private authority. It applies to the service's own connections, to SSH
upstreams and to hydration. Neither setting changes how clients reach the
CDN.

## Client credentials

Your credential helper must provide credentials for the **CDN domain** that
the selected upstream accepts — credentials stored for the upstream host do
not move automatically. Only `Authorization` is forwarded by default,
supporting the upstream's Basic/PAT or Bearer authentication; add Cookie or
other required headers explicitly to `auth_headers`.

With two or more upstreams, distinct `credential_host` values are required
by default. A credential-bearing request with the wrong Host returns 421
before contacting the origin. A shared domain requires explicit
`allow_shared_credential_host: true`, `credential.useHttpPath`, and
path-scoped credentials.

Proxy identity headers such as `X-Forwarded-*` and `X-Remote-User` cannot
be configured as client credentials. The proxy does not persist plaintext
credentials or exchange CDN tokens for upstream identities; credentials
remain in request memory and child-process environments.

## Health and metrics

`GET /healthz` returns health status. `GET /metrics` exports the node's
counters and gauges: every sample is an integer but the one ratio, and none
names a repository.

| Metric | Meaning |
| --- | --- |
| `gitcdn_local_requests_total` | Fetches served from the cache, over HTTP and SSH alike |
| `gitcdn_hydrations_total` | Fetches that brought objects over from the origin into the cache |
| `gitcdn_passthrough_requests_total` | Requests forwarded to the origin whole |
| `gitcdn_auth_denied_total` | Requests whose authorization probe the origin answered 401, 403 or 404 |
| `gitcdn_rejected_requests_total` | Requests refused at admission after waiting for a slot or a rate token |
| `gitcdn_active_requests` | Requests in flight right now, those still waiting for admission included |
| `gitcdn_ssh_refused_connections_total` | SSH connections turned away: past `ssh.max_connections`, or from an address the authentication throttle blocks |
| `gitcdn_cache_bytes`, `gitcdn_cache_max_bytes`, `gitcdn_cache_reserved_bytes` | Bytes held by cached repositories, the `max_cache_bytes` ceiling in force, and bytes reserved by hydration and packing in progress |
| `gitcdn_cache_entries` | Cached repositories: the scopes that hold bytes |
| `gitcdn_cache_evictions_total`, `gitcdn_cache_evicted_bytes_total` | Repositories evicted to make room, and the bytes they held |
| `gitcdn_repacks_total`, `gitcdn_repack_failures_total`, `gitcdn_repack_skipped_total` | Background geometric repacks: completed, failed, and completed without changing anything |
| `gitcdn_gcs_total`, `gitcdn_gc_failures_total`, `gitcdn_gc_skipped_total` | Garbage collections, counted the same way |
| `gitcdn_bitmaps_total`, `gitcdn_bitmap_failures_total`, `gitcdn_bitmap_skipped_total` | Reachability bitmaps written for scopes without one, counted the same way |
| `gitcdn_reconciles_total`, `gitcdn_roots_retired_total` | Background reference reconciliations, and the pinned roots they moved into the retention grace |
| `gitcdn_temp_response_bytes`, `gitcdn_temp_response_max_bytes` | Bytes in unfinished local responses, and the `max_temp_response_bytes` budget they draw on |
| `gitcdn_pack_cache_bytes` | Bytes held by reusable response packs, part of the cache bytes |
| `gitcdn_pack_cache_hits_total`, `gitcdn_pack_cache_stores_total` | Responses served from a stored pack, and packs stored for reuse |
| `gitcdn_response_fanout_subscribers_total`, `gitcdn_response_fanout_detached_total` | Responses served from one shared read of a stored pack, and readers that fell behind it and read the file themselves; counted over TLS and SSH, where the connection cannot send the stored file itself |
| `gitcdn_generation_flight_waits_total` | Requests that waited for an identical pack another request was generating |
| `gitcdn_auth_probe_cache_hits_total`, `gitcdn_auth_probes_merged_total` | Authorization probes answered from the lifetime cache, and probes that joined one already in flight |
| `gitcdn_git_memory_kills_total` | Git processes the kernel killed for the memory limit of their control group; stays at zero without control groups |

Logs omit authentication headers and upstream Git stderr.

The repositories are described in aggregate, so that no sample names one.
`gitcdn_repositories` counts the scopes that hold cache bytes, and these are
what the other figures describe:

- `gitcdn_repository_idle_bucket` and `gitcdn_repository_idle_bucket_bytes`
  count, per `min_idle_seconds`, the repositories last served at least that
  long ago and the bytes they hold; the oldest are in every bucket.
- `gitcdn_repository_size_bucket` and `gitcdn_repository_size_bucket_bytes`
  count, per `min_bytes`, the repositories of at least that size.
- `gitcdn_repository_bytes_largest` and `gitcdn_repository_bytes_quantile`
  (nearest-rank `0.5` and `0.9`) summarize the sizes.
- `gitcdn_active_repositories{window}` counts the repositories served within
  the window, and `gitcdn_request_top10_share` is the share of the last
  day's requests that went to the ten most requested ones. It is a ratio
  between 0 and 1, the only sample that is not an integer. The day is counted
  in memory, so right after a restart it holds the requests since.
- `gitcdn_site_repositories`, `gitcdn_site_bytes` and
  `gitcdn_site_requests_total` split the repositories by site: the upstream
  alias of a multi-site configuration, `default` in single-site mode, and
  `unknown` for repositories cached before sites were recorded and not
  served since. Requests are fetches served from the cache since the process
  started.
- `gitcdn_hydration_backoff_repositories` and
  `gitcdn_maintenance_backoff_repositories` count the repositories whose
  last hydration, GC, repack or reconciliation failed and whose retry is
  still waiting.
- `gitcdn_pack_cache_bytes` is held by response-pack entries,
  `gitcdn_disk_free_bytes` is the free space on the cache volume,
  `gitcdn_disk_floor_bytes` is the `min_free_disk_bytes` floor it is held
  against, and `gitcdn_process_start_time_seconds` is when the process
  started.

These are counted when `/metrics` is scraped, so they are as fresh as the
scrape. On a busy node the count holds the store lock for the pass over the
scopes.

`/healthz` answers any client. `/metrics` follows the transport rule of the
Git endpoints: it needs TLS, a loopback peer, or a proxy in
`trusted_proxy_cidrs` that set `X-Forwarded-Proto: https`; anything else
gets 403. Prometheus does not add such a header on its own, so it talks to
the service itself — from loopback or over TLS — or to the TLS proxy in
front of it:

```yaml
scrape_configs:
  # Prometheus on the same host: loopback needs no TLS.
  - job_name: git-cdn
    static_configs:
      - targets: ["127.0.0.1:8080"]

  # A listener with tls_cert and tls_key: scrape over HTTPS, trusting the
  # certificate's CA (insecure_skip_verify instead for a self-signed one).
  - job_name: git-cdn-tls
    scheme: https
    tls_config:
      ca_file: /etc/prometheus/git-cdn-ca.pem
    static_configs:
      - targets: ["cdn.example.com:8443"]

  # Behind a TLS reverse proxy: scrape the proxy's HTTPS address. The proxy
  # forwards X-Forwarded-Proto: https from an address in trusted_proxy_cidrs,
  # on the same route as the Git traffic.
  - job_name: git-cdn-proxy
    scheme: https
    static_configs:
      - targets: ["cdn.example.com:443"]
```

A Grafana dashboard for these metrics lives at
[dashboards/git-cdn.json](../dashboards/git-cdn.json). Import it under
Dashboards → New → Import and pick the Prometheus that scrapes the proxy;
every query filters by the `job` and `instance` variables. The Nodes panels
assume a scrape interval of 30 seconds or less. To change the dashboard,
edit it in Grafana, export the JSON and replace the file; CI lints it with
`dashboard-linter`.
