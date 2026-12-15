#!/usr/bin/env bash

set -o errexit
set -o nounset
set -o pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
source "${ROOT_DIR}/hack/lib/init.sh"
cd "${ROOT_DIR}"

function chart_lint() {
  # Two static assertions, neither needing a cluster, so both belong to lint rather than to test:
  # chart-tags checks the subchart image tags pinned in values.yaml against the versions the
  # bundled subcharts declare and needs no helm at all, and verify_images asserts over rendered
  # output.
  local chart_tags_rc=0
  bash "${ROOT_DIR}/hack/check/chart-tags.sh" "${ROOT_DIR}" || chart_tags_rc=$?
  if [[ ${chart_tags_rc} -eq 1 ]]; then
    gpustack::log::fatal "chart lint failed: chart-tags"
  elif [[ ${chart_tags_rc} -gt 1 ]]; then
    gpustack::log::fatal "the chart-tags check could not run; its diagnostic is above"
  fi
  gpustack::helm::verify_images "${ROOT_DIR}/deploy/gpustack-operator/chart"
  HELM_BIN="$(gpustack::helm::helm::bin)" \
    bash "${ROOT_DIR}/deploy/gpustack-operator/chart/ci/test-topograph.sh"
  HELM_BIN="$(gpustack::helm::helm::bin)" \
    bash "${ROOT_DIR}/deploy/gpustack-operator/chart/ci/test-model-transfer.sh"
  HELM_BIN="$(gpustack::helm::helm::bin)" \
    bash "${ROOT_DIR}/deploy/gpustack-operator/chart/ci/test-standalone-monitoring.sh"
  bash "${ROOT_DIR}/deploy/gpustack-operator/chart/ci/test-kueue-releases.sh"
  gpustack::helm::lint "${ROOT_DIR}/deploy/gpustack-operator/chart"
}

function docs_lint() {
  local scripts="${ROOT_DIR}/.claude/skills/gpustack-operator-docs/scripts"
  local failed=()

  # The repository self-tests run FIRST and are part of the gate. Each builds a throwaway tree, breaks one
  # thing, and asserts the checker names it — because a checker that has only ever been seen to
  # pass cannot be told apart from one that cannot fail, which is the defect half of these rules
  # exist to catch.
  #
  # Then the three contracts, all of them, before the verdict: links and anchors, each page's
  # Contents/header/footer, the docs/README.md index and the size caps (check-docs); the heading
  # limit and numbered-heading case self-test; the spec
  # Status word and every `go test -run` that names a test (check-specs); and cross-references
  # (check-crossrefs). Every one is bash and awk over the corpus — no cluster, no golangci-lint
  # pass — so running all five costs a few seconds.
  #
  # The checks run concurrently: each is self-contained (its own throwaway tree, its own reads of
  # the corpus, nothing written in common), and together they are the whole wall of this target —
  # measured 14 s serial, 7 s concurrent, the longest single check being check-docs at 6 s.
  # Output is buffered per check and replayed in list order, so a failed run prints the same
  # blocks in the same order the serial form printed them.
  #
  # Stopping at the first failure would cost one CI round per finding, which is the same reason
  # docs.yml reports every broken external URL rather than the first.
  local docs_tmp
  docs_tmp="$(mktemp -d)"
  local check
  local pids=() names=()
  for check in check-docs check-specs check-crossrefs; do
    bash "${scripts}/${check}.sh" "${ROOT_DIR}" >"${docs_tmp}/${check}.out" 2>&1 &
    pids+=("$!")
    names+=("${check}")
  done

  local rcs=() i rc
  for i in "${!names[@]}"; do
    rc=0
    wait "${pids[$i]}" || rc=$?
    rcs+=("${rc}")
  done
  for i in "${!names[@]}"; do
    if [[ -s "${docs_tmp}/${names[$i]}.out" ]]; then
      cat "${docs_tmp}/${names[$i]}.out"
    fi
    if [[ "${rcs[$i]}" -ne 0 ]]; then
      failed+=("${names[$i]}")
    fi
  done
  rm -rf "${docs_tmp}"

  # The skill contract rides here rather than with the Go lint because a SKILL.md is markdown: the
  # Stop hook and docs.yml both already fire on any .md, so this gate reaches every turn that edits
  # a skill without a second trigger to keep in sync.
  local skills_rc=0
  bash "${ROOT_DIR}/hack/check/skills.sh" "${ROOT_DIR}" || skills_rc=$?
  if [[ ${skills_rc} -eq 1 ]]; then
    failed+=("check-skills")
  elif [[ ${skills_rc} -gt 1 ]]; then
    failed+=("check-skills (could not run; its diagnostic is above)")
  fi

  # Rendered paths and heading IDs can differ from Markdown source links.
  if ! make -C "${ROOT_DIR}" site; then
    failed+=("site links")
  fi

  if [[ ${#failed[@]} -gt 0 ]]; then
    gpustack::log::fatal "docs lint failed: ${failed[*]}"
  fi
}

# The covering set for a turn that dirtied Python sources under model-transfer/python/ or
# engine-sentinel/python/. The Stop hook routes such a turn here in addition to or instead of the
# full code gate so uv + ruff check and format verification run directly on both Python packages,
# plus check-symbols.sh which also scans tracked sources for decorative symbols.
function python_lint() {
  if [[ "${GPUSTACK_SKIP_PYTHON_LINT:-}" == "true" ]]; then
    gpustack::log::info "skipping python lint (GPUSTACK_SKIP_PYTHON_LINT=true)"
    return 0
  fi
  local py_dirs=()
  local rel_dir
  for rel_dir in "model-transfer/python" "engine-sentinel/python"; do
    if [[ -d "${ROOT_DIR}/${rel_dir}" ]]; then
      py_dirs+=("${rel_dir}")
    fi
  done
  if [[ ${#py_dirs[@]} -eq 0 ]]; then
    return 0
  fi
  if [[ -z "$(command -v uv 2>/dev/null)" ]]; then
    if [[ "${GPUSTACK_IMAGE_BUILD:-}" == "true" ]]; then
      gpustack::log::info "uv is not installed in the Go builder image, skipping python lint"
      return 0
    fi
    gpustack::log::fatal "cannot execute python lint as uv is not found"
  fi
  for rel_dir in "${py_dirs[@]}"; do
    gpustack::log::info "linting Python sources in ${rel_dir} with uv and ruff"
    (
      cd "${ROOT_DIR}/${rel_dir}"
      uv run ruff check .
      uv run ruff format --check .
    )
  done
}

# The covering set for a turn that dirtied only shell under .agents/ outside hooks/. The Stop hook
# routes such a turn here instead of the full code gate: of everything lint() runs, only
# symbols.sh reads those files, so it runs beside the shell gate and the steps that read no such
# file are skipped.
function agents_shell_lint() {
  local agents_shell_rc=0
  if [[ -n "${AGENTS_SHELL_BASE:-}" ]]; then
    bash "${ROOT_DIR}/hack/check/agents-shell.sh" --base "${AGENTS_SHELL_BASE}" "${ROOT_DIR}" || agents_shell_rc=$?
  else
    bash "${ROOT_DIR}/hack/check/agents-shell.sh" "${ROOT_DIR}" || agents_shell_rc=$?
  fi
  if [[ ${agents_shell_rc} -eq 1 ]]; then
    gpustack::log::fatal "new syntax errors or shellcheck findings in changed .agents/ shell"
  elif [[ ${agents_shell_rc} -gt 1 ]]; then
    gpustack::log::fatal "the .agents shell check could not run; its diagnostic is above"
  fi

  local symbols_rc=0
  bash "${ROOT_DIR}/hack/check/symbols.sh" "${ROOT_DIR}" || symbols_rc=$?
  if [[ ${symbols_rc} -eq 1 ]]; then
    gpustack::log::fatal "decorative symbols in commented sources"
  elif [[ ${symbols_rc} -gt 1 ]]; then
    gpustack::log::fatal "the decorative-symbol check could not run; its diagnostic is above"
  fi
}

function lint() {
  if [[ "${1:-}" == "chart" ]]; then
    chart_lint
    return
  fi

  if [[ "${1:-}" == "docs" ]]; then
    docs_lint
    return
  fi

  if [[ "${1:-}" == "agents-shell" ]]; then
    agents_shell_lint
    return
  fi

  if [[ "${1:-}" == "python" ]]; then
    python_lint
    return
  fi

  python_lint

  gpustack::build::setup_env "$(go env GOOS)" "$(go env GOARCH)"

  local opts=()
  if [[ ${#BUILD_TAGS[@]} -gt 0 ]]; then
    opts+=("--build-tags=${BUILD_TAGS[*]}")
  fi
  opts+=("./...")
  GOLANGCI_LINT_CACHE="$(go env GOCACHE)/golangci-lint" gpustack::lint::run "${opts[@]}"

  local symbols_rc=0
  bash "${ROOT_DIR}/hack/check/symbols.sh" "${ROOT_DIR}" || symbols_rc=$?
  if [[ ${symbols_rc} -eq 1 ]]; then
    gpustack::log::fatal "decorative symbols in commented sources"
  elif [[ ${symbols_rc} -gt 1 ]]; then
    gpustack::log::fatal "the decorative-symbol check could not run; its diagnostic is above"
  fi

  local review_config_rc=0
  bash "${ROOT_DIR}/hack/check/review-config.sh" "${ROOT_DIR}" || review_config_rc=$?
  if [[ ${review_config_rc} -eq 1 ]]; then
    gpustack::log::fatal "the two review-exclusion lists disagree"
  elif [[ ${review_config_rc} -gt 1 ]]; then
    gpustack::log::fatal "the review-config check could not run; its diagnostic is above"
  fi

  local api_descriptions_rc=0
  bash "${ROOT_DIR}/hack/check/api-descriptions.sh" "${ROOT_DIR}" || api_descriptions_rc=$?
  if [[ ${api_descriptions_rc} -eq 1 ]]; then
    gpustack::log::fatal "an API description a cluster renders describes Go rather than the field"
  elif [[ ${api_descriptions_rc} -gt 1 ]]; then
    gpustack::log::fatal "the API-description check could not run; its diagnostic is above"
  fi

  # Exit 3 is the gate stepping aside in an image build from a git worktree, the one shape where
  # it has no base to diff against; its header states why no verdict is lost. It is accepted here
  # only: agents_shell_lint(), the hook route, never runs inside an image, so there it stays a
  # failure.
  local agents_shell_rc=0
  bash "${ROOT_DIR}/hack/check/agents-shell.sh" "${ROOT_DIR}" || agents_shell_rc=$?
  if [[ ${agents_shell_rc} -eq 1 ]]; then
    gpustack::log::fatal "new syntax errors or shellcheck findings in changed .agents/ shell"
  elif [[ ${agents_shell_rc} -eq 3 ]]; then
    gpustack::log::info "the .agents shell check skipped itself; its reason is above"
  elif [[ ${agents_shell_rc} -gt 1 ]]; then
    gpustack::log::fatal "the .agents shell check could not run; its diagnostic is above"
  fi

  # Three states, not two: the tree is clean, the tree is dirty, or git cannot answer
  # at all. Folding the last into "clean" is what made a build from a git worktree fail
  # — the checkout's .git is a file pointing outside the build context, so every git
  # call inside the image fails, the tree reads as clean, and the commit lint then runs
  # against a repository it cannot open.
  local dirty="false" git_readable="false"
  if [[ -n "$(command -v git)" ]] && git_status=$(git status --porcelain 2>/dev/null); then
    git_readable="true"
    if [[ -n ${git_status} ]]; then
      dirty="true"
    fi
  fi

  if [[ "${git_readable}" == "false" ]]; then
    gpustack::log::info "git cannot read this tree, skipping the commit lint"
  elif [[ "${dirty}" == "false" ]]; then
    gpustack::commit::lint
  fi

  if [[ "$*" =~ dirty ]] || [[ "${LINT_DIRTY:-}" == "true" ]]; then
    if [[ "${dirty}" != "false" ]]; then
      gpustack::log::fatal "the git tree is dirty:\n$(git status --porcelain)"
    fi
  fi
}

gpustack::log::info "+++ LINT +++"
lint "$@"
gpustack::log::info "--- LINT ---"
