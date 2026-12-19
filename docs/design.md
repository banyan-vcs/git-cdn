# Design

Git CDN is an HTTP reverse proxy with a local Git object cache. The upstream Git host remains authoritative for credentials, visible refs and writes. Native Git performs negotiation, object receipt and pack generation; Go controls routing, authorization, cache publication and resource limits.

## Request paths

```mermaid
flowchart LR
    C[Git client] --> H[HTTP frontend]
    H --> U[Live upstream discovery and authorization]
    H --> P[Fetch eligibility policy]
    P --> F[Upstream passthrough]
    P --> R[Repository cache and hydration]
    R --> G[Native upload-pack]
    G --> S[Bounded response spool]
    S --> C
```

Single-site mode uses `/owner/repository`; multi-site mode uses `/<site>/owner/repository`. The configured upstream is fixed, and `.git` is normalized before forwarding. The CDN has its own domain and credential scope. It is not a CONNECT tunnel or a byte-for-byte HTTP proxy: it filters headers, rewrites trusted redirects and generates local fetch responses.

Discovery and client ls-refs requests go upstream. Supported v2 fetches can use the cache — full, shallow and filtered alike; push, want-ref, unknown extensions, SHA-256 and v0/v1 use passthrough. A refs advertisement the origin answered with 200 but that cannot be parsed does not fail the request: without an authorization snapshot nothing is served from the cache, and the fetch itself goes upstream. See the README for the current support matrix.

## Authorization boundary

Every fetch selected for local execution performs a fresh upstream ls-refs query using that request's credentials. A previous discovery, another user's result or the presence of local objects does not authorize a read. Invalid/oversized responses and authentication failures cannot serve cached data. Concurrent probes for the same repository and credential merge into one upstream request — waiters reuse the leader's fresh result, which keeps authorization live while collapsing clone storms. A configured `auth_probe_cache_ttl` explicitly degrades this to near-live: a successful probe is reused for at most that lifetime, a revoked credential stays readable no longer than the window, and denials are never reused.

Protocol v2 permits direct OID wants beyond advertised refs. Git upload-pack can serve retained objects that no longer appear in upstream refs, so its configuration switches are not sufficient authorization. The local path accepts current advertised tip/tag/peeled OIDs; other wants are forwarded for the upstream to decide. Haves take part when they name cached commits that are ancestors of the authorized roots, or an object the live snapshot advertised to the caller — a client fetching older commits names the tip it holds, and the pack then leaves out everything under that tip; the others are removed from the request before upload-pack sees it, so an acknowledgement can never confirm the existence of an object the caller is not known to hold. The response to the narrowed request is a superset of the original one, because upload-pack would not have acknowledged a have it does not know either way. That holds only while a have is left: given a round without any, upload-pack answers with the packfile at once, and a client that sent haves rejects a response that has no acknowledgments. The node answers such a round itself, with the acknowledgments upload-pack sends when nothing is common — a NAK — and the client goes on with its next round. It is the first round of a developer with more than sixteen unpushed commits, of a fetch after a force push, and of the pass that follows an unshallow fetch for the tags the history carries. A developer's unpushed commits, which Git sends as haves before anything the cache knows, therefore no longer push the whole fetch upstream. Relevant tags — those whose targets descend from the wants — are decided in one batch for include-tag processing, whatever their number. A tag the cache holds, object and chain down to the commit the snapshot names, is served from it; only the missing ones are hydrated, and their targets already have their closures.

Cache identity includes the canonical upstream URL, repository path and object format. All authorized readers of the same repository share objects and a lease; token rotation does not create a new object store. When both frontends run in single-upstream mode, the SSH frontend derives the same identity from the HTTP upstream, so both protocols share one scope; multi-site deployments and explicit `cache_identity_url` settings key SSH separately by address, username and path. Credentials are passed to native Git through request-scoped configuration in the environment, without storing them in remote URLs. Request-specific ref views keep storage refs and stale tags out of response semantics. Shared storage assumes repository-level Git read access; an alternates view is not an independent ACL for different object visibility domains.

Native Git's [protocol v2 specification](https://git-scm.com/docs/gitprotocol-v2) and [namespace security discussion](https://git-scm.com/docs/gitnamespaces) are the behavioral references. Reproducible [protocol probes](protocol-probes.md) establish the relevant primitives.

## Object storage and hydration

```text
cache/
  .lock
  repos/<repository-hash>/
    .access
    repo.git/
  tmp/
    hydrate-*/
    view-*/
    response-*
    repack-*/
```

New caches and request views are bare reftable repositories. Existing files-format caches remain supported. `refs/cache/roots/<oid>` retain verified root histories. For a local fetch:

1. Acquire the shared repository lease.
2. Traverse the wanted roots with `rev-list --objects --missing=error`; a present commit alone does not prove completeness.
3. If data is missing, initialize staging and fetch exact OIDs with the caller's identity.
4. Use existing roots and alternates for incremental negotiation only when a walk over every ref found their dependency graph intact. That walk also lets the later walks cover only what the new roots add: the closures it verified are negated, so a walk stops where the new history meets theirs. A repository with more refs than a walk can afford to leave out — 16,384 — gets the whole closure each time.
5. Validate staging, reserve capacity, publish objects and pin roots, then check the published repository the same way.
6. Build the current request's ref view and run upload-pack.

Fresh caches are published by renaming checked staging. Existing caches install pack data before indexes and refs. Failed staging is removed on the normal error path. Missing objects, authorization failures and transport errors remain distinct outcomes; ordinary failures do not blindly delete/reclone the whole cache.

The current model stores complete histories for requested roots. It does not import arbitrary external shallow/promisor repositories or resume incomplete packs. Shallow and filtered client requests are served from those complete histories: the directives travel in the request bytes and reach the local upload-pack unchanged, so the server cache never becomes shallow or partial. A fetch from a shallow clone also names the boundaries it holds, in `shallow` lines, and is relayed: serving it from the cache was tried and measured, and the first fetch after each push pays a hydration on the local path, several times what the relay costs, for a pack that is small by construction. Server-side native lazy fetching is disabled. Adding promisor storage needs object authorization, completeness metadata, bounded fetches and safe interaction with maintenance.

Hydration fetches its roots by refspec on standard input. A default clone wants every advertised ref and an include-tag fetch can add thousands of tag roots, which is more than a command line holds on every platform; the packet budget bounds the request, not a count of wants, and a repository with more refs than the budget holds is relayed whole. Within the budget the cost of a served fetch grows with the ref count, since the view is written ref by ref: about 10 ms for a few hundred refs, 750 ms for sixty thousand. A hydration that fails — out of time, out of capacity, refused — backs the scope off for thirty seconds, doubling up to an hour, and roots that are missing are not fetched again until it passes. Requests meanwhile pass through without waiting for a repeat of the attempt under the exclusive gate. A cache volume below `min_free_disk_bytes` refuses before anything runs, and nothing backs off: nothing failed. The same floor keeps response packs from being stored and idle repositories from being rewritten.

Every locally served fetch carries a complete live ref snapshot from its authorization probe, and background reconciliation follows any of them: the trigger is debounced by snapshot-fingerprint drift or accumulated hydrations, it takes the repository gate only while the scope is idle, and a queued request preempts it. Complete cached tips and tags are named under `refs/cache/upstream/`; roots no longer named by the snapshot retire into the retention grace period — which also bounds root accumulation for fleets that keep fetching unadvertised SHAs — and HEAD follows the upstream. Uncached refs remain absent without fetching their objects. Queued requests from earlier probes cannot overwrite a later synchronized snapshot. Storage refs never authorize reads or replace the request's upstream view.

Idle repositories reaching `repack_pack_threshold` run `git repack --geometric=2 -d` with a repository lease, process limit and deadline. A private repository hardlinks immutable objects and copies mutable metadata. Extra capacity is reserved and new bytes are sampled every 200 ms. Its complete pack set is validated before installing new packs and removing superseded packs. Timeout and budget failure remove temporary output while retaining published objects. GC runs independently of pack count every 24 hours on idle repositories, under its own deadline (`gc_timeout`), because a cruft repack rewrites every pack. It expires objects through cruft repack and loose pruning with a minimum 14-day cutoff, preserves cruft `.mtimes` during geometric maintenance, and retains removed-root closures for at least 14 days from unpinning using `refs/cache/retained/` and `.gc-retained`. Expired grace refs are removed in staging, and retained packs plus age metadata are published before old pins and objects are removed. `.gc-last` persists successful runs. GC also rebuilds the commit-graph, the one pass that already touches every commit; ancestry checks then stop at generation boundaries instead of walking whole histories, and the graph is admitted like any other new bytes. The collection's repack writes a reachability bitmap beside the new pack. A scope that has none gets one from idle maintenance, `git multi-pack-index write --bitmap` in a staging copy, while it holds at most two regular packs; `cache-policy.md` has the measurements behind that bound. A run that fails or is skipped for capacity backs off before the next attempt — one minute, doubling up to an hour — rather than being restarted by every scan; a run a queued request cancels counts as neither. These internal refs do not authorize reads; ordinary whole-repository LRU remains separate from GC retention.

## Capacity and concurrency

Persistent repository scopes use LRU with capacity reservations and restartable access timestamps. Active and queued leases protect their objects. Oversized requests and fully pinned capacity use upstream fallback. Temporary files have separate operating constraints; the admission limit is not a filesystem quota. See [Cache policy](cache-policy.md).

The per-scope gate is a reader/writer lock. Hydration, ref reconciliation and maintenance hold it exclusively; validation, ref views and local pack generation run under shared reader leases, so warm incremental fetches of one repository proceed in parallel while writers wait, and waiting writers in turn block fresh readers to prevent starvation. Validation costs one batched process per stage: client haves and include-tag targets are decided by a single rev-list over signed revisions instead of per-pair probes, the tags' own objects by one cat-file batch, and on large scopes the completeness check first consults the pinned-root index — every ref under `refs/cache/` names a verified-complete closure, so a want inside those closures needs no object-graph walk. The index is a hint: an interrupted publish or an externally deleted pack defeats it, and the failed shared generation falls through to the exclusive path's authoritative walk, which rehydrates within the same request. Small scopes keep the direct walk, which is cheaper there than the index's two processes. Response-pack hits bypass the gate entirely: they pin the scope against eviction, stream the stored file and release the pin when the transfer ends. Storage-ref reconciliation for shared responses happens on a background writer instead of the response path — debounced, idle-only and preemptible by queued requests; store shutdown joins in-flight reconciliation, so no git child outlives the cache directory. A queued request cancels long maintenance on its scope; maintenance retries on its next pass. A global limit controls all native Git processes, including metadata commands.

Capacity accounting keeps filesystem work off the global critical section: writer releases and capacity reservations rescan their scope while still holding its exclusive gate, before taking the store mutex to apply the delta, and recency stamps persist outside the mutex at a throttled interval (shutdown flushes suppressed stamps so a clean restart keeps last-touch ordering). Eviction renames the scope directory under the mutex — an atomic step, after which a new scope of the same key cannot collide with the deletion — and the contents are removed in the background. The maintenance queue decides from the pack count of the writer's last rescan instead of listing the directory under the mutex. Response-pack bytes are accounted through the in-memory index, so an entry stored on the shared reader path enters the budget at once.

## Response delivery and performance

Local upload-pack writes a bounded temporary response before the server commits headers. This preserves the ability to forward one complete upstream response after local generation failure. Generation and spool writes overlap, but client transfer starts only after success. Cold requests additionally complete upstream fetch/index/check/publication before local packing.

This design increases time to first byte and file I/O. Cacheable requests — wants, `done`, no client haves, including shallow and filtered shapes such as `git fetch --depth=1` fleets — no longer regenerate on every object-cache HIT: their completed responses are reused verbatim from a per-repository pack cache keyed by the request bytes and the live ref snapshot's parse-time fingerprint, skipping hydration, ref views and upload-pack while the per-request authorization probe still runs (see [Configuration](configuration.md#response-pack-cache)). An entry is indexed the moment it is published and serves at once, under a staging name until a background flush has synced its data and renamed it into place: the node writes these files from the page cache, so after a crash the next start loses entries that were not flushed and never serves a file with its size and none of its bytes. The agent capability line is left out of the key: the client's Git version never changes a response, and keying on it stored one entry per version. Requests carrying client haves still generate per request; a streaming mode can reduce their latency but must define errors after response commitment, when complete fallback is no longer possible.

A response that cannot be generated — larger than `max_response_bytes`, or slower than `git_timeout` — is remembered for its key and not attempted again until its backoff passes. Such a failure on the shared path is not retried under the exclusive lease, because hydrating cannot shrink a response; the retry was reserved for failures hydration can repair, such as objects an interrupted publish left missing.

Concurrent identical cacheable requests share work at two levels. On a warm scope under shared reader leases, one reader leads the generation while the others wait on an in-flight flight and stream the stored entry, so a batch costs one upload-pack. How a warm hit then reaches the client depends on the connection. On a plain HTTP listener the connection takes the stored file itself: the response goes out in 64 KiB slices by sendfile, each slice under the write idle timeout, through no buffer of this process, and identical hits need no coordination. The node's own code is a small share of what sending a stored pack then costs: nearly all of it is kernel time. Where the connection cannot take the file — a TLS listener, an SSH session — warm hits share one read of the stored entry through a bounded response broadcast: the first reader's pump distributes fixed-size blocks to every subscriber that attached from the stream's start, a late subscriber serves the prefix it missed from its own file reads and continues with the broadcast, and a subscriber whose bounded queue fills detaches and finishes from its own reads at its own offset. Broadcast memory is hard-bounded by a fixed block-slot semaphore whose buffers come from a pooled free list — the collector drains idle buffers under memory pressure instead of counting them against a soft limit — server shutdown detaches rather than truncates in-flight transfers, and the per-request authorization probe is unchanged.

`memory_limit_bytes` configures a Go soft memory limit for the service process: the collector works harder as the heap approaches the limit instead of growing toward an out-of-memory kill. It bounds this process only, and the on-disk budgets (cache, temporary and response-pack) are unaffected.

`max_concurrent_git` counts the Git processes running at once; it does not bound what one of them takes. On Linux with cgroup v2, `git_cgroup_count` confines them: every Git process the service starts is placed in the control group of its repository, one of a fixed number chosen by a hash of the repository's cache key, and each group carries a memory limit and a CPU quota of its own under one shared limit. A process over the memory limit is killed by the kernel — its request passes through to the origin, or a later maintenance pass retries — and the kill is logged and counted as `memory_killed`. A process is born into its group through `clone3` where the kernel allows it and moved into it after starting otherwise. The groups live in a control group the service manages, its own or `git_cgroup_parent`, which the kernel delegates to its user; a host that cannot provide one is refused at start rather than run with Git processes unconfined. [Configuration](configuration.md#git-resource-isolation) has the layout and what the host has to provide.

Measure request upload, authorization, lease queueing, dependency checks, hydration, publication, pack generation, spool I/O and client transfer separately. Correctness checks and one-off elapsed times are not throughput or latency baselines. The [testing guide](testing.md) describes workload selection and reproducibility.

## Deployment

A production data plane benefits from stable placement, enough local SSD space and controlled cache lifecycle. Each instance currently owns an independent cache; application cache coordination and cross-node routing are external concerns. The upstream remains the recoverable source of all objects.

The [SSH password frontend](ssh.md) terminates SSH and submits the same password/token to a fixed origin. It accepts Git exec commands and GIT_PROTOCOL, validates current refs before supported complete v2 fetches, and receives missing objects over SSH with native index-pack. Concurrent ref lookups for one repository and password share a single origin connection, as they do over HTTP. A connection is bounded by silence rather than by age: `request_timeout` is the time without traffic or local work, so a clone that keeps transferring is not cut at a fixed age, and client keepalives count as traffic. On a stop signal the listener closes first and running sessions get the same grace window as HTTP responses. Other sessions stream upstream; negotiation-only fetches commit the remaining session to passthrough. Origin host keys are verified and reusable passwords remain connection-scoped. Key-only authentication still needs delegation or a signing design; transport acceptance is not repository authorization.

## Code map

| Package | Responsibility |
| --- | --- |
| `internal/config` | YAML, site modes, defaults and validation |
| `internal/protocol` | pkt-line parsing, v2 classification and ref snapshots |
| `internal/nativegit` | Controlled Git execution and process cancellation |
| `internal/cgroup` | Control groups of the Git processes: layout, limits, placement and memory-kill accounting |
| `internal/cache` | Leases, object receipt/publication, ref views and LRU |
| `internal/server` | Routing, upstream probes, local response generation and passthrough |
| `internal/sshproxy` | SSH password frontend: session framing, origin transport, host-key trust and LFS passthrough |
| `internal/logging` | Request-scoped logger correlation and credential-safe error fields |
| `cmd/git-cdn` | Listener, TLS and lifecycle |
