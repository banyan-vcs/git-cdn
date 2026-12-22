# Core request logging

The command writes structured JSON to stderr. INFO is the default; use `--log-level DEBUG` for native Git and queue diagnostics. Embedded users supply a standard `slog.Logger`; request contexts, including application correlation IDs, remain attached to events. The core has no platform logging dependency.

| Event | Level | Useful fields |
| --- | --- | --- |
| `repository request completed` | INFO, WARN for server errors | transport, method, upstream, upstream_host, repository, endpoint, HTTP status, response_bytes, duration_ms, cache_status, pack_cache_status, auth_cache_status |
| `SSH session completed` | INFO, WARN for failed exec | repository, command, upstream_user, cache_status, pack_cache_hit, exit_status, response_bytes, duration_ms |
| `upstream refs refreshed` / `upstream SSH refs refreshed` | INFO | refs phase, status for HTTP, ref_count, duration_ms |
| `upstream passthrough completed` | INFO | reason, upstream status, upstream_response_bytes, duration_ms |
| `upstream passthrough interrupted` | INFO | side (client_write or upstream_read), response_bytes, safe error fields |
| `upstream passthrough sent again` | DEBUG | error_kind; the origin's connection failed before an answer, and a request whose body the node holds was sent once more |
| `cache hydration started` / `cache objects hydrated` | INFO | cache_key, root_count, phase, duration_ms |
| `cache hydration deferred by backoff` | DEBUG | cache_key, root_count, phase, backoff_ms |
| `cache hydration deferred below the disk floor` | DEBUG | cache_key, root_count, phase, duration_ms; `min_free_disk_bytes` is not met — nothing ran, or the fetch was stopped — and nothing backs off |
| `cache disk below floor` / `cache disk above floor` | WARN / INFO, once per transition | free_bytes, min_free_disk_bytes |
| `cache objects reused` / `repository lease acquired` | DEBUG | cache_key, root_count or queue_wait_ms |
| `local fetch prepared` | INFO | cache_key, want_count, have_count, cache_status, pack_cache_hit, response_bytes, duration_ms |
| `local fetch preparation deferred` | DEBUG | phase (hydration_backoff, generation_backoff or disk_floor), cache_key, want_count, have_count, duration_ms |
| `local pack generated` | INFO | cache_key, response_bytes, duration_ms, pack_store_result (STORED/SKIPPED/FAILED/DISABLED) |
| `authorization probe completed` | DEBUG | probe_result (LIVE/MERGED/HIT), auth_cache_ttl_ms, ref_count, duration_ms, status for relayed responses |
| `response pack generation wait completed` / `canceled` / `retried` | DEBUG | cache_key, queue_wait_ms, safe error fields or retry reason |
| `response pack stream selected` / `response broadcast backpressure` | DEBUG | cache_key, stream_mode (broadcast/file; file with reason zero_copy where the connection sends the stored file itself), response_bytes or subscriber_queue_full reason |
| `cache refs reconciled` | INFO when changed, otherwise DEBUG | cache_key, ref_count, roots_retired, changed, duration_ms; operation=reconcile for background work |
| `response pack cache entry invalidated` / `response pack cache pruned` / `response pack cache superseded` / `response pack cache evicted` | WARN / INFO | cache_key; size_mismatch and expected/actual bytes, or entries_evicted/evicted_bytes and remaining budget, or the entries and bytes of the snapshots behind the two newest a repository has seen, or those dropped for the store budget while the repository itself stayed |
| `response pack flush failed` | WARN | cache_key, safe error fields; the entry keeps serving, and the next start sweeps it |
| `cache maintenance completed` | INFO, DEBUG when unchanged | cache_key, operation (repack/gc/bitmap), changed, duration_ms |
| `cache collection left uninstalled` | DEBUG | cache_key, reason (scope_changed); a hydration or ref transaction changed the scope while the collection ran, and the attempt counts as skipped |
| `commit-graph generation skipped` | WARN | cache_key, safe error fields; the collection itself still succeeds |
| `SSH connection refused by authentication throttle` | WARN | remote_ip |
| `Git cgroups ready` | INFO, once at start | parent, buckets, placement (fork or write), memory_bytes, cpu_quota_us |
| `Git process killed by its memory limit` | WARN | command, cgroup (the repository group's path, which names no repository) |
| `native Git command completed` | DEBUG | command, success, queue_wait_ms, duration_ms, exit_code and error_reason on failure |
| Failure events | WARN, DEBUG for cancellation | phase, error_kind, error_reason when known, exit_code, network_op, filesystem_op, errno, system_error |

`cache_status=HIT` means a local response was served without hydration, either by reusing complete objects or a stored response pack. `MISS` means objects were hydrated before local generation. `pack_cache_hit=true` explicitly identifies verbatim response-pack reuse; the HTTP summary also mirrors the pack-cache header as `pack_cache_status=HIT/MISS/NONE`. `NONE` means the header was absent, including disabled caching and bypass. An enabled but ineligible incremental request carries `MISS`. `BYPASS` streams the upstream response; the reason identifies protocol policy or local fallback. `cache_status=NONE` means no local/passthrough response was selected. HTTP response bytes are transmitted bytes; passthrough upstream bytes count what was read from the origin. SSH summary bytes include Git protocol output. Health and metrics polling do not emit repository access summaries.

`panicked=true` on `repository request completed` marks a defect in this process and is worth paging on. A passthrough whose upstream response failed after its headers were committed is not one: the proxy aborts it internally, the summary stays `panicked=false`, and `upstream passthrough interrupted` names the side that stopped — `client_write` when the client went away, `upstream_read` when the origin did. The standard library's plain-text proxy log line is suppressed in favor of these events. The HTTP server's own lines go into the structured log rather than to stderr in plain text: a TLS handshake that never started, the mark of a port scan or of a probe in plain HTTP, is a DEBUG record, and a panic the server catches in a handler is ERROR.

HTTP `auth_cache_status=LIVE` includes a fresh probe shared by concurrent callers; `HIT` means successful snapshot reuse within the explicitly configured `auth_probe_cache_ttl`. DEBUG probe events distinguish LIVE, MERGED and HIT, never include the credential-derived probe key, and keep each caller's log context. A shared upstream probe retains its leader's correlation values while using its own timeout and surviving leader cancellation.

Normal object-completeness probes can fail on a cold cache and remain DEBUG. A failed hydration or local response records its phase before fallback, so a successful upstream response does not hide the local failure. Work that keeps failing backs off, and a request that arrives inside the backoff is not a new failure: `local fetch preparation deferred` and `cache hydration deferred by backoff` report it at DEBUG, with `backoff_ms`, while the request passes through. Reconciliation preempted by a request remains DEBUG; other reconciliation failures use WARN. Maintenance, pack-file validation/pruning and broadcast backpressure events use the opaque cache key because shared/background work has no single current caller or permission snapshot. Broadcast backpressure means a subscriber falls back to private file reads; the transfer can still succeed.

A failed Git command is classified from the end of its stderr, which is read for that and then dropped. `error_reason` is `ref_locked` when a reference transaction could not take its lock, `origin_failed` when the origin did not serve a fetch, `objects_missing` when the object store was found incomplete or damaged, and `bitmap_unclosed` when a bitmap was asked for packs that do not hold the whole history of their commits; `other` is everything else. One class does not come from stderr: `memory_killed` when the kernel killed a process for the memory limit of the command's control group. The count of kills in that group decides, because the kernel takes the largest process and may leave the command itself to exit — `index-pack` under `git fetch` is the usual one. The class accompanies `exit_code` on `native Git command completed` and on the failure of the phase that ran the command — `cache refs reconciliation failed`, `cache hydration failed`, `local fetch preparation failed` — so a stale lock can be told from a missing object without reproducing the failure.

Passwords, authentication headers, URL query/userinfo, command arguments, packet bodies and raw Git stderr are not logged. Error diagnostics inspect known error types rather than formatting arbitrary upstream errors. Filesystem paths and network addresses inside errors are omitted; configured origin hosts and validated repository paths identify the operation. An SSH authentication/host-key failure preserves a safe client-facing message while retaining its cause for classification.
