# Git CDN

**English** | [简体中文](README.zh-CN.md)

An HTTP Git caching proxy built with Go and native Git. The CDN runs on its
own domain, such as `git-cdn.example`; clients connect to it, and it
contacts the configured origin with the request's upstream credentials.

- CI fleets, build agents and developer machines refetch the same
  repositories; a cache in between moves those bytes once per cache.
- Authorization stays live: every locally served fetch is authorized at the
  origin with the caller's own credentials; cached objects never authorize
  a read.
- Clients stay plain git — only the URL changes.

## Architecture

<p align="center">
  <img src="docs/assets/architecture.svg" width="780" alt="git-cdn architecture: git and SSH clients reach the HTTP v2 frontend or the SSH password proxy; a routing and eligibility policy sends cacheable v2 fetches, including shallow and filtered ones, through authorization, verification, exact-OID hydration and local upload-pack over a persistent object cache with LRU, geometric repack and cruft GC, while push, want-ref, SHA-256, v0/v1 and LFS requests pass through to the origin">
</p>

| Request | Behavior |
| --- | --- |
| Discovery and ls-refs | Live upstream forwarding, capabilities and refs preserved |
| v2 fetch, wants are fresh tip / tag / peeled OIDs | Local: authorize → verify → hydrate → upload-pack |
| v2 fetch with `deepen` or `filter` | Local, same path; the directives are part of the request |
| A repository's first full fetch, nothing cached yet | The origin's pack relayed to the client while the node indexes it for the cache |
| Have negotiation | Haves naming cached commits inside the authorized history, or an object advertised to the client, are used; the others are dropped from the request |
| want-ref, SHA-256, v0/v1, unknown extensions | Forward upstream |
| Push (receive-pack), Git LFS endpoints | Forward upstream, uncached |

Every fetch response carries `X-GitCDN-Cache-Status`: `HIT` (required
objects were already complete), `MISS` (hydrated this request, or — for a
repository's first full fetch — the origin's pack relayed while the cache
filled) or `BYPASS`
(an upstream response — HIT counts objects, not reused packs). Identical
clone-shaped requests additionally reuse the generated response verbatim
(`X-GitCDN-Pack-Cache`, [docs/configuration.md](docs/configuration.md#response-pack-cache)).
Object stores are shared per upstream URL, repository path and object
format; users and rotated tokens reuse the same objects. The design
record: [docs/design.md](docs/design.md).

## Quick start

Docker (multi-site default: github + gitlab, loopback-bound):

```sh
docker compose up -d --build --wait
git clone http://127.0.0.1:8080/github/git/git.git
```

From source — needs Go 1.26+ and Git 2.45+ (reftable, protocol v2, cruft
packs) on Linux or macOS:

```sh
mkdir -p ~/.git-cdn
cp config.example.yaml ~/.git-cdn/config.yaml
go build -o bin/git-cdn ./cmd/git-cdn
./bin/git-cdn serve            # listens on 127.0.0.1:8080
```

Point existing checkouts at the CDN — plain git, no plugins:

```sh
git config --global url."https://git-cdn.example/".insteadOf "https://gitlab.com/"
```

Operate the running node with the same binary ([docs/cli.md](docs/cli.md)).

Credentials are provided for the **CDN domain** and forwarded to the
origin on every fetch ([client credentials](docs/configuration.md#client-credentials)).
The rewrite also affects push, which the CDN forwards to the upstream.

## Modes

Single site maps repository paths directly to one host; multi-site selects
the host by the first path segment. Two upstreams need a `credential_host`
each, so that credentials for one are never sent to the other. Mode
inference, credential hosts and URL normalization:
[docs/configuration.md](docs/configuration.md#modes).

## Documentation

| Doc | Contents |
|---|---|
| [docs/design.md](docs/design.md) | Architecture, authorization boundary, cache consistency, performance tradeoffs |
| [docs/configuration.md](docs/configuration.md) | Every setting and default, request limits, transport and TLS, client credentials |
| [docs/cache-policy.md](docs/cache-policy.md) | Size admission, LRU, lease protection, repack, GC retention, ref storage and migration |
| [docs/ssh.md](docs/ssh.md) | SSH password proxy and Git LFS passthrough |
| [docs/http-security.md](docs/http-security.md) | Admission limits, response spools, multi-upstream credential binding |
| [docs/logging.md](docs/logging.md) | The structured log: events, fields and what is never logged |
| [docs/docker.md](docs/docker.md) | Compose quickstart, optional SSH, state management |
| [docs/cli.md](docs/cli.md) | The `git-cdn` subcommands: serve, status, scopes, drain, undrain, reload, version |
| [docs/protocol-probes.md](docs/protocol-probes.md) | Local Git checks behind the design |
| [docs/testing.md](docs/testing.md) | CI matrix, live validation, measurement rules |

Core logs are structured JSON and omit credentials, packet bodies and command arguments ([Core request logging](docs/logging.md)). A Grafana dashboard for `/metrics` is kept in [dashboards/git-cdn.json](dashboards/git-cdn.json); see [Health and metrics](docs/configuration.md#health-and-metrics) for importing it.

## Validation

```sh
go test ./...
go test -race ./...
go vet ./...
```

401 test functions across 73 files plus a fuzz target; CI runs
`go test -race` on Linux and macOS against an authenticated
`git http-backend` with standard Git clients ([docs/testing.md](docs/testing.md)).

## License

MIT. See [LICENSE](LICENSE). Third-party dependencies retain their own
licenses.
