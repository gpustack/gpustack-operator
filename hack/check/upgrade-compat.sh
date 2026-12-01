#!/usr/bin/env bash
# hack/check/upgrade-compat.sh — Kubernetes module-graph and staging consistency check.
#
#   modules   Which Kubernetes modules does the graph actually resolve to, are
#             they all on one minor, and does every staged module still carry
#             the version its pin claims?
#
# Usage:
#   bash hack/check/upgrade-compat.sh [--root DIR] modules
set -euo pipefail

ROOT=""
MODULES_FILE=""
PYTHON3=""

# How long a single patch check may run before it is called inconclusive.
PATCH_CHECK_TIMEOUT=15

# The one directory this run writes into. Everything it creates lives under
# it, so the exit trap removes all of it. A list of directories would not:
# the helper that creates one runs in a command substitution, and a
# registration made there dies with it.
WORK_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "${WORK_DIR}"
}
trap cleanup EXIT

make_workdir() {
  mktemp -d "${WORK_DIR}/work.XXXXXXXX"
}

# The helper the tool leans on. It does the three things the shell should not
# do by hand: read JSON, and run a command with a time limit on it.
HELPER="${WORK_DIR}/helper.py"
cat >"${HELPER}" <<'PYTHON'
import json
import subprocess
import sys


def bounded(argv):
    """Run a command with a time limit on it."""
    limit = float(argv[0])
    try:
        completed = subprocess.run(argv[1:], timeout=limit, stdin=subprocess.DEVNULL)
    except subprocess.TimeoutExpired:
        sys.exit(124)
    sys.exit(completed.returncode)


def modules(argv):
    """Read the module listing the go command printed and put it in records.

    The go command prints one JSON object per module, back to back, so the
    stream is read with the raw decoder rather than as one document.
    """
    decoder = json.JSONDecoder()
    text = sys.stdin.read()
    index = 0
    length = len(text)
    while index < length:
        while index < length and text[index] in " \t\r\n":
            index += 1
        if index >= length:
            break
        entry, index = decoder.raw_decode(text, index)
        replacement = entry.get("Replace") or {}
        print("|".join([
            entry.get("Path") or "",
            entry.get("Version") or "",
            replacement.get("Path") or "",
            replacement.get("Version") or "",
        ]))
    return 0


def snapshot(argv):
    """Read a snapshot file and put its records in the tool's record form.

    The path in a record is written the way the tool writes it, so a record
    read back here and a record written from the tree carry the same key.
    """
    try:
        with open(argv[0], encoding="utf-8") as handle:
            document = json.load(handle)
    except (OSError, ValueError) as error:
        sys.stderr.write("not a snapshot written by this tool: %s\n" % error)
        return 2
    if not isinstance(document, dict) or document.get("version") != 1:
        sys.stderr.write("not a snapshot written by this tool: no version marker\n")
        return 2
    entries = document.get("files")
    if not isinstance(entries, list):
        sys.stderr.write("not a snapshot written by this tool: no file list\n")
        return 2
    for entry in entries:
        if not isinstance(entry, dict):
            sys.stderr.write("malformed snapshot record: not an object\n")
            return 2
        path = entry.get("path")
        kind = entry.get("type")
        digest = entry.get("sha256")
        if not isinstance(path, str) or not isinstance(kind, str) or not isinstance(digest, str):
            sys.stderr.write("malformed snapshot record: a field is missing\n")
            return 2
        print("%s\t%s\t%s" % (json.dumps(path, ensure_ascii=False)[1:-1], kind, digest))
    return 0


def main(argv):
    if len(argv) < 2:
        sys.stderr.write("the helper needs a command\n")
        return 2
    command = argv[1]
    if command == "bounded":
        return bounded(argv[2:])
    if command == "modules":
        return modules(argv[2:])
    if command == "snapshot":
        return snapshot(argv[2:])
    sys.stderr.write("unknown helper command: %s\n" % command)
    return 2


sys.exit(main(sys.argv))
PYTHON

# The Kubernetes modules the specification names. Every one of them must be in
# the graph and every one of them must agree on the minor. The staged five are
# the ones the repository keeps under staging/; the rest come with the graph
# through other dependencies.
K8S_MODULES=(
  k8s.io/api
  k8s.io/apiextensions-apiserver
  k8s.io/apimachinery
  k8s.io/apiserver
  k8s.io/cli-runtime
  k8s.io/client-go
  k8s.io/code-generator
  k8s.io/component-base
  k8s.io/component-helpers
  k8s.io/kms
  k8s.io/kube-aggregator
  k8s.io/kubectl
  k8s.io/kubelet
)

# The modules the graph may carry without the specification naming them. The
# graph decides whether they are there, so the check does not ask for them,
# and a module that is there is still checked. The two lists differ in the
# version the module is checked against.
#
# k8s.io/csi-translation-lib is published in the Kubernetes release line.
# Upstream released v0.36.5 of it, and that release requires k8s.io/api and
# k8s.io/apimachinery v0.36.5, so a copy that sits on an older line is a
# mismatch and not a difference of cadence. When the module is present it
# joins the release cohort.
#
# k8s.io/cri-streaming and k8s.io/streaming are published in the Kubernetes
# release line too. The CRI streaming server left the kubelet module in the
# 1.36 line and moved into its own module, so a graph that reaches the server
# carries both of them. They are listed here rather than with the required
# modules, because a graph that does not reach the server does not carry them
# and must still pass.
#
# k8s.io/gengo v1 is published on its own cadence and the repository is
# moving off it, so the graph may drop it. When it is still there its version
# is its own and is not compared with the release line.
OPTIONAL_RELEASE_MODULES=(
  k8s.io/cri-streaming
  k8s.io/csi-translation-lib
  k8s.io/streaming
)

OPTIONAL_OWN_CADENCE_MODULES=(
  k8s.io/gengo
)

# The modules upstream versions independently. A rule that demanded these
# carry the Kubernetes minor would fail on every graph, because they have
# their own release cadence: kube-openapi and utils are versioned by
# pseudo-version, klog and logr by their own tags, and gogo/protobuf has not
# moved in years. Every one of them is checked for presence, and the ones the
# repository stages are also checked for a version stamp that agrees with their
# pin.
INDEPENDENT_MODULES=(
  github.com/gogo/protobuf
  github.com/go-logr/logr
  k8s.io/gengo/v2
  k8s.io/klog/v2
  k8s.io/kube-openapi
  k8s.io/utils
)

# Output helpers

log_info() { printf '%s\n' "$*"; }
log_error() { printf 'ERROR: %s\n' "$*" >&2; }

# list_contains reports whether the needle is one of the items.
list_contains() {
  local needle="$1" item
  shift
  for item in ${1+"$@"}; do
    [[ "${item}" == "${needle}" ]] && return 0
  done
  return 1
}

# require_python finds the interpreter that reads the module graph and the
# snapshots as JSON and that bounds the patch checks. It is looked for before
# the first use rather than assumed, and the tool says so plainly when it is
# missing.
require_python() {
  local candidate
  if [[ -z "${PYTHON3}" ]]; then
    for candidate in python3 python; do
      if command -v "${candidate}" >/dev/null 2>&1; then
        PYTHON3="${candidate}"
        break
      fi
    done
  fi
  if [[ -z "${PYTHON3}" ]]; then
    log_error "no python3 on PATH, so the module graph and the snapshots cannot be read and a patch check cannot be bounded"
    return 1
  fi
  return 0
}

# require_tools checks what the modules mode needs: the interpreter and git,
# which runs the staged patch checks.
require_tools() {
  require_python || return 1
  if ! command -v git >/dev/null 2>&1; then
    log_error "no git on PATH, so the staged patches cannot be checked"
    return 1
  fi
  return 0
}

# run_bounded runs a command and gives up after a number of seconds. It
# returns 124 when the command was still running when the limit passed, and
# the command's own status otherwise. The command's output is left alone, so
# a caller can capture it and report what the command said.
#
# The limit is a Python 3 subprocess timeout. macOS ships no timeout(1), so a
# tool that assumed one would not run on the host it has to run on, and a
# hand-rolled job-control watchdog is a framework this tool should not carry.
# The child gets an empty standard input, so it can never wait for an answer,
# and the timeout kills it and reaps it, so no helper process is left behind.
run_bounded() {
  local limit="$1"
  shift
  "${PYTHON3}" "${HELPER}" bounded "${limit}" "$@"
}

# modules

# go_list_modules prints one line per module: path, version, and the path and
# version of the module that replaces it, separated by "|".
#
# The go command is the only thing that knows how the graph resolved: reading
# go.mod directly would miss the replacements, the excludes and the minimum
# version selection that decide what is actually built. The listing is read
# as the JSON the go command prints, which is what the specification names.
go_list_modules() {
  local listing
  if ! listing="$(cd "${ROOT}" && go list -m -json all 2>/dev/null)"; then
    log_error "go list -m -json all failed in ${ROOT}"
    return 1
  fi
  printf '%s' "${listing}" | "${PYTHON3}" "${HELPER}" modules
}

# module_version prints the version a module resolves to, or nothing when the
# module is not in the graph.
module_version() {
  local wanted="$1"
  awk -F'|' -v m="${wanted}" '$1 == m { print $2; exit }' "${MODULES_FILE}"
}

# module_replacement prints the path a module is replaced by, or nothing.
module_replacement() {
  local wanted="$1"
  awk -F'|' -v m="${wanted}" '$1 == m { print $3; exit }' "${MODULES_FILE}"
}

# k8s_minor prints the minor of a Kubernetes module version, or nothing when
# the version is not a vMAJOR.MINOR.PATCH. A pseudo-version has no minor to
# speak of, and a module whose version is "(devel)" is not a release.
k8s_minor() {
  local version="$1"
  [[ "${version}" =~ ^v([0-9]+)\.([0-9]+)\. ]] || return 0
  printf 'v%s.%s\n' "${BASH_REMATCH[1]}" "${BASH_REMATCH[2]}"
}

# staged_version prints the version a staged module copy claims, or nothing
# when there is no staged copy of that module.
staged_version() {
  local module="$1"
  local stamp="${ROOT}/staging/${module}/_VERSION_"
  [[ -f "${stamp}" ]] || return 0
  tr -d '[:space:]' <"${stamp}"
}

# staged_replacements prints the modules the graph replaces with a copy under
# staging, one per line: the module, its version, and the path of the copy
# relative to staging. The copies are found through the replacement paths the
# graph resolved, so a copy is found at whatever depth it sits and not only at
# a fixed one.
staged_replacements() {
  awk -F'|' '{
    path = $3
    sub(/^\.\//, "", path)
    if (path !~ /^staging\//) next
    sub(/^staging\//, "", path)
    print $1 "|" $2 "|" path
  }' "${MODULES_FILE}"
}

# staged_module_of prints the graph module whose replacement points at the
# given staged directory. A staged tree is reached through a `replace`
# directive, so this is how a pin and a staged copy are put back together.
staged_module_of() {
  local staged_rel="$1"
  awk -F'|' -v s="${staged_rel}" '{
    path = $3
    sub(/^\.\//, "", path)
    sub(/^staging\//, "", path)
    if (path == s) { print $1; exit }
  }' "${MODULES_FILE}"
}

# release_cohort prints the Kubernetes modules in the graph that upstream
# publishes in the same release line as the ones the specification names. A
# module belongs to that line when it sits under k8s.io and carries a v0
# release version, which is the shape upstream gives the modules it publishes
# with the Kubernetes release. The modules published on their own cadence are
# left out, because their version does not follow the release line.
release_cohort() {
  local module
  while IFS= read -r module; do
    [[ -n "${module}" ]] || continue
    list_contains "${module}" ${INDEPENDENT_MODULES[@]+"${INDEPENDENT_MODULES[@]}"} && continue
    list_contains "${module}" ${OPTIONAL_OWN_CADENCE_MODULES[@]+"${OPTIONAL_OWN_CADENCE_MODULES[@]}"} && continue
    printf '%s\n' "${module}"
  done < <(
    awk -F'|' '$1 ~ /^k8s\.io\// && $2 ~ /^v0\.[0-9]+\.[0-9]+$/ { print $1 }' "${MODULES_FILE}" |
      LC_ALL=C sort
  )
}

# path_relative_to prints the path of a target relative to a base directory.
# The base is always an ancestor of the target.
path_relative_to() {
  local target="$1" base="$2" out=""
  while [[ "${target}" != "${base}" ]]; do
    if [[ "${target}" == "/" ]]; then
      log_error "cannot express ${target} relative to ${base}"
      return 1
    fi
    out="$(basename "${target}")/${out}"
    target="$(dirname "${target}")"
  done
  printf '%s' "${out%/}"
}

# git_base prints the directory git resolves patch paths against: the
# repository root when the tree is in a repository, and the tool's root
# otherwise. A patch names its files relative to the copy it patches, so the
# check runs from the base with the copy's path as a directory prefix.
git_base() {
  local top
  if top="$(git -C "${ROOT}" rev-parse --show-toplevel 2>/dev/null)" && [[ -n "${top}" ]]; then
    printf '%s' "${top}"
    return
  fi
  printf '%s' "${ROOT}"
}

# patch_state prints the state of one staged patch: applies, applied,
# rejected or timeout. The two probes are exact, so a patch that no longer
# matches its staged copy is told apart from one that is already in it, and
# neither probe writes to the staged tree.
#
# The forward probe asks whether the patch would still apply to the staged
# copy. The reverse probe asks whether the staged copy already carries it.
# When neither can be answered, the finding claims only that the staged copy
# and the patch disagree, and not why. A probe that ran out of time says
# nothing about the patch and is never counted as applied.
patch_state() {
  local target_rel="$1" patch="$2" base="$3"
  local dir_arg status
  if ! dir_arg="$(path_relative_to "${ROOT}/${target_rel}" "${base}")"; then
    printf 'error:path\n'
    return 0
  fi
  status=0
  run_bounded "${PATCH_CHECK_TIMEOUT}" git -C "${base}" apply --check -p1 \
    --directory="${dir_arg}" "${patch}" >/dev/null 2>&1 || status=$?
  if [[ ${status} -eq 0 ]]; then
    printf 'applies\n'
    return 0
  fi
  if [[ ${status} -eq 124 ]]; then
    printf 'timeout\n'
    return 0
  fi
  if [[ ${status} -ne 1 ]]; then
    printf 'error:%s\n' "${status}"
    return 0
  fi
  status=0
  run_bounded "${PATCH_CHECK_TIMEOUT}" git -C "${base}" apply --check --reverse -p1 \
    --directory="${dir_arg}" "${patch}" >/dev/null 2>&1 || status=$?
  if [[ ${status} -eq 0 ]]; then
    printf 'applied\n'
    return 0
  fi
  if [[ ${status} -eq 124 ]]; then
    printf 'timeout\n'
    return 0
  fi
  if [[ ${status} -ne 1 ]]; then
    printf 'error:%s\n' "${status}"
    return 0
  fi
  printf 'rejected\n'
  return 0
}

# check_modules is the whole of the modules mode.
check_modules() {
  local fails=0
  local work
  work="$(make_workdir)"
  MODULES_FILE="${work}/modules.txt"
  require_tools
  go_list_modules >"${MODULES_FILE}"

  # Every required module must be present. A module that is absent from the
  # graph is not a version problem, it is a dependency that stopped being
  # required, and the two are reported differently because they are fixed
  # differently.
  local module
  for module in "${K8S_MODULES[@]}" "${INDEPENDENT_MODULES[@]}"; do
    if [[ -z "$(module_version "${module}")" ]]; then
      log_error "required module missing from the graph: ${module}"
      fails=$((fails + 1))
    fi
  done

  # Every Kubernetes module in the release cohort must be on the same minor.
  # This is the check that catches a half-finished bump: one module moved and
  # its neighbours did not, and the graph still resolves. The cohort is the
  # modules the specification names plus the ones the graph carries from the
  # same release line, so a module that only this check knows about is still
  # checked when it appears.
  local cohort=()
  for module in "${K8S_MODULES[@]}"; do
    cohort+=("${module}")
  done
  while IFS= read -r module; do
    [[ -n "${module}" ]] || continue
    list_contains "${module}" ${cohort[@]+"${cohort[@]}"} && continue
    cohort+=("${module}")
  done < <(release_cohort)

  # A module the graph may carry joins the cohort when it is there and when its
  # version has the shape of a release line version. A module of the release
  # line that sits on an older line is a mismatch the check has to name, so it
  # is compared like any other member of the cohort.
  for module in "${OPTIONAL_RELEASE_MODULES[@]}"; do
    local optional_version
    optional_version="$(module_version "${module}")"
    [[ -n "${optional_version}" ]] || continue
    [[ "${optional_version}" =~ ^v0\.[0-9]+\.[0-9]+$ ]] || continue
    list_contains "${module}" ${cohort[@]+"${cohort[@]}"} && continue
    cohort+=("${module}")
  done

  local minor="" minor_source=""
  for module in "${cohort[@]}"; do
    local version
    version="$(module_version "${module}")"
    local this_minor
    this_minor="$(k8s_minor "${version}")"
    [[ -n "${this_minor}" ]] || continue
    if [[ -z "${minor}" ]]; then
      minor="${this_minor}"
      minor_source="${module}"
    elif [[ "${this_minor}" != "${minor}" ]]; then
      log_error "Kubernetes minor versions disagree: ${module} is ${this_minor} but ${minor_source} is ${minor}"
      fails=$((fails + 1))
    fi
  done
  if [[ -n "${minor}" ]]; then
    log_info "kubernetes minor: ${minor}"
  fi

  # A staged module carries the version its pin claims. The staged tree is
  # what the build compiles, so a stamp that disagrees with the pin in the
  # graph means the tree and the pin have drifted apart and one of them is
  # wrong. The comparison is against the PIN, not against the replacement:
  # a staged copy has no version of its own, and the version the graph names
  # is the one the replacement is standing in for.
  #
  # The copies are found through the replacement paths the graph resolved, so
  # a copy is checked at whatever depth it sits, and a copy the graph
  # replaces but that carries no stamp is a finding rather than a skip.
  local graph_module graph_version staged_rel stamp_version
  while IFS='|' read -r graph_module graph_version staged_rel; do
    [[ -n "${graph_module}" ]] || continue
    if [[ ! -f "${ROOT}/staging/${staged_rel}/_VERSION_" ]]; then
      log_error "staged module ${staged_rel} has no version stamp but the graph replaces it"
      fails=$((fails + 1))
      continue
    fi
    stamp_version="$(staged_version "${staged_rel}")"
    if [[ -z "${stamp_version}" ]]; then
      log_error "staged module ${staged_rel} has an empty version stamp but the graph replaces it"
      fails=$((fails + 1))
      continue
    fi
    if [[ "${graph_version}" != "${stamp_version}" ]]; then
      log_error "staged module ${staged_rel} is stamped ${stamp_version} but the graph pins ${graph_module} at ${graph_version}"
      fails=$((fails + 1))
    fi
  done < <(staged_replacements)

  # The other direction: a staged copy that carries a stamp has to be the
  # replacement of a module in the graph. A stamp that no module claims means
  # the tree and the graph have drifted apart. The copies are found by their
  # stamp, so a copy is found at whatever depth it sits.
  local stamp
  while IFS= read -r stamp; do
    staged_rel="${stamp#"${ROOT}/staging/"}"
    staged_rel="${staged_rel%/_VERSION_}"
    stamp_version="$(staged_version "${staged_rel}")"
    if [[ -z "$(staged_module_of "${staged_rel}")" ]]; then
      local claim="${stamp_version:+ (${stamp_version})}"
      log_error "staged module ${staged_rel}${claim} is not the replacement of any module in the graph"
      fails=$((fails + 1))
    fi
  done < <(find "${ROOT}/staging" -type f -name '_VERSION_' 2>/dev/null | LC_ALL=C sort)

  # The staged patches are the other half of the staged tree. A patch that no
  # longer applies is a silent loss of behaviour, so each one is checked
  # against the staged copy it targets. The patch lives under hack/staging
  # and the copy it patches lives under staging, and the two paths have the
  # same shape below those two roots, so the copy is found by the path the
  # patch has, not by the name of the directory it sits in. A patch with no
  # staged copy is a finding: the patch would never be applied.
  local base
  base="$(git_base)"
  local patch
  while IFS= read -r patch; do
    [[ -n "${patch}" ]] || continue
    local patch_rel="${patch#"${ROOT}/"}"
    local patch_dir_rel="${patch_rel#"hack/staging/"}"
    patch_dir_rel="${patch_dir_rel%/*}"
    local target_rel="staging/${patch_dir_rel}"
    if [[ ! -d "${ROOT}/${target_rel}" ]]; then
      log_error "staged patch ${patch_rel} has no staged target directory ${target_rel}"
      fails=$((fails + 1))
      continue
    fi
    local state
    state="$(patch_state "${target_rel}" "${patch}" "${base}")"
    case "${state}" in
      applied)
        log_info "staged patch already applied: ${patch_rel}"
        ;;
      applies)
        log_error "staged patch is not applied to the staged copy: ${patch_rel}"
        fails=$((fails + 1))
        ;;
      rejected)
        log_error "staged patch does not apply: ${patch_rel}"
        fails=$((fails + 1))
        ;;
      timeout)
        log_error "staged patch check was inconclusive: ${patch_rel} (the check timed out)"
        fails=$((fails + 1))
        ;;
      *)
        log_error "staged patch check failed: ${patch_rel} (the check exited ${state#error:})"
        fails=$((fails + 1))
        ;;
    esac
  done < <(
    if [[ -d "${ROOT}/hack/staging" ]]; then
      find "${ROOT}/hack/staging" -type f -name '*.patch' | LC_ALL=C sort
    fi
  )

  # The report, so the graph is a recorded fact and not only a verdict. Only
  # the modules this check reasons about are listed: the whole graph is
  # several hundred entries and printing them buries the ones under review.
  log_info "resolved module graph (modules under review):"
  local reported=()
  for module in "${K8S_MODULES[@]}" "${INDEPENDENT_MODULES[@]}" \
    "${OPTIONAL_OWN_CADENCE_MODULES[@]}" "${OPTIONAL_RELEASE_MODULES[@]}" "${cohort[@]}"; do
    list_contains "${module}" ${reported[@]+"${reported[@]}"} && continue
    reported+=("${module}")
    local version replacement
    version="$(module_version "${module}")"
    [[ -n "${version}" ]] || continue
    replacement="$(module_replacement "${module}")"
    if [[ -n "${replacement}" ]]; then
      printf '  %s %s (replaced by %s)\n' "${module}" "${version}" "${replacement}"
    else
      printf '  %s %s\n' "${module}" "${version}"
    fi
  done

  if [[ ${fails} -gt 0 ]]; then
    printf 'module check failed with %s finding(s)\n' "${fails}" >&2
    return 1
  fi
  log_info "module check passed"
  return 0
}

# Dispatch

main() {
  local command=""

  # The root is an option rather than a positional argument because the
  # positional arguments of snapshot and compare are paths, and a path and a
  # root are not told apart by their shape.
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --root)
        if [[ $# -lt 2 ]]; then
          log_error "--root needs a directory"
          return 2
        fi
        ROOT="$2"
        shift 2
        ;;
      --root=*)
        ROOT="${1#--root=}"
        shift
        ;;
      *)
        break
        ;;
    esac
  done

  if [[ -z "${ROOT}" ]]; then
    ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
  fi
  # The physical path. A root spelled /var/... and a path derived from it
  # spelled /private/var/... are one directory and two strings, and every
  # comparison between them fails in a way that reads as a content change.
  ROOT="$(cd "${ROOT}" && pwd -P)"

  command="${1:-}"
  shift || true

  case "${command}" in
    modules)
      check_modules
      ;;
    "" | -h | --help | help)
      sed -n '2,/^set -euo/p' "${BASH_SOURCE[0]}" | sed '$d'
      ;;
    *)
      log_error "unknown command: ${command}"
      return 2
      ;;
  esac
}

main "$@"
