# Command line

The `git-cdn` binary is one command with subcommands: `serve` runs the
daemon, and the operation subcommands drive a running node through its
loopback admin endpoint.

| Command | Purpose |
| --- | --- |
| `git-cdn serve` | Run the CDN daemon (`--config`, `--log-level`) |
| `git-cdn status` | Health, cache and traffic summary |
| `git-cdn scopes` | Cached repository scopes (hash keys, not names) |
| `git-cdn drain` / `git-cdn undrain` | Stop / resume admitting requests |
| `git-cdn reload` | Re-read the configuration file |
| `git-cdn version` | Print the build version |

## Operating a node

The operation subcommands talk to the admin endpoint configured by
`admin_listen` (default `127.0.0.1:8081`, see
[configuration.md](configuration.md#operations-endpoint)). The endpoint is
loopback-only and carries no authentication: it is for an operator on the
node itself, or behind an SSH tunnel to it. Every command takes
`--addr` to point at the endpoint, `--timeout` for the request, and
`--json` for the raw document.

```sh
git-cdn status
git-cdn scopes --sort access --limit 10
```

The `git` line of `status` says whether Git processes run in control
groups, and with [them configured](configuration.md#git-resource-isolation)
the parent group, how processes reach theirs, the limits and the memory
kills so far.

In Docker the endpoint is inside the container, on the container's own
loopback:

```sh
docker compose exec -T git-cdn git-cdn status
```

### Calling the endpoint directly

The endpoint is JSON over HTTP, so a script does not need the binary:

| Method and path | Purpose |
| --- | --- |
| `GET /status` | Health, cache and traffic summary |
| `GET /scopes` | Cached repository scopes, keyed by hash |
| `POST /drain`, `POST /undrain` | Stop / resume admitting requests |
| `POST /reload` | Re-read the configuration file; reports `applied` and `restart_required` |

A request has to satisfy three rules, or it gets 403 with the reason in a
JSON `error` field:

- `Host` is loopback: `127.0.0.1:8081`, `[::1]:8081` or `localhost:8081`.
- There is no `Origin` header.
- Every method other than GET and HEAD carries `X-GitCDN-Admin`, with
  any value.

The rules keep a web page open in the operator's browser from reaching
the endpoint, by DNS rebinding or a cross-site form post. They do not
make the endpoint private: without authentication, every local process
on the node can drain or reload it, and a multi-user host is the wrong
place for one. The subcommands send the header themselves.

```sh
curl -s http://127.0.0.1:8081/status
curl -s -X POST -H 'X-GitCDN-Admin: 1' http://127.0.0.1:8081/drain
```

## Draining

`drain` marks the node draining: new git requests are refused on both
frontends with a 503 (SSH sessions see the reason on stderr), and
`/healthz` reports the drain so load balancers that probe health stop
routing to the node. A balancer notices on its own probe schedule — with
the default Traefik health-check interval that is tens of seconds, not
instant — so keep draining for at least one probe interval before
relying on the reroute. In-flight transfers keep running. `--wait` polls
until requests and SSH sessions reach zero — a long clone may outlive
`--wait-timeout`; check `status` afterwards. It holds with `--json` too:
the command prints the drain acknowledgement and then waits, so a script
can go by its exit code.

```sh
git-cdn drain --wait --wait-timeout 5m
systemctl restart git-cdn   # or whatever the deployment uses
```

`undrain` reverses the mark for a node that stays up.

A stop signal — `SIGTERM`, what `systemctl stop` and `docker stop` send —
gives what is still running 15 seconds to finish, on both frontends, then
closes what is left and logs a WARN with the number it cut. On Linux the
HTTP window reaches further than the handler: a response that is written
but not yet received by a slow client is waited for as well, since in a
container the network leaves with the process. On other systems the kernel
goes on sending in the background once the process is gone. Draining first
is still the cleaner path — nothing has to be cut when the signal arrives.

## Reload

`reload` re-reads the YAML the node started from and applies the
reloadable subset live:

- `max_cache_bytes`, `max_pack_cache_bytes`, `max_temp_response_bytes`,
  `min_free_disk_bytes`
- `max_concurrent_requests`, `max_requests_per_second` (the token bucket
  restarts full; requests already running finish on the limits they
  started with, and stay counted until they do)
- `max_request_bytes`, `max_refs_bytes`
- `git_timeout`, `fetch_timeout`, `upstream_timeout`,
  `write_idle_timeout`, `request_timeout`
- `auth_probe_cache_ttl` (applies to probes stored after the reload;
  turning it off drops the stored probes)

Everything else — listeners, upstreams, the SSH frontend, transport and
TLS settings, the Git control groups, maintenance tuning — is fixed at
construction. When the
file differs from the running node on one of those, the response reports
it by name as restart-required, and keeps reporting it on every reload
until the node restarts into the new file. A file that fails validation
is refused whole: nothing is applied.

One setting is live in part. After `max_concurrent_requests` changes,
admission and the origin connection pool follow at once; the block pool
that fans a stored response out to identical requests keeps the size it
was given at startup. The field appears in both lists, and its
`restart_required` entry carries a `note` saying what the restart
completes.

```sh
git-cdn reload
applied   max_cache_bytes: 10737418240 -> 5368709120
restart   listen: 127.0.0.1:8080 -> 127.0.0.1:9090
```
