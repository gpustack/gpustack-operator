#!/usr/bin/env bash
#
# build-libvnpu.sh <src-dir> <out-dir>
#
# Build the vcann-rt logical-slicing runtime (libvruntime.so + enpu-monitor) inside a
# CANN base image. <src-dir> is the vcann-rt source tree (the Dockerfile stage clones
# ubs-virt and passes its ubs-virt-enpu/vcann-rt subdir), and sibling ../common is
# staged alongside vcann-rt when present. The stage must also bind-mount
# external/ascend/vcann-rt at /vcann-rt-patches, whose *.patch files are
# applied to a copy of that tree before the build; the build products are installed
# under:
#   <out-dir>/lib/libvruntime.so
#   <out-dir>/tools/enpu-monitor
#
# This script is a build-time asset only; it is never shipped into the final image.
#
set -exo pipefail

src="${1:?usage: build-libvnpu.sh <src-dir> <out-dir>}"
out="${2:?usage: build-libvnpu.sh <src-dir> <out-dir>}"

# CANN toolkit path (the base image already exports ASCEND_HOME_PATH; be defensive).
export ASCEND_HOME_PATH="${ASCEND_HOME_PATH:-/usr/local/Ascend/ascend-toolkit/latest}"

# Copy the source (and sibling ../common when present) into a writable work dir.
work_root="/tmp/ubs-virt-enpu"
work="${work_root}/vcann-rt"
rm -rf "${work_root}"
mkdir -p "${work}"
cp -r "${src}/." "${work}/"
common_src="$(dirname "${src}")/common"
if [ -d "${common_src}" ]; then
    mkdir -p "${work_root}/common"
    cp -r "${common_src}/." "${work_root}/common/"
fi
cd "${work}"

# Apply GPUStack's vendored patches to the pinned upstream source. The build stage
# bind-mounts them here; the work copy above carries no .git, so the tool is `patch`,
# not `git apply`. A missing mount or a rejected hunk aborts the build on purpose:
# silently building an unpatched libvruntime.so would drop the npu-smi slice view
# without anything failing.
patches_dir="/vcann-rt-patches"
patches=("${patches_dir}"/*.patch)
if [ ! -d "${patches_dir}" ] || [ ! -f "${patches[0]}" ]; then
    echo "[ERROR] no vendored patches under ${patches_dir}: the build stage must bind-mount pack/gpustack-operator/external/ascend/vcann-rt there." >&2
    exit 1
fi
for p in "${patches[@]}"; do
    patch -p1 --batch --forward <"${p}"
done

# Upstream securec.cmake (since ubs-virt 3df4f28) searches default system paths for
# libboundscheck.so, which Ubuntu CANN build and workload images do not ship. Resolve
# CANN's own securec.h and libc_sec.so as a matched pair from a single prefix so the
# built artifacts keep NEEDED libc_sec.so and avoid picking device/devlib/stub copies.
c_sec_include=""
c_sec_library=""
for prefix in \
    "${ASCEND_HOME_PATH}" \
    "${ASCEND_HOME_PATH}/runtime" \
    "/usr"; do
    [ -f "${prefix}/include/securec.h" ] || continue
    for lib in \
        "${prefix}/lib64/libc_sec.so" \
        "${prefix}"/lib/*/libc_sec.so; do
        if [ -f "${lib}" ]; then
            c_sec_include="${prefix}/include"
            c_sec_library="${lib}"
            break 2
        fi
    done
done
if [ -z "${c_sec_library}" ] && [ -d "${ASCEND_HOME_PATH}" ]; then
    # Fallback for alternative CANN layouts: locate host libc_sec.so (excluding
    # device/devlib/stub trees) and require its sibling ../include/securec.h.
    while IFS= read -r lib; do
        prefix="$(dirname "$(dirname "${lib}")")"
        if [ -f "${prefix}/include/securec.h" ]; then
            c_sec_include="${prefix}/include"
            c_sec_library="${lib}"
            break
        fi
    done < <(find -L "${ASCEND_HOME_PATH}" -maxdepth 4 \
        -name 'libc_sec.so' \
        ! -path '*/devlib/*' ! -path '*/device/*' ! -path '*/stub*' \
        -print 2>/dev/null | sort)
fi
if [ -z "${c_sec_include}" ] || [ -z "${c_sec_library}" ]; then
    echo "[ERROR] matched securec.h and libc_sec.so pair not found under ${ASCEND_HOME_PATH} or /usr (include + lib64/lib/*)." >&2
    exit 1
fi

# Upstream vcann-rt (since ubs-virt 3df4f28) dropped -ldcmi and CANN toolkit link
# dependencies and loads libdcmi.so via dlopen at runtime (../common/src/enpu_dcmi.c).
# Invoke cmake directly rather than make_build.sh so the C_SEC_BOUNDSCHECK_* cache
# variables bind libc_sec.so instead of searching for libboundscheck.so. At commit
# 6815d64e, upstream make_build.sh runs bare `cmake ..` + `make -j $(nproc)` with no
# extra flags; CMakeLists.txt sets -O2 and hardening options via SECURE_COMPILE_OPTIONS.
export LDFLAGS="-Wl,--allow-shlib-undefined ${LDFLAGS:-}"

mkdir -p "${work}/build"
cd "${work}/build"
cmake .. \
    -DC_SEC_BOUNDSCHECK_INCLUDE="${c_sec_include}" \
    -DC_SEC_BOUNDSCHECK_LIBRARY="${c_sec_library}"
make -j "$(nproc)"

mkdir -p "${out}/lib" "${out}/tools"
install -m 0644 "${work}/build/libvruntime.so" "${out}/lib/libvruntime.so"
install -m 0755 "${work}/build/enpu-monitor" "${out}/tools/enpu-monitor"
ls -la "${out}/lib/libvruntime.so" "${out}/tools/enpu-monitor"
