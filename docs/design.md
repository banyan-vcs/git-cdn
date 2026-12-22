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

Single-site mode uses `/owner/repository`; multi-site mode uses `/<site>/owner/repository`; [Configuration](configuration.md#modes) has the mapping to the upstream. The CDN has its own domain and credential scope. It is not a CONNECT tunnel or a byte-for-byte HTTP proxy: it filters headers, rewrites trusted redirects and generates local fetch responses.

Discovery and client ls-refs requests go upstream. Supported v2 fetches can use the cache — full, shallow and filtered alike; push, want-ref, unknown extensions, SHA-256 and v0/v1 use passthrough. A request the node cannot parse is forwarded rather than refused ([Admission and parsing](http-security.md#admission-and-parsing)). See the README for the current support matrix.

## Authorization boundary

Every fetch selected for local execution performs a fresh upstream ls-refs query using that request's credentials. A previous discovery, another user's result or the presence of local objects does not authorize a read. Invalid/oversized responses and authentication failures cannot serve cached data. Concurrent probes for the same repository and credential merge into one upstream request, and `auth_probe_cache_ttl` can reuse a successful one for a short lifetime; [Authorization probes](configuration.md#authorization-probes) describes both.

Protocol v2 permits direct OID wants beyond advertised refs. Git upload-pack can serve retained objects that no longer appear in upstream refs, so its configuration switches are not sufficient authorization. The local path accepts current advertised tip/tag/peeled OIDs; other wants are forwarded for the upstream to decide.

Haves take part when they name cached commits that are ancestors of the authorized roots, or an object the live snapshot advertised to the caller — a client fetching older commits names the tip it holds, and the pack then leaves out everything under that tip. The other haves are removed from the request before upload-pack sees it, so an acknowledgment can never confirm the existence of an object the caller is not known to hold. The response to the narrowed request is a superset of the original one, because upload-pack would not have acknowledged a have it does not know either way.

That holds only while a have is left. Given a round without any, upload-pack answers with the packfile at once, and a client that sent haves rejects a response that has no acknowledgments. The node answers such a round itself, with the acknowledgments upload-pack sends when nothing is common — a NAK — and the client goes on with its next round. It is the first round of a developer with more than sixteen unpushed commits, of a fetch after a force push, and of the pass that follows an unshallow fetch for the tags the history carries, so unpushed commits stay on the local path.

Relevant tags — those whose targets descend from the wants — are decided in one batch for include-tag processing, whatever their number. A tag the cache holds, object and chain down to the commit the snapshot names, is served from it; only the missing ones are hydrated, and their targets already have their closures.

Cache identity includes the canonical upstream URL, repository path and object format. All authorized readers of the same repository share objects and a lease; token rotation does not create a new object store. When both frontends run in single-upstream mode, the SSH frontend derives the same identity from the HTTP upstream, so both protocols share one scope; multi-site deployments and explicit `cache_identity_url` settings key SSH separately by address, username and path. Credentials are passed to native Git through request-scoped configuration in the environment, without storing them in remote URLs. Request-specific ref views keep storage refs and stale tags out of response semantics. Shared storage assumes repository-level Git read access; an alternates view is not an independent ACL for different object visibility domains.

Native Git's [protocol v2 specification](https://git-scm.com/docs/gitprotocol-v2) and [namespace security discussion](https://git-scm.com/docs/gitnamespaces) are the behavioral references. Reproducible [protocol probes](protocol-probes.md) establish the relevant primitives.

## Object storage and hydration

```text
cache/
  .lock
  repos/<identity>/
    .access
    .site
    repo.git/
    packcache/
  tmp/
    hydrate-*/
    view-*/
    response-*
    repack-*/
    bitmap-*/
```

New caches are bare reftable repositories; existing files-format caches remain supported. A request view is written by the service as a files-format repository — HEAD, config, alternates and one `packed-refs` naming the authorized roots — because upload-pack is the only command that reads it. `refs/cache/roots/<oid>` retain verified root histories. For a local fetch:

1. Acquire the shared repository lease.
2. Traverse the wanted roots with `rev-list --objects --missing=error`; a present commit alone does not prove completeness.
3. If data is missing, initialize staging and fetch exact OIDs with the caller's identity — or, for the first full fetch of a repository, index the pack of the origin's answer while that answer is on its way to the client ([Response delivery](#response-delivery-and-performance)).
4. Use existing roots and alternates for incremental negotiation only when a walk over every ref found their dependency graph intact. That walk also lets the later walks cover only what the new roots add: the closures it verified are negated, so a walk stops where the new history meets theirs. A repository with more refs than a walk can afford to leave out — 16,384 — gets the whole closure each time.
5. Validate staging, reserve capacity, publish objects and pin roots, then check the published repository the same way.
6. Build the current request's ref view and run upload-pack.

Fresh caches are published by renaming checked staging. Existing caches install pack data before indexes and refs. Failed staging is removed on the normal error path. Missing objects, authorization failures and transport errors remain distinct outcomes; ordinary failures do not blindly delete/reclone the whole cache.

The current model stores complete histories for requested roots. It does not import arbitrary external shallow/promisor repositories or resume incomplete packs. Shallow and filtered client requests are served from those complete histories: the directives travel in the request bytes and reach the local upload-pack unchanged, so the server cache never becomes shallow or partial. A fetch from a shallow clone also names the boundaries it holds, in `shallow` lines, and is relayed: serving it from the cache would pay a hydration on the local path after each push, several times what the relay costs, for a pack that is small by construction. Server-side native lazy fetching is disabled. Adding promisor storage needs object authorization, completeness metadata, bounded fetches and safe interaction with maintenance.

Hydration fetches its roots by refspec on standard input. A default clone wants every advertised ref and an include-tag fetch can add thousands of tag roots, which is more than a command line holds on every platform; the packet budget bounds the request, not a count of wants, and a repository with more refs than the budget holds is relayed whole. Within the budget the view is one `packed-refs` file written by the service, not a repository built ref by ref through Git. A hydration that fails backs the scope off, and a cache volume below `min_free_disk_bytes` refuses to grow; in both states requests pass through without a repeat attempt ([Cache policy](cache-policy.md#persistent-capacity), [Temporary storage](cache-policy.md#temporary-storage)).

Background reconciliation keeps the cached refs in step with the live snapshot of each locally served fetch: complete tips and tags are named under `refs/cache/upstream/`, uncached refs remain absent without fetching their objects, and a queued run applies the newest snapshot, never the older one it was started for. [Cache policy](cache-policy.md#persistent-capacity) has the schedule. Storage refs never authorize reads or replace the request's upstream view.

Idle repositories are repacked geometrically, collected on a schedule and given a reachability bitmap and a commit-graph, each in a staging copy under the Git process limit, a deadline and a capacity reservation; the repository gate is held only to build the copy and to install from it. [Pack maintenance](cache-policy.md#pack-maintenance), [Unreachable-object retention](cache-policy.md#unreachable-object-retention) and [Reachability bitmaps](cache-policy.md#reachability-bitmaps) have the steps and their measurements.

## Capacity and concurrency

Persistent repository scopes use LRU with capacity reservations and restartable access timestamps. Active and queued leases protect their objects; the least recently used scope gives up its response packs before it is evicted. See [Cache policy](cache-policy.md#persistent-capacity).

The per-scope gate is a reader/writer lock. Hydration, ref reconciliation, and the staging and the install of maintenance hold it exclusively; validation, ref views and local pack generation run under shared reader leases, so warm incremental fetches of one repository proceed in parallel while writers wait, and waiting writers in turn block fresh readers to prevent starvation. Validation costs one batched process per stage: client haves and include-tag targets are decided by a single rev-list over signed revisions instead of per-pair probes, the tags' own objects by one cat-file batch, and on large scopes the completeness check first consults the pinned-root index — every ref under `refs/cache/` names a verified-complete closure, so a want inside those closures needs no object-graph walk. The index is a hint: an interrupted publish or an externally deleted pack defeats it, and the failed shared generation falls through to the exclusive path's authoritative walk, which rehydrates within the same request. Small scopes keep the direct walk, which is cheaper there than the index's two processes. Response-pack hits bypass the gate entirely: they pin the scope against eviction, stream the stored file and release the pin when the transfer ends. Storage-ref reconciliation for shared responses happens on a background writer instead of the response path — debounced, idle-only and preemptible by queued requests up to its ref transaction, which they wait for; store shutdown joins in-flight reconciliation, so no git child outlives the cache directory. A queued request cancels the completeness check and the staging of a maintenance step on its scope; past that the step holds no gate, is served around, and takes the gate back for an install that no request cancels. A global limit controls all native Git processes, including metadata commands. Bulk commands — a hydration fetch, an index-pack, the rewrites of maintenance — take all but one slot, so the commands a request waits on are not queued behind a full set of them.

Capacity accounting keeps filesystem work off the global critical section: writer releases and capacity reservations rescan their scope while still holding its exclusive gate, before taking the store mutex to apply the delta, and recency stamps persist outside the mutex at a throttled interval (shutdown flushes suppressed stamps so a clean restart keeps last-touch ordering). Eviction renames the scope directory under the mutex — an atomic step, after which a new scope of the same key cannot collide with the deletion — and the contents are removed in the background. The maintenance queue decides from the pack count of the writer's last rescan instead of listing the directory under the mutex. Response-pack bytes are accounted through the in-memory index, so an entry stored on the shared reader path enters the budget at once.

## Response delivery and performance

Local upload-pack writes a bounded temporary response before the server commits headers. This preserves the ability to forward one complete upstream response after local generation failure. Generation and spool writes overlap, but client transfer starts only after success. Cold requests additionally complete upstream fetch/index/check/publication before local packing — all but the first full fetch of a repository. That one is answered with the origin's own pack, relayed as the request came, while `index-pack` reads the same stream into staging: the client waits for one pack where the regular path had it wait for two. The relay is taken only for a scope that holds nothing. A scope with objects keeps the negotiated fetch, which moves only what is missing; the relay would move all of it again. Everything that can be in doubt is decided before the first byte goes out — an origin that refuses is relayed as it answered, and an answer that is not a pack goes back to the regular path — and nothing can be after: a stream the origin cuts off reaches the client cut off, and the connection closes as a passthrough's does. The origin has `fetch_timeout` to start answering. One that has not by then is a hydration that ran out of time — the scope backs off and the request passes through — and from the first pack byte on only `request_timeout` bounds the answer, as it bounds a passthrough. The index, the check and the publication run in a worker of the store once the response is over; it holds the repository gate until then, and shutdown joins it. A client that leaves mid-stream is no failed hydration; an origin that breaks off is one.

This design increases time to first byte and file I/O. Cacheable requests — wants, `done`, no client haves, shallow and filtered shapes included — reuse their completed response verbatim from the per-repository pack cache, skipping hydration, ref views and upload-pack while the per-request authorization probe still runs; [Response pack cache](configuration.md#response-pack-cache) defines the key. Requests carrying client haves generate per request: streaming them the way the first fetch is streamed would need a thin pack completed against the cache before its first byte could go out.

A response too large or too slow is not attempted again until its backoff passes, nor is it retried under the exclusive lease, because hydrating cannot shrink it; that retry is for failures hydration can repair, such as objects an interrupted publish left missing.

Concurrent identical cacheable requests share one generation, and how a warm hit reaches the client depends on the connection; [Cache policy](cache-policy.md#response-pack-cache) has both paths. On a plain HTTP listener nearly all of what sending a stored pack costs is kernel time. The broadcast takes subscribers from the start of the stream: a late one serves the prefix it missed from its own reads before it continues with the broadcast, and a shutdown detaches the readers rather than truncating their transfers.

`max_concurrent_git` counts the Git processes running at once; it does not bound what one of them takes. On Linux with cgroup v2, `git_cgroup_count` confines each repository's processes to a control group with a memory limit and a CPU quota. A process is born into its group through `clone3` where the kernel allows it and moved into it after starting otherwise. [Git resource isolation](configuration.md#git-resource-isolation) has the layout, the limits and what the host has to provide.

Measure request upload, authorization, lease queueing, dependency checks, hydration, publication, pack generation, spool I/O and client transfer separately. Correctness checks and one-off elapsed times are not throughput or latency baselines. The [testing guide](testing.md) describes workload selection and reproducibility.

## Deployment

A production data plane benefits from stable placement, enough local SSD space and controlled cache lifecycle. Each instance owns an independent cache; application cache coordination and cross-node routing are external concerns. The upstream remains the recoverable source of all objects.

The [SSH password frontend](ssh.md) terminates SSH and submits the same password or token to a fixed origin: cacheable fetches use the object cache, everything else streams from the origin. Session rules, cache scope, host-key trust and the LFS passthrough are in [ssh.md](ssh.md).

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
