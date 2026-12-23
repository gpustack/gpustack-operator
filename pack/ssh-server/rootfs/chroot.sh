#!/bin/sh

set -e

###############################################################################
# Target process detection
###############################################################################

TARGET_PID=""
for pid in /proc/[0-9]*; do
  pid=${pid##*/}
  # Skip the init process and any process that doesn't have a stat file (e.g., kernel threads).
  [ "$pid" = "1" ] && continue
  [ -r "/proc/$pid/stat" ] || continue
  # Check if the process is a child of init (ppid=0) to avoid entering sshd or other user processes.
  ppid=$(awk '{print $4}' "/proc/$pid/stat")
  [ "$ppid" != "0" ] && continue
  # Check if the process is sshd to avoid entering it.
  comm=$(cat "/proc/$pid/comm" 2>/dev/null || echo "")
  [ "$comm" = "sshd" ] && continue
  # If we reach here, we have found a suitable target process.
  TARGET_PID=$pid
  break
done
# Fail closed: a workload that makes the scan find nothing (every process named
# sshd, or none running) must not be handed a shell in the sidecar, which still
# holds every capability at this point. The client sees the message and the
# session closes.
if [ -z "${TARGET_PID:-}" ]; then
  echo "gpustack: no workload process found to serve this session" >&2
  exit 1
fi

TARGET_ROOT="/proc/$TARGET_PID/root"
CGROUP_DIR="$TARGET_ROOT/sys/fs/cgroup"

###############################################################################
# Shell detection
###############################################################################

# Find a suitable shell in the target process's filesystem.
TARGET_SHELL=""
for shell in /bin/bash /usr/bin/bash /bin/zsh /usr/bin/zsh; do
  if [ -x "$TARGET_ROOT$shell" ]; then
    TARGET_SHELL="$shell"
    break
  fi
done
[ -z "$TARGET_SHELL" ] && TARGET_SHELL="/bin/sh"

###############################################################################
# System information
###############################################################################

get_uptime_info() {
  if [ -r /proc/1/stat ]; then
    bt="$(awk '/btime/ {print $2}' /proc/stat)"
    st="$(awk '{print $22}' /proc/1/stat 2>/dev/null || echo 0)"
    hz="$(getconf CLK_TCK 2>/dev/null || echo 100)"
    now="$(date +%s)"

    awk -v st="$st" -v hz="$hz" -v bt="$bt" -v now="$now" '
      BEGIN {
        start_epoch = bt + (st / hz)
        uptime = now - start_epoch
        if (uptime < 0) uptime = 0

        days = int(uptime / 86400)
        uptime %= 86400
        hours = int(uptime / 3600)
        uptime %= 3600
        minutes = int(uptime / 60)
        uptime %= 60
        seconds = int(uptime)

        if (days > 0)
          if (days == 1)
            print "1 Day"
          else
            printf "%d Days\n", days
        else
          if (hours > 0)
            if (hours == 1)
              print "1 Hour"
            else
              printf "%d Hours\n", hours
          else
            if (minutes > 0)
              if (minutes == 1)
                print "1 Minute"
              else
                printf "%d Minutes\n", minutes
            else
              printf "%d Seconds\n", seconds
      }
    '
    return
  fi

  uptime 2>/dev/null \
    | sed -E 's/.*up ([^,]+),.*/\1/' \
    || echo 'N/A'
}

get_cpu_load_info() {
  # cgroup v2
  if [ -f /sys/fs/cgroup/cgroup.controllers ]; then
    cpu_max="$CGROUP_DIR/cpu.max"

    if [ -r "$cpu_max" ]; then
      read -r quota period <"$cpu_max"

      if [ "$quota" = "max" ]; then
        limit="$(nproc 2>/dev/null || echo 1)"
      else
        limit="$(awk -v q="$quota" -v p="$period" \
          'BEGIN {
            if (p == 0) { print 0; exit }
            r = q / p
            if (r < 0) { print 0; exit }
            print int(r) == r ? int(r) : int(r) + 1
          }')"
      fi

      echo "${limit} Cores"
      return
    fi
  fi

  # cgroup v1
  if [ -r "$CGROUP_DIR/cpu.cfs_quota_us" ]; then
    quota="$(cat "$CGROUP_DIR/cpu.cfs_quota_us" 2>/dev/null || echo "-1")"
    period="$(cat "$CGROUP_DIR/cpu.cfs_period_us" 2>/dev/null || echo "100000")"

    if [ "$quota" -lt 0 ] 2>/dev/null; then
      limit="$(nproc 2>/dev/null || echo 1)"
    else
      limit="$(awk -v q="$quota" -v p="$period" \
        'BEGIN {
          if (p == 0) { print 0; exit }
          r = q / p
          if (r < 0) { print 0; exit }
          print int(r) == r ? int(r) : int(r) + 1
        }')"
    fi

    echo "${limit} Cores"
    return
  fi

  echo "N/A"
}

get_memory_info() {
  # cgroup v2
  if [ -r "$CGROUP_DIR/memory.current" ]; then
    current="$(cat "$CGROUP_DIR/memory.current" 2>/dev/null || echo "0")"
    max="$(cat "$CGROUP_DIR/memory.max" 2>/dev/null || echo "max")"

    if [ "$max" = "max" ]; then
      max="$(awk '/MemTotal/ {print $2 * 1024}' /proc/meminfo)"
    fi

    awk -v cur="$current" -v max="$max" '
      BEGIN {
        pct = (max > 0) ? (cur / max * 100) : 0
        printf "%.0f / %.0f MB (%.1f%%)",
          cur / 1024 / 1024,
          max / 1024 / 1024,
          pct
      }
    '
    return
  fi

  # cgroup v1
  if [ -r "$CGROUP_DIR/memory.usage_in_bytes" ]; then
    current="$(cat "$CGROUP_DIR/memory.usage_in_bytes" 2>/dev/null || echo "0")"
    max="$(cat "$CGROUP_DIR/memory.limit_in_bytes" 2>/dev/null || echo "0")"

    if [ "$max" -ge 9223372036850000000 ] 2>/dev/null; then
      max="$(awk '/MemTotal/ {print $2 * 1024}' /proc/meminfo)"
    fi

    awk -v cur="$current" -v max="$max" '
      BEGIN {
        pct = (max > 0) ? (cur / max * 100) : 0
        printf "%.0f / %.0f MB (%.1f%%)",
          cur / 1024 / 1024,
          max / 1024 / 1024,
          pct
      }
    '
    return
  fi

  echo "N/A"
}

get_process_info() {
  if [ -r "$CGROUP_DIR/cgroup.procs" ]; then
    wc -l <"$CGROUP_DIR/cgroup.procs" 2>/dev/null | tr -d ' '
    return
  fi

  # The pod shares one PID namespace, so the sidecar's own /proc shows the same
  # processes the workload sees; count them here instead of joining the namespace
  # just to run a shell there.
  ret="$(find /proc -maxdepth 1 -type d -name "[0-9]*" 2>/dev/null | wc -l | tr -d ' ')"

  [ -n "$ret" ] && echo "$ret" || echo "N/A"
}

get_user_info() {
  ret="$(ps -eo args 2>/dev/null \
    | awk '
        /sshd-session:/ && /@pts\// {
          count++
        }
        END {
          print count + 0
        }
      '
  )"

  [ -n "$ret" ] && echo "$ret" || echo "N/A"
}

get_disk_info() {
  VOLUME_MOUNT_PATH="${VOLUME_MOUNT_PATH:-/workspace}"
  if [ -e "$TARGET_ROOT/$VOLUME_MOUNT_PATH" ]; then
    # df through the /proc/<pid>/root path measures the workload's filesystem
    # without joining its namespaces, so no workload binary is executed here.
    ret="$(df -P "$TARGET_ROOT/$VOLUME_MOUNT_PATH" 2>/dev/null \
      | awk 'NR==2 && NF>=6 {print $3, $2, $5}'
    )"
    if [ -n "$ret" ]; then
      current="$(echo "$ret" | awk '{print $1}')"
      max="$(echo "$ret" | awk '{print $2}')"
      pct="$(echo "$ret" | awk '{print $3}' | tr -d '%')"
      ret="$(awk -v cur="$current" -v max="$max" -v pct="$pct" '
          BEGIN {
            printf "%.0f / %.0f GB (%.1f%%)",
              cur / 1024 / 1024,
              max / 1024 / 1024,
              pct
          }
        '
      )"
      echo "$ret [$VOLUME_MOUNT_PATH]"
      return
    fi
    echo "N/A [$VOLUME_MOUNT_PATH]"
    return
  fi

  echo "N/A"
}

get_ip_info() {
  # The pod shares one network namespace, so the sidecar's own interfaces are the
  # workload's interfaces.
  ip -o -4 addr show scope global 2>/dev/null \
    | awk '{print $4}' \
    | cut -d/ -f1
}

###############################################################################
# Banner
###############################################################################

print_banner() {
  [ -f /banner.txt ] && cat /banner.txt >&2

  uptime_info="$(get_uptime_info)"
  cpu_info="$(get_cpu_load_info)"
  memory_info="$(get_memory_info)"
  process_info="$(get_process_info)"
  user_info="$(get_user_info)"
  disk_info="$(get_disk_info)"
  ip_info="$(get_ip_info)"

  if [ -r "$TARGET_ROOT/etc/os-release" ]; then
    # Parse PRETTY_NAME as data — never `.`/source it: os-release lives in the target
    # (user-controlled) image, and sourcing would execute arbitrary shell here in the
    # sidecar while it still holds SYS_ADMIN/SYS_PTRACE, before the shell's caps are
    # dropped below. awk reads the value only; echo prints it without re-evaluation.
    pretty_name="$(awk -F= '$1=="PRETTY_NAME"{sub(/^"/,"",$2);sub(/"$/,"",$2);print $2;exit}' \
      "$TARGET_ROOT/etc/os-release" 2>/dev/null)"
    if [ -n "$pretty_name" ]; then
      echo "Welcome to ${pretty_name}" >&2
    fi
    echo >&2
  fi

  echo "System information as of $(date)" >&2
  echo >&2

  echo "  * Uptime:          $uptime_info" >&2
  echo "  * CPU:             $cpu_info" >&2
  echo "  * Memory:          $memory_info" >&2
  echo "  * Processes:       $process_info" >&2
  echo "  * Users Online:    $user_info" >&2
  echo "  * Workspace:       $disk_info" >&2
  if [ -n "$ip_info" ]; then
    echo "  * IP:              $(echo "$ip_info" | head -n1)" >&2
    ip_count="$(echo "$ip_info" | wc -l | tr -d ' ')"
    if [ "$ip_count" -gt 1 ]; then
      echo "$ip_info" | tail -n +2 | while read -r ip; do
        echo "                     ${ip}" >&2
      done
    fi
    echo >&2
  fi
}

###############################################################################
# Environment preparation
###############################################################################

# The workload program must see its own environment: the session runs with main's
# environ, so GPU limits, visible devices and the rest of the workload's variables
# still reach every process the SSH session launches. None of that environ may enter
# THIS shell on the way: with the workload's PATH or LD_PRELOAD imported, every
# command this script runs before the drop would resolve through the workload's
# filesystem — a PATH entry can name /proc/<pid>/root paths, which reach into the
# workload image from here — and would run workload code with the sidecar's caps. So
# the environ is filtered onto a descriptor that the drop helper reads only at the
# final exec, and the workload's variables reach its program without ever reaching
# this script. The filter keeps the historical import exclusions, the historical
# unset list (which never took effect: its pipeline ran the unsets in a subshell)
# and IFS, a live variable of this shell.
prepare_environment() {
  if [ -r "/proc/$TARGET_PID/environ" ]; then
    tmpfile="$(mktemp)"

    tr '\0' '\n' <"/proc/$TARGET_PID/environ" \
      | grep -Ev '^(KUBE|IFS=|SSH_|SHELL=|.*_POD_|.*_PORT|.*_ADDR=|.*_PROTO=|.*_HOST=)' \
      >"$tmpfile" || true
    printf 'TERM=xterm-256color\n' >>"$tmpfile"

    exec 6<"$tmpfile"
    rm -f "$tmpfile"
    GPUSTACK_ENVIRON_FD=6
    export GPUSTACK_ENVIRON_FD
  fi

  export TERM=xterm-256color
}

###############################################################################
# Main
###############################################################################

# Capture the client's request before prepare_environment touches the environment.
# Under ForceCommand $SSH_ORIGINAL_COMMAND is empty for an interactive/PTY session
# and the client's command string for a non-interactive exec (ssh host <cmd>, rsync,
# scp -O, the VS Code Remote-SSH server bootstrap).
REQUEST="${SSH_ORIGINAL_COMMAND:-}"

prepare_environment

# enter runs its arguments inside the target's namespaces/rootfs, confined. The
# sidecar's own BusyBox nsenter joins the target's namespaces and sets the root
# directory; joining the mount namespace alone already leaves the process rooted in
# the target's filesystem, so every path after it is looked up there. gpustack-capdrop
# then performs the drop: it clears the supplementary groups, empties the bounding set
# and clears the inheritable set, and the exec of the plain target shell that follows
# is left with an empty effective set — no capability survives that exec, so a setuid
# or file-capability binary in the target image cannot regain what was dropped. The
# drop must be the last privileged step, and nothing before it may come from the
# target image: a workload may ship only BusyBox applets, whose setpriv rejects these
# operations, or no setpriv or chroot at all, and any target file would run here
# holding the sidecar's caps. So both privileged binaries are the sidecar's own:
# nsenter by absolute path, running before the join under the sidecar's own loader
# and PATH, and the drop helper through the descriptor /proc/self/fd/4, opened before
# the join — the kernel follows the descriptor to the sidecar's file, and no path is
# looked up in the target's filesystem before the drop. Every container runtime
# mounts /proc, so the descriptor is always reachable. The workload's environment
# reaches its program the same way, on GPUSTACK_ENVIRON_FD, and never this shell.
# Device access and GPU slicing still work (they come from the device-cgroup grant,
# not a capability), while host escapes such as mknod are denied. Every path below
# hands control off through this same chain.
enter() {
  exec 4</usr/local/bin/gpustack-capdrop
  exec /bin/busybox nsenter -F -t "$TARGET_PID" -m -u -i -n -p -r -- \
    /proc/self/fd/4 \
    "$@"
}

case "$REQUEST" in
  "")
    # Interactive login: clear the terminal, print the banner, then a login shell.
    if [ -t 1 ]; then
      clear || true
    fi
    print_banner
    enter "$TARGET_SHELL" -l
    ;;
  "/usr/lib/ssh/sftp-server"|internal-sftp)
    # SFTP subsystem (sftp, sshfs, default scp): serve the target's files, not the
    # sidecar's. OpenSSH's internal-sftp would operate on the sidecar's Alpine
    # filesystem, so instead run the bundled static server inside the target's rootfs,
    # under the same confinement. Match the exact path pinned by the sidecar's sftp
    # Subsystem directive — a glob would also swallow a user exec command that merely
    # ends in /sftp-server and silently discard it. The server is reached the way the
    # drop helper is: opened before the join and executed through the descriptor, so
    # no path is looked up in the target's filesystem and nothing is written into it.
    exec 5</usr/local/bin/gpustack-sftp-server
    enter /proc/self/fd/5
    ;;
  *)
    # Non-interactive command exec: run the request inside the target and return only
    # its output. No banner or terminal clear — either would corrupt the client stream
    # (VS Code, scp, and rsync abort on unexpected bytes).
    enter "$TARGET_SHELL" -c "$REQUEST"
    ;;
esac
