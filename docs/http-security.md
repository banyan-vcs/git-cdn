# HTTP security and resource limits

The HTTP frontend terminates client transport and receives upstream credentials. Production clients must use HTTPS and trust the CDN operator. These protections cover Git reads, unsupported protocol passthrough and pushes.

## Admission and parsing

A request holds its `max_concurrent_requests` slot from before body parsing until its response handler finishes, including while waiting for Git, contacting the origin or sending a local response. Limits are per process. A request over the concurrency or the rate limit queues for up to five seconds before it is rejected: Git does not retry a 503, so a burst that lasts a few seconds would otherwise fail clones and CI jobs. The queue holds four bursts, which the rate drains in four seconds, and requests beyond it are rejected at once, so waiting requests cannot pile up faster than the rate can serve them. A clone is three requests, so a default node serves 256 clones that start together without a rejection. After the wait, overload returns 503 with `Retry-After: 1`; no Git input has been read by then. Health endpoints and metrics do not consume Git admission slots.

`max_request_bytes` bounds the upload-pack request, compressed and decompressed. The parser processes packets individually, rejects invalid framing immediately, and classifies at most 65536 packets per command; a longer command is forwarded upstream unparsed instead of being rejected — a default `git clone` sends one want per advertised ref, and a repository with more refs than that still clones, only without the cache. Selection size has no smaller bound — wants, haves and tags are each decided by a constant number of Git processes — so a large selection costs the same validation as a small one; what grows with it is the memory the request itself holds, about 14 MB for sixty thousand wants against the 3.3 MB they occupy in the body. Upstream refs use a separate streaming parser and the configured byte bound. An origin advertisement that cannot be parsed, or exceeds that bound, sends the fetch upstream instead of answering 502: nothing the advertisement could have authorized is served from the cache, and the origin that produced it serves the same client directly.

`request_timeout` includes input, origin access and response transfer. Cancellation interrupts network reads/writes and origin requests. `write_idle_timeout` bounds each output write or flush, and each read of a request body: a client that stops sending its upload is disconnected after that silence instead of holding its slot until an absolute limit. Progress refreshes the deadline, so it is not a total download limit, and a push that keeps making progress may take as long as `request_timeout`. Native Git commands run under `git_timeout` and `fetch_timeout`. Authorization probes have their own connection pool, so a burst of long passthrough transfers — pushes, v0/v1 fetches — never queues a probe behind them; each pool is bounded per host by the request concurrency limit.

A passthrough transfer that fails after its headers were committed — the client stopped reading, or the origin stopped sending — is closed and logged as `upstream passthrough interrupted` with the side that failed. It is an ordinary outcome of a lost connection, not a fault of the service: the request summary reports it without `panicked`. The first full fetch of a repository is relayed the same way ([Design](design.md#response-delivery-and-performance)) and ends the same way when it breaks off; until the origin starts answering it is under `fetch_timeout`, like a hydration.

## Response spools and restart recovery

`max_response_bytes` limits one local response; `max_temp_response_bytes` limits all unfinished local response files together. Writers reserve capacity before each write; reservations remain charged during client transfer and are released only after file removal. If generation exceeds either budget, the partial file is removed and the original request goes to the origin before local output is committed. Failed removal remains charged until restart. Neither limit bounds what a relayed first fetch sends its client: its copy for the response-pack cache is written under them and dropped when it cannot be held.

Startup holds the exclusive cache directory lock and removes orphaned files and directories under the service-owned `tmp/` directory. Persistent repository objects remain intact. Do not store unrelated files under `tmp/`.

These are admission budgets, not a filesystem quota; staging is checked against `max_cache_bytes` every 200 ms ([Temporary storage](cache-policy.md#temporary-storage)). Provision disk for persistent objects, concurrent staging, response spools and filesystem overhead.

Git passthrough responses use `Cache-Control: no-store` so a front HTTP cache does not replace application authorization.

## Transport configuration

Loopback HTTP needs no TLS; it serves development and a same-machine TLS proxy. Upstream HTTP URLs off loopback require HTTPS or an explicit `allow_insecure_http: true`.

A non-loopback listener requires local TLS, configured trusted proxy CIDRs, or explicit `allow_insecure_http`. For a TLS proxy on another host:

```yaml
listen: ":8080"
trusted_proxy_cidrs: ["10.20.30.0/24"] # Replace with the actual proxy addresses.
```

The proxy must preserve the CDN Host, Git paths, `Git-Protocol` and configured credential headers, pass Git request and response bodies, and overwrite `X-Forwarded-Proto` with a single `https` value. Plaintext requests from untrusted non-loopback peers are rejected even when they supply that header. Restrict network access to the intended proxy. `allow_insecure_http` is an explicit opt-out for controlled private transport.

Proxy identity headers such as `X-Forwarded-*`, `X-Remote-User`, `X-Authenticated-User` and `X-Real-IP` are rejected in `auth_headers`. The service forwards caller credentials and does not support client-supplied trusted identity assertions.

## Multi-upstream credentials

With two or more upstreams and credential forwarding enabled, the default requires a distinct `credential_host` for each upstream ([Modes](configuration.md#modes) has the upstream map). Point both CDN hostnames at the service and configure their TLS certificates. A credential-bearing request whose Host does not match the selected upstream returns 421 before any origin request. Matching is case-insensitive and includes an explicitly configured port. Hosts must use distinct hostnames even when ports differ.

Existing shared-domain installations can set `allow_shared_credential_host: true`. Configure path-scoped credentials before using that mode:

```sh
git config --global credential.https://git-cdn.example.useHttpPath true
```

Configure the helper separately for `gitlab/` and `github/`. A helper returning one token for every path defeats client-side isolation. Cookie credentials must likewise be scoped to the intended site path. The server cannot infer the intended issuer of an arbitrary caller-supplied token in shared-domain mode. Distinct custom domains can use default host binding.

## Verification

The tests behind these rules, and how to run them: [Testing](testing.md).
