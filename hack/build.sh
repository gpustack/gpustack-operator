#!/usr/bin/env bash

set -o errexit
set -o nounset
set -o pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
source "${ROOT_DIR}/hack/lib/init.sh"
cd "${ROOT_DIR}"

BUILD_DIR="${ROOT_DIR}/.dist/build"
mkdir -p "${BUILD_DIR}"

function build() {
  local tasks
  if [[ "$#" -gt 0 ]]; then
    IFS=" " read -r -a tasks <<<"$*"
  else
    tasks=("gpustack-operator" "gpustack-forge-step")
  fi

  for task in "${tasks[@]}"; do
    for platform in "${BUILD_PLATFORMS[@]}"; do
      local target_os_arch
      IFS="/" read -r -a target_os_arch <<<"${platform}"
      local target_os="${target_os_arch[0]}"
      local target_arch="${target_os_arch[1]}"

      local output
      output="${BUILD_DIR}/${task}-${target_os}-${target_arch}"
      if [[ "${#BUILD_PLATFORMS[*]}" -eq 1 ]]; then
        output="${BUILD_DIR}/${task}"
      fi
      if [[ "${target_os}" == "windows" ]]; then
        output="${output}.exe"
      fi

      local is_static="false"
      local ldflags=()
      local extldflags=""
      if [[ "${task}" == "gpustack-forge-step" ]]; then
        is_static="true"
        ldflags=(
          "-X main.version=${GIT_VERSION}"
          "-X main.gitCommit=${GIT_COMMIT}"
          "-w -s"
        )
      else
        ldflags=(
          "-X gpustack.ai/gpustack/pkg/utils/version.Version=${GIT_VERSION}"  # Inject the git version.
          "-X gpustack.ai/gpustack/pkg/utils/version.GitCommit=${GIT_COMMIT}" # Inject the git commit.
          "-w -s"
        )
        if [[ "${target_os}" == "linux" ]]; then
          extldflags=" -extldflags=-Wl,-z,lazy"
        fi
      fi

      local opts=(
        "-trimpath"
        "-buildvcs=false"
        "-ldflags=${ldflags[*]}${extldflags}"
        "-o=${output}"
      )
      if [[ "${is_static}" == "false" && ${#BUILD_TAGS[@]} -gt 0 ]]; then
        opts+=("-tags=${BUILD_TAGS[*]}")
      fi
      (
        if [[ "${is_static}" == "true" ]]; then
          gpustack::build::setup_static_env
        else
          gpustack::build::setup_env "${target_os}" "${target_arch}"
        fi
        set -x
        GOOS=${target_os} GOARCH=${target_arch} go build "${opts[@]}" "${ROOT_DIR}/cmd/${task}"
        set +x
        if [[ "${is_static}" == "true" ]]; then
          gpustack::build::verify_static_binary "${output}" "${target_os}" "${target_arch}"
        else
          gpustack::build::verify_binary "${output}" "${target_os}" "${target_arch}"
        fi
      )
    done
  done
}

gpustack::log::info "+++ BUILD +++" "info: ${GIT_VERSION},${GIT_COMMIT:0:7},${GIT_TREE_STATE},${BUILD_DATE}"
build "$@"
gpustack::log::info "--- BUILD ---"
