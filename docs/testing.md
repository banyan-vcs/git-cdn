# Testing

## Continuous integration

[GitHub Actions](../.github/workflows/ci.yml) runs for pull requests, pushes to `main` and `next`, and manual dispatches. It ensures Git can create reftable repositories and installs the Git LFS client for SSH/LFS checkout and upload tests. It builds, vets, runs the Go suite with race detection and executes the native Git protocol probes on Linux and macOS using the version in `go.mod`. Linux also checks the latest stable Go release. The Linux job using `go.mod` checks formatting, verifies that module files are tidy and fuzzes the protocol parser for ten seconds. It also runs the control group tests inside a subtree it creates for them (see below).

Test origins run on loopback; public-repository live tests remain an explicit separate operation. CI downloads tools and Go modules, but Git test scenarios require no external repositories or credentials. Module/build caches are reused, and a newer run cancels an older run for the same pull request or branch. A failed job keeps its complete test output as an artifact, and a failed server test prints the tail of the service's log with its failure: the phase and error class of a hydration, reconciliation or passthrough that only reproduces on CI are in there.

## Local correctness

Run the deterministic Go suite first:

```sh
go test ./...
go test -race ./...
go vet ./...
```

Integration tests run a local authenticated native `git http-backend`. They cover clone/fetch/push, v2 request classification, both site modes and URL suffixes, live authorization on cache hits, isolation, deleted refs, missing objects, LRU, capacity admission, staging cancellation, gzip, redirects and GitHub missing-owner responses.

Cache lifecycle tests additionally cover cross-credential reuse with independent authorization, geometric pack reduction with root connectivity, budget failure preserving packs, queued leases delaying maintenance, full-clone ref pruning and single-branch clones leaving unrequested objects uncached. Roots reach `git fetch` on standard input: one hydration of 150 roots completes and is reused. A hydration that cannot publish is attempted once and deferred until its backoff passes, while a caller that already left is not counted as a failure. The first full fetch of a repository is checked to be the origin's pack itself, relayed while the cache fills behind the response, and to leave the next identical request a hit: an origin that refuses is relayed as it answered, one that answers anything but a pack hands the request to the regular path, a stream the origin cuts off reaches the client cut off and publishes nothing, a client that leaves is no failed fetch, and a scope that holds objects already keeps the regular path. The disk floor, the bitmap step — the big pack indexed alone, an index kept or dropped by a repack, two packs indexed together when one lacks its history, a larger scope skipped — and a rewrite's margin against the bitmap and reverse index a collection adds are covered scenario by scenario; [Cache policy](cache-policy.md) states what each one holds.

Coverage tests drive standard Git clients through the shapes that stress the eligibility rules: a default `git clone` of a repository with a hundred branches hydrates once and serves the second clone without upstream traffic, a repository with 134 tags, annotated ones behind the wanted tip included, keeps an ordinary `git fetch` on the local path, and a developer's unpushed commits, which Git sends as haves, are dropped from the request while the fetch itself stays local and correct ([Design](design.md#authorization-boundary)). At the cache level, the batched ancestry decision is checked against the all-or-nothing check, and a batch whose escaping history overflows the metadata output limit is bisected.

Failure-backoff tests pin the cost of work that cannot succeed: three requests to a scope whose hydration fails cost one failed attempt and two deferrals, a response above `max_response_bytes` is generated once per backoff period instead of twice per request, a collection that cannot meet its deadline is retried a handful of times rather than by every scan, and the commit-graph it rebuilds is replaced, not rejected, by the next collection. A passthrough is sent again when the origin's connection fails before an answer — an origin that drops an idle keep-alive connection just as the node reuses it — only while the node holds the body of the request, and not once the caller is gone.

Concurrency tests cover the reader/writer repository gate, warm incremental fetches under shared leases, response-pack single-flight, the Git process limit keeping a slot from bulk commands, streaming pins protecting in-flight responses from eviction, the background work a shutdown joins and a queued request preempts, one reconciliation waiting per scope with triggers that only replace its snapshot, reference writes in reftable and files repositories discarding what a writer killed mid-transaction left, staged maintenance that serves requests while Git works on its copy, keeps what a hydration lands meanwhile, installs after the current readers and before fresh ones, cannot be cancelled at the install, and installs a collection only when nothing has written to the scope in the meantime, and a reconciliation's ref transaction that a queued request waits for rather than cancels. A terminated Git process that ignores the termination is killed after the grace period, failed Git commands are classified without their stderr reaching the log, orphaned response-pack staging files are swept at startup, and eviction moves a scope's directory aside under the store mutex before its contents are deleted in the background, after taking the response packs of the least recently used scope, coldest first, when they cover the shortage.

Authorization-probe tests cover concurrent probes with the same repository and credential merging into one upstream request, the opt-in lifetime reuse including expiry and the revocation window, denials never being reused, credential and repository key separation, upstream failures relaying to merged waiters without wedging the flight, and the shared probe outliving a disconnected leader. Lifetime entries leave the cache when their lifetime ends without a lookup. An advertisement the parser cannot read, or one above `max_refs_bytes`, passes the fetch through to the origin instead of answering 502, and cached objects are never served on its account.

Partial-clone tests cover shallow and filtered fetches serving locally with verbatim reuse, batch `--depth=1` fleets collapsing to one generation, real `git clone --depth=1` and `--filter=blob:none` round-trips including lazy blob reads, and the reconciliation that shallow traffic arms — end to end, and also when a killed reference writer left its lock in the scope. Response-broadcast tests cover concurrent identical hits sharing one stored read byte for byte, slow consumers detaching to their own file reads without divergence, even after the entry was renamed and removed, a low-memory stress workload under a tight soft memory limit, and on a plain listener a stored file leaving in slices whatever its size.

Hot-path tests pin the concurrency envelope: concurrent warm requests stay in the latency ballpark of sequential ones instead of serializing, warm hits allocate less than the response size per request, and the response-pack index and the recency stamps behave as [Cache policy](cache-policy.md) states through restarts, failed flushes, truncated entries, pruning and a rescan. Parser tests pin the snapshot fingerprint against ref-order, unborn and missing-ref changes, that a command beyond the packet budget is forwarded rather than rejected and that selection size has no smaller bound, and cache tests pin the pinned-root completeness index: covered wants skip the walk, uncovered or unindexed ones fall back to it. Metrics tests read `/metrics` back: the aggregates without a repository name, and each duration histogram holding the requests that fed it.

Admission tests cover the bounded queue: a burst the rate can absorb within the wait is served, a burst of twice the rate waits out its drain and is served whole, a burst beyond the waiting room is still rejected, and a canceled waiter leaves without a slot. An upstream response cut after its headers is reported as an interrupted transfer naming the side that failed, with `panicked=false`. A request whose body stalls gives its slot back once the idle read deadline passes. Egress follows configuration only: a configured proxy and private CA reach both connection pools, the pools are separate, proxy variables from the environment reach neither, and a loopback origin is never sent through the proxy. The Git children that hydrate objects take the same route: a hydration goes through the configured proxy, keeps a loopback origin off it and trusts the configured private CA. The broadcast block pool follows the configured stream limit.

Control group tests are Linux-only. They place real child processes in groups under a delegated subtree, through `clone3` and through a move after the start, and read each child's group back from `/proc`: a process over a memory limit is killed and counted once, also when the kernel takes a grandchild and leaves the command to exit on its own, as `index-pack` under `git fetch`; a CPU quota shows in the throttling count; a placed process leads a process group of its own, which a canceled command is signalled through; a service that starts in its parent moves into a child; and a parent outside the delegated subtree, or one that already hands the controllers down, is refused with its reason. An unprivileged service is covered by root alone. The layout, the limits written and the stable choice of a repository's group are checked against a stand-in directory on every system. The runner's tests cover the group of each command, the `memory_killed` class, and a placement that fails failing its command rather than running it unconfined.

These tests need a subtree the test process may manage, because the kernel lets a process move another one into a group only inside the subtree delegated to its user. Without one they skip. CI builds it with `sudo` — the group, the controllers handed to its children while it is empty, ownership and a child to run in — and sets `GIT_CDN_TEST_DELEGATED_CGROUP=1`, which turns a missing subtree into a failure. The same on a Linux host:

```sh
delegated=/sys/fs/cgroup/git-cdn-test
sudo mkdir "$delegated"
echo '+cpu +memory' | sudo tee "$delegated/cgroup.subtree_control" >/dev/null
sudo mkdir "$delegated/run"
sudo chown -R "$(id -u):$(id -g)" "$delegated"
echo $$ | sudo tee "$delegated/run/cgroup.procs" >/dev/null
GIT_CDN_TEST_DELEGATED_CGROUP=1 go test -race -count=1 ./internal/cgroup ./internal/nativegit
```

The shell itself moves into `run`, since a group that hands the controllers down takes no process moved into it, so use a shell that can be closed afterwards. The tests exercise the kernel's rules and no supervisor: the systemd arrangement in [Configuration](configuration.md#git-resource-isolation) was tried by hand on systemd 257 — start, stop and restart — and is not part of CI.

GC tests use controlled object mtimes and collection cutoffs without sleeping for the retention window. They verify expiry beyond 14 days, recent cruft surviving geometric repack, retained history at day 13 and expiry after day 14, queued leases preventing collection below the pack threshold, and budget failures retaining objects.

The Go live harness also has an offline integration test. It exercises all clone, update, mixed concurrency, cold-cache and replay scenarios using a temporary local origin and six clients:

```sh
go test ./scripts/live-repository -run TestLiveSuiteOffline
```

The [local protocol probes](protocol-probes.md) require Go and Git but no network:

```sh
go run ./scripts/protocol-probe
go test ./internal/protocol -fuzz=FuzzParseFetch -fuzztime=10s -parallel=4
```

## Optional real repository validation

With a multi-site server running and `bin/git-cdn` built, select a public workload explicitly:

```sh
go run ./scripts/live-repository --repository git/git --concurrency 6
go run ./scripts/live-repository --repository redis/redis --concurrency 6
```

`git/git` is the primary reference workload. `redis/redis` is a recognizable practical server repository. Large projects such as `kubernetes/kubernetes` or `torvalds/linux` are appropriate only when disk, timeouts and transfer budgets are prepared for them; the full matrix retains multiple complete and partial client repositories.

The isolated cold-cache server uses GitHub by default. Override `-origin` when validating a CDN configured for a local replay origin; use the same origin as the running CDN.

The script checks blob:none and lazy reads, checkout, depth/deepen/unshallow, historical-to-current updates, URL alias reuse, mixed concurrent requests and cold-cache hydration sharing. It also replays a ref update on a local HTTP origin backed by real project objects. That replay is a cache correctness test, not a write to the public upstream.

Output defaults to `bin/live-tests/<owner>-<repository>-<timestamp>/`. It contains command timings, protocol/curl traces, metrics, client repositories and test caches. Keep these artifacts out of version control. The script does not alter the main service or its cache configuration and closes its temporary services. It reports failures if the current configuration or resource budget cannot support its requested local path.

## Performance measurement

The live suite is a correctness harness. Its one-shot elapsed times are useful observations, not a latency or throughput baseline. It does not measure every internal phase or TTFB.

For a performance study:

1. Pin the upstream commit, client/server Git versions, binary revision, CPU/memory, disk and network environment.
2. Separate ordinary, partial and shallow traffic. Record final fetch HIT/MISS/BYPASS; discovery passthrough is not a pack miss.
3. Compare direct-origin traffic, an isolated empty CDN cache and a warmed CDN cache using equivalent commands and fresh client directories.
4. Repeat each workload, sweep concurrency and report distributions, failures, queueing and cache metrics. Include transfer bytes, CPU and disk I/O. Add phase and TTFB instrumentation before attributing cost to packing or networking.
5. Record whether update tests use an actual upstream change or controlled local history replay. Incremental pack size is an observation and need not be smaller for every change.

Put run data in ignored artifacts or an external benchmark report. Durable documentation should retain the methodology and acceptance criteria, not dated service IDs, PIDs, machine paths, fixed commit hashes or a single project's timings.

SSH integration tests use a local password-authenticated SSH Git origin and standard Git/OpenSSH clients. They cover ordinary/warm clones, origin updates and subsequent cache hydration, shallow clones serving locally, access revocation and rejected paths. Unit tests cover the silence-bounded session clock (progress moves the deadline, local work is not silence, silence cancels with its cause), concurrent ref lookups sharing one origin connection, the authentication throttle, draining, which waits for running sessions rather than idle connections and closes what outlives the grace, and reaching the origin through HTTP CONNECT and SOCKS5 proxies with and without credentials, an `https` proxy included and verified against the configured CA. Stop tests drive the daemon with both frontends up: a response and an SSH session that are in flight when the stop signal arrives finish, a transfer that outlives the grace is closed, and closing the admin listener leaves no failed-listener record behind. `GIT_SSH_COMMAND` carries its paths with forward slashes — a shell parses the variable — so the client tests also run on Windows; there the symlink, file-lock and accept-new host-key tests remain unsupported. See [SSH requirements](ssh.md).

## Performance scenarios

`scripts/perf` runs such a study against a node in Docker, with standard Git clients. It needs Docker and Go and downloads nothing beyond the Go image it builds on:

```sh
scripts/perf/run.sh lan                                      # the origin on the Docker network
scripts/perf/run.sh wan                                      # a shim before the origin: 50 ms, 20 Mbit/s
scripts/perf/run.sh lan -sets fetch -shapes medium -repeats 2
```

One image carries one binary, `git-cdn-perf`, in four roles. `origin` serves bare repositories over smart HTTP by running `git http-backend` as CGI, so every answer costs what an origin without a cache pays. `shim` holds each response back by the configured delay and paces its body to the configured bandwidth; the node's probes and hydrations cross it like a direct client's requests. `run` generates the repositories and drives the scenarios from a third container: every Git command goes through a recording proxy that times each exchange and keeps the node's `X-GitCDN-*` headers, and a captured upload-pack request can be resent by clients that only transfer, to reach concurrency levels that real clones cannot for want of client CPU. `report` joins the results with the node's log, and `compare` puts two runs side by side. The node is built from the working tree, or taken from `PERF_NODE_BIN`, and runs with default settings and debug logging; `GIT_CDN_NODE_CONFIG` gives it another configuration. `stat` runs beside the node and the origin and answers the driver with the accounting of its container — the CPU time in user code and in the kernel, the time its quota held it back, memory, and the main process's resident set — so the cost of one repetition is known to the millisecond, where `docker stats` samples once a second.

Repositories are generated in fixed shapes, to the same history every run: small (30 commits, 12 files), medium (2,000 commits, 400 files, 20 binary files), large (12,000 commits, 1,500 files, 180 MiB of binaries), wide (500 commits, 10,000 refs) and bigwide (large with 2,000 more refs); huge (500 commits, 60,000 refs) is left out of the default set and asked for by name, for the upper end of the packet budget. A case that needs a repository the node has not seen runs on a hard-linked copy. Every case runs on the node and again on the origin directly; `client-floor` clones the file path to show what the client spends on its own.

| Set | What it measures |
| --- | --- |
| clone | First clone; clones served from a stored response; concurrency sweeps with Git clients and with replay clients |
| stampede | First clones started together, on one repository and on sixteen |
| shallow | `--depth 1` and `--depth 50` clones |
| partial | `--filter=blob:none`, `blob:limit` and `tree:0` clones, a checkout of a blob:none clone, twenty blobs read one at a time |
| fetch | Nothing new; one pushed commit, with and without its objects cached; 100 commits with binaries; a force push; unpushed local commits; a commit no ref names; a client 300 commits behind; new branches and tags; depth, deepen and unshallow from a shallow clone; a filtered fetch |
| mixed | Clones of the small repository while the node hydrates the large one, and while four large clones stream |
| maint | Forty pushes, each followed by a fetch |
| scale | A hundred small repositories, each cloned twice |

`git-cdn-perf run` takes `-sets`, `-cases` (only the cases with these names), `-shapes`, `-concurrency`, `-big-concurrency`, `-replay-concurrency`, `-repeats` and `-note`. A case repeats its concurrency level, starts its clients together and counts failures. A run leaves `results.json` (every command, and for each repetition its window and what the three containers spent inside it), `report.md` (a table per set, a Throughput table, then what reached the origin and what the node's Git did per case), `node.log`, `stats.csv` (container CPU and memory) and `node-rss.csv` (the node process's resident set) under `bin/perf/`. The Throughput table takes one repetition at a time: the bytes per second the clients received together, the CPU each container spent per GiB of it — the node's split into user code and kernel — and the node's resident set. All three containers share one kernel, and most of what the node is charged for sending is kernel time, so an absolute figure is that of the testbed; a comparison of two nodes under the same conditions is sound.

Two readings of the report take care. The response column follows a command's first fetch round; the rounds after it — a lazy fetch of blobs, a later negotiation round — are counted in the column beside it. And a warm clone that takes as long on the node as on the origin is not a tie: on a local network the client's own checkout dominates, which the TTFB column and the bytes the origin sent show apart.
