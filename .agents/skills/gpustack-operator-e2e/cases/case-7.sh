#!/usr/bin/env bash
#
# CASE 7 — Unified single-container SSH Instance suite: CPU (PTY & non-PTY shell, zero-banner
#          exec, SFTP, TCP + streamlocal forward, empty spec.command), exclusive, sliced,
#          partition-backed, and External GPU SSH
#          (MUTATING, self-recovering; AUTO-SKIPS without ssh client tools; accelerated & External
#          legs auto-skip individually when matching Mock or Real pools are absent)
#
#   case-7.sh <NS>
#
# Prerequisites: nodes=1; gpu=none; cluster=any; inputs=E2E_SSH_IMAGE,E2E_SSH_ENTRYPOINT_IMAGE,F11_EXPECT,F11_IMAGE
# Goal:        Verify the unified single-container static gpustack-sshd Instance architecture
#              (main workload container + stage-ssh-server initContainer + postStart + TCP :22
#              probes; zero sshd sidecar, zero ShareProcessNamespace, zero .visibility) across all
#              workload modes in one self-recovering suite:
#                Leg 1 (CPU-only SSH Instance — runs on every cluster):
#                  1/1 Running with stage-ssh-server initContainer and zero sshd/.visibility;
#                  non-interactive `ssh host '<cmd>'` runs in main with zero banner, stdin EOF
#                  propagation, CapEff/CapBnd stripped to all-zero, and host `mknod` denied (EPERM);
#                  PTY `ssh -tt` prints ANSI clear + banner + runs shell; non-PTY heredoc `ssh -T`
#                  prints banner without ANSI clear + runs shell; `sftp` put/get round-trips into
#                  main's /workspace; `-L` loopback TCP and Unix-socket streamlocal forwards both
#                  round-trip; and an Instance with omitted spec.command on a default-entrypoint
#                  image reaches 1/1 Running and serves SFTP;
#                Leg 2 (Exclusive whole-card SSH Instance — Mock or Real DM):
#                  1/1 Running with stage-ssh-server and zero sshd/.visibility, main holds
#                  whole-card resource, SSH session is capability-stripped with mknod denied and
#                  sees the whole-card grant (via Mock env or nvidia-smi >= 90%);
#                Leg 3 (Logically sliced 60% SSH Instance — Mock or Real DM):
#                  1/1 Running (no >50% AdmissionCheck self-eviction) with stage-ssh-server and zero
#                  sshd/.visibility, main holds .sliced, SSH session is capability-stripped with
#                  mknod denied and sees the sliced grant (via Mock env or nvidia-smi < VRAM);
#                Leg 4 (Partition-backed SSH Instance confinement — Mock or Real MIG):
#                  1/1 Running on a 4-memory-slice hardware/virtual partition (hot-reloading Mock
#                  DM to nvidia-h100-mig when Mock DM is active and no partitioned pool is live),
#                  and the SSH session's visible-devices environment names EXACTLY main's partition
#                  ((MOCK-)?MIG-...) with zero parent whole-card UUID leak;
#                Leg 5 (External GPU SSH Instance — External or Mixed pool):
#                  1/1 Running with stage-ssh-server and zero sshd/.visibility on an External or
#                  Mixed accelerated pool, capability-stripped with mknod denied, and SSH session
#                  sees main's allocated external accelerator grant.
# Environment: Any cluster with a materialized general pool and `ssh`, `ssh-keygen`, `sftp` on the
#              runner. Leg 1 runs everywhere; Legs 2, 3, 4, and 5 run automatically against matching
#              CPU Mock Device Manager, Real GPU, or External pools, recording explicit SKIP rows
#              when matching pools are absent.
# Inputs:      Temporary ed25519 SSH keypair + Secret, plus SSH-enabled Instances in namespace
#              default (override images via E2E_SSH_IMAGE / E2E_SSH_ENTRYPOINT_IMAGE / F11_IMAGE).
# Expected:    Leg 1 and every available accelerated/External leg record PASS; absent legs record
#              SKIP.
# Cleanup:     EXIT trap closes all SSH port-forwards, deletes all test Instances and Secrets,
#              restores the original mock ConfigMap if Leg 4 hot-reloaded Mock DM, and removes the
#              temporary key directory.
set -uo pipefail

# shellcheck disable=SC2034 # Read by _rows-lib.sh.
CASE_ID=7
CASE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# shellcheck source=/dev/null
. "${CASE_DIR}/_rows-lib.sh"
# shellcheck source=/dev/null
. "${CASE_DIR}/_pool-lib.sh"
# shellcheck source=/dev/null
. "${CASE_DIR}/_ssh-lib.sh"
# shellcheck source=/dev/null
. "${CASE_DIR}/_mock-dm-lib.sh"

NS="${1:?usage: case-7.sh <NS>}"
SSH_IMAGE="${E2E_SSH_IMAGE:-ubuntu:24.04}"
SSH_ENTRYPOINT_IMAGE="${E2E_SSH_ENTRYPOINT_IMAGE:-registry.k8s.io/pause:3.10}"
F11_IMAGE="${F11_IMAGE:-$SSH_IMAGE}"
F11_EXPECT="${F11_EXPECT:-own}"

for _tool in ssh ssh-keygen sftp; do
  if ! command -v "$_tool" >/dev/null 2>&1; then
    echo "== CASE 7 — SKIPPED =="
    echo "missing ssh client tool on runner: ${_tool}"
    exit 0
  fi
done

SECRET_SSH=e2e-c7-ssh-key
INST_CPU=e2e-c7-ssh-cpu
INST_EMPTY=e2e-c7-ssh-empty-cmd
INST_EXCL=e2e-c7-ssh-excl
INST_SLICE=e2e-c7-ssh-slice
INST_PART=e2e-c7-ssh-part
INST_EXT=e2e-c7-ssh-ext
INST_RDMA=e2e-c7-ssh-rdma

PORT_CPU=22071
FWD_PORT_CPU=22171
STREAM_PORT_CPU=22271
PORT_EMPTY=22075
PORT_EXCL=22072
PORT_SLICE=22073
PORT_PART=22074
PORT_EXT=22076
PORT_RDMA=22077

STREAM_FWD_PID=""
KEYDIR="$(mktemp -d)"
ORIG_CM_FILE="$(mktemp)"
CM_MUTATED=0

IT_GEN="$(kubectl get instancetypes.worker.gpustack.ai \
  -o jsonpath='{.items[?(@.spec.acceleratable==false)].metadata.name}' 2>/dev/null \
  | tr ' ' '\n' | grep -m1 'gpustack-' || true)"
[ -n "$IT_GEN" ] || { echo "no general InstanceType found — run case-1 first to materialize the chain"; exit 1; }

# shellcheck disable=SC2317 # Invoked via EXIT trap.
cleanup() {
  echo
  echo "[case-7] cleanup: closing forwards, deleting test Instances/Secret, restoring mock ConfigMap if mutated"
  if [ -n "$STREAM_FWD_PID" ]; then
    kill "$STREAM_FWD_PID" 2>/dev/null || true
  fi
  STREAM_FWD_PID=""
  ssh_cleanup
  kubectl -n default delete instance "$INST_CPU" "$INST_EMPTY" "$INST_EXCL" "$INST_SLICE" "$INST_PART" "$INST_EXT" "$INST_RDMA" \
    --ignore-not-found --wait=false >/dev/null 2>&1 || true
  kubectl -n default delete secret "$SECRET_SSH" --ignore-not-found >/dev/null 2>&1 || true
  if [ "$CM_MUTATED" -eq 1 ]; then
    mock_dm_restore_cm "$NS" "$MOCK_DM_CM" "$ORIG_CM_FILE" || true
  fi
  rm -rf "$KEYDIR" "$ORIG_CM_FILE"
}
trap cleanup EXIT

wait_1of1_running() {
  local pod="$1" tries="${2:-45}" ph rd cnt
  for _ in $(seq 1 "$tries"); do
    ph="$(kubectl -n default get pod "$pod" -o jsonpath='{.status.phase}' 2>/dev/null)"
    rd="$(kubectl -n default get pod "$pod" -o jsonpath='{range .status.containerStatuses[*]}{.ready} {end}' 2>/dev/null)"
    cnt="$(kubectl -n default get pod "$pod" -o jsonpath='{range .spec.containers[*]}{.name}{" "}{end}' 2>/dev/null)"
    [ "$ph" = "Running" ] && [ "$rd" = "true " ] && [ "$cnt" = "main " ] && return 0
    sleep 4
  done
  return 1
}

check_single_container_ssh_pod() {
  local pod="$1"
  kubectl -n default get pod "$pod" -o json 2>/dev/null | python3 -c "
import json, sys
p = json.load(sys.stdin)
sp = p.get('spec', {})
ctrs = [c.get('name') for c in sp.get('containers', [])]
inits = [c.get('name') for c in sp.get('initContainers', [])]
spns = sp.get('shareProcessNamespace')
vis = []
for c in sp.get('containers', []) + sp.get('initContainers', []):
    res = c.get('resources') or {}
    for sec in ('limits', 'requests'):
        for k in (res.get(sec) or {}):
            if k.startswith('device.gpustack.ai/') and k.endswith('.visibility'):
                vis.append(f'{c.get(\"name\")}.{sec}:{k}')
ok = (ctrs == ['main']) and ('stage-ssh-server' in inits) and (not spns) and (not vis)
print('OK' if ok else 'BAD', f'ctrs={ctrs} inits={inits} shareProcessNamespace={spns} vis={vis}')
" 2>/dev/null
}

node_is_mock() {
  local node="$1"
  [ "$(kubectl get devices.worker.gpustack.ai "$node" \
    -o jsonpath='{.metadata.annotations.device\.gpustack\.ai/mock}' 2>/dev/null)" = "true" ]
}

ctr_env() {
  local pod="$1" ctr="$2" var="$3"
  kubectl -n default exec "$pod" -c "$ctr" -- sh -c "printf '%s' \"\${${var}:-}\"" 2>/dev/null || true
}

ssh_setup_key_secret default "$SECRET_SSH" "${KEYDIR}/id"

# ===================================================================================================
# Leg 1 — CPU-only SSH Instance: 1/1 Running, exec, PTY/non-PTY shell, SFTP, TCP + streamlocal, empty cmd
# ===================================================================================================
echo
echo "[case-7] === Leg 1: CPU-only unified SSH Instance (exec, PTY/heredoc shell, caps, SFTP, TCP + streamlocal) ==="
cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: worker.gpustack.ai/v1alpha1
kind: Instance
metadata: { name: ${INST_CPU}, namespace: default }
spec:
  type: ${IT_GEN}
  image: ${SSH_IMAGE}
  command: ["sleep", "infinity"]
  resources:
    cpu: "1"
    ram: "2Gi"
    localStorage: "10Gi"
  sshPublicKey: { name: ${SECRET_SSH} }
  volume: { ephemeral: { capacity: 10Gi } }
  volumeMount: /workspace
EOF

if ! wait_1of1_running "$INST_CPU" 45; then
  record FAIL "Leg 1: CPU SSH Instance reaches 1/1 Running" "${INST_CPU} did not reach 1/1 Running"
else
  cpu_shape="$(check_single_container_ssh_pod "$INST_CPU")"
  case "$cpu_shape" in
    OK*) record PASS "Leg 1: CPU SSH Instance reaches 1/1 Running (stage-ssh-server, zero sshd/.visibility)" "${cpu_shape#OK }" ;;
    *)   record FAIL "Leg 1: CPU SSH Instance reaches 1/1 Running (stage-ssh-server, zero sshd/.visibility)" "${cpu_shape#BAD }" ;;
  esac

  ssh_open_port_forward default "pod/${INST_CPU}" 22 "$PORT_CPU"

  MARK="__case7_exec__"
  EXEC_CMD="echo MARK=${MARK}; grep -E '^Cap(Eff|Bnd):' /proc/self/status; mknod /tmp/c7blk b 8 0 2>/dev/null; echo MKNOD_RC=\$?"
  exec_stdout="$(ssh_exec "${KEYDIR}/id" "$PORT_CPU" "$EXEC_CMD" 2>"${KEYDIR}/exec.err" || true)"
  exec_stderr="$(cat "${KEYDIR}/exec.err" 2>/dev/null || true)"
  exec_capeff="$(printf '%s\n' "$exec_stdout" | awk '/^CapEff:/{print $2}')"
  exec_capbnd="$(printf '%s\n' "$exec_stdout" | awk '/^CapBnd:/{print $2}')"
  exec_mknod="$(printf '%s\n' "$exec_stdout" | sed -n 's/^MKNOD_RC=//p')"

  if printf '%s\n' "$exec_stdout" | grep -q "MARK=${MARK}"; then
    record PASS "Leg 1: non-interactive command runs in main" "MARK=${MARK} returned"
  else
    record FAIL "Leg 1: non-interactive command runs in main" "marker missing from stdout"
  fi

  if printf '%s\n' "$exec_stdout" "$exec_stderr" | grep -q 'System information as of'; then
    record FAIL "Leg 1: no banner on exec channel" "login banner leaked into exec output"
  else
    record PASS "Leg 1: no banner on exec channel" "clean stdout+stderr"
  fi

  eof_out="$(printf 'stdin-eof-payload\n' | ssh_exec "${KEYDIR}/id" "$PORT_CPU" 'cat' 2>/dev/null || true)"
  if [ "$eof_out" = "stdin-eof-payload" ]; then
    record PASS "Leg 1: exec propagates stdin EOF to child" "cat returned stdin payload cleanly"
  else
    record FAIL "Leg 1: exec propagates stdin EOF to child" "got '${eof_out:-<empty>}'"
  fi

  if [ "$exec_capeff" = "0000000000000000" ] && [ "$exec_capbnd" = "0000000000000000" ]; then
    record PASS "Leg 1: exec path is capability-stripped" "CapEff=${exec_capeff} CapBnd=${exec_capbnd}"
  else
    record FAIL "Leg 1: exec path is capability-stripped" "CapEff='${exec_capeff:-?}' CapBnd='${exec_capbnd:-?}'"
  fi

  if [ "$exec_mknod" = "1" ]; then
    record PASS "Leg 1: exec path cannot mknod host device" "mknod rc=1 (EPERM)"
  else
    record FAIL "Leg 1: exec path cannot mknod host device" "mknod rc='${exec_mknod:-?}', want 1"
  fi

  int_out="$(ssh_exec "${KEYDIR}/id" "$PORT_CPU" 2>&1 <<'CMDS' || true
echo INT_MARK=__case7_int__
exit
CMDS
)"
  if printf '%s\n' "$int_out" | grep -q 'System information as of' \
    && printf '%s\n' "$int_out" | grep -q 'INT_MARK=__case7_int__' \
    && ! printf '%s' "$int_out" | grep -q $'\033\[2J'; then
    record PASS "Leg 1: non-PTY heredoc shell prints banner (no ANSI clear) + runs shell" "banner + shell output verified"
  else
    record FAIL "Leg 1: non-PTY heredoc shell prints banner (no ANSI clear) + runs shell" "banner, clear-absence, or shell output check failed"
  fi

  _ssh_opts "${KEYDIR}/id" "$PORT_CPU"
  pty_out="$(printf 'echo PTY_MARK=%s%s\nexit 0\n' '__case7_' 'pty__' | ssh -tt "${SSH_OPTS[@]}" root@127.0.0.1 2>&1 || true)"
  if printf '%s' "$pty_out" | grep -q $'\033\[2J' \
    && printf '%s\n' "$pty_out" | grep -q 'System information as of' \
    && printf '%s\n' "$pty_out" | grep -q 'PTY_MARK=__case7_pty__'; then
    record PASS "Leg 1: PTY shell emits ANSI clear + banner + runs shell" "PTY clear + banner + shell output verified"
  else
    record FAIL "Leg 1: PTY shell emits ANSI clear + banner + runs shell" "PTY clear, banner, or shell output missing"
  fi

  SFTP_MARK="__case7_sftp__"
  printf '%s\n' "$SFTP_MARK" >"${KEYDIR}/up.txt"
  ssh_sftp "${KEYDIR}/id" "$PORT_CPU" >/dev/null 2>&1 <<SFTP || true
put ${KEYDIR}/up.txt /workspace/case7-sftp.txt
get /workspace/case7-sftp.txt ${KEYDIR}/down.txt
SFTP
  sftp_seen="$(ssh_exec "${KEYDIR}/id" "$PORT_CPU" 'cat /workspace/case7-sftp.txt' 2>/dev/null || true)"
  if [ -f "${KEYDIR}/down.txt" ] && diff -q "${KEYDIR}/up.txt" "${KEYDIR}/down.txt" >/dev/null 2>&1 \
    && printf '%s\n' "$sftp_seen" | grep -qF "$SFTP_MARK"; then
    record PASS "Leg 1: sftp round-trips file into main's /workspace" "put/get byte-identical in main"
  else
    record FAIL "Leg 1: sftp round-trips file into main's /workspace" "sftp round-trip or /workspace visibility failed"
  fi

  ssh_open_loopback_forward "${KEYDIR}/id" "$PORT_CPU" "$FWD_PORT_CPU" 127.0.0.1 22
  fwd_greeting=""
  for _ in $(seq 1 15); do
    g="$( (exec 3<>"/dev/tcp/127.0.0.1/${FWD_PORT_CPU}" && head -c 8 <&3) 2>/dev/null || true )"
    if printf '%s' "$g" | grep -q '^SSH-2.0'; then
      fwd_greeting="$g"
      break
    fi
    sleep 1
  done
  if [ -n "$fwd_greeting" ]; then
    record PASS "Leg 1: loopback TCP port-forward round-trips" "greeting=${fwd_greeting}"
  else
    record FAIL "Leg 1: loopback TCP port-forward round-trips" "no SSH greeting over forwarded port"
  fi

  has_sock_tool="$(kubectl -n default exec "$INST_CPU" -c main -- sh -c 'command -v python3 >/dev/null 2>&1 || command -v perl >/dev/null 2>&1 && echo YES || true' 2>/dev/null || true)"
  if [ "$has_sock_tool" = "YES" ]; then
    # shellcheck disable=SC2016 # Variables expand inside the container's shell.
    kubectl -n default exec "$INST_CPU" -c main -- sh -c '
if command -v python3 >/dev/null 2>&1; then
  nohup python3 -c "
import os, socket
p = \"/tmp/c7-stream.sock\"
if os.path.exists(p): os.unlink(p)
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.bind(p); s.listen(5)
while True:
    c, _ = s.accept()
    c.recv(64)
    c.sendall(b\"UNIX_OK!\\n\")
    c.close()
" </dev/null >/dev/null 2>&1 &
else
  nohup perl -MIO::Socket::UNIX -e "
my \$p = \"/tmp/c7-stream.sock\"; unlink \$p;
my \$s = IO::Socket::UNIX->new(Local=>\$p, Type=>SOCK_STREAM, Listen=>5) or die \$!;
while (my \$c = \$s->accept) { sysread(\$c, my \$b, 64); print \$c \"UNIX_OK!\n\"; close \$c; }
" </dev/null >/dev/null 2>&1 &
fi
' >/dev/null 2>&1 || true

    _ssh_opts "${KEYDIR}/id" "$PORT_CPU"
    ssh -N -T "${SSH_OPTS[@]}" -o ExitOnForwardFailure=yes \
      -L "127.0.0.1:${STREAM_PORT_CPU}:/tmp/c7-stream.sock" root@127.0.0.1 >/dev/null 2>&1 &
    STREAM_FWD_PID=$!

    stream_reply=""
    for _ in $(seq 1 15); do
      r="$( (exec 3<>"/dev/tcp/127.0.0.1/${STREAM_PORT_CPU}" && printf 'PING\n' >&3 && head -c 8 <&3) 2>/dev/null || true )"
      if printf '%s' "$r" | grep -q 'UNIX_OK!'; then
        stream_reply="$r"
        break
      fi
      sleep 1
    done
    if [ -n "$STREAM_FWD_PID" ]; then
      kill "$STREAM_FWD_PID" 2>/dev/null || true
    fi
    STREAM_FWD_PID=""
    if [ -n "$stream_reply" ]; then
      record PASS "Leg 1: Unix-socket streamlocal forward round-trips" "reply=${stream_reply}"
    else
      record FAIL "Leg 1: Unix-socket streamlocal forward round-trips" "no UNIX_OK! reply over streamlocal forward"
    fi
  else
    record SKIP "Leg 1: Unix-socket streamlocal forward round-trips" "${SSH_IMAGE} has neither python3 nor perl"
  fi

  # Hot-reload authorized_keys Secret rotation (without Pod restart).
  ssh-keygen -q -t ed25519 -N '' -f "${KEYDIR}/id_rot" >/dev/null 2>&1
  rot_pub_b64="$(base64 <"${KEYDIR}/id_rot.pub" | tr -d '\n')"
  orig_pub_b64="$(base64 <"${KEYDIR}/id.pub" | tr -d '\n')"
  kubectl -n default patch secret "$SECRET_SSH" --type=merge \
    -p "{\"data\":{\"authorized_keys\":\"${rot_pub_b64}\"}}" >/dev/null 2>&1 || true
  rot_ok=0
  for _ in $(seq 1 30); do
    if [ "$(ssh_exec "${KEYDIR}/id_rot" "$PORT_CPU" 'echo ROTATED_OK' 2>/dev/null | tr -d '\r\n' || true)" = "ROTATED_OK" ]; then
      rot_ok=1
      break
    fi
    sleep 3
  done
  old_rc=0
  ssh_exec "${KEYDIR}/id" "$PORT_CPU" 'echo OLD_KEY' >/dev/null 2>&1 || old_rc=$?
  # Restore original key in Secret for subsequent legs.
  kubectl -n default patch secret "$SECRET_SSH" --type=merge \
    -p "{\"data\":{\"authorized_keys\":\"${orig_pub_b64}\"}}" >/dev/null 2>&1 || true
  if [ "$rot_ok" -eq 1 ] && [ "$old_rc" -ne 0 ]; then
    record PASS "Leg 1: authorized_keys Secret rotation hot-reloads without Pod restart" "new key accepted, old key refused"
  else
    record FAIL "Leg 1: authorized_keys Secret rotation hot-reloads without Pod restart" "rot_ok=${rot_ok} old_rc=${old_rc}"
  fi
  ssh_cleanup
fi
kubectl -n default delete instance "$INST_CPU" --ignore-not-found --wait=false >/dev/null 2>&1 || true

echo
echo "[case-7] === Leg 1b: SSH Instance with empty spec.command on default-entrypoint image ==="
cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: worker.gpustack.ai/v1alpha1
kind: Instance
metadata: { name: ${INST_EMPTY}, namespace: default }
spec:
  type: ${IT_GEN}
  image: ${SSH_ENTRYPOINT_IMAGE}
  resources:
    cpu: "1"
    ram: "1Gi"
    localStorage: "5Gi"
  sshPublicKey: { name: ${SECRET_SSH} }
  volume: { ephemeral: { capacity: 1Gi } }
  volumeMount: /workspace
EOF

if ! wait_1of1_running "$INST_EMPTY" 45; then
  record FAIL "Leg 1b: empty spec.command SSH Instance reaches 1/1 Running" "${INST_EMPTY} (${SSH_ENTRYPOINT_IMAGE}) did not reach 1/1 Running"
else
  empty_shape="$(check_single_container_ssh_pod "$INST_EMPTY")"
  case "$empty_shape" in
    OK*) record PASS "Leg 1b: empty spec.command SSH Instance reaches 1/1 Running" "${empty_shape#OK }" ;;
    *)   record FAIL "Leg 1b: empty spec.command SSH Instance reaches 1/1 Running" "${empty_shape#BAD }" ;;
  esac

  ssh_open_port_forward default "pod/${INST_EMPTY}" 22 "$PORT_EMPTY"
  EMPTY_MARK="__case7_empty_sftp__"
  printf '%s\n' "$EMPTY_MARK" >"${KEYDIR}/empty_up.txt"
  ssh_sftp "${KEYDIR}/id" "$PORT_EMPTY" >/dev/null 2>&1 <<SFTP || true
put ${KEYDIR}/empty_up.txt /workspace/case7-empty-sftp.txt
get /workspace/case7-empty-sftp.txt ${KEYDIR}/empty_down.txt
SFTP
  ssh_cleanup
  if [ -f "${KEYDIR}/empty_down.txt" ] && diff -q "${KEYDIR}/empty_up.txt" "${KEYDIR}/empty_down.txt" >/dev/null 2>&1; then
    record PASS "Leg 1b: empty spec.command SSH Instance serves embedded SFTP" "put/get byte-identical on ${SSH_ENTRYPOINT_IMAGE}"
  else
    record FAIL "Leg 1b: empty spec.command SSH Instance serves embedded SFTP" "SFTP round-trip failed on ${SSH_ENTRYPOINT_IMAGE}"
  fi
fi
kubectl -n default delete instance "$INST_EMPTY" --ignore-not-found --wait=false >/dev/null 2>&1 || true

# ===================================================================================================
# Leg 2 — Exclusive Whole-Card SSH Instance (Mock or Real DM)
# ===================================================================================================
echo
echo "[case-7] === Leg 2: exclusive whole-card SSH Instance ==="
read -r IT_EXCL CARDMEM_EXCL MANUF_EXCL <<<"$(kubectl get instancetypes.worker.gpustack.ai -o json 2>/dev/null | python3 -c "
import json, sys
for it in json.load(sys.stdin).get('items', []):
    s = it.get('spec', {})
    st = it.get('status', {}) or {}
    d = st.get('detail') or {}
    rem = int((st.get('accelerator') or {}).get('remaining', 0) or 0)
    if s.get('acceleratable') and st.get('phase') == 'Active' and st.get('entrance') and rem >= 1:
        print(it['metadata']['name'], d.get('memory', ''), d.get('manufacturer', ''))
        break
" 2>/dev/null)"

if [ -z "${IT_EXCL:-}" ]; then
  record SKIP "Leg 2: exclusive whole-card SSH Instance" "no Active accelerated pool with remaining whole-card capacity >= 1"
else
  PHYS_EXCL_MIB="$(python3 -c "
import re
m = re.match(r'\s*(\d+)\s*([GM])i?', '${CARDMEM_EXCL}')
print(int(m.group(1)) * (1024 if m.group(2) == 'G' else 1) if m else 0)
" 2>/dev/null)"

  cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: worker.gpustack.ai/v1alpha1
kind: Instance
metadata: { name: ${INST_EXCL}, namespace: default }
spec:
  type: ${IT_EXCL}
  image: ${SSH_IMAGE}
  command: ["sleep", "infinity"]
  resources:
    cpu: "1"
    ram: "2Gi"
    localStorage: "10Gi"
    accelerator: "1"
  sshPublicKey: { name: ${SECRET_SSH} }
  volume: { ephemeral: { capacity: 5Gi } }
  volumeMount: /workspace
EOF

  if ! wait_1of1_running "$INST_EXCL" 45; then
    record FAIL "Leg 2: exclusive SSH Instance reaches 1/1 Running" "${INST_EXCL} did not reach 1/1 Running"
  else
    record PASS "Leg 2: exclusive SSH Instance reaches 1/1 Running" "${INST_EXCL} 1/1 Running on ${IT_EXCL}"
    excl_shape="$(kubectl -n default get pod "$INST_EXCL" -o json 2>/dev/null | python3 -c "
import json, re, sys
p = json.load(sys.stdin)
sp = p.get('spec', {})
ctrs = [c.get('name') for c in sp.get('containers', [])]
inits = [c.get('name') for c in sp.get('initContainers', [])]
spns = sp.get('shareProcessNamespace')
main = {}
vis = []
for c in sp.get('containers', []) + sp.get('initContainers', []):
    lim = (c.get('resources') or {}).get('limits') or {}
    if c['name'] == 'main':
        main = lim
    for k in lim:
        if k.startswith('device.gpustack.ai/') and k.endswith('.visibility'):
            vis.append(k)
main_excl = any(re.match(r'^[^/]+/[^.]+$', k) and k != 'device.gpustack.ai/rdma' for k in main)
main_sl = any('.sliced' in k or '.partitioned' in k for k in main)
ok = (ctrs == ['main']) and ('stage-ssh-server' in inits) and (not spns) and (not vis) and main_excl and (not main_sl)
print('OK' if ok else 'BAD', f'ctrs={ctrs} stage={\"stage-ssh-server\" in inits} main_excl={main_excl} main_sl={main_sl} vis={vis}')
" 2>/dev/null)"
    case "$excl_shape" in
      OK*) record PASS "Leg 2: single-container main holds whole-card resource (zero sshd/.visibility)" "${excl_shape#OK }" ;;
      *)   record FAIL "Leg 2: single-container main holds whole-card resource (zero sshd/.visibility)" "${excl_shape#BAD }" ;;
    esac

    EXCL_NODE="$(kubectl -n default get pod "$INST_EXCL" -o jsonpath='{.spec.nodeName}' 2>/dev/null)"
    ssh_open_port_forward default "pod/${INST_EXCL}" 22 "$PORT_EXCL"
    ssh_excl_out="$(ssh_exec "${KEYDIR}/id" "$PORT_EXCL" 2>/dev/null <<'CMDS' || true
echo "CAPEFF=$(grep CapEff /proc/self/status | awk '{print $2}')"
echo "MOCK_MODE=${GPUSTACK_MOCK_ALLOCATION_MODE:-}"
echo "MOCK_DEVS=${GPUSTACK_MOCK_ALLOCATED_DEVICES:-}"
echo "SMI=$(command -v nvidia-smi >/dev/null 2>&1 && nvidia-smi --query-gpu=memory.total --format=csv,noheader 2>/dev/null | grep -oE '[0-9]+' | head -1 || true)"
mknod /tmp/c7exclblk b 8 0 2>/dev/null; echo "MKNOD_RC=$?"
exit
CMDS
)"
    ssh_cleanup

    ex_cap="$(printf '%s\n' "$ssh_excl_out" | sed -n 's/^CAPEFF=//p')"
    ex_mknod="$(printf '%s\n' "$ssh_excl_out" | sed -n 's/^MKNOD_RC=//p')"
    ex_mock_mode="$(printf '%s\n' "$ssh_excl_out" | sed -n 's/^MOCK_MODE=//p')"
    ex_mock_devs="$(printf '%s\n' "$ssh_excl_out" | sed -n 's/^MOCK_DEVS=//p')"
    ex_smi="$(printf '%s\n' "$ssh_excl_out" | sed -n 's/^SMI=//p')"

    if [ "$ex_cap" = "0000000000000000" ] && [ -n "$ex_mknod" ] && [ "$ex_mknod" != "0" ]; then
      record PASS "Leg 2: exclusive SSH shell is capability-stripped & mknod denied" "CapEff=${ex_cap} mknod_rc=${ex_mknod}"
    else
      record FAIL "Leg 2: exclusive SSH shell is capability-stripped & mknod denied" "CapEff='${ex_cap}' mknod_rc='${ex_mknod}'"
    fi

    if node_is_mock "$EXCL_NODE"; then
      main_excl_devs="$(ctr_env "$INST_EXCL" main GPUSTACK_MOCK_ALLOCATED_DEVICES)"
      if [ "$ex_mock_mode" = "exclusive" ] && [ -n "$ex_mock_devs" ] && [ "$ex_mock_devs" = "$main_excl_devs" ]; then
        record PASS "Leg 2: exclusive SSH session sees main's whole-card grant" "UUID=${ex_mock_devs}"
      else
        record FAIL "Leg 2: exclusive SSH session sees main's whole-card grant" \
          "mode='${ex_mock_mode}' ssh='${ex_mock_devs}' main='${main_excl_devs}'"
      fi
    elif [ "$MANUF_EXCL" = "nvidia" ] && [ "${PHYS_EXCL_MIB:-0}" -gt 0 ]; then
      whole_min=$(( PHYS_EXCL_MIB * 9 / 10 ))
      if [ -n "$ex_smi" ] && [ "$ex_smi" -ge "$whole_min" ]; then
        record PASS "Leg 2: exclusive SSH session sees whole card (no slice cap)" "${ex_smi}MiB >= ${whole_min}MiB"
      else
        record FAIL "Leg 2: exclusive SSH session sees whole card (no slice cap)" "smi='${ex_smi:-?}' < ${whole_min}MiB"
      fi
    else
      record PASS "Leg 2: exclusive SSH session rendered on ${MANUF_EXCL:-accelerator}" "node=${EXCL_NODE}"
    fi
  fi
  kubectl -n default delete instance "$INST_EXCL" --ignore-not-found --timeout=60s >/dev/null 2>&1 || true
fi

# ===================================================================================================
# Leg 3 — Logically Sliced 60% SSH Instance (Mock or Real DM)
# ===================================================================================================
echo
echo "[case-7] === Leg 3: logically sliced 60% SSH Instance ==="
read -r IT_SL CARDMEM_SL MANUF_SL <<<"$(kubectl get instancetypes.worker.gpustack.ai -o json 2>/dev/null | python3 -c "
import json, sys
for it in json.load(sys.stdin).get('items', []):
    s = it.get('spec', {})
    st = it.get('status', {}) or {}
    d = st.get('detail') or {}
    sd = ((d.get('slicedDetail') or {}).get('logical') or {}).get('count', 0) or 0
    omr = int((st.get('acceleratorSliced') or {}).get('onceMaxRequest', 0) or 0)
    if s.get('acceleratable') and st.get('phase') == 'Active' and st.get('entrance') and sd > 0 and omr >= 60:
        print(it['metadata']['name'], d.get('memory', ''), d.get('manufacturer', ''))
        break
" 2>/dev/null)"

if [ -z "${IT_SL:-}" ]; then
  record SKIP "Leg 3: logically sliced SSH Instance" "no Active logically sliceable pool with onceMaxRequest >= 60"
else
  PHYS_SL_MIB="$(python3 -c "
import re
m = re.match(r'\s*(\d+)\s*([GM])i?', '${CARDMEM_SL}')
print(int(m.group(1)) * (1024 if m.group(2) == 'G' else 1) if m else 0)
" 2>/dev/null)"

  cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: worker.gpustack.ai/v1alpha1
kind: Instance
metadata: { name: ${INST_SLICE}, namespace: default }
spec:
  type: ${IT_SL}
  image: ${SSH_IMAGE}
  command: ["sleep", "infinity"]
  resources:
    cpu: "1"
    ram: "2Gi"
    localStorage: "10Gi"
    accelerator: "1"
    acceleratorSlicedMemoryPercentage: 60
    acceleratorSlicedCoresPercentage: 100
  sshPublicKey: { name: ${SECRET_SSH} }
  volume: { ephemeral: { capacity: 5Gi } }
  volumeMount: /workspace
EOF

  if ! wait_1of1_running "$INST_SLICE" 45; then
    record FAIL "Leg 3: sliced SSH Instance reaches 1/1 Running" "${INST_SLICE} did not reach 1/1 Running"
  else
    record PASS "Leg 3: sliced SSH Instance reaches 1/1 Running" "${INST_SLICE} 1/1 Running (60% slice)"
    sl_shape="$(kubectl -n default get pod "$INST_SLICE" -o json 2>/dev/null | python3 -c "
import json, sys
p = json.load(sys.stdin)
sp = p.get('spec', {})
ctrs = [c.get('name') for c in sp.get('containers', [])]
inits = [c.get('name') for c in sp.get('initContainers', [])]
spns = sp.get('shareProcessNamespace')
main = {}
vis = []
for c in sp.get('containers', []) + sp.get('initContainers', []):
    lim = (c.get('resources') or {}).get('limits') or {}
    if c['name'] == 'main':
        main = lim
    for k in lim:
        if k.startswith('device.gpustack.ai/') and k.endswith('.visibility'):
            vis.append(k)
main_sl = any(k.endswith('.sliced') for k in main)
ok = (ctrs == ['main']) and ('stage-ssh-server' in inits) and (not spns) and (not vis) and main_sl
print('OK' if ok else 'BAD', f'ctrs={ctrs} stage={\"stage-ssh-server\" in inits} main_sl={main_sl} vis={vis}')
" 2>/dev/null)"
    case "$sl_shape" in
      OK*) record PASS "Leg 3: single-container main holds .sliced (zero sshd/.visibility)" "${sl_shape#OK }" ;;
      *)   record FAIL "Leg 3: single-container main holds .sliced (zero sshd/.visibility)" "${sl_shape#BAD }" ;;
    esac

    SL_NODE="$(kubectl -n default get pod "$INST_SLICE" -o jsonpath='{.spec.nodeName}' 2>/dev/null)"
    ssh_open_port_forward default "pod/${INST_SLICE}" 22 "$PORT_SLICE"
    ssh_sl_out="$(ssh_exec "${KEYDIR}/id" "$PORT_SLICE" 2>/dev/null <<'CMDS' || true
echo "CAPEFF=$(grep CapEff /proc/self/status | awk '{print $2}')"
echo "CAPBND=$(grep CapBnd /proc/self/status | awk '{print $2}')"
echo "MOCK_MODE=${GPUSTACK_MOCK_ALLOCATION_MODE:-}"
echo "MOCK_DEVS=${GPUSTACK_MOCK_ALLOCATED_DEVICES:-}"
echo "SMI=$(command -v nvidia-smi >/dev/null 2>&1 && nvidia-smi --query-gpu=memory.total --format=csv,noheader 2>/dev/null | grep -oE '[0-9]+' | head -1 || true)"
mknod /tmp/c7slblk b 8 0 2>/dev/null; echo "MKNOD_RC=$?"
exit
CMDS
)"
    ssh_cleanup

    sl_cap="$(printf '%s\n' "$ssh_sl_out" | sed -n 's/^CAPEFF=//p')"
    sl_bnd="$(printf '%s\n' "$ssh_sl_out" | sed -n 's/^CAPBND=//p')"
    sl_mknod="$(printf '%s\n' "$ssh_sl_out" | sed -n 's/^MKNOD_RC=//p')"
    sl_mock_mode="$(printf '%s\n' "$ssh_sl_out" | sed -n 's/^MOCK_MODE=//p')"
    sl_mock_devs="$(printf '%s\n' "$ssh_sl_out" | sed -n 's/^MOCK_DEVS=//p')"
    sl_smi="$(printf '%s\n' "$ssh_sl_out" | sed -n 's/^SMI=//p')"

    if [ "$sl_cap" = "0000000000000000" ] && [ "$sl_bnd" = "0000000000000000" ] && [ -n "$sl_mknod" ] && [ "$sl_mknod" != "0" ]; then
      record PASS "Leg 3: sliced SSH shell is capability-stripped & mknod denied" "CapEff=${sl_cap} mknod_rc=${sl_mknod}"
    else
      record FAIL "Leg 3: sliced SSH shell is capability-stripped & mknod denied" "CapEff='${sl_cap}' CapBnd='${sl_bnd}' mknod='${sl_mknod}'"
    fi

    if node_is_mock "$SL_NODE"; then
      main_sl_devs="$(ctr_env "$INST_SLICE" main GPUSTACK_MOCK_ALLOCATED_DEVICES)"
      if [ "$sl_mock_mode" = "sliced" ] && [ -n "$sl_mock_devs" ] && [ "$sl_mock_devs" = "$main_sl_devs" ]; then
        record PASS "Leg 3: sliced SSH session sees main's sliced grant" "UUID=${sl_mock_devs}"
      else
        record FAIL "Leg 3: sliced SSH session sees main's sliced grant" \
          "mode='${sl_mock_mode}' ssh='${sl_mock_devs}' main='${main_sl_devs}'"
      fi
    elif [ "$MANUF_SL" = "nvidia" ] && [ "${PHYS_SL_MIB:-0}" -gt 0 ]; then
      main_smi="$(kubectl -n default exec "$INST_SLICE" -c main -- nvidia-smi --query-gpu=memory.total --format=csv,noheader 2>/dev/null | grep -oE '[0-9]+' | head -1 || true)"
      if [ -n "$main_smi" ] && [ "$main_smi" -lt "$PHYS_SL_MIB" ] && [ -n "$sl_smi" ] && [ "$sl_smi" -lt "$PHYS_SL_MIB" ]; then
        record PASS "Leg 3: main and SSH session both see capped slice (< physical VRAM)" \
          "main=${main_smi}MiB ssh=${sl_smi}MiB < ${PHYS_SL_MIB}MiB"
      else
        record FAIL "Leg 3: main and SSH session both see capped slice (< physical VRAM)" \
          "main='${main_smi:-?}' ssh='${sl_smi:-?}' phys=${PHYS_SL_MIB}MiB"
      fi
    else
      record PASS "Leg 3: sliced SSH session rendered on ${MANUF_SL:-accelerator}" "node=${SL_NODE}"
    fi
  fi
  kubectl -n default delete instance "$INST_SLICE" --ignore-not-found --timeout=60s >/dev/null 2>&1 || true
fi

# ===================================================================================================
# Leg 4 — Partition-Backed SSH Instance Confinement (Mock or Real MIG)
# ===================================================================================================
echo
echo "[case-7] === Leg 4: partition-backed SSH Instance confinement ==="

discover_partition_target() {
  kubectl get devices.worker.gpustack.ai -o json 2>/dev/null | python3 -c "
import json, sys
for d in json.load(sys.stdin).get('items', []):
    node = d['metadata']['name']
    for g in d.get('spec', {}).get('groups', []):
        gid = g.get('id', '')
        mfr = g.get('manufacturer', '')
        for a in g.get('accelerators', []):
            if (a.get('status') or {}).get('unhealthy'):
                continue
            profs = ((a.get('status') or {}).get('physicalSliced') or {}).get('profiles') or []
            if not profs:
                continue
            mid = next((p['name'] for p in profs if p.get('memorySlices') == 4 and p.get('computeSlices') == 3), '')
            chosen = mid or profs[0]['name']
            print(node, gid, mfr, chosen)
            sys.exit(0)
" 2>/dev/null
}

read -r PART_NODE PART_GID PART_MANUF PART_PROF <<<"$(discover_partition_target || true)"

# If no partitioned card is currently live and Mock DM is active (serving nvidia), hot-reload the
# primary mock node to nvidia-h100-mig temporarily (restored by EXIT trap).
if [ -z "${PART_NODE:-}" ] && mock_dm_detect_env "$NS" && mock_dm_manufacturer_allowed nvidia; then
  if mock_dm_snapshot_cm "$NS" "$MOCK_DM_CM" "$ORIG_CM_FILE"; then
    CM_MUTATED=1
    DEFAULT_C7="  groups: []"
    mock_dm_manufacturer_allowed amd && DEFAULT_C7="  preset: amd-mi300x
  count: 1"
    SPEC_MIG_C7="$(cat <<EOF
default:
${DEFAULT_C7}
nodes:
  ${MOCK_DM_PRIMARY_NODE}:
    preset: nvidia-h100-mig
    count: 1
EOF
)"
    mock_dm_apply_spec "$NS" "$MOCK_DM_CM" "$MOCK_DM_KEY" "$SPEC_MIG_C7"
    mock_dm_wait_devices "$NS" "$MOCK_DM_PRIMARY_NODE" \
      '([.spec.groups[] | select(.manufacturer == "nvidia") | .accelerators[] | select((.status.physicalSliced.profiles // []) | length > 0)] | length == 1)' 90 || true
    mock_dm_wait_node_allocatable "$MOCK_DM_PRIMARY_NODE" '(.["nvidia.com/gpu.partitioned"] // "0" | tonumber) > 0' 90 || true
    read -r PART_NODE PART_GID PART_MANUF PART_PROF <<<"$(discover_partition_target || true)"
  fi
fi

if [ -z "${PART_NODE:-}" ] || [ -z "${PART_PROF:-}" ]; then
  record SKIP "Leg 4: partition-backed SSH confinement" \
    "no active hardware-partitioned pool or nvidia Mock DM on this cluster"
else
  IT_PART=""
  for _ in $(seq 1 30); do
    IT_PART="$(discover_node_pool "$PART_NODE" "$PART_GID" --require-entrance --fallback-any name 2>/dev/null || true)"
    [ -n "$IT_PART" ] && break
    sleep 3
  done

  if [ -z "$IT_PART" ]; then
    record FAIL "Leg 4: partition-backed SSH Instance reaches 1/1 Running" \
      "no InstanceType backs partitioned node ${PART_NODE} group=${PART_GID}"
  else
    cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: worker.gpustack.ai/v1alpha1
kind: Instance
metadata: { name: ${INST_PART}, namespace: default }
spec:
  type: ${IT_PART}
  nodeName: ${PART_NODE}
  image: ${F11_IMAGE}
  command: ["sleep", "infinity"]
  resources:
    cpu: "1"
    ram: "2Gi"
    localStorage: "10Gi"
    accelerator: "1"
    acceleratorPartitionedProfile: ${PART_PROF}
  sshPublicKey: { name: ${SECRET_SSH} }
  volume: { ephemeral: { capacity: 5Gi } }
  volumeMount: /workspace
EOF

    if ! wait_1of1_running "$INST_PART" 50; then
      record FAIL "Leg 4: partition-backed SSH Instance reaches 1/1 Running" \
        "${INST_PART} did not reach 1/1 Running on profile ${PART_PROF}"
    else
      part_shape="$(check_single_container_ssh_pod "$INST_PART")"
      case "$part_shape" in
        OK*) record PASS "Leg 4: partition-backed SSH Instance reaches 1/1 Running (zero sshd/.visibility)" \
               "${INST_PART} 1/1 Running on ${PART_MANUF} profile ${PART_PROF} (${PART_NODE})" ;;
        *)   record FAIL "Leg 4: partition-backed SSH Instance reaches 1/1 Running (zero sshd/.visibility)" \
               "${part_shape#BAD }" ;;
      esac

      # shellcheck disable=SC2016 # Variables expand inside the container's shell.
      MAIN_ENV="$(kubectl -n default exec "$INST_PART" -c main -- sh -c \
        'printf "NVIDIA=%s CUDA=%s MOCK=%s PPU=%s HIP=%s" "${NVIDIA_VISIBLE_DEVICES:-}" "${CUDA_VISIBLE_DEVICES:-}" "${GPUSTACK_MOCK_ALLOCATED_DEVICES:-}" "${PPU_VISIBLE_DEVICES:-}" "${DMI_MIG_VISIBLE_DEVICE:-}"' \
        2>/dev/null || true)"

      ssh_open_port_forward default "pod/${INST_PART}" 22 "$PORT_PART"
      ssh_part_out="$(ssh_exec "${KEYDIR}/id" "$PORT_PART" 2>/dev/null <<'CMDS' || true
echo "CAPEFF=$(awk '/^CapEff:/{print $2}' /proc/self/status)"
printf "SSH_ENV=NVIDIA=%s CUDA=%s MOCK=%s PPU=%s HIP=%s\n" \
  "${NVIDIA_VISIBLE_DEVICES:-}" "${CUDA_VISIBLE_DEVICES:-}" "${GPUSTACK_MOCK_ALLOCATED_DEVICES:-}" "${PPU_VISIBLE_DEVICES:-}" "${DMI_MIG_VISIBLE_DEVICE:-}"
exit
CMDS
)"
      ssh_cleanup

      ssh_part_cap="$(printf '%s\n' "$ssh_part_out" | sed -n 's/^CAPEFF=//p' | tr -d '\r\n')"
      SSH_ENV="$(printf '%s\n' "$ssh_part_out" | sed -n 's/^SSH_ENV=//p')"

      part_handles() {
        printf '%s\n' "$1" | grep -oE '(MOCK-)?MIG-[A-Za-z0-9._-]+' | sort -u | paste -sd, -
      }
      parent_gpus() {
        printf '%s\n' "$1" | grep -oE 'GPU-[0-9a-fA-F-]+' | sort -u | paste -sd, -
      }

      MAIN_MIG="$(part_handles "$MAIN_ENV")"
      SSH_MIG="$(part_handles "$SSH_ENV")"
      SSH_GPU="$(parent_gpus "$SSH_ENV")"

      if [ "$ssh_part_cap" = "0000000000000000" ]; then
        record PASS "Leg 4: partition SSH shell is capability-stripped" "CapEff=${ssh_part_cap}"
      else
        record FAIL "Leg 4: partition SSH shell is capability-stripped" "CapEff='${ssh_part_cap:-?}'"
      fi

      if [ -n "$MAIN_MIG" ] && [ "$SSH_MIG" = "$MAIN_MIG" ] && [ -z "$SSH_GPU" ]; then
        VSTATE="own"
        VERDICT="SSH session visible-devices names EXACTLY main's partition (${MAIN_MIG}) with zero parent GPU UUID"
      elif [ -n "$SSH_GPU" ]; then
        VSTATE="whole"
        VERDICT="SSH session visible-devices leaked parent GPU (${SSH_GPU}) instead of partition (${MAIN_MIG:-<none>})"
      else
        VSTATE="other"
        VERDICT="SSH session visible-devices (${SSH_MIG:-<empty>}) differs from main (${MAIN_MIG:-<empty>}); raw main=[${MAIN_ENV}] ssh=[${SSH_ENV}]"
      fi

      if [ "$F11_EXPECT" = "observe" ]; then
        record PASS "Leg 4: OBSERVED partition confinement verdict" "${VERDICT} (F11_EXPECT=observe)"
      elif [ "$VSTATE" = "own" ]; then
        record PASS "Leg 4: SSH session sees exactly main's partition" "$VERDICT"
      else
        record FAIL "Leg 4: SSH session sees exactly main's partition" "$VERDICT"
      fi
    fi
  fi
  kubectl -n default delete instance "$INST_PART" --ignore-not-found --timeout=60s >/dev/null 2>&1 || true
fi

# ===================================================================================================
# Leg 5 — External GPU SSH Instance (External or Mixed pool)
# ===================================================================================================
echo
echo "[case-7] === Leg 5: External GPU SSH Instance ==="
read -r IT_EXT MANUF_EXT MODE_EXT <<<"$(kubectl get instancetypes.worker.gpustack.ai -o json 2>/dev/null | python3 -c "
import json, sys
for it in json.load(sys.stdin).get('items', []):
    s = it.get('spec', {})
    st = it.get('status', {}) or {}
    d = st.get('detail') or {}
    mode = d.get('allocatorMode', '')
    rem = int((st.get('accelerator') or {}).get('remaining', 0) or 0)
    if s.get('acceleratable') and st.get('phase') == 'Active' and st.get('entrance') and mode in ('External', 'Mixed') and rem >= 1:
        print(it['metadata']['name'], d.get('manufacturer', ''), mode)
        break
" 2>/dev/null)"

if [ -z "${IT_EXT:-}" ]; then
  record SKIP "Leg 5: External GPU SSH Instance" "no Active External/Mixed pool with remaining whole-card capacity >= 1"
else
  cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: worker.gpustack.ai/v1alpha1
kind: Instance
metadata: { name: ${INST_EXT}, namespace: default }
spec:
  type: ${IT_EXT}
  image: ${SSH_IMAGE}
  command: ["sleep", "infinity"]
  resources:
    cpu: "1"
    ram: "2Gi"
    localStorage: "10Gi"
    accelerator: "1"
  sshPublicKey: { name: ${SECRET_SSH} }
  volume: { ephemeral: { capacity: 5Gi } }
  volumeMount: /workspace
EOF

  if ! wait_1of1_running "$INST_EXT" 45; then
    record FAIL "Leg 5: External GPU SSH Instance reaches 1/1 Running" "${INST_EXT} did not reach 1/1 Running on ${IT_EXT} (${MODE_EXT})"
  else
    ext_shape="$(check_single_container_ssh_pod "$INST_EXT")"
    case "$ext_shape" in
      OK*) record PASS "Leg 5: External GPU SSH Instance reaches 1/1 Running (${MODE_EXT}, zero sshd/.visibility)" "${ext_shape#OK }" ;;
      *)   record FAIL "Leg 5: External GPU SSH Instance reaches 1/1 Running (${MODE_EXT}, zero sshd/.visibility)" "${ext_shape#BAD }" ;;
    esac

    # shellcheck disable=SC2016 # Variables expand inside the container's shell.
    MAIN_EXT_ENV="$(kubectl -n default exec "$INST_EXT" -c main -- sh -c \
      'printf "NVIDIA=%s ASCEND=%s MOCK=%s" "${NVIDIA_VISIBLE_DEVICES:-}" "${ASCEND_VISIBLE_DEVICES:-}" "${GPUSTACK_MOCK_ALLOCATED_DEVICES:-}"' \
      2>/dev/null || true)"

    ssh_open_port_forward default "pod/${INST_EXT}" 22 "$PORT_EXT"
    ssh_ext_out="$(ssh_exec "${KEYDIR}/id" "$PORT_EXT" 2>/dev/null <<'CMDS' || true
echo "CAPEFF=$(awk '/^CapEff:/{print $2}' /proc/self/status)"
mknod /tmp/c7extblk b 8 0 2>/dev/null; echo "MKNOD_RC=$?"
printf "SSH_EXT=NVIDIA=%s ASCEND=%s MOCK=%s\n" "${NVIDIA_VISIBLE_DEVICES:-}" "${ASCEND_VISIBLE_DEVICES:-}" "${GPUSTACK_MOCK_ALLOCATED_DEVICES:-}"
exit
CMDS
)"
    ssh_cleanup

    ext_cap="$(printf '%s\n' "$ssh_ext_out" | sed -n 's/^CAPEFF=//p')"
    ext_mknod="$(printf '%s\n' "$ssh_ext_out" | sed -n 's/^MKNOD_RC=//p')"
    SSH_EXT_ENV="$(printf '%s\n' "$ssh_ext_out" | sed -n 's/^SSH_EXT=//p')"

    if [ "$ext_cap" = "0000000000000000" ] && [ -n "$ext_mknod" ] && [ "$ext_mknod" != "0" ]; then
      record PASS "Leg 5: External GPU SSH shell is capability-stripped & mknod denied" "CapEff=${ext_cap} mknod_rc=${ext_mknod}"
    else
      record FAIL "Leg 5: External GPU SSH shell is capability-stripped & mknod denied" "CapEff='${ext_cap}' mknod_rc='${ext_mknod}'"
    fi

    if [ -n "$MAIN_EXT_ENV" ] && [ "$MAIN_EXT_ENV" != "NVIDIA= ASCEND= MOCK=" ] && [ "$SSH_EXT_ENV" = "$MAIN_EXT_ENV" ]; then
      record PASS "Leg 5: External GPU SSH session inherits main's accelerator env (${MANUF_EXT}/${MODE_EXT})" "${SSH_EXT_ENV}"
    else
      record FAIL "Leg 5: External GPU SSH session inherits main's accelerator env (${MANUF_EXT}/${MODE_EXT})" "ssh=[${SSH_EXT_ENV}] main=[${MAIN_EXT_ENV}]"
    fi
  fi
  kubectl -n default delete instance "$INST_EXT" --ignore-not-found --timeout=60s >/dev/null 2>&1 || true
fi

# ===================================================================================================
# Leg 6 — RDMA SSH Instance (--keep-caps IPC_LOCK,SYS_RESOURCE) & legacy .visibility window check
# ===================================================================================================
echo
echo "[case-7] === Leg 6: RDMA SSH capabilities & Managed .visibility deprecation window ==="
IT_RDMA="$(python3 - <<'PY' 2>/dev/null
import json, subprocess, sys
def kg(*a):
    return json.loads(subprocess.check_output(["kubectl", *a, "-o", "json"], text=True))
nodes = kg("get", "nodes").get("items", [])
rdma_groups = set()
for n in nodes:
    alloc = (n.get("status") or {}).get("allocatable") or {}
    if int(alloc.get("device.gpustack.ai/rdma.shared", 0) or 0) < 1 and int(alloc.get("device.gpustack.ai/rdma", 0) or 0) < 1:
        continue
    for k, v in (n.get("metadata", {}).get("labels") or {}).items():
        if k.startswith("acceleratable.feature.gpustack.ai/") and v == "true" and "." not in k.split("/", 1)[1]:
            rdma_groups.add(k.split("/", 1)[1])
for it in kg("get", "instancetypes.worker.gpustack.ai").get("items", []):
    s = it.get("spec") or {}
    st = it.get("status") or {}
    grp = s.get("acceleratorGroup", "")
    if s.get("acceleratable") and st.get("phase") == "Active" and st.get("entrance") \
       and int((st.get("accelerator") or {}).get("remaining", 0) or 0) >= 1 \
       and grp in rdma_groups:
        print(it["metadata"]["name"])
        sys.exit(0)
PY
)"

if [ -z "${IT_RDMA:-}" ]; then
  record SKIP "Leg 6: RDMA SSH retains IPC_LOCK and SYS_RESOURCE" "no Active pool with remaining accelerator >= 1 and RDMA interface >= 1"
else
  cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: worker.gpustack.ai/v1alpha1
kind: Instance
metadata: { name: ${INST_RDMA}, namespace: default }
spec:
  type: ${IT_RDMA}
  image: ${SSH_IMAGE}
  command: ["sleep", "infinity"]
  resources:
    cpu: "1"
    ram: "2Gi"
    localStorage: "10Gi"
    accelerator: "1"
    interface: "1"
  sshPublicKey: { name: ${SECRET_SSH} }
  volume: { ephemeral: { capacity: 5Gi } }
  volumeMount: /workspace
EOF
  if ! wait_1of1_running "$INST_RDMA" 45; then
    record FAIL "Leg 6: RDMA SSH Instance reaches 1/1 Running" "${INST_RDMA} did not reach 1/1 Running on ${IT_RDMA}"
  else
    ssh_open_port_forward default "pod/${INST_RDMA}" 22 "$PORT_RDMA"
    rdma_caps="$(ssh_exec "${KEYDIR}/id" "$PORT_RDMA" 'grep -E "^(CapEff|CapBnd):" /proc/self/status' 2>/dev/null || true)"
    ssh_cleanup
    if printf '%s\n' "$rdma_caps" | grep -qE '^CapEff:[[:space:]]+0000000001004000$' \
      && printf '%s\n' "$rdma_caps" | grep -qE '^CapBnd:[[:space:]]+0000000001004000$'; then
      record PASS "Leg 6: RDMA SSH retains IPC_LOCK and SYS_RESOURCE only" "${rdma_caps}"
    else
      record FAIL "Leg 6: RDMA SSH retains IPC_LOCK and SYS_RESOURCE only" "got [${rdma_caps}] (want 0000000001004000)"
    fi
  fi
  kubectl -n default delete instance "$INST_RDMA" --ignore-not-found --timeout=60s >/dev/null 2>&1 || true
fi

managed_vis_nodes="$(kubectl get nodes -o json 2>/dev/null | python3 -c "
import json, sys
found = []
for n in json.load(sys.stdin).get('items', []):
    alloc = (n.get('status') or {}).get('allocatable') or {}
    for k, v in alloc.items():
        if k.startswith('device.gpustack.ai/') and k.endswith('.visibility') and int(v or 0) > 0:
            found.append(f'{n[\"metadata\"][\"name\"]}:{k}={v}')
print(','.join(found))
" 2>/dev/null || true)"
if [ -n "$managed_vis_nodes" ]; then
  record PASS "Leg 6: Managed device-manager still advertises deprecated .visibility (#1043)" "${managed_vis_nodes}"
else
  record SKIP "Leg 6: Managed device-manager still advertises deprecated .visibility (#1043)" "no Managed accelerator node advertising .visibility"
fi

echo
echo "== CASE 7 — Unified single-container SSH Instance suite (CPU, empty cmd, exclusive, sliced, partition, External) =="
print_rows
if [ "$FAILS" -ne 0 ]; then
  echo
  echo "FAILED ${FAILS} check(s)."
  exit 1
fi
echo "CASE 7 PASS"
