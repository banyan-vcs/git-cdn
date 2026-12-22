# Cache policy

## Persistent capacity

`max_cache_bytes` accounts for regular-file lengths in managed `repos/<identity>/` repositories — packs, indexes, refs and repository metadata — and one cache directory shares it across sites and repositories.

Each scope has a persisted `.access` timestamp and a `.site` record naming the upstream it was last served for; only the repository metrics read them. Startup reconstructs size and recency, then trims old scopes if the configured budget is smaller than existing usage. Capacity is reserved before publication, and the oldest idle scopes are evicted. Recency stamps persist at most once per scope per 30 seconds: memory always advances, a suppressed flush marks the scope dirty, and shutdown flushes dirty stamps, so a clean restart keeps last-touch ordering and after a crash the ordering is only as fresh as the last stamp. Active and queued leases pin their entry, including while staging reads its objects through alternates. Streams served from the response pack cache pin their scope without any lease and release the pin — refreshing recency — when the transfer ends, so an in-flight response keeps its scope. A candidate whose directory cannot be moved aside — a response still streaming on Windows holds its files — is skipped and reported, and admission continues. The repository gate and the eviction mechanics: [Design](design.md#capacity-and-concurrency).

LRU removes whole repositories, least recently used first. Before one goes, its response packs are dropped when they cover the shortage — the least recently served first and only as many as needed — and it keeps its objects: a pack comes back with one local generation, the objects with a fetch from the origin. An evicted repository hydrates again on demand. A repository larger than the budget or capacity pinned by active jobs uses upstream passthrough, and does not repeat the attempt for every request: a hydration that fails — out of time, out of capacity, refused — backs the repository off for thirty seconds, doubling up to an hour, and roots that are missing are not fetched again until that passes.

Every locally served fetch, a response-pack hit included, reconciles cached refs against its complete live snapshot in the background — debounced by fingerprint drift or hydration accumulation, and running only while the scope is idle. One run waits per scope and applies the newest snapshot asked for by the time it takes the scope; a run that finds the scope busy for two seconds gives up, and the next fetch served arms it again. A request arms it before it releases the scope, so a run a request preempted applies that request's snapshot, never the older one it was started for. A queued request cancels a run's walks; once the run is about to write its refs it finishes, and the request waits for it. Available complete roots are pinned and mapped to `refs/cache/upstream/`, HEAD follows the upstream, and roots the snapshot no longer names retire into the retention grace period, which bounds root accumulation for fleets that never stop at any advertised ref. Unrequested branches are not downloaded. Unpinning removes a retention ref, not an individual pack. Source refs and current requested roots govern every response.

## Ref storage

New object caches and hydration staging use `git init --bare --ref-format=reftable`. Native Git 2.45+ is required, and startup probes this capability before opening the cache. Ref lookup and updates benefit from indexed storage and fewer loose files when repositories have many branches or tags. A client ref view is written by the service instead: HEAD, config, alternates and one `packed-refs` file, which claims nothing about peeled tags so that Git peels them itself. Upstream discovery and `ls-refs` continue to use live origin authorization.

HEAD is read and written through native Git, since the on-disk `HEAD` in a reftable repository is a compatibility marker. Ref update admission reserves room for new records, table-stack compaction and backend metadata; existing files repositories retain their packed-refs rewrite allowance. Repack and GC copy the repository's current backend into private staging and preserve its format.

Git deletes its lock and temporary files when a reference transaction ends, and again through its signal handlers when it is terminated. A Git process the service cancels is therefore terminated first on Linux and macOS, and killed when it has not exited two seconds later; Windows ends it at once. One that dies without that chance — killed, or lost with the service — leaves the files behind: in a reftable repository the stack lock, the temporary file it was writing and any table the table list does not name; in a files repository the locks on `HEAD`, `packed-refs` and the references it was moving. The lock makes every later transaction in the repository fail with `cannot lock`. Reference transactions only run where the previous writers are known to have exited: under the writer side of the repository gate or in a maintenance staging copy. Before its own, the writer discards what a killed one left there — a reftable repository by its table list, a files repository for the references the transaction writes — so the repository keeps hydrating and reconciling instead of waiting for the files to be removed by hand.

Existing files-format caches stay usable without downloading their objects again. To convert one, stop all users of its cache directory, then use Git 2.46+:

```sh
git -C /path/to/cache/repos/REPOSITORY_HASH/repo.git refs migrate --ref-format=reftable
```

The service's newly created temporary repositories use reftable even when serving an existing files cache. Migration is optional; the service does not run it on existing shared caches automatically.

## Pack maintenance

Maintenance runs under `repack_pack_threshold` and `repack_timeout`. A bounded background queue coalesces maintenance, and idle-only acquisition uses the existing repository gate. Active and waiting clients pin their repository. Maintenance also consumes the global native Git process limit.

A maintenance step holds the repository gate to check the scope and build its staging copy, and again to install. In between the gate is open: requests are served from the scope while Git works on the copy, and a step therefore runs to its end on a repository that never goes idle. A request that arrives during the check or the staging cancels that attempt. The install waits for the gate as a writer, so fresh readers queue behind it, and no request cancels it: it is a few renames and at most one ref transaction. The Git work of a step runs beside the requests it used to hold off, inside the same process limit and control group as before.

`git repack --geometric=2 -d` runs in a temporary copy with hardlinked immutable objects and copied metadata. New-file bytes have a capacity reservation and are checked every 200 ms and before publication. The reservation covers the scope's object bytes plus a margin for what the rewrite adds, a sixteenth of them and half the pack index bytes with a floor of one mebibyte: a collection writes a reachability bitmap beside the new pack, and on a history of many small commits that bitmap alone is several times the floor. The staged pack set must have complete ref dependencies before new packs are installed and old packs are removed. A pack that a hydration lands while the repack runs is not among the files the install removes and stays beside the new ones. Failed or timed-out generation preserves the existing pack set. Capacity shortages skip maintenance. A failure is retried on a later repository access or scan once its backoff has passed: one minute after the first failure, doubling up to an hour. An attempt that a queued request cancels is neither a failure nor a success — it keeps its place in the schedule — so a busy repository does not accumulate backoff it never earned.

## Reachability bitmaps

A collection's full repack writes a reachability bitmap beside the pack it repacks into, and upload-pack, reading the scope through a view's alternates, copies the stored objects into a clone instead of encoding them again. On Git 2.47.3, generating a clone of a 104 MB repository of 115,000 objects took 633 ms without a bitmap and 341 ms with one. A response is stored once it is generated, so the bitmap pays for the first response to each snapshot and for fetches that reach into the stored history, not for the responses served again.

A scope has none from its first hydration until its first collection. Idle maintenance gives it one without rewriting a pack: `git multi-pack-index write --bitmap --stdin-packs` runs in a staging copy over the scope's big packs, and the index and its bitmap are installed by rename under a capacity reservation, like a repack's output. The minute-based scan queues the step, not every release of the scope, and only when it finds the scope with no request holding it; like a repack the step holds the gate only to stage and to install, so it completes on a scope that is never idle for long. A repository whose requests leave no such moment waits for one that does; a scan that finds the scope idle has its bitmap there within a minute of the hydration. On the repository above the step takes half a second and adds 4.5 MB: a 3.7 MB index and the 0.8 MB bitmap. On a 4 MB repository it takes a fifth of a second and adds 0.7 MB, a sixth of the pack. The bytes leave with the index at the first collection.

The big packs are the regular packs at least a quarter of the biggest one, and the step runs only when that one is at least a mebibyte: below it a clone's response generates in a few milliseconds. The pack count does not matter. An index over small packs makes the objects in them expensive to serve — on Git 2.47.3 a fetch of the newest twenty commits took 81 ms while a complete index covered their packs, 5 ms with an index over the big pack beside them alone and 4 ms without one, and a fetch of the newest commit took 2–3 ms throughout — while the index over the big pack alone shortened a clone's generation as much as the complete one did (752 ms to 476 ms, against 529 ms). Git writes no bitmap for packs that do not hold the whole history of their commits, so a large pack fetched after pushes, whose parents are in the packs beside it, gets none on its own: a scope of two packs is indexed completely then, as before, and a larger one gets no bitmap until its collection.

Any bitmap is read by every upload-pack before it can tell whether the request has use for it, the one beside a single pack no less than an index. From the page cache that is under a millisecond. A request that finds the pages evicted pays for reading them back: with the pages dropped by hand in a container, a fetch of one commit took 20–40 ms longer with the index and its bitmap and 15–50 ms longer with the bitmap a collection writes, while dropping the pack's index alone changed nothing. In the performance harness, whose driver builds a client clone for every case, small fetches took 4 ms longer while an index was present.

A geometric repack keeps the index while it removed no pack the index names, and drops it otherwise; the step then runs again for what the repack left. A collection replaces both files with the bitmap beside the new pack.

## Unreachable-object retention

GC runs on `gc_interval`. A minute-based maintenance scan also queues idle repositories whose persisted `.gc-last` is due; activity and queued leases prevent acquisition. GC does not depend on pack count and has its own deadline, `gc_timeout`, because a cruft repack rewrites every pack where a geometric repack touches a few; it shares the Git process limit. Successful runs advance `.gc-last`. Failed and capacity-skipped attempts retry on later activity or a scan under the same backoff as repack failures, instead of being restarted by every scan until they time out again.

A collection judges reachability from the refs of its staging copy and leaves out what they do not reach. A hydration or a ref transaction that changes the scope while the collection runs may have made some of that reachable, so such an attempt installs nothing: it counts as skipped, is retried under the backoff, and readers alone do not cost it anything.

GC also rebuilds the commit-graph, the one pass that already touches every commit: `git commit-graph write --reachable` runs in staging and the file is installed by rename with the packs. Ancestry checks — client haves, include-tag targets and the pinned-root index — then stop at generation boundaries instead of walking whole histories. The graph's growth over the graph it replaces needs its own capacity reservation; when it does not fit, the repository keeps its previous graph or none, and stays correct either way.

`gc_retention` sets the cutoff. Cruft repack (`-a -d --cruft --cruft-expiration=<cutoff>`) and loose pruning run in a private repository; the repack writes a reachability bitmap beside the new pack (see Reachability bitmaps). Recent unreachable objects and dependencies are retained using object mtimes and `.mtimes`; these are storage ages, not commit author/committer dates. Geometric repack excludes cruft packs, and publication includes their `.mtimes` sidecars.

Ref reconciliation moves removed roots to `refs/cache/retained/<oid>` and persists their removal time in `.gc-retained`. A renewed live root clears its old grace period; a later removal starts a new period. Whole histories receive at least 14 days from unpinning, even when their object storage is older. Missing ref timestamp metadata renews the grace period conservatively. Internal grace refs never authorize reads or appear in client ref views.

GC expires grace pins in staging, validates the surviving object closure and publishes pack data and age metadata before deleting expired pins and superseded objects. Budget, timeout or validation failure during generation leaves the published repository intact. Whole-repository LRU eviction is an independent recoverable-cache policy, and cannot remove active or queued repositories.

The repository lease can end before a spool response finishes transmission because the response file is independent of cached objects. This permits client transfers to overlap without allowing eviction during pack generation.

## Response pack cache

Cacheable requests — done-terminated fetches without client haves, shallow
and filtered shapes included
([Configuration](configuration.md#response-pack-cache)) — reuse their
completed responses verbatim. Entries live under
`repos/<identity>/packcache/`, keyed by the repository identity, the exact
decoded request bytes and the live ref snapshot; the entry's name carries
that snapshot. A repository keeps the entries of the two newest snapshots it
has served or stored a response for and drops the rest when the next
response is stored, or when its storage refs catch up — the only chance for
a repository that keeps serving warm hits. Nothing asks for those entries
again. The previous snapshot keeps its place because requests authorized
before a push are still finishing, and an origin whose advertisement flaps
between two states keeps both sides. An entry written before names carried
a snapshot counts as the previous one until the next turn.

Entry bytes count toward the scope size and the persistent budget from the
moment they are stored, whichever lease stored them. The in-memory index is
the authority for those bytes: a directory rescan adds the indexed sizes
instead of counting the files again, so storing, pruning, invalidating and
losing a file each adjust the budget exactly once; and a warm lookup
validates one file instead of scanning the directory. The index is rebuilt
at startup, publication removes stale same-key files, and a mismatched or
missing file drops out of the index and the directory so the next request
regenerates.

Concurrent identical requests collapse to one generation per entry — on a
warm scope a shared-lease flight serializes the upload-pack run — and how a
warm hit reaches the client depends on the connection. On a plain HTTP
listener each hit's connection sends the stored file itself, in 64 KiB
slices by sendfile under the write idle timeout. Over TLS and SSH, where the
connection cannot take the file, warm hits share one read of the entry
through a bounded in-memory broadcast whose block buffers come from a
pooled free list (drained by the collector under memory pressure) and whose
slow consumers fall back to their own reads of the entry's open file, so
the flush renaming it or pruning removing it does not cut them off. The
broadcast's block pool follows the configured request and SSH concurrency,
so raising them does not leave a fast stream waiting on a slow reader's
slots.

A stored entry serves at once, but under the staging suffix until a
background flush has synced its data and renamed it into place: the node
writes these files from the page cache, and after a crash a directory entry
committed ahead of its bytes would otherwise leave a file with its full
size and none of its content, which the size check cannot tell. A flush
that fails leaves the entry serving. Startup sweeps every staging file under
the directory lock — the leftovers of interrupted publications and the
entries the previous process had not flushed — and a clean shutdown flushes
what is still waiting.

## Temporary storage

Each staging repository is checked against the same limit before publication and every 200 ms while fetching. Writes can temporarily exceed that check between samples. Local response files are bounded by `max_response_bytes` and `max_temp_response_bytes`: [Response spools and restart recovery](http-security.md#response-spools-and-restart-recovery).

These budgets are admission controls, not a filesystem quota on the entire cache directory: staging and response files need space beyond `max_cache_bytes` ([Configuration](configuration.md#settings)). Request admission and transfer deadlines bound active responses; see [HTTP security](http-security.md).

`min_free_disk_bytes` puts a floor under the free space of the cache volume. Below it the node stops growing the cache: missing roots are not fetched, responses are not stored for reuse, and idle repositories are neither repacked nor collected — a rewrite needs room for a second copy of its objects. Requests pass through upstream as they do during backoff, and nothing backs off: the state is the volume's, not a repository's. A fetch or a rewrite already running when the volume reaches the floor stops at its next growth check: the hydration leaves nothing behind and passes the request through, and the rewrite retries under its backoff. The floor evicts nothing. `max_cache_bytes` stays the control over how much of the volume the cache holds; a node that sits at its floor has a budget larger than its volume. Entering and leaving the state are logged, `/status` reports the floor beside the free bytes, and `gitcdn_disk_floor_bytes` exports it so an alert can compare it with `gitcdn_disk_free_bytes`.

## Metrics and verification

Metrics: [Health and metrics](configuration.md#health-and-metrics). Validation commands: [Testing](testing.md). Generated metrics, traces, run-specific service IDs and timings belong in ignored artifacts.

## GitHub missing-repository responses

GitHub's Git endpoint can challenge a missing or inaccessible repository with 401. After that response, the CDN checks the public owner endpoint without sending caller credentials. A valid JSON `Not Found` response for the owner changes the Git response to 404 and removes the login challenge.

Existing owners, metadata failures/rate limits and unknown visibility preserve 401. A repository API 404 alone is insufficient because it may conceal a private repository. This is an owner-based exception for github.com, not a universal method to distinguish nonexistent repositories from private repositories under an existing owner. Other Git hosts keep their upstream status.
