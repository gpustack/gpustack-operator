#!/usr/bin/env bash
# pack/ssh-server/test.sh - the runtime contract of the static Go gpustack-sshd staging image.
#
# The image is a FROM scratch staging image carrying /gpustack-sshd. An initContainer runs
# `gpustack-sshd stage --dest /var/run/gpustack/ssh` into a Pod-private emptyDir volume, and
# the workload container mounts that volume read-only and starts
# `/var/run/gpustack/ssh/gpustack-sshd serve --daemonize` via lifecycle.postStart.
#
# What this contract covers:
#
#   image        version output, architecture match, and FROM scratch staging behavior
#   stage        atomic binary (0555) and ephemeral Ed25519 host key (0600) staging
#   daemonize    postStart-style ExecSync exits promptly without hanging on stdio pipes
#   exec         zero banner, workload filesystem, env preservation & filtering, stdin EOF
#   shell        PTY shell (ANSI clear + banner) and non-PTY heredoc shell (banner, no clear)
#   caps         CapEff=0, CapBnd=0, and mknod EPERM in standard sessions
#   busybox      Alpine BusyBox-only workload without setpriv or chroot
#   shell-less   distroless/shell-less container fails exec cleanly while SFTP keeps working
#   rdma-caps    --keep-caps IPC_LOCK,SYS_RESOURCE retains only those two capabilities
#   privileged   --privileged skips capdrop inside privileged containers
#   denial       invalid public key is refused
#   hot-reload   atomic symlink swap rotates authorized_keys without daemon restart
#   sftp         byte-exact round trip inside the workload container
#   forwarding   local TCP (-L) and Unix-domain socket (streamlocal) forwarding
#
# Usage: bash pack/ssh-server/test.sh <image-reference>
set -euo pipefail

if [[ $# -ne 1 || -z "${1:-}" ]]; then
  echo "usage: bash pack/ssh-server/test.sh <image-reference>" >&2
  exit 2
fi

IMAGE="$1"

# wait_for <what> <timeout-seconds> <command...>
# Runs <command> once a second until it succeeds or timeout elapses.
function wait_for() {
  local what="$1" timeout="$2"
  shift 2
  local deadline=$((SECONDS + timeout))
  while :; do
    if "$@" > /dev/null 2>&1; then
      return 0
    fi
    if ((SECONDS >= deadline)); then
      break
    fi
    sleep 1
  done
  echo "gave up after ${timeout}s waiting for ${what}" >&2
  return 1
}

# port_accepts <port>: whether a loopback TCP connection to <port> is accepted.
function port_accepts() {
  local port="$1"
  (exec 3<> /dev/tcp/127.0.0.1/"$port") 2> /dev/null
}

UBUNTU_WORKLOAD="${UBUNTU_WORKLOAD:-ubuntu:24.04}"
ALPINE_WORKLOAD="${ALPINE_WORKLOAD:-alpine:3.24.3}"

fails=0
function pass() {
  printf 'PASS  %s\n' "$1"
}
function fail() {
  printf 'FAIL  %s\n' "$1"
  fails=$((fails + 1))
}

function check() {
  if [[ "$2" == "$3" ]]; then
    pass "$1"
  else
    fail "$1 (want [$2], got [$3])"
  fi
}

function check_contains() {
  if [[ "$3" == *"$2"* ]]; then
    pass "$1"
  else
    fail "$1 (want to contain [$2], got [$3])"
  fi
}

function check_not_contains() {
  if [[ "$3" != *"$2"* ]]; then
    pass "$1"
  else
    fail "$1 (want not to contain [$2], got [$3])"
  fi
}

function require_tool() {
  if ! command -v "$1" > /dev/null 2>&1; then
    echo "missing required tool: $1" >&2
    exit 2
  fi
}

function sha256_of() {
  if command -v sha256sum > /dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  else
    shasum -a 256 "$1" | cut -d' ' -f1
  fi
}

function free_local_port() {
  local port
  port="$(python3 -c 'import socket
s = socket.socket()
s.bind(("127.0.0.1", 0))
print(s.getsockname()[1])
s.close()' 2> /dev/null || true)"
  if [[ -z "$port" ]]; then
    port=$((20000 + RANDOM % 40000))
  fi
  printf '%s' "$port"
}

forward_payload=""
forward_port=""
function forward_reaches_listener() {
  forward_payload="$(curl -s --max-time 10 "http://127.0.0.1:${forward_port}/" 2>&1 || true)"
  [[ "$forward_payload" == *"WORKLOAD!"* ]]
}

stream_payload=""
stream_port=""
function streamlocal_reaches_listener() {
  stream_payload="$(curl -s --max-time 10 "http://127.0.0.1:${stream_port}/" 2>&1 || true)"
  [[ "$stream_payload" == *"UNIX_OK!"* ]]
}

for tool in docker ssh ssh-keygen sftp curl; do
  require_tool "$tool"
done

PREFIX="gpustack-sshd-contract-$$-$(date +%s)"
UBUNTU_C="${PREFIX}-ubuntu"
ALPINE_C="${PREFIX}-alpine"
SHELLLESS_C="${PREFIX}-shellless"
RDMA_C="${PREFIX}-rdma"
PRIV_C="${PREFIX}-priv"
DROPALL_C="${PREFIX}-dropall"
NOSETPCAP_C="${PREFIX}-nosetpcap"
STAGE_VOL="${PREFIX}-stage"
WORK="$(mktemp -d)"
FORWARD_PID=""
STREAM_PID=""

MARKER_NAME="gpustack-ssh-smoke-marker.txt"
MARKER_PATH="/${MARKER_NAME}"
MARKER_CONTENT="GPUSTACK_SSH_SMOKE_WORKLOAD_MARKER"

function cleanup() {
  local rc=$?
  for pid in "$FORWARD_PID" "$STREAM_PID"; do
    if [[ -n "$pid" ]]; then
      kill "$pid" > /dev/null 2>&1 || true
      wait "$pid" 2> /dev/null || true
    fi
  done
  docker rm -f "$UBUNTU_C" "$ALPINE_C" "$SHELLLESS_C" "$RDMA_C" "$PRIV_C" "$DROPALL_C" "$NOSETPCAP_C" > /dev/null 2>&1 || true
  docker volume rm -f "$STAGE_VOL" > /dev/null 2>&1 || true
  rm -rf "$WORK"
  return $rc
}
trap cleanup EXIT

SSH_OPTS=(
  -o StrictHostKeyChecking=no
  -o UserKnownHostsFile=/dev/null
  -o BatchMode=yes
  -o IdentitiesOnly=yes
  -o LogLevel=ERROR
  -o ConnectTimeout=10
)

echo "== image inspection and staging =="
image_id="$(docker image inspect "$IMAGE" --format '{{.Id}}' 2> /dev/null || true)"
if [[ -z "$image_id" ]]; then
  echo "no local image named [$IMAGE]" >&2
  exit 1
fi
image_platform="$(docker image inspect "$IMAGE" --format '{{.Os}}/{{.Architecture}}')"
host_platform="$(docker version --format '{{.Server.Os}}/{{.Server.Arch}}')"
echo "image:    $IMAGE"
echo "id:       $image_id"
echo "platform: $image_platform (docker server: $host_platform)"

if [[ "$host_platform" != "$image_platform" ]]; then
  fail "the image architecture matches the docker server (want [$host_platform], got [$image_platform])"
  exit 1
fi
pass "the image architecture matches the docker server"

version_out="$(docker run --rm "$IMAGE" --version 2>&1 || true)"
check_contains "the image reports gpustack-sshd version" "gpustack-sshd " "$version_out"

docker volume create "$STAGE_VOL" > /dev/null
stage_rc=0
docker run --rm -v "${STAGE_VOL}:/var/run/gpustack/ssh" "$IMAGE" \
  stage --dest /var/run/gpustack/ssh > /dev/null 2>&1 || stage_rc=$?
check "initContainer stage command succeeds" "0" "$stage_rc"
if [[ "$stage_rc" -ne 0 ]]; then
  echo "stage failed; aborting" >&2
  exit 1
fi

# Prepare Kubernetes Secret-style atomic symlink projection for authorized_keys.
ssh-keygen -q -t ed25519 -N '' -f "${WORK}/id_a" <<< y > /dev/null 2>&1
ssh-keygen -q -t ed25519 -N '' -f "${WORK}/id_b" <<< y > /dev/null 2>&1
ssh-keygen -q -t ed25519 -N '' -f "${WORK}/wrong" <<< y > /dev/null 2>&1

auth_root="${WORK}/auth"
mkdir -p "${auth_root}/..data_a" "${auth_root}/..data_b" "${WORK}/workspace"
cp "${WORK}/id_a.pub" "${auth_root}/..data_a/authorized_keys"
cp "${WORK}/id_b.pub" "${auth_root}/..data_b/authorized_keys"
# When test.sh runs under a non-root host UID, a --cap-drop ALL container (UID 0 without
# CAP_DAC_OVERRIDE) cannot read host-owned 0600 files; make the fixture world-readable to
# match Kubernetes Secret mounts owned by the container UID.
chmod 755 "${WORK}" "${auth_root}" "${auth_root}/..data_a" "${auth_root}/..data_b"
chmod 644 "${auth_root}/..data_a/authorized_keys" "${auth_root}/..data_b/authorized_keys"
ln -s "..data_a" "${auth_root}/..data"
ln -s "..data/authorized_keys" "${auth_root}/authorized_keys"

printf '%s\n' "$MARKER_CONTENT" > "${WORK}/${MARKER_NAME}"

echo
echo "== Ubuntu single-container workload: daemonize, exec, shell, caps, SFTP, forwarding, hot-reload =="
docker run -d --name "$UBUNTU_C" \
  -p 127.0.0.1::22 \
  -v "${STAGE_VOL}:/var/run/gpustack/ssh:ro" \
  -v "${auth_root}:/var/run/sshd-authorized-keys:ro" \
  -v "${WORK}/workspace:/workspace" \
  -v "${WORK}/${MARKER_NAME}:${MARKER_PATH}:ro" \
  -e MASTER_ADDR=10.0.0.10 \
  -e MASTER_PORT=29500 \
  -e CUDA_VISIBLE_DEVICES=0,1 \
  -e KUBERNETES_SERVICE_HOST=10.96.0.1 \
  -e SSH_PUBLIC_KEY=should-be-filtered \
  -e WORKLOAD_POD_NAME=should-be-filtered \
  "$UBUNTU_WORKLOAD" sleep 3600 > /dev/null

# Verify staged permissions from inside the workload container.
stage_perms="$(docker exec "$UBUNTU_C" stat -c '%a %n' /var/run/gpustack/ssh/gpustack-sshd /var/run/gpustack/ssh/host_key 2> /dev/null || true)"
check_contains "staged binary has 0555 permissions" "555 /var/run/gpustack/ssh/gpustack-sshd" "$stage_perms"
check_contains "staged host key has 0600 permissions" "600 /var/run/gpustack/ssh/host_key" "$stage_perms"

# Simulate CRI postStart ExecSync: command must exit 0 promptly without hanging on stdio pipes.
start_ts=$SECONDS
poststart_rc=0
docker exec "$UBUNTU_C" /var/run/gpustack/ssh/gpustack-sshd serve \
  --daemonize \
  --workspace /workspace > "${WORK}/poststart.out" 2> "${WORK}/poststart.err" || poststart_rc=$?
poststart_elapsed=$((SECONDS - start_ts))
check "postStart daemonize exits 0" "0" "$poststart_rc"
if ((poststart_elapsed <= 5)); then
  pass "postStart daemonize closed stdio pipes promptly (${poststart_elapsed}s)"
else
  fail "postStart daemonize took too long (${poststart_elapsed}s)"
fi

UBUNTU_PORT="$(docker port "$UBUNTU_C" 22/tcp 2> /dev/null | head -1 | sed 's/.*://')"
if [[ -z "$UBUNTU_PORT" ]]; then
  echo "could not read published SSH port for $UBUNTU_C" >&2
  exit 1
fi
if ! wait_for "Ubuntu gpustack-sshd to accept connections on ${UBUNTU_PORT}" 15 port_accepts "$UBUNTU_PORT"; then
  exit 1
fi

# Zero-banner exec, env sanitization, stdout/stderr drain, and stdin EOF.
exec_out="$(ssh "${SSH_OPTS[@]}" -i "${WORK}/id_a" -p "$UBUNTU_PORT" root@127.0.0.1 \
  'cat /'"$MARKER_NAME"'; printf "MASTER=%s:%s CUDA=%s KUBE=%s SSH=%s POD=%s PWD=%s\n" "$MASTER_ADDR" "$MASTER_PORT" "$CUDA_VISIBLE_DEVICES" "${KUBERNETES_SERVICE_HOST:-}" "${SSH_PUBLIC_KEY:-}" "${WORKLOAD_POD_NAME:-}" "$PWD"' 2>&1 || true)"
check_contains "exec reads workload marker" "$MARKER_CONTENT" "$exec_out"
check_contains "exec preserves workload and accelerator env" "MASTER=10.0.0.10:29500 CUDA=0,1" "$exec_out"
check_contains "exec filters KUBE/SSH/POD env and enters workspace" "KUBE= SSH= POD= PWD=/workspace" "$exec_out"
check_not_contains "exec emits zero welcome banner" "System information as of" "$exec_out"

eof_out="$(printf 'stdin-eof-payload\n' | ssh "${SSH_OPTS[@]}" -i "${WORK}/id_a" -p "$UBUNTU_PORT" root@127.0.0.1 'cat' 2>&1 || true)"
check "exec propagates stdin EOF to child" "stdin-eof-payload" "$eof_out"

# Non-PTY heredoc shell prints welcome banner without ANSI clear.
heredoc_out="$(ssh "${SSH_OPTS[@]}" -T -i "${WORK}/id_a" -p "$UBUNTU_PORT" root@127.0.0.1 <<'CMDS' 2>&1 || true
echo HEREDOC_SHELL_OK
exit 0
CMDS
)"
check_contains "non-PTY heredoc shell prints banner" "System information as of" "$heredoc_out"
check_contains "non-PTY heredoc shell runs commands" "HEREDOC_SHELL_OK" "$heredoc_out"
check_not_contains "non-PTY heredoc shell omits ANSI clear" $'\033[2J' "$heredoc_out"

# PTY shell prints ANSI clear + banner and runs commands (split marker so PTY echo cannot pass vacuously).
pty_out="$(printf 'echo PTY_SHELL_%s\nexit 0\n' 'OK' | ssh "${SSH_OPTS[@]}" -tt -i "${WORK}/id_a" -p "$UBUNTU_PORT" root@127.0.0.1 2>&1 || true)"
check_contains "PTY shell emits ANSI clear" $'\033[2J' "$pty_out"
check_contains "PTY shell prints welcome banner" "System information as of" "$pty_out"
check_contains "PTY shell executes commands" "PTY_SHELL_OK" "$pty_out"

# Capability confinement: CapEff=0, CapBnd=0, mknod EPERM.
caps_out="$(ssh "${SSH_OPTS[@]}" -i "${WORK}/id_a" -p "$UBUNTU_PORT" root@127.0.0.1 \
  'awk "/^(CapEff|CapBnd)/{print \$1, \$2}" /proc/self/status' 2>&1 || true)"
check_contains "standard session has empty CapEff" "CapEff: 0000000000000000" "$caps_out"
check_contains "standard session has empty CapBnd" "CapBnd: 0000000000000000" "$caps_out"

mknod_rc=0
mknod_out="$(ssh "${SSH_OPTS[@]}" -i "${WORK}/id_a" -p "$UBUNTU_PORT" root@127.0.0.1 \
  'mknod /tmp/gpustack-deny-test c 1 3' 2>&1)" || mknod_rc=$?
check "mknod is denied in standard session" "nonzero" "$([ "$mknod_rc" -ne 0 ] && echo nonzero || echo zero)"
check_contains "mknod fails with Operation not permitted" "Operation not permitted" "$mknod_out"

# Invalid key refusal.
denied_rc=0
denied_out="$(ssh "${SSH_OPTS[@]}" -i "${WORK}/wrong" -p "$UBUNTU_PORT" root@127.0.0.1 'echo NOPE' 2>&1)" || denied_rc=$?
check "invalid key is refused" "nonzero" "$([ "$denied_rc" -ne 0 ] && echo nonzero || echo zero)"
check_contains "invalid key refusal reports Permission denied" "Permission denied" "$denied_out"

# Embedded SFTP round trip.
payload="${WORK}/payload.bin"
head -c 200000 /dev/urandom > "$payload"
payload_sha="$(sha256_of "$payload")"
batch="${WORK}/sftp_batch.txt"
printf 'put %s /tmp/gpustack-sftp-test.bin\nget /tmp/gpustack-sftp-test.bin %s\n' \
  "$payload" "${WORK}/roundtrip.bin" > "$batch"
sftp "${SSH_OPTS[@]}" -i "${WORK}/id_a" -P "$UBUNTU_PORT" -b "$batch" root@127.0.0.1 > /dev/null 2>&1 || true
if [[ -f "${WORK}/roundtrip.bin" ]]; then
  check "SFTP round trip is byte exact" "$payload_sha" "$(sha256_of "${WORK}/roundtrip.bin")"
else
  fail "SFTP round trip produced no file"
fi

# Legacy SCP (-O) and optional rsync over exec channel.
if command -v scp > /dev/null 2>&1; then
  scp_src="${WORK}/scp_src.txt"
  scp_dst="${WORK}/scp_dst.txt"
  printf 'gpustack-scp-payload\n' > "$scp_src"
  if scp -O "${SSH_OPTS[@]}" -i "${WORK}/id_a" -P "$UBUNTU_PORT" \
    "$scp_src" "root@127.0.0.1:/tmp/gpustack-scp-test.txt" > /dev/null 2>&1 \
    && scp -O "${SSH_OPTS[@]}" -i "${WORK}/id_a" -P "$UBUNTU_PORT" \
      "root@127.0.0.1:/tmp/gpustack-scp-test.txt" "$scp_dst" > /dev/null 2>&1; then
    check "scp -O round trip is byte exact" "$(sha256_of "$scp_src")" "$(sha256_of "$scp_dst")"
  else
    # Ubuntu minimal image may lack /usr/bin/scp on the remote side; verify only when remote scp exists.
    if docker exec "$UBUNTU_C" sh -c 'command -v scp >/dev/null 2>&1'; then
      fail "scp -O round trip failed"
    else
      pass "scp -O skipped (remote workload image has no scp binary)"
    fi
  fi
fi
if command -v rsync > /dev/null 2>&1 && docker exec "$UBUNTU_C" sh -c 'command -v rsync >/dev/null 2>&1'; then
  rsync_src="${WORK}/rsync_src.txt"
  rsync_dst="${WORK}/rsync_dst.txt"
  printf 'gpustack-rsync-payload\n' > "$rsync_src"
  rsync_rsh="ssh ${SSH_OPTS[*]} -i ${WORK}/id_a -p ${UBUNTU_PORT}"
  if rsync -e "$rsync_rsh" "$rsync_src" "root@127.0.0.1:/tmp/gpustack-rsync-test.txt" > /dev/null 2>&1 \
    && rsync -e "$rsync_rsh" "root@127.0.0.1:/tmp/gpustack-rsync-test.txt" "$rsync_dst" > /dev/null 2>&1; then
    check "rsync round trip is byte exact" "$(sha256_of "$rsync_src")" "$(sha256_of "$rsync_dst")"
  else
    fail "rsync round trip failed"
  fi
fi

# Local TCP forwarding (-L) and Unix-domain socket forwarding (streamlocal).
docker exec -d "$UBUNTU_C" /bin/sh -c '
if command -v python3 >/dev/null 2>&1; then
  exec python3 -c "
import http.server, socketserver
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200); self.send_header(\"Content-Length\", \"9\"); self.end_headers(); self.wfile.write(b\"WORKLOAD!\")
    def log_message(self, *a): pass
socketserver.TCPServer((\"127.0.0.1\", 9000), H).serve_forever()
"
else
  exec perl -MIO::Socket::INET -e "
my \$s = IO::Socket::INET->new(LocalAddr=>\"127.0.0.1:9000\", Listen=>5, ReuseAddr=>1) or die \$!;
while (my \$c = \$s->accept) { <\$c>; print \$c \"HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\nWORKLOAD!\"; close \$c; }
"
fi
' > /dev/null 2>&1 || true

forward_port="$(free_local_port)"
ssh "${SSH_OPTS[@]}" -i "${WORK}/id_a" -p "$UBUNTU_PORT" -N \
  -L "127.0.0.1:${forward_port}:127.0.0.1:9000" root@127.0.0.1 > /dev/null 2>&1 &
FORWARD_PID=$!
if wait_for "TCP forward to reach workload listener" 20 forward_reaches_listener; then
  check_contains "TCP forward returns workload payload" "WORKLOAD!" "$forward_payload"
else
  fail "TCP forward did not reach workload listener"
fi
kill "$FORWARD_PID" > /dev/null 2>&1 || true
wait "$FORWARD_PID" 2> /dev/null || true
FORWARD_PID=""

docker exec -d "$UBUNTU_C" /bin/sh -c '
if command -v python3 >/dev/null 2>&1; then
  exec python3 -c "
import os, socket
p = \"/tmp/gpustack-stream.sock\"
if os.path.exists(p): os.unlink(p)
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.bind(p); s.listen(5)
while True:
    c, _ = s.accept()
    c.recv(1024)
    c.sendall(b\"HTTP/1.1 200 OK\r\nContent-Length: 8\r\n\r\nUNIX_OK!\")
    c.close()
"
else
  exec perl -MIO::Socket::UNIX -e "
my \$p = \"/tmp/gpustack-stream.sock\"; unlink \$p;
my \$s = IO::Socket::UNIX->new(Local=>\$p, Type=>SOCK_STREAM, Listen=>5) or die \$!;
while (my \$c = \$s->accept) { <\$c>; print \$c \"HTTP/1.1 200 OK\r\nContent-Length: 8\r\n\r\nUNIX_OK!\"; close \$c; }
"
fi
' > /dev/null 2>&1 || true

stream_port="$(free_local_port)"
ssh "${SSH_OPTS[@]}" -i "${WORK}/id_a" -p "$UBUNTU_PORT" -N \
  -L "127.0.0.1:${stream_port}:/tmp/gpustack-stream.sock" root@127.0.0.1 > /dev/null 2>&1 &
STREAM_PID=$!
if wait_for "streamlocal forward to reach unix socket listener" 20 streamlocal_reaches_listener; then
  check_contains "streamlocal forward returns unix payload" "UNIX_OK!" "$stream_payload"
else
  fail "streamlocal forward did not reach unix socket listener"
fi
kill "$STREAM_PID" > /dev/null 2>&1 || true
wait "$STREAM_PID" 2> /dev/null || true
STREAM_PID=""

# Atomic symlink swap hot-reloads authorized_keys with zero daemon restart.
ln -s "..data_b" "${auth_root}/..data_tmp"
if command -v python3 > /dev/null 2>&1; then
  python3 -c 'import os, sys; os.replace(sys.argv[1], sys.argv[2])' \
    "${auth_root}/..data_tmp" "${auth_root}/..data"
else
  mv -Tf "${auth_root}/..data_tmp" "${auth_root}/..data"
fi
old_rc=0
ssh "${SSH_OPTS[@]}" -i "${WORK}/id_a" -p "$UBUNTU_PORT" root@127.0.0.1 true > /dev/null 2>&1 || old_rc=$?
new_rc=0
ssh "${SSH_OPTS[@]}" -i "${WORK}/id_b" -p "$UBUNTU_PORT" root@127.0.0.1 true > /dev/null 2>&1 || new_rc=$?
check "atomic symlink swap revokes previous key" "nonzero" "$([ "$old_rc" -ne 0 ] && echo nonzero || echo zero)"
check "atomic symlink swap activates rotated key" "0" "$new_rc"

start_daemonize() {
  local ctr="$1"
  local label="$2"
  shift 2
  local rc=0 out=""
  out="$(docker exec "$ctr" /var/run/gpustack/ssh/gpustack-sshd serve --daemonize "$@" 2>&1)" || rc=$?
  check "${label} serve --daemonize exits 0" "0" "$rc"
  if [[ "$rc" -ne 0 ]]; then
    echo "  daemonize output (${label}): ${out}" >&2
  fi
}

echo
echo "== Alpine BusyBox-only workload (without setpriv/chroot) =="
docker run -d --name "$ALPINE_C" \
  -p 127.0.0.1::22 \
  -v "${STAGE_VOL}:/var/run/gpustack/ssh:ro" \
  -v "${auth_root}:/var/run/sshd-authorized-keys:ro" \
  -v "${WORK}/${MARKER_NAME}:${MARKER_PATH}:ro" \
  "$ALPINE_WORKLOAD" sleep 3600 > /dev/null
docker exec "$ALPINE_C" sh -c 'rm -f "$(command -v setpriv || true)" "$(command -v chroot || true)"' > /dev/null 2>&1 || true
start_daemonize "$ALPINE_C" "Alpine"

ALPINE_PORT="$(docker port "$ALPINE_C" 22/tcp 2> /dev/null | head -1 | sed 's/.*://')"
if ! wait_for "Alpine gpustack-sshd on ${ALPINE_PORT}" 15 port_accepts "$ALPINE_PORT"; then
  exit 1
fi
alpine_out="$(ssh "${SSH_OPTS[@]}" -i "${WORK}/id_b" -p "$ALPINE_PORT" root@127.0.0.1 \
  'cat /'"$MARKER_NAME"'; awk "/^(CapEff|CapBnd)/{print \$1, \$2}" /proc/self/status' 2>&1 || true)"
check_contains "Alpine BusyBox workload reads marker" "$MARKER_CONTENT" "$alpine_out"
check_contains "Alpine BusyBox session has empty CapEff" "CapEff: 0000000000000000" "$alpine_out"
check_contains "Alpine BusyBox session has empty CapBnd" "CapBnd: 0000000000000000" "$alpine_out"

echo
echo "== Shell-less (distroless-equivalent) workload =="
docker run -d --name "$SHELLLESS_C" \
  -p 127.0.0.1::22 \
  -v "${STAGE_VOL}:/var/run/gpustack/ssh:ro" \
  -v "${auth_root}:/var/run/sshd-authorized-keys:ro" \
  "$ALPINE_WORKLOAD" sleep 3600 > /dev/null
start_daemonize "$SHELLLESS_C" "shell-less"
docker exec "$SHELLLESS_C" sh -c 'rm -f /bin/sh /bin/ash /bin/bash /usr/bin/bash /bin/zsh /usr/bin/zsh' > /dev/null 2>&1 || true

SHELLLESS_PORT="$(docker port "$SHELLLESS_C" 22/tcp 2> /dev/null | head -1 | sed 's/.*://')"
if ! wait_for "shell-less gpustack-sshd on ${SHELLLESS_PORT}" 15 port_accepts "$SHELLLESS_PORT"; then
  exit 1
fi
shellless_rc=0
shellless_err="$(ssh "${SSH_OPTS[@]}" -i "${WORK}/id_b" -p "$SHELLLESS_PORT" root@127.0.0.1 'echo hi' 2>&1)" || shellless_rc=$?
check "shell-less exec fails cleanly" "nonzero" "$([ "$shellless_rc" -ne 0 ] && echo nonzero || echo zero)"
check_contains "shell-less exec reports missing shell" "no executable shell" "$shellless_err"

sftp_shellless_rc=0
printf 'put %s /tmp/shellless.bin\n' "$payload" > "${WORK}/sftp_shellless.txt"
sftp "${SSH_OPTS[@]}" -i "${WORK}/id_b" -P "$SHELLLESS_PORT" -b "${WORK}/sftp_shellless.txt" root@127.0.0.1 > /dev/null 2>&1 || sftp_shellless_rc=$?
check "SFTP still works on shell-less container" "0" "$sftp_shellless_rc"

echo
echo "== RDMA --keep-caps IPC_LOCK,SYS_RESOURCE and --privileged modes =="
docker run -d --name "$RDMA_C" \
  -p 127.0.0.1::22 \
  --cap-add IPC_LOCK \
  --cap-add SYS_RESOURCE \
  -v "${STAGE_VOL}:/var/run/gpustack/ssh:ro" \
  -v "${auth_root}:/var/run/sshd-authorized-keys:ro" \
  "$ALPINE_WORKLOAD" sleep 3600 > /dev/null
start_daemonize "$RDMA_C" "RDMA" --keep-caps IPC_LOCK,SYS_RESOURCE

RDMA_PORT="$(docker port "$RDMA_C" 22/tcp 2> /dev/null | head -1 | sed 's/.*://')"
if ! wait_for "RDMA gpustack-sshd on ${RDMA_PORT}" 15 port_accepts "$RDMA_PORT"; then
  exit 1
fi
rdma_caps="$(ssh "${SSH_OPTS[@]}" -i "${WORK}/id_b" -p "$RDMA_PORT" root@127.0.0.1 \
  'awk "/^(CapEff|CapBnd)/{print \$1, \$2}" /proc/self/status' 2>&1 || true)"
# IPC_LOCK (bit 14 = 0x4000) | SYS_RESOURCE (bit 24 = 0x01000000) = 0000000001004000.
check_contains "RDMA session retains only IPC_LOCK and SYS_RESOURCE in CapEff" "CapEff: 0000000001004000" "$rdma_caps"
check_contains "RDMA session retains only IPC_LOCK and SYS_RESOURCE in CapBnd" "CapBnd: 0000000001004000" "$rdma_caps"

docker run -d --name "$PRIV_C" \
  -p 127.0.0.1::22 \
  --privileged \
  -v "${STAGE_VOL}:/var/run/gpustack/ssh:ro" \
  -v "${auth_root}:/var/run/sshd-authorized-keys:ro" \
  "$ALPINE_WORKLOAD" sleep 3600 > /dev/null
start_daemonize "$PRIV_C" "privileged" --privileged

PRIV_PORT="$(docker port "$PRIV_C" 22/tcp 2> /dev/null | head -1 | sed 's/.*://')"
if ! wait_for "privileged gpustack-sshd on ${PRIV_PORT}" 15 port_accepts "$PRIV_PORT"; then
  exit 1
fi
priv_caps="$(ssh "${SSH_OPTS[@]}" -i "${WORK}/id_b" -p "$PRIV_PORT" root@127.0.0.1 \
  'awk "/^CapEff/{print \$2}" /proc/self/status' 2>&1 || true)"
check "privileged session retains non-zero capabilities" "nonzero" \
  "$([[ -n "$priv_caps" && "$priv_caps" != "0000000000000000" ]] && echo nonzero || echo zero)"

echo
echo "== Restricted PSA (--cap-drop ALL) and fail-closed (--cap-drop SETPCAP) =="
# (a) Container with --cap-drop ALL (and unprivileged port :2222): CAP_SETPCAP and CAP_SETGID
# are absent while CapBnd is already 0, so SSH must succeed with CapEff=0, CapBnd=0.
docker run -d --name "$DROPALL_C" \
  -p 127.0.0.1::2222 \
  --cap-drop ALL \
  -v "${STAGE_VOL}:/var/run/gpustack/ssh:ro" \
  -v "${auth_root}:/var/run/sshd-authorized-keys:ro" \
  "$ALPINE_WORKLOAD" sleep 3600 > /dev/null
start_daemonize "$DROPALL_C" "cap-drop ALL" --listen :2222

DROPALL_PORT="$(docker port "$DROPALL_C" 2222/tcp 2> /dev/null | head -1 | sed 's/.*://')"
if ! wait_for "cap-drop ALL gpustack-sshd on ${DROPALL_PORT}" 15 port_accepts "$DROPALL_PORT"; then
  exit 1
fi
dropall_caps="$(ssh "${SSH_OPTS[@]}" -i "${WORK}/id_b" -p "$DROPALL_PORT" root@127.0.0.1 \
  'awk "/^(CapEff|CapBnd)/{print \$1, \$2}" /proc/self/status' 2>&1 || true)"
check_contains "cap-drop ALL session succeeds with empty CapEff" "CapEff: 0000000000000000" "$dropall_caps"
check_contains "cap-drop ALL session succeeds with empty CapBnd" "CapBnd: 0000000000000000" "$dropall_caps"

# (b) Container with --cap-drop SETPCAP retaining default CapBnd bits: capdrop must fail closed.
docker run -d --name "$NOSETPCAP_C" \
  -p 127.0.0.1::22 \
  --cap-drop SETPCAP \
  -v "${STAGE_VOL}:/var/run/gpustack/ssh:ro" \
  -v "${auth_root}:/var/run/sshd-authorized-keys:ro" \
  "$ALPINE_WORKLOAD" sleep 3600 > /dev/null
start_daemonize "$NOSETPCAP_C" "cap-drop SETPCAP"

NOSETPCAP_PORT="$(docker port "$NOSETPCAP_C" 22/tcp 2> /dev/null | head -1 | sed 's/.*://')"
if ! wait_for "cap-drop SETPCAP gpustack-sshd on ${NOSETPCAP_PORT}" 15 port_accepts "$NOSETPCAP_PORT"; then
  exit 1
fi
nosetpcap_rc=0
nosetpcap_out="$(ssh "${SSH_OPTS[@]}" -i "${WORK}/id_b" -p "$NOSETPCAP_PORT" root@127.0.0.1 \
  'echo SHOULD_NOT_RUN' 2>&1)" || nosetpcap_rc=$?
check "cap-drop SETPCAP with non-empty CapBnd fails closed" "nonzero" "$([ "$nosetpcap_rc" -ne 0 ] && echo nonzero || echo zero)"
check_contains "cap-drop SETPCAP reports missing CAP_SETPCAP" "CAP_SETPCAP" "$nosetpcap_out"
check_not_contains "cap-drop SETPCAP does not run command" "SHOULD_NOT_RUN" "$nosetpcap_out"

echo
if [[ $fails -gt 0 ]]; then
  echo "SSH image contract FAILED: ${fails} case(s)"
  exit 1
fi
echo "SSH image contract passed"
