# GPUStack Operator, bundled charts, tools and accelerator preload libraries.
# Build target: gpustack (default final stage); the other stages build inputs.
# Platforms: linux/amd64 and linux/arm64.
# Run from the repository root:
#   PACKAGE_ARCH=amd64 PACKAGE_TAG=dev make package gpustack-operator
# Set PACKAGE_NAMESPACE to select the image namespace; PACKAGE_PUSH=true publishes.
# VERSION sets the operator version embedded by the packaging script.

ARG GO_VERSION="1.27.3"
ARG SKOPEO_VERSION="1.25.2"
ARG HELM_VERSION="3.21.4"
ARG VALS_VERSION="0.54.0"
ARG KUSTOMIZE_VERSION="5.8.3"
ARG YTT_VERSION="0.56.0"
ARG KUBECTL_VERSION="1.36.8"
ARG GPUSTACK_DATA_DIR="/var/lib/gpustack"
ARG GPUSTACK_CONF_DIR="/etc/gpustack"
ARG GPUSTACK_CHARTS_DIR="${GPUSTACK_CONF_DIR}/charts"
ARG GPUSTACK_LIB_DIR="${GPUSTACK_CONF_DIR}/lib"
ARG UBUNTU_IMAGE="ubuntu:24.04@sha256:c4a8d5503dfb2a3eb8ab5f807da5bc69a85730fb49b5cfca2330194ebcc41c7b"

# Logical-slicing preload-library sources, cloned inline per build stage at a pinned
# commit (no git submodule). Bump the commit to update; the ARG busts the build cache.
ARG LIB_UBS_VIRT_ENPU_COMMIT="6815d64e407c740307d9ab9ea25a211d2c1722a0"
ARG LIB_HAMI_CORE_COMMIT="98700e0300d8f975b0280ac11be20b02f0c54096"

# Intel Level Zero user-space runtime libraries bundled on amd64 for discrete XPU detection.
ARG INTEL_COMPUTE_RUNTIME_VERSION="26.40.40196.8"
ARG INTEL_COMPUTE_RUNTIME_DEB="libze-intel-gpu1_26.40.40196.8-0_amd64.deb"
ARG INTEL_COMPUTE_RUNTIME_SHA256="d9c86b2bb195baea6936c2708846cd1fceeadc39bc5e167f728858a5ca6fb86e"
ARG INTEL_GMMLIB_VERSION="22.10.2"
ARG INTEL_GMMLIB_DEB="libigdgmm12_22.10.2_amd64.deb"
ARG INTEL_GMMLIB_SHA256="053fceadb84a1d2f9a30a0d1bc9b16424b3f1a90cc49900fcd80aadcf25c8a4d"
ARG INTEL_LEVEL_ZERO_VERSION="1.35.0"
ARG INTEL_LEVEL_ZERO_DEB="libze1_1.35.0+u24.04_amd64.deb"
ARG INTEL_LEVEL_ZERO_SHA256="8420f4fd710a44bed054afad2f7e0fbc408d8b3e266a2b5464bd4ab71a0dfcf3"

# =============================================================================
# Stage: tools
# Download static-linked CLI binaries into
# /out so the final image never has to install aria2/xz-utils.
# =============================================================================
FROM ${UBUNTU_IMAGE} AS tools
SHELL ["/bin/bash", "-c"]

ARG TARGETOS
ARG TARGETARCH

ENV DEBIAN_FRONTEND=noninteractive

RUN <<EOF
    set -exo pipefail
    apt-get update -y
    apt-get install -y --no-install-recommends ca-certificates aria2
    rm -rf /var/lib/apt/lists/*
    mkdir -p /out/bin
EOF

ARG HELM_VERSION
RUN <<EOF
    set -exo pipefail
    aria2c -x $(nproc) -s $(nproc) -c -o /tmp/helm.tar.gz "https://get.helm.sh/helm-v${HELM_VERSION}-${TARGETOS}-${TARGETARCH}.tar.gz"
    tar -xzf /tmp/helm.tar.gz --directory /out/bin/ ${TARGETOS}-${TARGETARCH}/helm --no-same-owner --strip-components=1
    chmod a+x /out/bin/helm
    rm -f /tmp/helm.tar.gz
EOF

ARG VALS_VERSION
RUN <<EOF
    set -exo pipefail
    aria2c -x $(nproc) -s $(nproc) -c -o /tmp/vals.tar.gz "https://github.com/helmfile/vals/releases/download/v${VALS_VERSION}/vals_${VALS_VERSION}_${TARGETOS}_${TARGETARCH}.tar.gz"
    tar -xzf /tmp/vals.tar.gz --directory /out/bin/ vals --no-same-owner
    chmod a+x /out/bin/vals
    rm -f /tmp/vals.tar.gz
EOF

ARG KUSTOMIZE_VERSION
RUN <<EOF
    set -exo pipefail
    aria2c -x $(nproc) -s $(nproc) -c -o /tmp/kustomize.tar.gz "https://github.com/kubernetes-sigs/kustomize/releases/download/kustomize%2Fv${KUSTOMIZE_VERSION}/kustomize_v${KUSTOMIZE_VERSION}_${TARGETOS}_${TARGETARCH}.tar.gz"
    tar -xzf /tmp/kustomize.tar.gz --directory /out/bin/ kustomize --no-same-owner
    chmod a+x /out/bin/kustomize
    rm -f /tmp/kustomize.tar.gz
EOF

ARG YTT_VERSION
RUN <<EOF
    set -exo pipefail
    aria2c -x $(nproc) -s $(nproc) -c -o /out/bin/ytt "https://github.com/carvel-dev/ytt/releases/download/v${YTT_VERSION}/ytt-${TARGETOS}-${TARGETARCH}"
    chmod a+x /out/bin/ytt
EOF

ARG KUBECTL_VERSION
RUN <<EOF
    set -exo pipefail
    aria2c -x $(nproc) -s $(nproc) -c -o /out/bin/kubectl "https://dl.k8s.io/release/v${KUBECTL_VERSION}/bin/${TARGETOS}/${TARGETARCH}/kubectl"
    chmod a+x /out/bin/kubectl
EOF

# =============================================================================
# Stage: builder
# Build skopeo and gpustack-operator from source. Uses the official
# golang:<version>-bookworm image (Debian 12 ships glibc 2.36, which is older
# than Ubuntu 24.04's 2.39 — so the resulting binaries link against symbols
# the runtime image still provides).
# =============================================================================
FROM golang:${GO_VERSION}-bookworm AS builder
SHELL ["/bin/bash", "-c"]

ARG TARGETPLATFORM
ARG TARGETOS
ARG TARGETARCH
ARG BUILDPLATFORM

ENV DEBIAN_FRONTEND=noninteractive \
    GOPROXY="https://proxy.golang.org,direct" \
    GOCACHE="/root/.cache/go-build" \
    GOMODCACHE="/go/pkg/mod"

RUN <<EOF
    # Build deps
    set -exo pipefail
    apt-get update -y
    apt-get install -y --no-install-recommends \
        ca-certificates curl git git-lfs \
        build-essential binutils pkg-config python3 python3-packaging \
        unzip file \
        libgpgme-dev libassuan-dev libbtrfs-dev libdrm-dev
    rm -rf /var/lib/apt/lists/*
    mkdir -p /out/bin
EOF

# Build skopeo

ARG SKOPEO_VERSION

RUN --mount=type=cache,target=/root/.cache/go-build,sharing=locked \
    --mount=type=cache,target=/go/pkg/mod,sharing=locked <<EOF
    # Skopeo
    set -exo pipefail

    # Download
    # The project moved from containers/skopeo to podman-container-tools/skopeo, and its
    # module path moved with it to go.podman.io/skopeo. The old URL still resolves through a
    # rename redirect, but the clone names where the tag actually lives.
    git -C /tmp clone --recursive --shallow-submodules \
        --depth 1 --branch v${SKOPEO_VERSION} --single-branch \
        https://github.com/podman-container-tools/skopeo.git skopeo

    # Build and install
    # The Makefile exports GOPROXY itself, which would drop the ",direct" fallback the image
    # sets, so that line is removed and the image's proxy stays in charge. The export is still
    # present in the selected source, so the removal still applies to it.
    pushd /tmp/skopeo \
        && sed -i "/export GOPROXY=.*/d" Makefile \
        && make vendor \
        && DISABLE_DOCS=1 PREFIX=/out make install-binary
    popd

    # Review
    /out/bin/skopeo --version

    # Cleanup
    rm -rf /tmp/skopeo
EOF

# Build gpustack-operator

ARG GPUSTACK_WORKSPACE="/usr/local/go/src/gpustack.ai/gpustack"
ARG GPUSTACK_GIT_COMMIT
ARG GPUSTACK_GIT_VERSION
# Optional ("true" or "false"): set to "false" to run 'make build' instead of 'make ci'.
ARG GPUSTACK_BUILD_CI

RUN --mount=type=cache,target=/root/.cache/go-build,sharing=locked \
    --mount=type=cache,target=/go/pkg/mod,sharing=locked \
    --mount=type=bind,target=${GPUSTACK_WORKSPACE},rw \
    --mount=type=cache,target=${GPUSTACK_WORKSPACE}/.sbin,sharing=locked <<EOF
    # Build
    set -exo pipefail
    echo "GPUSTACK_GIT_COMMIT=${GPUSTACK_GIT_COMMIT}"
    echo "GPUSTACK_GIT_VERSION=${GPUSTACK_GIT_VERSION}"
    case "${GPUSTACK_BUILD_CI:-}" in
      "" | "true" | "false") ;;
      *)
        echo "invalid GPUSTACK_BUILD_CI=${GPUSTACK_BUILD_CI}: expected empty, true, or false" >&2
        exit 1
        ;;
    esac

    # Stamp the version deterministically from the build-arg (set by hack/package.sh / CI from the git
    # tag), so the builder cache key tracks the VERSION — not just the commit — and a release tag on an
    # already-built commit cannot serve a stale binary. Empty falls back to in-container git detection.
    if [[ -n "${GPUSTACK_GIT_VERSION}" ]]; then
        export VERSION="${GPUSTACK_GIT_VERSION}"
    fi

    # Stamp the commit from the build-arg too. In-container git detection cannot supply it from a
    # worktree checkout — .git points outside the build context — and an unstamped binary defeats
    # every check that asks which revision is running.
    if [[ -n "${GPUSTACK_GIT_COMMIT}" ]]; then
        export COMMIT="${GPUSTACK_GIT_COMMIT}"
    fi

    # Link staging modules under GOROOT/src for legacy lookups.
    for dir in $(find ${GPUSTACK_WORKSPACE}/staging -mindepth 1 -maxdepth 1 -type d); do
        target="$(go env GOROOT)/src/$(basename ${dir})"
        ln -sfn ${dir} ${target}
    done

    # Build
    CI="true"
    if [[ "${GPUSTACK_BUILD_CI}" == "false" ]] || [[ "${BUILDPLATFORM}" != "${TARGETPLATFORM}" ]] || [[ ! -d "${GPUSTACK_WORKSPACE}/.git" ]]; then
      CI="false"
    fi
    export BUILD_OS=${TARGETOS}
    export BUILD_ARCH=${TARGETARCH}
    export LINT_DIRTY=${CI}
    # Lets the .agents shell check tell this build from a host whose git broke: from a worktree
    # checkout the context carries .git but not the gitdir it points at, and only here is that a
    # reason to skip rather than a failure. hack/check/agents-shell.sh states why.
    export GPUSTACK_IMAGE_BUILD="true"
    pushd ${GPUSTACK_WORKSPACE}
    if [[ "${CI}" == "true" ]]; then
        make ci
    else
        make build
    fi
    cp ${GPUSTACK_WORKSPACE}/.dist/build/gpustack-operator /out/bin/gpustack-operator
    cp ${GPUSTACK_WORKSPACE}/.dist/build/gpustack-forge-step /out/bin/gpustack-forge-step
    popd

    # Review
    /out/bin/gpustack-operator --version
    /out/bin/gpustack-forge-step --version
EOF

# Stage pure-Python gpustack-engine-sentinel unpacked with PEP 376 .dist-info metadata
# (version locked to GPUSTACK_GIT_VERSION) and sitecustomize.py so device-manager copies it
# atomically into /var/lib/gpustack/operator/lib/engine-sentinel.
RUN --mount=type=bind,src=engine-sentinel/python,target=/tmp/engine-sentinel-src,ro <<EOF
    set -exo pipefail
    python3 -B /tmp/engine-sentinel-src/stage_build.py \
        --output-dir /out/engine-sentinel \
        --version "${GPUSTACK_GIT_VERSION}"
    ls -la /out/engine-sentinel/
EOF

# =============================================================================
# Stage: wheel-model-transfer
# Build the universal pure-Python gpustack_model_transfer wheel locked to
# GPUSTACK_GIT_VERSION so device-manager stages it onto the host for offline
# ModelExpress use without requiring model-transfer DaemonSets.
# =============================================================================
FROM --platform=${BUILDPLATFORM} ${UBUNTU_IMAGE} AS wheel-model-transfer
SHELL ["/bin/bash", "-c"]

ARG GPUSTACK_GIT_VERSION="0.0.0"
ENV DEBIAN_FRONTEND=noninteractive

RUN <<EOF
    set -exo pipefail
    apt-get update -y
    apt-get install -y --no-install-recommends \
        ca-certificates python3 python3-pip \
        python3-hatchling python3-hatch-vcs python3-packaging
    rm -rf /var/lib/apt/lists/*
EOF

RUN --mount=type=bind,src=model-transfer/python,target=/tmp/model-transfer-src,ro <<EOF
    set -exo pipefail
    mkdir -p /build/model-transfer/python
    cp /tmp/model-transfer-src/pyproject.toml \
        /tmp/model-transfer-src/hatch.toml \
        /tmp/model-transfer-src/README.md \
        /tmp/model-transfer-src/LICENSE \
        /tmp/model-transfer-src/gpustack_model_transfer_autoload.pth \
        /build/model-transfer/python/
    cp -r /tmp/model-transfer-src/gpustack_model_transfer /build/model-transfer/python/
    cd /build/model-transfer/python
    version="$(python3 -c '
import sys
from packaging.version import InvalidVersion, Version
try:
    print(Version(sys.argv[1]))
except InvalidVersion:
    print("warning: GPUSTACK_GIT_VERSION is not a Python package version; "
          "using 0.0.0 for the SDK wheel", file=sys.stderr)
    print("0.0.0")
' "${GPUSTACK_GIT_VERSION}")"
    export SETUPTOOLS_SCM_PRETEND_VERSION="${version}"
    export SETUPTOOLS_SCM_PRETEND_VERSION_FOR_GPUSTACK_MODEL_TRANSFER="${version}"
    export PIP_BREAK_SYSTEM_PACKAGES=1
    python3 -m pip wheel --no-deps --no-build-isolation --wheel-dir /out/wheels .
    test -n "$(ls /out/wheels/gpustack_model_transfer-*-py3-none-any.whl 2>/dev/null)"
    chmod 0644 /out/wheels/*.whl
    ls -la /out/wheels/
    rm -rf /build/model-transfer
EOF

# =============================================================================
# Stages: xbuild-ascend-cann-* (Ascend logical-slicing)
# Build the vcann-rt runtime (libvruntime.so + enpu-monitor) once per CANN/family
# target against the matching quay.io/ascend/cann base image. Each stage installs
# its products under /out/{lib,tools}; the final image copies them into
# ${GPUSTACK_LIB_DIR}/ascend/cann-<major>-<family>. libdcmi.so is loaded via
# runtime dlopen (no link-time stub), while build-libvnpu.sh passes CANN's
# securec.h and libc_sec.so to CMake so artifacts stay compatible with CANN images.
# =============================================================================
FROM quay.io/ascend/cann:8.5.0-910b-ubuntu22.04-py3.11 AS xbuild-ascend-cann-8-910b
ARG LIB_UBS_VIRT_ENPU_COMMIT
RUN --mount=type=bind,src=pack/gpustack-operator/external/ascend/build-libvnpu.sh,target=/build-libvnpu.sh \
    --mount=type=bind,src=pack/gpustack-operator/external/ascend/vcann-rt,target=/vcann-rt-patches <<EOF
    set -exo pipefail
    command -v git >/dev/null 2>&1 && command -v patch >/dev/null 2>&1 || { apt-get update -y && apt-get install -y --no-install-recommends git patch ca-certificates && rm -rf /var/lib/apt/lists/*; }
    rm -rf /tmp/ubs-virt && git init -q /tmp/ubs-virt && cd /tmp/ubs-virt
    git remote add origin https://gitcode.com/openeuler/ubs-virt.git
    git fetch --depth 1 origin "${LIB_UBS_VIRT_ENPU_COMMIT}" || git fetch origin
    git checkout -q "${LIB_UBS_VIRT_ENPU_COMMIT}"
    bash /build-libvnpu.sh /tmp/ubs-virt/ubs-virt-enpu/vcann-rt /out
EOF

FROM quay.io/ascend/cann:8.5.0-a3-ubuntu22.04-py3.11 AS xbuild-ascend-cann-8-910c
ARG LIB_UBS_VIRT_ENPU_COMMIT
RUN --mount=type=bind,src=pack/gpustack-operator/external/ascend/build-libvnpu.sh,target=/build-libvnpu.sh \
    --mount=type=bind,src=pack/gpustack-operator/external/ascend/vcann-rt,target=/vcann-rt-patches <<EOF
    set -exo pipefail
    command -v git >/dev/null 2>&1 && command -v patch >/dev/null 2>&1 || { apt-get update -y && apt-get install -y --no-install-recommends git patch ca-certificates && rm -rf /var/lib/apt/lists/*; }
    rm -rf /tmp/ubs-virt && git init -q /tmp/ubs-virt && cd /tmp/ubs-virt
    git remote add origin https://gitcode.com/openeuler/ubs-virt.git
    git fetch --depth 1 origin "${LIB_UBS_VIRT_ENPU_COMMIT}" || git fetch origin
    git checkout -q "${LIB_UBS_VIRT_ENPU_COMMIT}"
    bash /build-libvnpu.sh /tmp/ubs-virt/ubs-virt-enpu/vcann-rt /out
EOF

FROM quay.io/ascend/cann:9.1.0-910b-ubuntu22.04-py3.12 AS xbuild-ascend-cann-9-910b
ARG LIB_UBS_VIRT_ENPU_COMMIT
RUN --mount=type=bind,src=pack/gpustack-operator/external/ascend/build-libvnpu.sh,target=/build-libvnpu.sh \
    --mount=type=bind,src=pack/gpustack-operator/external/ascend/vcann-rt,target=/vcann-rt-patches <<EOF
    set -exo pipefail
    command -v git >/dev/null 2>&1 && command -v patch >/dev/null 2>&1 || { apt-get update -y && apt-get install -y --no-install-recommends git patch ca-certificates && rm -rf /var/lib/apt/lists/*; }
    rm -rf /tmp/ubs-virt && git init -q /tmp/ubs-virt && cd /tmp/ubs-virt
    git remote add origin https://gitcode.com/openeuler/ubs-virt.git
    git fetch --depth 1 origin "${LIB_UBS_VIRT_ENPU_COMMIT}" || git fetch origin
    git checkout -q "${LIB_UBS_VIRT_ENPU_COMMIT}"
    bash /build-libvnpu.sh /tmp/ubs-virt/ubs-virt-enpu/vcann-rt /out
EOF

FROM quay.io/ascend/cann:9.1.0-a3-ubuntu22.04-py3.12 AS xbuild-ascend-cann-9-910c
ARG LIB_UBS_VIRT_ENPU_COMMIT
RUN --mount=type=bind,src=pack/gpustack-operator/external/ascend/build-libvnpu.sh,target=/build-libvnpu.sh \
    --mount=type=bind,src=pack/gpustack-operator/external/ascend/vcann-rt,target=/vcann-rt-patches <<EOF
    set -exo pipefail
    command -v git >/dev/null 2>&1 && command -v patch >/dev/null 2>&1 || { apt-get update -y && apt-get install -y --no-install-recommends git patch ca-certificates && rm -rf /var/lib/apt/lists/*; }
    rm -rf /tmp/ubs-virt && git init -q /tmp/ubs-virt && cd /tmp/ubs-virt
    git remote add origin https://gitcode.com/openeuler/ubs-virt.git
    git fetch --depth 1 origin "${LIB_UBS_VIRT_ENPU_COMMIT}" || git fetch origin
    git checkout -q "${LIB_UBS_VIRT_ENPU_COMMIT}"
    bash /build-libvnpu.sh /tmp/ubs-virt/ubs-virt-enpu/vcann-rt /out
EOF

FROM quay.io/ascend/cann:9.1.0-950-ubuntu22.04-py3.12 AS xbuild-ascend-cann-9-950
ARG LIB_UBS_VIRT_ENPU_COMMIT
RUN --mount=type=bind,src=pack/gpustack-operator/external/ascend/build-libvnpu.sh,target=/build-libvnpu.sh \
    --mount=type=bind,src=pack/gpustack-operator/external/ascend/vcann-rt,target=/vcann-rt-patches <<EOF
    set -exo pipefail
    command -v git >/dev/null 2>&1 && command -v patch >/dev/null 2>&1 || { apt-get update -y && apt-get install -y --no-install-recommends git patch ca-certificates && rm -rf /var/lib/apt/lists/*; }
    rm -rf /tmp/ubs-virt && git init -q /tmp/ubs-virt && cd /tmp/ubs-virt
    git remote add origin https://gitcode.com/openeuler/ubs-virt.git
    git fetch --depth 1 origin "${LIB_UBS_VIRT_ENPU_COMMIT}" || git fetch origin
    git checkout -q "${LIB_UBS_VIRT_ENPU_COMMIT}"
    bash /build-libvnpu.sh /tmp/ubs-virt/ubs-virt-enpu/vcann-rt /out
EOF

FROM quay.io/ascend/cann:9.1.0-310p-ubuntu22.04-py3.12 AS xbuild-ascend-cann-9-310p
ARG LIB_UBS_VIRT_ENPU_COMMIT
RUN --mount=type=bind,src=pack/gpustack-operator/external/ascend/build-libvnpu.sh,target=/build-libvnpu.sh \
    --mount=type=bind,src=pack/gpustack-operator/external/ascend/vcann-rt,target=/vcann-rt-patches <<EOF
    set -exo pipefail
    command -v git >/dev/null 2>&1 && command -v patch >/dev/null 2>&1 || { apt-get update -y && apt-get install -y --no-install-recommends git patch ca-certificates && rm -rf /var/lib/apt/lists/*; }
    rm -rf /tmp/ubs-virt && git init -q /tmp/ubs-virt && cd /tmp/ubs-virt
    git remote add origin https://gitcode.com/openeuler/ubs-virt.git
    git fetch --depth 1 origin "${LIB_UBS_VIRT_ENPU_COMMIT}" || git fetch origin
    git checkout -q "${LIB_UBS_VIRT_ENPU_COMMIT}"
    bash /build-libvnpu.sh /tmp/ubs-virt/ubs-virt-enpu/vcann-rt /out
EOF

# =============================================================================
# Stages: xbuild-nvidia-cuda-* (NVIDIA logical-slicing)
# Build the HAMi-core preload library (libvgpu.so) once per CUDA major against the
# matching nvidia/cuda devel image. Each stage installs its product at /out; the
# final image copies it into ${GPUSTACK_LIB_DIR}/nvidia/cuda-<major>. HAMi-core only
# needs the CUDA headers (it hooks the driver/NVML at runtime), so the devel image
# alone suffices once cmake is installed.
# =============================================================================
FROM nvidia/cuda:12.9.2-cudnn-devel-ubi8 AS xbuild-nvidia-cuda-12
ARG LIB_HAMI_CORE_COMMIT
RUN dnf install -y cmake git && dnf clean all
RUN --mount=type=bind,src=pack/gpustack-operator/external/nvidia/build-libvgpu.sh,target=/build-libvgpu.sh <<EOF
    set -exo pipefail
    rm -rf /tmp/hami-core-src && git init -q /tmp/hami-core-src && cd /tmp/hami-core-src
    git remote add origin https://github.com/Project-HAMi/HAMi-core.git
    git fetch --depth 1 origin "${LIB_HAMI_CORE_COMMIT}" || git fetch origin
    git checkout -q "${LIB_HAMI_CORE_COMMIT}"
    bash /build-libvgpu.sh /tmp/hami-core-src /out
EOF

FROM nvidia/cuda:13.0.3-cudnn-devel-ubi8 AS xbuild-nvidia-cuda-13
ARG LIB_HAMI_CORE_COMMIT
RUN dnf install -y cmake git && dnf clean all
RUN --mount=type=bind,src=pack/gpustack-operator/external/nvidia/build-libvgpu.sh,target=/build-libvgpu.sh <<EOF
    set -exo pipefail
    rm -rf /tmp/hami-core-src && git init -q /tmp/hami-core-src && cd /tmp/hami-core-src
    git remote add origin https://github.com/Project-HAMi/HAMi-core.git
    git fetch --depth 1 origin "${LIB_HAMI_CORE_COMMIT}" || git fetch origin
    git checkout -q "${LIB_HAMI_CORE_COMMIT}"
    bash /build-libvgpu.sh /tmp/hami-core-src /out
EOF

# =============================================================================
# Stages: xbuild-thead-ppu-* (THead PPU logical slicing)
# Build the two preloaded shims and the usage reader from this repo's own
# csrc/thead/ppu-slicing-shim tree, against the SDK headers the devel image
# carries; the final image copies /out into ${GPUSTACK_LIB_DIR}/thead. No
# runtime-version fan-out, unlike the two stages above: the workload container
# brings its own SDK, so there is no host library to match a generation against.
#
# The SDK ships x86_64-linux only. Selecting by TARGETARCH keeps one Dockerfile
# building on both legs -- an arm64 build takes the empty stand-in and never
# resolves the amd64-only devel image. This is safe not because the detector
# inspects the staged libraries -- it does not; a non-partitioned card always
# advertises logical slicing -- but because a PPU card only exists in an x86_64
# host, so the detector never runs against one on an arm64 node.
# =============================================================================
FROM gpustack/thead-ppu-devel:2.1.1 AS xbuild-thead-ppu-amd64
RUN --mount=type=bind,src=pack/gpustack-operator/external/thead/build-libvppu.sh,target=/build-libvppu.sh \
    --mount=type=bind,src=csrc/thead/ppu-slicing-shim,target=/src <<EOF
    set -exo pipefail
    bash /build-libvppu.sh /src /out
EOF

# WORKDIR rather than a RUN: the directory has to exist for the final stage's
# unconditional COPY, and nothing has to run to create it.
FROM ${UBUNTU_IMAGE} AS xbuild-thead-ppu-arm64
WORKDIR /out

FROM xbuild-thead-ppu-${TARGETARCH} AS xbuild-thead-ppu

# =============================================================================
# Stages: xbuild-amd-rocm-* (AMD ROCm logical slicing)
# Build the preloaded quota library, the usage reader and the CU-mask
# self-check from this repo's own csrc/amd/rocm-slicing-shim tree; the final
# image copies /out into ${GPUSTACK_LIB_DIR}/amd.
#
# ONE stage, not a per-runtime fan-out like NVIDIA's cuda-12/cuda-13 or
# Ascend's cann-<major>-<family>: the product links no ROCm object at all --
# every runtime symbol is reached through the resolver at run time, which the
# tree's own `build.sh check` asserts inside this build -- so one build serves
# every ROCm version the workload container may bring, and the staged
# directory is flat. The devel base is here for the mask self-check, which is
# compiled by hipcc and links libhsa-runtime64; the base tag therefore fixes
# only the glibc floor, not a ROCm generation.
#
# ROCm ships no aarch64 user space, so the arm64 leg takes an empty stand-in.
# Selecting by TARGETARCH rather than FROM --platform=linux/amd64 is what
# makes that correct: --platform would resolve the amd64 manifest under
# emulation on the arm64 leg and ship an object that cannot load there.
# Omitting the stage is not an option either, because the final stage's
# COPY --from is unconditional.
# =============================================================================
FROM rocm/dev-ubuntu-22.04:7.2.4 AS xbuild-amd-rocm-amd64
# This base leaves /bin/sh as dash, which has no `set -o pipefail`, so the heredoc below would die
# on its first line. The vendor bases the other xbuild stages use happen to ship bash as /bin/sh and
# get away without this; `docker buildx build --check` cannot tell the difference, because it never
# runs a RUN. Declared here for the same reason the builder stages above declare it.
SHELL ["/bin/bash", "-c"]
RUN --mount=type=bind,src=pack/gpustack-operator/external/amd/build-libvrocm.sh,target=/build-libvrocm.sh \
    --mount=type=bind,src=csrc/amd/rocm-slicing-shim,target=/src <<EOF
    set -exo pipefail
    bash /build-libvrocm.sh /src /out
EOF

# WORKDIR rather than a RUN: the directory has to exist for the final stage's
# unconditional COPY, and nothing has to run to create it.
FROM ${UBUNTU_IMAGE} AS xbuild-amd-rocm-arm64
WORKDIR /out

FROM xbuild-amd-rocm-${TARGETARCH} AS xbuild-amd-rocm

# =============================================================================
# Stages: intel-libs-* (Intel Level Zero runtime libraries)
# Download, checksum-verify, and unpack the amd64 Intel Level Zero loader,
# compute-runtime GPU driver, and gmmlib .deb packages so device-manager can
# dlopen libze_loader.so.1 without host user-space packages or Intel graphics
# compiler packages.
#
# Intel compute-runtime ships amd64 user space only, so the arm64 leg takes an
# empty stand-in selected by TARGETARCH.
# =============================================================================
FROM ${UBUNTU_IMAGE} AS intel-libs-amd64
SHELL ["/bin/bash", "-c"]

ARG INTEL_COMPUTE_RUNTIME_VERSION
ARG INTEL_COMPUTE_RUNTIME_DEB
ARG INTEL_COMPUTE_RUNTIME_SHA256
ARG INTEL_GMMLIB_VERSION
ARG INTEL_GMMLIB_DEB
ARG INTEL_GMMLIB_SHA256
ARG INTEL_LEVEL_ZERO_VERSION
ARG INTEL_LEVEL_ZERO_DEB
ARG INTEL_LEVEL_ZERO_SHA256

ENV DEBIAN_FRONTEND=noninteractive

RUN <<EOF
    set -exo pipefail

    apt-get update -y
    apt-get install -y --no-install-recommends ca-certificates curl
    rm -rf /var/lib/apt/lists/*

    mkdir -p /tmp/intel-debs /tmp/intel-root /out/x86_64-linux-gnu
    cd /tmp/intel-debs

    curl --retry 3 --retry-connrefused -fsSLO \
        "https://github.com/intel/compute-runtime/releases/download/${INTEL_COMPUTE_RUNTIME_VERSION}/${INTEL_COMPUTE_RUNTIME_DEB}"
    curl --retry 3 --retry-connrefused -fsSLO \
        "https://github.com/intel/compute-runtime/releases/download/${INTEL_COMPUTE_RUNTIME_VERSION}/${INTEL_GMMLIB_DEB}"
    curl --retry 3 --retry-connrefused -fsSLO \
        "https://github.com/oneapi-src/level-zero/releases/download/v${INTEL_LEVEL_ZERO_VERSION}/${INTEL_LEVEL_ZERO_DEB}"

    sha256sum -c <<EOT
${INTEL_COMPUTE_RUNTIME_SHA256}  ${INTEL_COMPUTE_RUNTIME_DEB}
${INTEL_GMMLIB_SHA256}  ${INTEL_GMMLIB_DEB}
${INTEL_LEVEL_ZERO_SHA256}  ${INTEL_LEVEL_ZERO_DEB}
EOT

    dpkg-deb -x "${INTEL_COMPUTE_RUNTIME_DEB}" /tmp/intel-root
    dpkg-deb -x "${INTEL_GMMLIB_DEB}" /tmp/intel-root
    dpkg-deb -x "${INTEL_LEVEL_ZERO_DEB}" /tmp/intel-root

    cp -a \
        /tmp/intel-root/usr/lib/x86_64-linux-gnu/libze_loader.so* \
        /tmp/intel-root/usr/lib/x86_64-linux-gnu/libze_intel_gpu.so* \
        /tmp/intel-root/usr/lib/x86_64-linux-gnu/libigdgmm.so* \
        /out/x86_64-linux-gnu/

    ls -la /out/x86_64-linux-gnu/

    ldd_out="$(LD_LIBRARY_PATH=/out/x86_64-linux-gnu ldd \
        /out/x86_64-linux-gnu/libze_loader.so.1 \
        /out/x86_64-linux-gnu/libze_intel_gpu.so.1 \
        /out/x86_64-linux-gnu/libigdgmm.so.12)"
    printf '%s\n' "${ldd_out}"
    if grep -q "not found" <<< "${ldd_out}"; then
        echo "unresolved shared library dependency in staged Intel Level Zero libraries" >&2
        exit 1
    fi

    rm -rf /tmp/intel-debs /tmp/intel-root
EOF

# WORKDIR rather than a RUN: the directory has to exist for the final stage's
# unconditional COPY, and nothing has to run to create it.
FROM ${UBUNTU_IMAGE} AS intel-libs-arm64
WORKDIR /out

FROM intel-libs-${TARGETARCH} AS intel-libs

# =============================================================================
# Stage: gpustack (final)
# Ubuntu 24.04 with only runtime packages — no Go, no build toolchain, no
# download utilities, no -dev headers. Compiled binaries and CLI tools are
# copied from the earlier stages.
# =============================================================================
FROM ${UBUNTU_IMAGE} AS gpustack
SHELL ["/bin/bash", "-c"]

ARG TARGETPLATFORM
ARG TARGETOS
ARG TARGETARCH

## Install runtime packages

ENV DEBIAN_FRONTEND=noninteractive \
    LANG='en_US.UTF-8' \
    LANGUAGE='en_US:en' \
    LC_ALL='en_US.UTF-8'

RUN <<EOF
    # Runtime packages
    set -exo pipefail

    # Refresh
    apt-get update -y && apt-get install -y --no-install-recommends \
        software-properties-common apt-transport-https \
        ca-certificates gnupg2 lsb-release gnupg-agent \
      && apt-get update -y

    # Install
    #  - core utilities the runtime image is expected to ship for ops/debug
    #  - shared libraries needed by skopeo (libgpgme/libassuan/libbtrfs/libdevmapper)
    #  - libdrm runtime for amdgpu binding dlopen
    apt-get install -y --no-install-recommends \
        bash openssl curl binutils \
        tzdata locales \
        iproute2 iputils-ping ifstat net-tools dnsutils pciutils ipmitool \
        procps sysstat glances htop numactl \
        vim jq bc tree gosu tini \
        logrotate cron netcat-openbsd \
        libgpgme11t64 libassuan0 libbtrfs0 libdevmapper1.02.1 \
        libdrm2 libdrm-amdgpu1

    # Update locale
    localedef -i en_US -c -f UTF-8 -A /usr/share/locale/locale.alias en_US.UTF-8

    # Update timezone
    rm -f /etc/localtime \
        && ln -sf /usr/share/zoneinfo/Asia/Shanghai /etc/localtime \
        && echo "Asia/Shanghai" > /etc/timezone \
        && dpkg-reconfigure --frontend noninteractive tzdata

    # Cleanup
    rm -rf /var/tmp/* \
        && rm -rf /tmp/* \
        && apt-get clean \
        && rm -rf /var/lib/apt/lists/*
EOF

## Copy the Ascend logical-slicing runtime (vcann-rt) per CANN/family target.
## buildkit builds each xbuild-ascend-cann-* stage for the final image's target arch
## (the CANN base images are multi-arch), so these are arch-correct.

ARG GPUSTACK_LIB_DIR

COPY --from=xbuild-ascend-cann-8-910b /out ${GPUSTACK_LIB_DIR}/ascend/cann-8-910b
COPY --from=xbuild-ascend-cann-8-910c /out ${GPUSTACK_LIB_DIR}/ascend/cann-8-910c
COPY --from=xbuild-ascend-cann-9-910b /out ${GPUSTACK_LIB_DIR}/ascend/cann-9-910b
COPY --from=xbuild-ascend-cann-9-910c /out ${GPUSTACK_LIB_DIR}/ascend/cann-9-910c
COPY --from=xbuild-ascend-cann-9-950  /out ${GPUSTACK_LIB_DIR}/ascend/cann-9-950
COPY --from=xbuild-ascend-cann-9-310p /out ${GPUSTACK_LIB_DIR}/ascend/cann-9-310p

## Copy the NVIDIA logical-slicing runtime (HAMi-core) per CUDA major.
COPY --from=xbuild-nvidia-cuda-12 /out ${GPUSTACK_LIB_DIR}/nvidia/cuda-12
COPY --from=xbuild-nvidia-cuda-13 /out ${GPUSTACK_LIB_DIR}/nvidia/cuda-13

## Copy the Iluvatar logical-slicing runtime (HAMi-core). corex is a CUDA-compatible layer that
## needs only HAMi-core's headers, not CUDA linkage, so it reuses the NVIDIA cuda-12 artifact —
## one flat library, no CUDA-major subdirectory and no new build stage.
COPY --from=xbuild-nvidia-cuda-12 /out ${GPUSTACK_LIB_DIR}/iluvatar

## Copy the THead PPU logical-slicing shims and their usage reader. Flat, with no
## runtime-version subdirectory: the workload brings its own SDK, so there is no
## host library to match a generation against. Empty on arm64, by design.
COPY --from=xbuild-thead-ppu /out ${GPUSTACK_LIB_DIR}/thead

## Copy the AMD ROCm logical-slicing library, its usage reader and its CU-mask self-check.
## Flat, with no ROCm-version subdirectory: the library links no ROCm object, so one build
## serves every runtime the workload brings. Empty on arm64, by design.
COPY --from=xbuild-amd-rocm /out ${GPUSTACK_LIB_DIR}/amd

## Copy the unpacked pure-Python engine-sentinel package (version locked to GPUSTACK_GIT_VERSION).
COPY --from=builder /out/engine-sentinel ${GPUSTACK_LIB_DIR}/engine-sentinel

## Copy the pure-Python gpustack_model_transfer wheel (version locked to GPUSTACK_GIT_VERSION).
COPY --from=wheel-model-transfer /out/wheels ${GPUSTACK_LIB_DIR}/model-transfer

## Copy CLI binaries from the build stages

COPY --from=tools     /out/bin/helm        /usr/bin/helm
COPY --from=tools     /out/bin/vals        /usr/bin/vals
COPY --from=tools     /out/bin/kustomize   /usr/bin/kustomize
COPY --from=tools     /out/bin/ytt         /usr/bin/ytt
COPY --from=tools     /out/bin/kubectl     /usr/bin/kubectl
COPY --from=builder   /out/bin/skopeo      /usr/bin/skopeo
COPY --from=builder   /out/bin/gpustack-operator /usr/bin/gpustack-operator
COPY --from=builder   /out/bin/gpustack-forge-step /usr/bin/gpustack-forge-step

## Skopeo policy and sanity checks

RUN <<EOF
    set -exo pipefail

    # Configure Skopeo to allow insecure registries.
    mkdir -p /etc/containers
    cat<<EOT > /etc/containers/policy.json
{
  "default": [
    {
      "type": "insecureAcceptAnything"
    }
  ]
}
EOT

    # Review
    skopeo --version
    helm version
    vals version
    kustomize version
    ytt version
    kubectl version --client
    gpustack-operator --version
    gpustack-forge-step --version
EOF

# Prepare Charts and Images for Airgap Installation

ARG GPUSTACK_CHARTS_DIR

## GPUStack Operator
## The chart carries its four upstream dependencies (Kueue, Node Feature
## Discovery, CSI Driver NFS, CSI Driver S3) vendored, patched and committed under its own
## "charts/" directory, so packaging it below is what makes image mode self-contained —
## no separate upstream chart ADDs are needed.
RUN --mount=type=bind,src=deploy/gpustack-operator/chart,target=/tmp/gpustack-operator-chart <<EOF
    set -exo pipefail

    # Extract version from the built binary, fallback to 0.0.0 if not in expected format (e.g. during development).
    VERSION="$(gpustack-operator --version | awk '{for (i = 1; i < NF; i++) if ($i == "version") print $(i + 1)}')"
    CHART_VERSION="${VERSION#v}"
    if [[ ! "${CHART_VERSION}" =~ ^[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.-]+)?$ ]]; then
        CHART_VERSION="0.0.0"
    fi

    # Package the chart with the resolved version. version == appVersion, as the chart released to
    # the Helm repository also states (.github/workflows/ci-chart.yml): the chart's default image
    # tag is "v<appVersion>", so an appVersion keeping the binary version's "v" would name it twice.
    helm package /tmp/gpustack-operator-chart \
        --version "${CHART_VERSION}" --app-version "${CHART_VERSION}" \
        --destination "${GPUSTACK_CHARTS_DIR}"
EOF

# Runtime

## Copy Intel Level Zero user-space runtime libraries on amd64 (/usr/lib/x86_64-linux-gnu).
## Empty on arm64, by design.
COPY --from=intel-libs /out/ /usr/lib/

RUN --mount=type=bind,src=pack/gpustack-operator/rootfs,target=/rootfs <<EOF
    # Runtime
    set -exo pipefail

    # Prepare libs
    cp -rf /rootfs/lib/$(uname -m)-linux-gnu/gpustack /lib/$(uname -m)-linux-gnu/
    cat <<EOT >/etc/ld.so.conf.d/zz-zzzz-9999999999-gpustack.conf
/lib/$(uname -m)-linux-gnu/gpustack
EOT
    ldconfig -v

    # Install the host-staging helper used by the device-manager init container.
    install -m 0755 /rootfs/usr/bin/copy-dir.sh /usr/bin/copy-dir.sh

    # Install the logical-slicing ld.so.preload files (point at the in-container library
    # mounts); staged onto the host alongside the per-target preload libs.
    install -D -m 0644 /rootfs/etc/gpustack/lib/ascend/ld.so.preload \
        "${GPUSTACK_LIB_DIR}"/ascend/ld.so.preload
    install -D -m 0644 /rootfs/etc/gpustack/lib/nvidia/ld.so.preload \
        "${GPUSTACK_LIB_DIR}"/nvidia/ld.so.preload
    install -D -m 0644 /rootfs/etc/gpustack/lib/iluvatar/ld.so.preload \
        "${GPUSTACK_LIB_DIR}"/iluvatar/ld.so.preload
    install -D -m 0644 /rootfs/etc/gpustack/lib/thead/ld.so.preload \
        "${GPUSTACK_LIB_DIR}"/thead/ld.so.preload
    install -D -m 0644 /rootfs/etc/gpustack/lib/amd/ld.so.preload \
        "${GPUSTACK_LIB_DIR}"/amd/ld.so.preload

    # Try to update PCI IDs
    if ! update-pciids; then
        curl -o /usr/share/misc/pci.ids https://pci-ids.ucw.cz/v2.2/pci.ids || true
    fi

    # Cleanup
    rm -rf /var/tmp/* \
        && rm -rf /tmp/*
EOF

## Search the host's /usr/lib64 for user-space driver libraries a container
## runtime bind-mounts there (the Ascend 950 generation's UB family: liburma,
## libummu). Placed ahead of every vendor section below, each of which prepends
## its own directories, so /usr/lib64 lands last and never shadows image
## libraries; the image's own /usr/lib64 stays empty until something mounts there.
ENV LD_LIBRARY_PATH="${LD_LIBRARY_PATH:+${LD_LIBRARY_PATH}:}/usr/lib64"

## AMD
## -- Tell container runtime to inject all devices.
ENV AMD_VISIBLE_DEVICES="all"
## Ascend
## -- Configure paths.
ENV LD_LIBRARY_PATH="/usr/local/dcmi:/usr/local/Ascend/driver/lib64/common:/usr/local/Ascend/driver/lib64/driver:/usr/local/Ascend/ascend-toolkit/latest/runtime/lib64:${LD_LIBRARY_PATH}"
## Cambricon
## -- Tell container runtime to inject all devices, and configure paths.
ENV CAMBRICON_VISIBLE_DEVICES="all" \
    NEUWARE_HOME="/usr/local/neuware" \
    LD_LIBRARY_PATH="/usr/local/neuware/lib64:${LD_LIBRARY_PATH}"
## Hygon
## -- Nothing to do.
## Iluvatar
## -- Tell container runtime to inject all devices, and configure paths.
ENV IX_VISIBLE_DEVICES="all" \
    COREX_HOME="/usr/local/corex" \
    LD_LIBRARY_PATH="/usr/local/corex/lib64:${LD_LIBRARY_PATH}"
## Intel
## -- Nothing to do.
## Metax
## -- Configure paths.
ENV LD_LIBRARY_PATH="/opt/maca/lib:/opt/mxdriver/lib:${LD_LIBRARY_PATH}"
## MThreads
## -- Tell container runtime to inject all devices.
ENV MTHREADS_VISIBLE_DEVICES="all" \
    MTHREADS_DRIVER_CAPABILITIES="compute,utility"
## NVIDIA
## -- Tell container runtime to inject all devices.
ENV NVIDIA_DISABLE_REQUIRE="true" \
    NVIDIA_VISIBLE_DEVICES="all" \
    NVIDIA_DRIVER_CAPABILITIES="compute,utility"
## THead
## -- Configure paths.
ENV PPU_HOME="/usr/local/PPU_SDK" \
    LD_LIBRARY_PATH="/usr/local/PPU_SDK/CUDA_SDK/lib64:/usr/local/PPU_SDK/lib:${LD_LIBRARY_PATH}"

# Entrypoint

ARG GPUSTACK_DATA_DIR

ENV _RUNNING_INSIDE_CONTAINER_="true" \
    KUBE_FEATURE_WatchListClient="false"

VOLUME ${GPUSTACK_DATA_DIR}
WORKDIR /
EXPOSE 80 443
ENTRYPOINT [ "tini", "--" ]
