#!/usr/bin/env bash
# test-copy-dir.sh - offline contract tests for pack/gpustack-operator/rootfs/usr/bin/copy-dir.sh.
#
# Usage: bash pack/gpustack-operator/test-copy-dir.sh
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
copy_dir="${script_dir}/rootfs/usr/bin/copy-dir.sh"

if [[ ! -f "${copy_dir}" ]]; then
    echo "copy-dir.sh not found at ${copy_dir}" >&2
    exit 1
fi

work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

fails=0

pass() {
    printf 'PASS  %s\n' "$1"
}

fail() {
    printf 'FAIL  %s\n' "$1"
    fails=$((fails + 1))
}

assert_eq() {
    local desc="$1" want="$2" got="$3"
    if [[ "${want}" == "${got}" ]]; then
        pass "${desc}"
    else
        fail "${desc} (want [${want}], got [${got}])"
    fi
}

assert_file_eq() {
    local desc="$1" path="$2" want="$3"
    if [[ ! -f "${path}" ]]; then
        fail "${desc} (missing file: ${path})"
        return
    fi
    local got
    got="$(cat "${path}")"
    assert_eq "${desc}" "${want}" "${got}"
}

assert_absent() {
    local desc="$1" path="$2"
    if [[ ! -e "${path}" ]]; then
        pass "${desc}"
    else
        fail "${desc} (expected to be absent: ${path})"
    fi
}

sha256_of() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{ print $1 }'
    else
        shasum -a 256 "$1" | awk '{ print $1 }'
    fi
}

mtime_of() {
    if stat -c '%Y' "$1" >/dev/null 2>&1; then
        stat -c '%Y' "$1"
    else
        stat -f '%m' "$1"
    fi
}

write_file() {
    local path="$1" content="$2"
    mkdir -p "$(dirname "${path}")"
    printf '%s' "${content}" > "${path}"
}

# Case (a): Fresh staging copies model-transfer wheel, engine-sentinel, and vendor slicing libs.
echo "== (a) fresh staging =="
src_a="${work}/a/src"
dst_a="${work}/a/dst"
write_file "${src_a}/model-transfer/gpustack_model_transfer-0.1.0-py3-none-any.whl" "wheel-0.1.0"
write_file "${src_a}/engine-sentinel/sitecustomize.py" "# sentinel v1"
write_file "${src_a}/engine-sentinel/gpustack_engine_sentinel/observer.py" "V=1"
write_file "${src_a}/engine-sentinel/gpustack_engine_sentinel-0.1.0.dist-info/METADATA" "Version: 0.1.0"
write_file "${src_a}/nvidia/cuda-12/libvgpu.so" "libvgpu-cuda12"

"${BASH}" "${copy_dir}" "${src_a}" "${dst_a}"

assert_file_eq "stages model-transfer 0.1.0 wheel" \
    "${dst_a}/model-transfer/gpustack_model_transfer-0.1.0-py3-none-any.whl" "wheel-0.1.0"
assert_file_eq "stages engine-sentinel sitecustomize.py" \
    "${dst_a}/engine-sentinel/sitecustomize.py" "# sentinel v1"
assert_file_eq "stages engine-sentinel observer.py" \
    "${dst_a}/engine-sentinel/gpustack_engine_sentinel/observer.py" "V=1"
assert_file_eq "stages vendor slicing lib" \
    "${dst_a}/nvidia/cuda-12/libvgpu.so" "libvgpu-cuda12"

# Case (b): Idempotency keeps checksums and timestamps intact and leaves no temp files.
echo "== (b) idempotency =="
whl_dst="${dst_a}/model-transfer/gpustack_model_transfer-0.1.0-py3-none-any.whl"
sum_before="$(sha256_of "${whl_dst}")"
touch -t 202001010000 "${whl_dst}"
mtime_before="$(mtime_of "${whl_dst}")"

"${BASH}" "${copy_dir}" "${src_a}" "${dst_a}"

sum_after="$(sha256_of "${whl_dst}")"
mtime_after="$(mtime_of "${whl_dst}")"
leftover_temps="$(find "${dst_a}" -type f -name '.*.stage-*')"
assert_eq "idempotent re-run preserves wheel checksum" "${sum_before}" "${sum_after}"
assert_eq "idempotent re-run skips rewrite and preserves mtime" "${mtime_before}" "${mtime_after}"
assert_eq "idempotent re-run leaves no stage temp files" "" "${leftover_temps}"

# Case (c): Version bump prunes old wheel while leaving engine-sentinel and nvidia untouched.
echo "== (c) version bump pruning =="
src_c="${work}/c/src"
write_file "${src_c}/model-transfer/gpustack_model_transfer-0.2.0-py3-none-any.whl" "wheel-0.2.0"
write_file "${src_c}/engine-sentinel/sitecustomize.py" "# sentinel v1"
write_file "${src_c}/engine-sentinel/gpustack_engine_sentinel/observer.py" "V=1"
write_file "${src_c}/engine-sentinel/gpustack_engine_sentinel-0.1.0.dist-info/METADATA" "Version: 0.1.0"
write_file "${src_c}/nvidia/cuda-12/libvgpu.so" "libvgpu-cuda12"
write_file "${dst_a}/model-transfer/stale-subdir/old-artifact.whl" "stale-nested"

out_c="$("${BASH}" "${copy_dir}" "${src_c}" "${dst_a}" 2>&1)"
assert_eq "staging operator lib tree with model-transfer emits no warning" "" "${out_c}"

assert_file_eq "stages new model-transfer 0.2.0 wheel" \
    "${dst_a}/model-transfer/gpustack_model_transfer-0.2.0-py3-none-any.whl" "wheel-0.2.0"
assert_absent "prunes old model-transfer 0.1.0 wheel" \
    "${dst_a}/model-transfer/gpustack_model_transfer-0.1.0-py3-none-any.whl"
assert_absent "prunes stale nested file under model-transfer" \
    "${dst_a}/model-transfer/stale-subdir/old-artifact.whl"
assert_absent "prunes stale empty subdir under model-transfer" \
    "${dst_a}/model-transfer/stale-subdir"
assert_file_eq "keeps engine-sentinel intact during wheel upgrade" \
    "${dst_a}/engine-sentinel/sitecustomize.py" "# sentinel v1"
assert_file_eq "keeps vendor slicing lib intact during wheel upgrade" \
    "${dst_a}/nvidia/cuda-12/libvgpu.so" "libvgpu-cuda12"

# Case (d): Scoped pruning safety across disjoint source trees.
echo "== (d) scoped pruning safety =="
src_d1="${work}/d/src-no-transfer"
write_file "${src_d1}/engine-sentinel/sitecustomize.py" "# sentinel v2"
write_file "${src_d1}/engine-sentinel/gpustack_engine_sentinel/observer.py" "V=2"
write_file "${src_d1}/engine-sentinel/gpustack_engine_sentinel-0.2.0.dist-info/METADATA" "Version: 0.2.0"

warn_d1="$("${BASH}" "${copy_dir}" "${src_d1}" "${dst_a}" 2>&1)"

if [[ "${warn_d1}" == *"model-transfer is absent"* ]]; then
    pass "staging operator lib tree without model-transfer warns on stderr"
else
    fail "staging operator lib tree without model-transfer warns on stderr" "expected warning, got '${warn_d1}'"
fi
assert_file_eq "staging without model-transfer preserves existing wheel" \
    "${dst_a}/model-transfer/gpustack_model_transfer-0.2.0-py3-none-any.whl" "wheel-0.2.0"
assert_file_eq "staging without model-transfer preserves vendor slicing lib" \
    "${dst_a}/nvidia/cuda-12/libvgpu.so" "libvgpu-cuda12"

src_d2="${work}/d/src-only-transfer"
write_file "${src_d2}/model-transfer/gpustack_model_transfer-0.3.0-py3-none-any.whl" "wheel-0.3.0"

"${BASH}" "${copy_dir}" "${src_d2}" "${dst_a}"

assert_file_eq "staging only model-transfer updates wheel to 0.3.0" \
    "${dst_a}/model-transfer/gpustack_model_transfer-0.3.0-py3-none-any.whl" "wheel-0.3.0"
assert_absent "staging only model-transfer prunes 0.2.0 wheel" \
    "${dst_a}/model-transfer/gpustack_model_transfer-0.2.0-py3-none-any.whl"
assert_file_eq "staging only model-transfer preserves engine-sentinel" \
    "${dst_a}/engine-sentinel/gpustack_engine_sentinel/observer.py" "V=2"
assert_file_eq "staging only model-transfer preserves vendor slicing lib" \
    "${dst_a}/nvidia/cuda-12/libvgpu.so" "libvgpu-cuda12"

# Case (e): Orphan temp file cleanup.
echo "== (e) orphan temp file cleanup =="
write_file "${dst_a}/model-transfer/.gpustack_model_transfer-0.3.0-py3-none-any.whl.stage-old" "orphan"
write_file "${dst_a}/nvidia/cuda-12/.libvgpu.so.stage-old" "orphan"

"${BASH}" "${copy_dir}" "${src_d2}" "${dst_a}"

assert_absent "cleans orphan stage temp file under model-transfer" \
    "${dst_a}/model-transfer/.gpustack_model_transfer-0.3.0-py3-none-any.whl.stage-old"
assert_absent "cleans orphan stage temp file under vendor dir" \
    "${dst_a}/nvidia/cuda-12/.libvgpu.so.stage-old"

# Case (f): engine-sentinel pruning still removes stale files and stale __pycache__ dirs.
echo "== (f) engine-sentinel pruning =="
src_f="${work}/f/src"
dst_f="${work}/f/dst"
write_file "${src_f}/engine-sentinel/sitecustomize.py" "# sentinel v3"
write_file "${src_f}/engine-sentinel/gpustack_engine_sentinel/observer.py" "V=3"
write_file "${src_f}/engine-sentinel/gpustack_engine_sentinel-0.3.0.dist-info/METADATA" "Version: 0.3.0"

write_file "${dst_f}/engine-sentinel/sitecustomize.py" "# sentinel v2"
write_file "${dst_f}/engine-sentinel/gpustack_engine_sentinel/legacy.py" "OLD=True"
write_file "${dst_f}/engine-sentinel/gpustack_engine_sentinel/__pycache__/legacy.cpython-312.pyc" "pyc"
write_file "${dst_f}/engine-sentinel/gpustack_engine_sentinel-0.2.0.dist-info/METADATA" "Version: 0.2.0"

"${BASH}" "${copy_dir}" "${src_f}" "${dst_f}"

assert_file_eq "updates engine-sentinel observer.py" \
    "${dst_f}/engine-sentinel/gpustack_engine_sentinel/observer.py" "V=3"
assert_absent "prunes stale module under engine-sentinel" \
    "${dst_f}/engine-sentinel/gpustack_engine_sentinel/legacy.py"
assert_absent "prunes stale __pycache__/*.pyc under engine-sentinel" \
    "${dst_f}/engine-sentinel/gpustack_engine_sentinel/__pycache__/legacy.cpython-312.pyc"
assert_absent "prunes empty __pycache__ directory under engine-sentinel" \
    "${dst_f}/engine-sentinel/gpustack_engine_sentinel/__pycache__"
assert_absent "prunes stale .dist-info directory under engine-sentinel" \
    "${dst_f}/engine-sentinel/gpustack_engine_sentinel-0.2.0.dist-info"

# Case (g): direct model-transfer directory invocation (fallback stage-libs) prunes stale
# wheels on upgrades/rollbacks without unlinking .copy-dir.lock.
echo "== (g) direct model-transfer invocation and lock preservation =="
src_g1="${work}/g/v2/model-transfer"
src_g2="${work}/g/v1/model-transfer"
dst_g="${work}/g/dst/model-transfer"
write_file "${src_g1}/gpustack_model_transfer-0.2.0-py3-none-any.whl" "wheel-0.2.0"
write_file "${src_g2}/gpustack_model_transfer-0.1.0-py3-none-any.whl" "wheel-0.1.0"
write_file "${dst_g}/.copy-dir.lock" "lock-sentinel"

"${BASH}" "${copy_dir}" "${src_g1}" "${dst_g}"

assert_file_eq "direct invocation stages 0.2.0 wheel" \
    "${dst_g}/gpustack_model_transfer-0.2.0-py3-none-any.whl" "wheel-0.2.0"
assert_file_eq "direct invocation preserves .copy-dir.lock" \
    "${dst_g}/.copy-dir.lock" "lock-sentinel"

"${BASH}" "${copy_dir}" "${src_g2}" "${dst_g}"

assert_file_eq "direct rollback stages 0.1.0 wheel" \
    "${dst_g}/gpustack_model_transfer-0.1.0-py3-none-any.whl" "wheel-0.1.0"
assert_absent "direct rollback prunes stale 0.2.0 wheel" \
    "${dst_g}/gpustack_model_transfer-0.2.0-py3-none-any.whl"
assert_file_eq "direct rollback preserves .copy-dir.lock" \
    "${dst_g}/.copy-dir.lock" "lock-sentinel"

echo
if [[ ${fails} -gt 0 ]]; then
    echo "copy-dir tests FAILED: ${fails} assertion(s)"
    exit 1
fi
echo "copy-dir tests passed"
