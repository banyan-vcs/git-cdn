#!/bin/sh
set -eu

# Started as root where the cgroup filesystem is writable — a privileged
# container — the entry point hands the cpu and memory controllers down
# from the container's root group, so the service can build the groups of
# its Git processes below its own. A group that hands the controllers down
# holds no process: the init process and this one leave the root group
# first, and the service's group is made its own. The service itself stays
# unprivileged: the entry point hands over to its user and runs again.
task_root=/sys/fs/cgroup
task_entrypoint=/usr/local/bin/docker-entrypoint.sh

# Root's own writability test passes on a read-only mount, so the options
# of the mount are read instead.
task_cgroup_writable() {
  awk -v root="$task_root" '$5 == root { options = $6; writable = options ~ /(^|,)rw(,|$)/ } END { exit !writable }' /proc/self/mountinfo 2>/dev/null
}

# Becoming another user needs CAP_SETGID and CAP_SETUID, bits 6 and 7 of
# the effective set.
task_may_switch_user() {
  task_caps=$(sed -n 's/^CapEff:[[:space:]]*//p' /proc/self/status)
  [ "$((0x$task_caps & 0xc0))" -eq 192 ]
}

task_hand_down() {
  mkdir -p "$task_root/init" "$task_root/service" || return 1
  for task_pid in $(cat "$task_root/cgroup.procs"); do
    if [ "$task_pid" != "$$" ]; then
      # A process that has exited since, the cat above included, is no
      # process to move.
      echo "$task_pid" > "$task_root/init/cgroup.procs" 2>/dev/null || true
    fi
  done
  echo "$$" > "$task_root/service/cgroup.procs" || return 1
  echo '+cpu +memory' > "$task_root/cgroup.subtree_control" || return 1
  chown -R gitcdn:gitcdn "$task_root/service"
}

if [ "${1:-}" = git-cdn ] && [ "${2:-}" = serve ] && [ "$(id -u)" = 0 ] \
   && task_cgroup_writable \
   && ! grep -qw cpu "$task_root/cgroup.subtree_control" 2>/dev/null; then
  # A container whose cgroup root lacks the controllers keeps none: the
  # service reports that when its configuration asks for them.
  if ! task_hand_down; then
    echo "git-cdn: the cpu and memory controllers could not be handed down from $task_root; Git control groups stay unavailable" >&2
  fi
  if task_may_switch_user; then
    exec su-exec gitcdn:gitcdn "$task_entrypoint" "$@"
  fi
fi

if [ "${1:-}" = git-cdn ] && [ "${2:-}" = serve ]; then
  umask 077
  task_key=/var/lib/git-cdn/ssh_host_ed25519_key
  mkdir -p /var/lib/git-cdn/caches
  if [ ! -s "$task_key" ]; then
    task_temp_key="${task_key}.tmp.$$"
    trap 'rm -f "$task_temp_key" "$task_temp_key.pub"' EXIT HUP INT TERM
    ssh-keygen -q -t ed25519 -N '' -f "$task_temp_key"
    mv "$task_temp_key" "$task_key"
    mv "$task_temp_key.pub" "$task_key.pub"
    trap - EXIT HUP INT TERM
  elif [ ! -s "$task_key.pub" ]; then
    ssh-keygen -y -f "$task_key" > "$task_key.pub"
  fi
fi

exec "$@"
