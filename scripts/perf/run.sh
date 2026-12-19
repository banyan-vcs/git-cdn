#!/usr/bin/env bash
# Runs the performance scenarios in Docker and writes results.json,
# report.md, node.log, stats.csv and node-rss.csv into an output directory.
#
#   scripts/perf/run.sh [lan|wan] [flags of "git-cdn-perf run"]
#
# lan puts the origin on the Docker network. wan places a shim before it
# that holds every response back by PERF_WAN_DELAY (50ms) and limits it to
# PERF_WAN_MBIT (20) megabits per second, for the node as for direct
# clients. The node is built from the working tree, or taken from
# PERF_NODE_BIN — a git-cdn built for Linux — to measure a node before a
# change. GIT_CDN_NODE_CONFIG replaces the node's configuration; its
# upstream must then be the one the profile places before it. Output goes
# to bin/perf/<timestamp>-<profile> unless PERF_OUT is set.
# PERF_KEEP_REPOS=1 keeps the generated repositories for the next run,
# which then passes -reuse.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
profile=${1:-lan}
if [ $# -gt 0 ]; then shift; fi
case "$profile" in
  lan | wan) ;;
  *)
    echo "usage: $0 [lan|wan] [flags of git-cdn-perf run]" >&2
    exit 2
    ;;
esac

native() { if command -v cygpath >/dev/null 2>&1; then cygpath -m "$1"; else echo "$1"; fi; }
out=${PERF_OUT:-$root/bin/perf/$(date +%Y%m%d-%H%M%S)-$profile}
image=$root/bin/perf/image
mkdir -p "$out" "$image"
# From here the output directory is absolute: the driver reaches it through
# the compose file, where a relative path would count from scripts/perf and
# land the results somewhere else than the node's log.
out=$(cd "$out" && pwd)
rm -f "$image/git-cdn" "$image/git-cdn-perf"
cp "$here/Dockerfile" "$image/Dockerfile"
export CGO_ENABLED=0 GOOS=linux
if [ -n "${PERF_NODE_BIN:-}" ]; then
  cp "$PERF_NODE_BIN" "$image/git-cdn"
  node_build=${PERF_NODE_LABEL:-external binary}
else
  (cd "$root" && go build -trimpath -o "$(native "$image")/git-cdn" ./cmd/git-cdn)
  node_build=$(cd "$root" && git describe --always --dirty)
fi
(cd "$root" && go build -trimpath -o "$(native "$image")/git-cdn-perf" ./scripts/perf)

compose() {
  MSYS_NO_PATHCONV=1 docker compose --project-directory "$(native "$here")" -f "$(native "$here/compose.yaml")" "$@"
}
export PERF_IMAGE_DIR="$(native "$image")" PERF_OUT="$(native "$out")"
args=(--profile "$profile" --out /out --direct http://origin:80/git)
extra=()
services=(origin node)
config=$here/node.yaml
if [ "$profile" = wan ]; then
  config=$here/node.wan.yaml
  args=(--profile "$profile" --out /out --direct http://shim:8080/git)
  extra=(--profile wan)
  services=(origin shim node)
fi
# A preset node configuration is used as it is: the way to measure other
# settings than the defaults.
export GIT_CDN_NODE_CONFIG="$(native "${GIT_CDN_NODE_CONFIG:-$config}")"

[ "${PERF_KEEP_REPOS:-0}" = 1 ] || compose down -v --remove-orphans >/dev/null 2>&1 || true
compose build
compose "${extra[@]}" up -d --wait "${services[@]}"
args+=(
  -note "node=$(compose exec -T node git --version)"
  -note "build=$node_build"
  -note "origin=$(compose exec -T origin git --version)"
  -note "cpus=origin:${PERF_ORIGIN_CPUS:-1},node:${PERF_NODE_CPUS:-1.5},driver:${PERF_DRIVER_CPUS:-1.5}"
  "$@"
)
if [ "$profile" = wan ]; then
  args+=(-note "wan=${PERF_WAN_DELAY:-50ms}, ${PERF_WAN_MBIT:-20} Mbit/s")
fi

# The node's log and the containers' CPU and memory, for the whole run.
compose logs -f --no-color node >"$out/node.log" 2>&1 &
logs=$!
(
  echo "unix,name,cpu,mem"
  while true; do
    now=$(date +%s)
    ids=$(docker ps -q --filter label=com.docker.compose.project=git-cdn-perf)
    if [ -n "$ids" ]; then
      docker stats --no-stream --format '{{.Name}},{{.CPUPerc}},{{.MemUsage}}' $ids 2>/dev/null \
        | tr -d '\r' | awk -F, -v now="$now" '{gsub(/%/, "", $2); split($3, m, " "); printf "%s,%s,%s,%s\n", now, $1, $2, m[1]}'
    fi
    sleep 1
  done
) >"$out/stats.csv" &
sampler=$!
# The node process's own resident set: what docker stats reports also
# carries the page cache of the files the node writes.
(
  echo "unix,rss_kb"
  compose exec -T node sh -c 'while sleep 1; do echo "$(date +%s) $(awk "/^VmRSS/ {print \$2}" /proc/1/status)"; done'
) >"$out/node-rss.csv" 2>/dev/null &
rss=$!
trap 'kill "$logs" "$sampler" "$rss" 2>/dev/null || true' EXIT

rc=0
compose "${extra[@]}" run --rm -T driver git-cdn-perf run "${args[@]}" || rc=$?
kill "$logs" "$sampler" "$rss" 2>/dev/null || true
wait "$logs" "$sampler" "$rss" 2>/dev/null || true
trap - EXIT
compose "${extra[@]}" run --rm -T driver git-cdn-perf report -results /out/results.json -node-log /out/node.log -out /out/report.md
compose "${extra[@]}" down --remove-orphans
echo "results in $out"
exit "$rc"
