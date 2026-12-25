#!/usr/bin/env bash
# hack/check/autosync-selftest.sh - fast static checks for .auto-sync/ and auto-sync.yml.
#
# Usage:
#   bash hack/check/autosync-selftest.sh [fast|all|common] [repo-root]
#   bash hack/check/autosync-selftest.sh [repo-root]
set -euo pipefail

usage() {
  cat >&2 <<'EOF'
Usage:
  bash hack/check/autosync-selftest.sh [fast|all|common] [repo-root]
  bash hack/check/autosync-selftest.sh [repo-root]
EOF
}

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
DEFAULT_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd -P)"
ROOT_DIR="${DEFAULT_ROOT}"

if [[ $# -ge 1 ]]; then
  if [[ -d "${1}" ]]; then
    ROOT_DIR="$(cd "${1}" && pwd -P)"
  else
    case "${1}" in
      fast|all|common)
        if [[ $# -ge 2 ]]; then
          if [[ ! -d "${2}" ]]; then
            echo "FAIL: repo-root does not exist: ${2}" >&2
            exit 2
          fi
          ROOT_DIR="$(cd "${2}" && pwd -P)"
        fi
        ;;
      -h|--help)
        usage
        exit 0
        ;;
      *)
        echo "FAIL: unknown mode or missing directory: ${1}" >&2
        usage
        exit 2
        ;;
    esac
  fi
fi

FAILS=0
PASSES=0
TMP_PYCACHE=""
TMP_SELFTEST_ROOT=""
TMP_ROUTER_STAG=""

cleanup_on_exit() {
  if [[ -n "${TMP_PYCACHE}" && -d "${TMP_PYCACHE}" ]]; then
    rm -rf "${TMP_PYCACHE}"
  fi
  if [[ -n "${TMP_SELFTEST_ROOT}" && -d "${TMP_SELFTEST_ROOT}" ]]; then
    rm -rf "${TMP_SELFTEST_ROOT}"
  fi
  if [[ -n "${TMP_ROUTER_STAG}" && -d "${TMP_ROUTER_STAG}" ]]; then
    rm -rf "${TMP_ROUTER_STAG}"
  fi
}
trap cleanup_on_exit EXIT

pass() {
  printf 'PASS  %s\n' "$1"
  PASSES=$((PASSES + 1))
}

fail() {
  printf 'FAIL  %s\n' "$1" >&2
  FAILS=$((FAILS + 1))
}

resolve_shellcheck() {
  if [[ -n "${SHELLCHECK_BIN:-}" ]]; then
    if [[ ! -x "${SHELLCHECK_BIN}" ]]; then
      echo "COULD-NOT-RUN: SHELLCHECK_BIN (${SHELLCHECK_BIN}) is not executable." >&2
      return 2
    fi
    printf '%s\n' "${SHELLCHECK_BIN}"
    return 0
  fi

  local lib_dir="${ROOT_DIR}/hack/lib"
  if [[ -f "${lib_dir}/util.sh" && -f "${lib_dir}/log.sh" && -f "${lib_dir}/style.sh" ]]; then
    # shellcheck source=../lib/util.sh
    # shellcheck disable=SC1091
    source "${lib_dir}/util.sh"
    # shellcheck source=../lib/log.sh
    # shellcheck disable=SC1091
    source "${lib_dir}/log.sh"
    # shellcheck source=../lib/style.sh
    # shellcheck disable=SC1091
    source "${lib_dir}/style.sh"
    if gpustack::lint::shellcheck::validate >/dev/null 2>&1; then
      gpustack::lint::shellcheck::bin
      return 0
    fi
  fi

  local sys_sc
  sys_sc="$(command -v shellcheck 2>/dev/null || true)"
  if [[ -n "${sys_sc}" ]]; then
    printf '%s\n' "${sys_sc}"
    return 0
  fi

  echo "COULD-NOT-RUN: shellcheck could not be resolved or installed." >&2
  return 2
}

if [[ ! -d "${ROOT_DIR}/.auto-sync" ]]; then
  echo "FAIL: missing .auto-sync directory under ${ROOT_DIR}" >&2
  exit 1
fi

SHELLCHECK_CMD="$(resolve_shellcheck)" || exit 2

echo "== shell syntax and shellcheck =="
SH_FILES=("${ROOT_DIR}/hack/check/autosync-selftest.sh")
while IFS= read -r f; do
  [[ -n "${f}" ]] && SH_FILES+=("${f}")
done < <(find "${ROOT_DIR}/.auto-sync" -type f -name '*.sh' | sort)

for file in "${SH_FILES[@]}"; do
  rel="${file#"${ROOT_DIR}/"}"
  if bash -n "${file}"; then
    pass "bash -n ${rel}"
  else
    fail "bash -n ${rel}"
  fi
  if "${SHELLCHECK_CMD}" -x --severity=info "${file}"; then
    pass "shellcheck ${rel}"
  else
    fail "shellcheck ${rel}"
  fi
done

echo "== python syntax =="
PY_FILES=()
while IFS= read -r pf; do
  [[ -n "${pf}" ]] && PY_FILES+=("${pf}")
done < <(find "${ROOT_DIR}/.auto-sync" -type f -name '*.py' | sort)

TMP_PYCACHE="$(mktemp -d)"
for pf in "${PY_FILES[@]}"; do
  rel="${pf#"${ROOT_DIR}/"}"
  if PYTHONPYCACHEPREFIX="${TMP_PYCACHE}" python3 -m py_compile "${pf}"; then
    pass "py_compile ${rel}"
  else
    fail "py_compile ${rel}"
  fi
done

echo "== TaskpackSuite, Taskpack 2.0 manifests, digests, memory, proposals, holds, and workflow validation =="
if python3 -B - "${ROOT_DIR}" <<'PY'
import glob
import hashlib
import importlib.util
import json
import os
import re
import shutil
import subprocess
import sys

root = sys.argv[1]
autosync_dir = os.path.join(root, ".auto-sync")

try:
    import yaml  # type: ignore
except ImportError:
    yaml = None


def _strip_yaml_scalar(val: str) -> object:
    val = val.strip()
    if not val:
        return ""
    if len(val) >= 2 and val[0] == val[-1] and val[0] in ("'", '"'):
        return val[1:-1]
    val = re.sub(r"\s+#.*$", "", val).strip()
    if val == "[]":
        return []
    if val.startswith("[") and val.endswith("]"):
        inner = val[1:-1].strip()
        return [_strip_yaml_scalar(x) for x in inner.split(",")] if inner else []
    if val in ("true", "True"):
        return True
    if val in ("false", "False"):
        return False
    if re.fullmatch(r"-?\d+", val):
        return int(val)
    return val


def _parse_yaml_stdlib(raw: str, path: str) -> dict:
    root_obj: dict = {}
    stack: list[tuple[int, object]] = [(-1, root_obj)]
    pending: tuple[int, dict, str] | None = None
    block_indent: int | None = None
    key_val_re = re.compile(r"^([^:\s][^:]*?):(?:\s+(.*)|)$")

    for lineno, line in enumerate(raw.splitlines(), start=1):
        if not line.strip():
            continue
        indent = len(line) - len(line.lstrip(" "))
        if "\t" in line[:indent]:
            raise ValueError(f"{path}:{lineno}: tab indentation is not allowed in YAML")
        stripped = line.strip()
        if block_indent is not None:
            if indent > block_indent:
                continue
            block_indent = None
        if stripped.startswith("#"):
            continue

        is_seq = stripped.startswith("- ") or stripped == "-"
        if pending is not None and (indent > pending[0] or (indent == pending[0] and is_seq)):
            p_indent, p_dict, p_key = pending
            new_container: object = [] if is_seq else {}
            p_dict[p_key] = new_container
            stack.append((p_indent, new_container))
            pending = None
        elif pending is not None:
            _, p_dict, p_key = pending
            p_dict[p_key] = None
            pending = None

        while len(stack) > 1 and indent <= stack[-1][0]:
            stack.pop()

        cur = stack[-1][1]
        if is_seq:
            if not isinstance(cur, list):
                raise ValueError(f"{path}:{lineno}: unexpected list item")
            rest = stripped[1:].strip()
            m = key_val_re.match(rest) if rest else None
            if not rest:
                item_dict: dict = {}
                cur.append(item_dict)
                stack.append((indent, item_dict))
            elif m:
                k = m.group(1).strip().strip("'\"")
                v = (m.group(2) or "").strip()
                item_dict = {}
                cur.append(item_dict)
                stack.append((indent, item_dict))
                if not v or v.startswith("#"):
                    pending = (indent + 2, item_dict, k)
                elif v[0] in ("|", ">") and len(v) <= 2:
                    item_dict[k] = ""
                    block_indent = indent + 2
                else:
                    item_dict[k] = _strip_yaml_scalar(v)
            else:
                cur.append(_strip_yaml_scalar(rest))
        else:
            if not isinstance(cur, dict):
                raise ValueError(f"{path}:{lineno}: expected mapping entry")
            m = key_val_re.match(stripped)
            if not m:
                raise ValueError(f"{path}:{lineno}: expected 'key: value'")
            k = m.group(1).strip().strip("'\"")
            v = (m.group(2) or "").strip()
            if not v or v.startswith("#"):
                pending = (indent, cur, k)
            elif v[0] in ("|", ">") and len(v) <= 2:
                cur[k] = ""
                block_indent = indent
            else:
                cur[k] = _strip_yaml_scalar(v)

    if pending is not None:
        _, p_dict, p_key = pending
        p_dict[p_key] = None
    return root_obj


def load_yaml(path: str):
    with open(path, "r", encoding="utf-8") as f:
        raw = f.read()
    if yaml is not None:
        return yaml.safe_load(raw)
    ruby_bin = shutil.which("ruby")
    if ruby_bin:
        res = subprocess.run(
            [ruby_bin, "-ryaml", "-rjson", "-e", "puts JSON.generate(YAML.safe_load(STDIN.read))"],
            input=raw,
            text=True,
            capture_output=True,
        )
        if res.returncode != 0:
            raise RuntimeError(res.stderr.strip() or f"ruby YAML parse failed for {path}")
        return json.loads(res.stdout)
    yq_bin = shutil.which("yq")
    if yq_bin:
        res = subprocess.run(
            [yq_bin, "-o=json", "."],
            input=raw,
            text=True,
            capture_output=True,
        )
        if res.returncode != 0:
            raise RuntimeError(res.stderr.strip() or f"yq YAML parse failed for {path}")
        return json.loads(res.stdout)
    return _parse_yaml_stdlib(raw, path)


def check_repo_file(rel_path: object, label: str) -> str:
    if not isinstance(rel_path, str) or not rel_path.strip():
        raise AssertionError(f"{label}: expected non-empty path string, got {rel_path!r}")
    if os.path.isabs(rel_path):
        raise AssertionError(f"{label}: path must be repo-relative, got {rel_path!r}")
    full = os.path.join(root, rel_path)
    if not os.path.isfile(full):
        raise AssertionError(f"{label}: referenced file does not exist: {rel_path}")
    return full


def check_scope_glob(pattern: object, label: str) -> None:
    if not isinstance(pattern, str) or not pattern.strip():
        raise AssertionError(f"{label}: expected non-empty glob string, got {pattern!r}")
    if os.path.isabs(pattern) or pattern.startswith("./") or pattern.endswith("/"):
        raise AssertionError(f"{label}: invalid scope pattern {pattern!r}")
    if pattern.endswith("/**"):
        base_rel = pattern[:-3]
        if "**" in base_rel:
            raise AssertionError(f"{label}: '**' is only allowed as trailing '/**' in {pattern!r}")
        if "*" not in base_rel and "?" not in base_rel:
            full = os.path.join(root, base_rel)
            if os.path.isfile(full):
                raise AssertionError(f"{label}: exact file {base_rel!r} must not end with '/**'")
            if not os.path.isdir(full):
                raise AssertionError(f"{label}: directory {base_rel!r} does not exist for {pattern!r}")
    else:
        if "**" in pattern:
            raise AssertionError(f"{label}: invalid '**' placement in {pattern!r}")
        if "*" not in pattern and "?" not in pattern:
            full = os.path.join(root, pattern)
            if os.path.isdir(full):
                raise AssertionError(
                    f"{label}: directory {pattern!r} MUST use explicit '{pattern}/**' under Taskpack 2.0"
                )
            if not os.path.isfile(full):
                raise AssertionError(f"{label}: exact file {pattern!r} does not exist")


def sha256_tree(dir_path: str) -> str:
    # Matches Loopwright's computeDirectoryTreeDigest in packages/taskpack/src/digests.ts.
    rows: list[tuple[str, int, str]] = []
    for cur_root, dirs, files in os.walk(dir_path):
        dirs.sort()
        for fn in sorted(files):
            full = os.path.join(cur_root, fn)
            rel = os.path.relpath(full, dir_path).replace(os.sep, "/")
            data = open(full, "rb").read()
            fhash = hashlib.sha256(data).hexdigest()
            rows.append((rel, len(data), fhash))
    rows.sort(key=lambda item: item[0])
    h = hashlib.sha256()
    h.update(b"loopwright.dev/digests/tree/v1\n")
    for rel, size, fhash in rows:
        h.update(f"{rel}\0{size}\0{fhash}\n".encode("utf-8"))
    return h.hexdigest()


def canonical_json(value: object) -> str:
    # Matches @loopwright/memory canonical() in packages/memory/src/schema.ts.
    if value is None or isinstance(value, (bool, int, float, str)):
        return json.dumps(value, ensure_ascii=False, separators=(",", ":"))
    if isinstance(value, list):
        return "[" + ",".join(canonical_json(item) for item in value) + "]"
    if isinstance(value, dict):
        return (
            "{"
            + ",".join(
                json.dumps(k, ensure_ascii=False, separators=(",", ":")) + ":" + canonical_json(value[k])
                for k in sorted(value.keys())
            )
            + "}"
        )
    raise TypeError(f"unsupported JSON type: {type(value)!r}")


FORBIDDEN_ENV_RE = re.compile(
    r"(?:^|_)(?:TOKEN|SECRET|PASSWORD|PASSWD|API_KEY|APIKEY|PRIVATE_KEY|ACCESS_KEY|CREDENTIAL)(?:$|_)"
)
FORBIDDEN_ENV_PREFIXES = ("LOOPWRIGHT_", "GITHUB_APP_", "INPUT_", "ACTIONS_", "RUNNER_", "GIT_")
EXPECTED_DOMAINS = ["slicing", "kv-transfer", "router", "priors", "charts", "k8s-deps", "vendor-libs"]
MAX_LOOPWRIGHT_PATTERNS = 128
GITHUB_BUILT_IN_PROTECTED = {
    ".git",
    ".github",
    ".loopwright",
    ".agents",
    ".claude",
    ".codex",
    "AGENTS.md",
    "CLAUDE.md",
}

taskpacks = sorted(glob.glob(os.path.join(autosync_dir, "*-taskpack.yaml")))
if len(taskpacks) != 7:
    raise AssertionError(f"expected 7 *-taskpack.yaml files under .auto-sync, found {len(taskpacks)}")

seen_lockfiles: set[str] = set()
manifest_by_rel: dict[str, dict] = {}

for tp in taskpacks:
    rel_tp = os.path.relpath(tp, root).replace(os.sep, "/")
    doc = load_yaml(tp)
    if not isinstance(doc, dict):
        raise AssertionError(f"{rel_tp}: expected YAML mapping")
    if doc.get("apiVersion") != "loopwright.dev/v1alpha1":
        raise AssertionError(f"{rel_tp}: apiVersion must be loopwright.dev/v1alpha1")
    if doc.get("kind") != "Taskpack":
        raise AssertionError(f"{rel_tp}: kind must be Taskpack")

    meta = doc.get("metadata") or {}
    tp_name = meta.get("name")
    if not isinstance(tp_name, str) or not tp_name:
        raise AssertionError(f"{rel_tp}: missing metadata.name")

    spec = doc.get("spec")
    if not isinstance(spec, dict):
        raise AssertionError(f"{rel_tp}: missing spec mapping")

    execution = spec.get("execution")
    if not isinstance(execution, dict) or execution.get("mode") != "strict":
        raise AssertionError(f"{rel_tp}: spec.execution.mode must be 'strict'")
    digests_cfg = execution.get("digests")
    if not isinstance(digests_cfg, dict) or digests_cfg.get("pinDigests") is not True:
        raise AssertionError(f"{rel_tp}: spec.execution.digests.pinDigests must be true")
    lockfile_rel = digests_cfg.get("lockfile")
    lockfile_full = check_repo_file(lockfile_rel, f"{rel_tp} spec.execution.digests.lockfile")
    if lockfile_rel in seen_lockfiles:
        raise AssertionError(f"{rel_tp}: duplicate digest lockfile {lockfile_rel!r} across taskpacks")
    seen_lockfiles.add(lockfile_rel)

    lock_doc = json.load(open(lockfile_full, "r", encoding="utf-8"))
    if lock_doc.get("taskpack") != tp_name:
        raise AssertionError(
            f"{lockfile_rel}: taskpack {lock_doc.get('taskpack')!r} != manifest {tp_name!r}"
        )
    for entry in lock_doc.get("entries") or []:
        epath = entry.get("path", "")
        ekind = entry.get("kind", "")
        ewant = entry.get("sha256", "")
        efull = os.path.join(root, epath)
        if ekind == "directory":
            egot = sha256_tree(efull)
        else:
            egot = hashlib.sha256(open(efull, "rb").read()).hexdigest()
        if egot != ewant:
            raise AssertionError(
                f"{lockfile_rel}: digest drift for {epath} ({ekind}): lockfile={ewant[:12]} != actual={egot[:12]}"
            )

    preflight = spec.get("preflight")
    if not isinstance(preflight, dict):
        raise AssertionError(f"{rel_tp}: missing spec.preflight mapping")
    pf_script = check_repo_file(preflight.get("script"), f"{rel_tp} spec.preflight.script")
    if not os.access(pf_script, os.X_OK):
        raise AssertionError(f"{rel_tp}: preflight script {preflight.get('script')} must be executable")
    for env_name in preflight.get("env") or []:
        if (
            not isinstance(env_name, str)
            or env_name in ("GITHUB_TOKEN", "GH_TOKEN")
            or env_name.startswith(FORBIDDEN_ENV_PREFIXES)
            or FORBIDDEN_ENV_RE.search(env_name)
        ):
            raise AssertionError(f"{rel_tp}: forbidden preflight env variable {env_name!r}")

    scope = spec.get("scope")
    if not isinstance(scope, dict):
        raise AssertionError(f"{rel_tp}: missing spec.scope mapping")
    writable = scope.get("writable")
    protected = scope.get("protected")
    if not isinstance(writable, list) or not writable:
        raise AssertionError(f"{rel_tp}: spec.scope.writable must be non-empty")
    if not isinstance(protected, list):
        raise AssertionError(f"{rel_tp}: spec.scope.protected must be a list")
    for idx, pat in enumerate(writable):
        check_scope_glob(pat, f"{rel_tp} spec.scope.writable[{idx}]")
    for idx, pat in enumerate(protected):
        check_scope_glob(pat, f"{rel_tp} spec.scope.protected[{idx}]")

    instructions = spec.get("instructions")
    if not isinstance(instructions, list) or not instructions:
        raise AssertionError(f"{rel_tp}: spec.instructions must be a non-empty list")
    for idx, instr in enumerate(instructions):
        instr_path = instr.get("path") if isinstance(instr, dict) else instr
        check_repo_file(instr_path, f"{rel_tp} spec.instructions[{idx}]")

    proposal = spec.get("proposal")
    if not isinstance(proposal, dict):
        raise AssertionError(f"{rel_tp}: missing spec.proposal mapping")
    prop_full = check_repo_file(proposal.get("path"), f"{rel_tp} spec.proposal.path")
    if proposal.get("path") not in writable:
        raise AssertionError(f"{rel_tp}: spec.proposal.path must appear as an exact file in spec.scope.writable")
    req_fields = proposal.get("requiredFields")
    if isinstance(req_fields, list):
        with open(prop_full, "r", encoding="utf-8") as pf_handle:
            prop_obj = json.load(pf_handle)
        missing_fields = [rf for rf in req_fields if rf not in prop_obj]
        if missing_fields:
            raise AssertionError(
                f"{rel_tp}: proposal {proposal.get('path')} missing requiredFields {missing_fields!r}"
            )

    baseline_align = spec.get("baselineAlignment")
    if not isinstance(baseline_align, dict) or baseline_align.get("policy") not in ("extract-context", "fail-fast"):
        raise AssertionError(
            f"{rel_tp}: spec.baselineAlignment.policy must be 'extract-context' or 'fail-fast', got {baseline_align!r}"
        )
    if "maxConflictFiles" in baseline_align:
        mcf = baseline_align["maxConflictFiles"]
        if isinstance(mcf, bool) or not isinstance(mcf, int) or not (1 <= mcf <= 64):
            raise AssertionError(f"{rel_tp}: spec.baselineAlignment.maxConflictFiles out of range: {mcf!r}")
    if "maxConflictBytes" in baseline_align:
        mcb = baseline_align["maxConflictBytes"]
        if isinstance(mcb, bool) or not isinstance(mcb, int) or not (1024 <= mcb <= 262144):
            raise AssertionError(f"{rel_tp}: spec.baselineAlignment.maxConflictBytes out of range: {mcb!r}")

    verification = spec.get("verification")
    if not isinstance(verification, dict):
        raise AssertionError(f"{rel_tp}: missing spec.verification mapping")
    local_checks = verification.get("localChecks")
    if not isinstance(local_checks, list):
        raise AssertionError(f"{rel_tp}: spec.verification.localChecks must be a list")
    has_cmd_v1 = False
    for idx, chk in enumerate(local_checks):
        if not isinstance(chk, dict):
            raise AssertionError(f"{rel_tp}: localChecks[{idx}] must be a mapping")
        params = chk.get("parameters")
        if chk.get("implementation") == "command.v1":
            has_cmd_v1 = True
            if not isinstance(params, dict):
                raise AssertionError(f"{rel_tp}: command.v1 missing parameters")
            check_repo_file(
                params.get("script"),
                f"{rel_tp} spec.verification.localChecks[{idx}].parameters.script",
            )
            toolchains = params.get("toolchainPaths")
            if toolchains is not None:
                if not isinstance(toolchains, list) or not all(
                    isinstance(p, str) and p.strip() for p in toolchains
                ):
                    raise AssertionError(
                        f"{rel_tp}: command.v1 toolchainPaths must be a list of non-empty strings"
                    )
                if "/usr/local/bin" in toolchains:
                    raise AssertionError(
                        f"{rel_tp}: command.v1 toolchainPaths must not include /usr/local/bin"
                    )
    if not has_cmd_v1:
        raise AssertionError(f"{rel_tp}: expected at least one command.v1 check")

    output_cfg = spec.get("output")
    if not isinstance(output_cfg, dict) or set(output_cfg.get("formats") or []) < {"json", "github-step-summary"}:
        raise AssertionError(f"{rel_tp}: spec.output.formats must include json and github-step-summary")

    manifest_by_rel[rel_tp] = doc
    print(f"PASS  taskpack {rel_tp}")

suite_rel = ".auto-sync/suite.yaml"
suite_path = check_repo_file(suite_rel, suite_rel)
suite_doc = load_yaml(suite_path)
if not isinstance(suite_doc, dict):
    raise AssertionError(f"{suite_rel}: expected YAML mapping")
if suite_doc.get("apiVersion") != "loopwright.dev/v1alpha1":
    raise AssertionError(f"{suite_rel}: apiVersion must be loopwright.dev/v1alpha1")
if suite_doc.get("kind") != "TaskpackSuite":
    raise AssertionError(f"{suite_rel}: kind must be TaskpackSuite")
suite_meta = suite_doc.get("metadata") or {}
if not isinstance(suite_meta.get("name"), str) or not suite_meta["name"].strip():
    raise AssertionError(f"{suite_rel}: missing metadata.name")
suite_spec = suite_doc.get("spec")
if not isinstance(suite_spec, dict):
    raise AssertionError(f"{suite_rel}: missing spec mapping")
suite_domains = suite_spec.get("domains")
if not isinstance(suite_domains, list) or len(suite_domains) != 7:
    raise AssertionError(f"{suite_rel}: expected 7 spec.domains entries, got {suite_domains!r}")

suite_domain_ids: list[str] = []
suite_schedules: set[str] = set()
head_prefixes: list[tuple[str, str]] = []
for idx, d_entry in enumerate(suite_domains):
    if not isinstance(d_entry, dict):
        raise AssertionError(f"{suite_rel}: spec.domains[{idx}] must be a mapping")
    did = d_entry.get("id")
    dtp = d_entry.get("taskpack")
    if not isinstance(did, str) or not did:
        raise AssertionError(f"{suite_rel}: spec.domains[{idx}] missing id")
    if did in suite_domain_ids:
        raise AssertionError(f"{suite_rel}: duplicate domain id {did!r}")
    suite_domain_ids.append(did)
    expected_tp_rel = f".auto-sync/{did}-taskpack.yaml"
    if dtp != expected_tp_rel or dtp not in manifest_by_rel:
        raise AssertionError(
            f"{suite_rel}: domain {did!r} taskpack must be {expected_tp_rel!r}, got {dtp!r}"
        )
    if d_entry.get("enabled", True) is not True:
        raise AssertionError(f"{suite_rel}: domain {did!r} must be enabled")
    scheds = d_entry.get("schedules")
    if not isinstance(scheds, list) or not scheds or not all(isinstance(s, str) and s.strip() for s in scheds):
        raise AssertionError(f"{suite_rel}: domain {did!r} must declare non-empty schedules")
    suite_schedules.update(scheds)
    pub = (manifest_by_rel[dtp].get("spec") or {}).get("publication") or {}
    hbp = str(pub.get("headBranchPrefix") or "")
    if not hbp:
        raise AssertionError(f"{dtp}: missing spec.publication.headBranchPrefix")
    for prev_id, prev_hbp in head_prefixes:
        if hbp.startswith(prev_hbp) or prev_hbp.startswith(hbp):
            raise AssertionError(
                f"{suite_rel}: colliding headBranchPrefix between {prev_id!r} ({prev_hbp!r}) and {did!r} ({hbp!r})"
            )
    head_prefixes.append((did, hbp))

if set(suite_domain_ids) != set(EXPECTED_DOMAINS):
    raise AssertionError(
        f"{suite_rel}: domain set {suite_domain_ids!r} != expected {EXPECTED_DOMAINS!r}"
    )

# Verify Loopwright suite-wide and per-domain protected-path union stays well within 128 patterns.
suite_union: set[str] = set(GITHUB_BUILT_IN_PROTECTED) | {
    suite_rel,
    ".auto-sync/policies",
    ".auto-sync/checks",
    ".auto-sync/scripts",
    ".auto-sync/memory",
    ".auto-sync/taskpack.yaml",
    ".auto-sync/taskpack.yml",
    ".auto-sync/taskpack.json",
    ".auto-sync/digests.lock.json",
}
for entry_name in sorted(os.listdir(autosync_dir)):
    rel_entry = f".auto-sync/{entry_name}"
    if rel_entry == ".auto-sync/proposals":
        for prop_name in sorted(os.listdir(os.path.join(autosync_dir, "proposals"))):
            suite_union.add(f".auto-sync/proposals/{prop_name}")
    else:
        suite_union.add(rel_entry)
for rel_tp, mdoc in manifest_by_rel.items():
    suite_union.add(rel_tp)
    mspec = mdoc["spec"]
    suite_union.add(mspec["execution"]["digests"]["lockfile"])
    suite_union.add(mspec["preflight"]["script"])
    suite_union.add(mspec["memory"]["directory"])
    for instr in mspec["instructions"]:
        suite_union.add(instr["path"] if isinstance(instr, dict) else instr)
    for chk in mspec["verification"]["localChecks"]:
        if chk.get("implementation") == "command.v1":
            suite_union.add(chk["parameters"]["script"])

if len(suite_union) > MAX_LOOPWRIGHT_PATTERNS:
    raise AssertionError(
        f"{suite_rel}: suiteProtectedPaths union ({len(suite_union)}) exceeds {MAX_LOOPWRIGHT_PATTERNS}"
    )
for rel_tp, mdoc in manifest_by_rel.items():
    mspec = mdoc["spec"]
    prop_path = mspec["proposal"]["path"]
    dom_protected = set(mspec["scope"]["protected"]) | (
        (suite_union - GITHUB_BUILT_IN_PROTECTED) - {prop_path}
    )
    if len(dom_protected) > MAX_LOOPWRIGHT_PATTERNS:
        raise AssertionError(
            f"{rel_tp}: merged suite protectedPaths ({len(dom_protected)}) exceeds {MAX_LOOPWRIGHT_PATTERNS}"
        )
print(f"PASS  suite {suite_rel} (protected union={len(suite_union)}/{MAX_LOOPWRIGHT_PATTERNS})")

proposals = sorted(glob.glob(os.path.join(autosync_dir, "proposals", "*.json")))
if len(proposals) != 7:
    raise AssertionError(f"expected 7 proposal JSON files under .auto-sync/proposals, found {len(proposals)}")
for prop in proposals:
    rel_prop = os.path.relpath(prop, root).replace(os.sep, "/")
    with open(prop, "r", encoding="utf-8") as f:
        pdata = json.load(f)
    if not isinstance(pdata, dict):
        raise AssertionError(f"{rel_prop}: expected JSON object")
    sv = pdata.get("schema_version")
    if isinstance(sv, bool) or sv != 1:
        raise AssertionError(f"{rel_prop}: schema_version must be 1, got {sv!r}")
    print(f"PASS  proposal {rel_prop}")

memory_indices = sorted(glob.glob(os.path.join(autosync_dir, "memory", "*", "index.json")))
for midx in memory_indices:
    rel_midx = os.path.relpath(midx, root).replace(os.sep, "/")
    raw_bytes = open(midx, "rb").read()
    if not raw_bytes.endswith(b"\n") or raw_bytes.endswith(b"\n\n"):
        raise AssertionError(f"{rel_midx}: must end with a single trailing LF")
    mdoc = json.loads(raw_bytes.decode("utf-8"))
    if not isinstance(mdoc, dict) or mdoc.get("version") != 1:
        raise AssertionError(f"{rel_midx}: expected version=1 memory index object")
    expected_tp_dir = os.path.basename(os.path.dirname(midx))
    if mdoc.get("taskpack") != expected_tp_dir:
        raise AssertionError(f"{rel_midx}: taskpack {mdoc.get('taskpack')!r} != {expected_tp_dir!r}")
    digest_base = {
        "version": mdoc["version"],
        "taskpack": mdoc["taskpack"],
        "repository": mdoc["repository"],
        "updatedAtMs": mdoc["updatedAtMs"],
        "entries": mdoc["entries"],
        "retired": mdoc["retired"],
    }
    want_digest = hashlib.sha256(
        b"loopwright.dev/memory/memory-store-index/v1alpha1\0"
        + canonical_json(digest_base).encode("utf-8")
    ).hexdigest()
    got_digest = (mdoc.get("storeDigest") or {}).get("hex")
    if got_digest != want_digest:
        raise AssertionError(
            f"{rel_midx}: storeDigest mismatch: got {got_digest!r}, expected {want_digest!r}"
        )
    print(f"PASS  memory {rel_midx}")

holds_mod_path = os.path.join(autosync_dir, "checks", "setting_image_holds.py")
holds_json_path = os.path.join(autosync_dir, "setting-image-holds.json")
spec_mod = importlib.util.spec_from_file_location("setting_image_holds", holds_mod_path)
if spec_mod is None or spec_mod.loader is None:
    raise AssertionError(f"unable to load {holds_mod_path}")
holds_mod = importlib.util.module_from_spec(spec_mod)
spec_mod.loader.exec_module(holds_mod)
holds_mod.load_setting_image_holds(holds_json_path)
print("PASS  setting-image-holds.json via setting_image_holds.py")

workflow_path = os.path.join(root, ".github", "workflows", "auto-sync.yml")
if not os.path.isfile(workflow_path):
    raise AssertionError("missing .github/workflows/auto-sync.yml")
wf_doc = load_yaml(workflow_path)
if not isinstance(wf_doc, dict):
    raise AssertionError(".github/workflows/auto-sync.yml: expected YAML mapping")

wf_on = wf_doc.get("on") if "on" in wf_doc else wf_doc.get(True)
if not isinstance(wf_on, dict):
    raise AssertionError("auto-sync.yml: missing top-level 'on' trigger block")
wf_crons = {
    str(item.get("cron") or "").strip()
    for item in (wf_on.get("schedule") or [])
    if isinstance(item, dict) and str(item.get("cron") or "").strip()
}
if wf_crons != suite_schedules:
    raise AssertionError(
        f"auto-sync.yml: on.schedule crons {sorted(wf_crons)!r} != suite.yaml schedules {sorted(suite_schedules)!r}"
    )

wf_dispatch = wf_on.get("workflow_dispatch") or {}
wf_domain_input = (wf_dispatch.get("inputs") or {}).get("domain") or {}
wf_domain_opts = [str(opt) for opt in (wf_domain_input.get("options") or [])]
expected_dispatch_opts = ["all", *EXPECTED_DOMAINS]
if set(wf_domain_opts) != set(expected_dispatch_opts):
    raise AssertionError(
        f"auto-sync.yml: workflow_dispatch domain options {wf_domain_opts!r} != expected {expected_dispatch_opts!r}"
    )

jobs = wf_doc.get("jobs") or {}
resolve_job = jobs.get("resolve-domains") or {}
resolve_steps = resolve_job.get("steps") or []
resolve_lw_steps = [
    s for s in resolve_steps if isinstance(s, dict) and str(s.get("uses") or "").startswith("gpustack/loopwright@")
]
if len(resolve_lw_steps) != 1:
    raise AssertionError("auto-sync.yml: resolve-domains must contain exactly one gpustack/loopwright step")
resolve_lw_uses = str(resolve_lw_steps[0].get("uses") or "")
resolve_lw_ref = resolve_lw_uses.split("@", 1)[1].strip()
if resolve_lw_ref != "main" and not re.fullmatch(r"[0-9a-f]{40}", resolve_lw_ref):
    raise AssertionError(
        f"auto-sync.yml: resolve-domains gpustack/loopwright must target main or a 40-char SHA, got {resolve_lw_uses!r}"
    )
resolve_with = resolve_lw_steps[0].get("with") or {}
if resolve_with.get("suite-path") != suite_rel:
    raise AssertionError(
        f"auto-sync.yml: resolve-domains must set suite-path: {suite_rel}, got {resolve_with.get('suite-path')!r}"
    )
if str(resolve_with.get("resolve-suite-only")).lower() != "true":
    raise AssertionError("auto-sync.yml: resolve-domains must set resolve-suite-only: 'true'")

auto_sync_job = jobs.get("auto-sync") or {}
strategy_matrix = str((auto_sync_job.get("strategy") or {}).get("matrix") or "")
if "needs.resolve-domains.outputs.matrix" not in strategy_matrix:
    raise AssertionError("auto-sync.yml: auto-sync strategy.matrix must consume needs.resolve-domains.outputs.matrix")
concurrency_group = str((auto_sync_job.get("concurrency") or {}).get("group") or "")
if "matrix.domainId" not in concurrency_group:
    raise AssertionError("auto-sync.yml: auto-sync concurrency.group must be keyed by matrix.domainId")

sync_steps = auto_sync_job.get("steps") or []
lw_steps = [s for s in sync_steps if isinstance(s, dict) and str(s.get("uses") or "").startswith("gpustack/loopwright@")]
if len(lw_steps) != 1:
    raise AssertionError(".github/workflows/auto-sync.yml: expected exactly one gpustack/loopwright step in auto-sync")
lw_uses = str(lw_steps[0].get("uses") or "")
lw_ref = lw_uses.split("@", 1)[1].strip()
if lw_ref != "main" and not re.fullmatch(r"[0-9a-f]{40}", lw_ref):
    raise AssertionError(f"auto-sync.yml: gpustack/loopwright must target main or a 40-char commit SHA, got {lw_uses!r}")
if lw_ref != resolve_lw_ref:
    raise AssertionError(
        f"auto-sync.yml: resolve-domains ({resolve_lw_ref}) and auto-sync ({lw_ref}) must use identical Loopwright refs"
    )
fetch_pr_steps = [s for s in sync_steps if isinstance(s, dict) and s.get("name") == "Fetch PR head"]
expected_pr_expr = str((fetch_pr_steps[0].get("env") or {}).get("EXPECTED_PR_HEAD_SHA") or "") if len(fetch_pr_steps) == 1 else ""
if len(fetch_pr_steps) != 1 or (
    "needs.resolve-domains.outputs.pr_head_sha" not in expected_pr_expr
    and "matrix.headSha" not in expected_pr_expr
):
    raise AssertionError("auto-sync.yml: Fetch PR head step must verify EXPECTED_PR_HEAD_SHA from suite resolution")
lw_with = lw_steps[0].get("with") or {}
if lw_with.get("suite-path") != suite_rel:
    raise AssertionError(f"auto-sync.yml: Loopwright step must set suite-path: {suite_rel}, got {lw_with.get('suite-path')!r}")
if "matrix.domainId" not in str(lw_with.get("domain") or ""):
    raise AssertionError(f"auto-sync.yml: Loopwright step must set domain: ${{{{ matrix.domainId }}}}, got {lw_with.get('domain')!r}")
if lw_with.get("mode") != "auto":
    raise AssertionError(f"auto-sync.yml: Loopwright step must set mode: auto, got {lw_with.get('mode')!r}")
if str(lw_with.get("allow-privileged-execution")).lower() != "true":
    raise AssertionError("auto-sync.yml: Loopwright step must set allow-privileged-execution: 'true'")
if lw_with.get("output") != "json,github-step-summary":
    raise AssertionError("auto-sync.yml: Loopwright step must set output: json,github-step-summary")
for legacy_key in ("upstream-records", "source-revision"):
    if legacy_key in lw_with:
        raise AssertionError(f"auto-sync.yml: legacy input {legacy_key!r} must be removed under Taskpack 2.0")

buildx_steps = [s for s in sync_steps if isinstance(s, dict) and s.get("name") == "Setup Buildx"]
if len(buildx_steps) != 1:
    raise AssertionError("auto-sync.yml: expected exactly one Setup Buildx step in auto-sync")
buildx_if = str(buildx_steps[0].get("if") or "")
for req_dom in ("slicing", "kv-transfer", "router", "vendor-libs"):
    if f"'{req_dom}'" not in buildx_if:
        raise AssertionError(f"auto-sync.yml: Setup Buildx step must include domain {req_dom!r}, got {buildx_if!r}")

print("PASS  workflow .github/workflows/auto-sync.yml")
PY
then
  pass "TaskpackSuite, Taskpack 2.0 manifests, digests, memory, proposals, holds, and workflow static checks"
else
  fail "TaskpackSuite, Taskpack 2.0 manifests, digests, memory, proposals, holds, and workflow static checks"
fi

echo "== kv-transfer pairing gate, CANN-minor alignment, and Stage A cann tag recommendation =="
TMP_SELFTEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/autosync-kv-selftest.XXXXXXXX")"
if python3 -B - "${ROOT_DIR}" "${TMP_SELFTEST_ROOT}" <<'PY'
import json
import os
import re
import shutil
import subprocess
import sys

root = sys.argv[1]
tmp_root = sys.argv[2]
sys.path.insert(0, os.path.join(root, ".auto-sync", "checks"))
from base_image_builds import recommend_for_preflight, recommend_from_diff
from dockerfile_arg import read_dockerfile_arg


def read_text(path: str) -> str:
    with open(path, "r", encoding="utf-8") as f:
        return f.read()


def write_text(path: str, content: str) -> None:
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as f:
        f.write(content)


def replace_arg(df_txt: str, name: str, value: str) -> str:
    out, n = re.subn(
        rf'^(ARG {re.escape(name)}=)(?:"[^"]*"|\'[^\']*\'|\S+)',
        rf'\g<1>"{value}"',
        df_txt,
        count=1,
        flags=re.MULTILINE,
    )
    if n != 1:
        raise AssertionError(f"could not replace ARG {name} in Dockerfile")
    return out


# 1. base_image_builds.py derives Stage A cann9.3-a5 tag while values.yaml stays at cann9.2-a5.
mt_df_orig = read_text(os.path.join(root, "pack/model-transfer/Dockerfile"))
values_orig = read_text(os.path.join(root, "deploy/gpustack-operator/chart/values.yaml"))
values_92, n_sub = re.subn(
    r"(ascend:\s*gpustack/model-transfer:)v\d+\.\d+\.\d+-cann\S+",
    r"\g<1>v0.1.1-cann9.2-a5",
    values_orig,
    count=1,
)
if n_sub != 1:
    raise AssertionError("could not normalize modelTransfer.images.ascend fixture in values.yaml")

bib_base = os.path.join(tmp_root, "bib-base")
bib_cand = os.path.join(tmp_root, "bib-cand")
for d in (bib_base, bib_cand):
    write_text(os.path.join(d, "deploy/gpustack-operator/chart/values.yaml"), values_92)

df_92 = replace_arg(
    mt_df_orig,
    "CANN_RUNTIME_IMAGE",
    "quay.io/ascend/cann:9.2.0-950-ubuntu22.04-py3.12",
)
df_92 = replace_arg(df_92, "HIXL_COMMIT", "60dbe9d1d7d9a7eef04bc3dbf84edbad2188230a")
df_93 = replace_arg(
    mt_df_orig,
    "CANN_RUNTIME_IMAGE",
    "quay.io/ascend/cann:9.3.0-beta.2-950-ubuntu22.04-py3.12",
)
df_93 = replace_arg(df_93, "HIXL_COMMIT", "cf8617188bbcc48e5eeca27572ea27bb80622da4")
write_text(os.path.join(bib_base, "pack/model-transfer/Dockerfile"), df_92)
write_text(os.path.join(bib_cand, "pack/model-transfer/Dockerfile"), df_93)

diff_builds = recommend_from_diff(bib_base, bib_cand, domain="kv-transfer")
if len(diff_builds) != 1 or diff_builds[0]["target"] != "cann":
    raise AssertionError(f"expected single cann diff build, got {diff_builds!r}")
if diff_builds[0]["recommended_tag"] != "v0.1.2-cann9.3-a5":
    raise AssertionError(f"expected v0.1.2-cann9.3-a5 from diff, got {diff_builds[0]!r}")

pf_builds = recommend_for_preflight(
    bib_cand,
    "kv-transfer",
    "recipe_sync",
    {"gpustack-runner": True},
    {},
)
if len(pf_builds) != 1 or pf_builds[0]["recommended_tag"] != "v0.1.2-cann9.3-a5":
    raise AssertionError(f"expected v0.1.2-cann9.3-a5 from preflight, got {pf_builds!r}")
print("PASS  base_image_builds.py Stage A cann9.3-a5 tag recommendation")


# 2. validate_kv_transfer.sh pairing gate & CANN-minor alignment checks.
SHARED_FILES = (
    "pkg/worker/settings/value.go",
    "docs/reference/settings.md",
    "docs/modules/model-delivery/remote.md",
    "deploy/gpustack-operator/chart/values.yaml",
    "pack/mirrored-mooncake/Dockerfile",
    "pack/model-transfer/patches/hixl/001_channel_generation.patch",
    "pack/mirrored-modelexpress-server/Dockerfile",
    ".auto-sync/setting-image-holds.json",
)
mx_ver = read_dockerfile_arg(
    read_text(os.path.join(root, "pack/mirrored-modelexpress-server/Dockerfile")),
    "MODELEXPRESS_VERSION",
).lstrip("v")
prop_template = json.loads(read_text(os.path.join(root, ".auto-sync/proposals/kv-transfer.json")))
prop_template["base_image_builds"] = []


def run_validate(case_name: str, mt_df_txt: str, runner_df_txt: str) -> subprocess.CompletedProcess:
    case_dir = os.path.join(tmp_root, f"val-{case_name}")
    base_dir = os.path.join(case_dir, "baseline")
    cand_dir = os.path.join(case_dir, "candidate")
    stage_dir = os.path.join(case_dir, "stage")

    for target_root in (base_dir, cand_dir):
        for rel in SHARED_FILES:
            src = os.path.join(root, rel)
            dst = os.path.join(target_root, rel)
            os.makedirs(os.path.dirname(dst), exist_ok=True)
            shutil.copy2(src, dst)
        write_text(os.path.join(target_root, "pack/model-transfer/Dockerfile"), mt_df_txt)

    shutil.copytree(
        os.path.join(root, ".auto-sync/checks"),
        os.path.join(cand_dir, ".auto-sync/checks"),
        ignore=shutil.ignore_patterns("__pycache__", "*.pyc"),
    )

    prop = json.loads(json.dumps(prop_template))
    prop["versions"]["hixl"] = read_dockerfile_arg(mt_df_txt, "HIXL_COMMIT")
    write_text(
        os.path.join(cand_dir, ".auto-sync/proposals/kv-transfer.json"),
        json.dumps(prop, indent=2) + "\n",
    )

    write_text(
        os.path.join(stage_dir, "kv-transfer-preflight-report.json"),
        json.dumps(
            {
                "schemaVersion": 1,
                "stage": "recipe_sync",
                "enforce_runner_hixl_parity": True,
                "stage_a_recipe_files": ["pack/model-transfer/Dockerfile"],
            }
        )
        + "\n",
    )
    write_text(
        os.path.join(stage_dir, "modelexpress/Cargo.toml"),
        f'[workspace.package]\nversion = "{mx_ver}"\n',
    )
    write_text(
        os.path.join(stage_dir, "gpustack-runner/pack/cann/Dockerfile.vllm"),
        runner_df_txt,
    )
    runner_patch = os.path.join(stage_dir, "gpustack-runner/pack/cann/patches/hixl/001_channel_generation.patch")
    os.makedirs(os.path.dirname(runner_patch), exist_ok=True)
    shutil.copy2(
        os.path.join(root, "pack/model-transfer/patches/hixl/001_channel_generation.patch"),
        runner_patch,
    )

    env = {
        **os.environ,
        "AUTOSYNC_STAGE_DIR": stage_dir,
        "LOOPWRIGHT_BASE_DIR": base_dir,
        "LOOPWRIGHT_CANDIDATE_DIR": cand_dir,
        "AUTOSYNC_FAST_SELFTEST": "true",
    }
    return subprocess.run(
        ["bash", os.path.join(root, ".auto-sync/checks/validate_kv_transfer.sh")],
        env=env,
        capture_output=True,
        text=True,
    )


hixl_93 = "cf8617188bbcc48e5eeca27572ea27bb80622da4"
runner_with_93 = f'ARG CANN_VERSION="9.3.0"\nARG VLLM_HIXL_COMMIT="{hixl_93}"\n'
runner_minimal = f'ARG VLLM_HIXL_COMMIT="{hixl_93}"\n'

res_ok = run_validate("ok", df_93, runner_with_93)
if res_ok.returncode != 0:
    raise AssertionError(f"valid 9.3 pairing + CANN_VERSION failed: {res_ok.stderr}")
print("PASS  validate_kv_transfer.sh valid pairing markers and matching CANN minor")

res_min = run_validate("minimal", df_93, runner_minimal)
if res_min.returncode != 0:
    raise AssertionError(f"minimal runner fixture without CANN_VERSION failed: {res_min.stderr}")
print("PASS  validate_kv_transfer.sh tolerates runner fixture without CANN_VERSION")

for marker, repl in (
    ("libllm_datadist", "libother_datadist"),
    ("HIXL_DATADIST_MISMATCH", "HIXL_OTHER_DATADIST_ERR"),
    ("HIXL_PYTHON_MISMATCH", "HIXL_OTHER_PYTHON_ERR"),
):
    mutated = df_93.replace(marker, repl)
    res_m = run_validate(f"drop-{marker}", mutated, runner_with_93)
    if res_m.returncode == 0:
        raise AssertionError(f"expected failure when {marker} is dropped")
    if marker not in res_m.stderr:
        raise AssertionError(f"expected stderr to mention {marker}, got: {res_m.stderr}")
    print(f"PASS  validate_kv_transfer.sh rejects missing marker {marker}")

df_92_mismatch = replace_arg(df_93, "CANN_RUNTIME_IMAGE", "quay.io/ascend/cann:9.2.0-950-ubuntu22.04-py3.12")
df_92_mismatch = replace_arg(df_92_mismatch, "HIXL_COMMIT", "60dbe9d1d7d9a7eef04bc3dbf84edbad2188230a")
res_cm = run_validate("cross-minor", df_92_mismatch, runner_with_93)
if res_cm.returncode == 0:
    raise AssertionError("expected failure on CANN 9.2 vs 9.3 cross-minor mismatch")
if "9.2" not in res_cm.stderr or "9.3" not in res_cm.stderr or "CANN" not in res_cm.stderr:
    raise AssertionError(f"expected explicit CANN minor mismatch error, got: {res_cm.stderr}")
print("PASS  validate_kv_transfer.sh rejects cross-minor CANN mismatch before HIXL_COMMIT check")
PY
then
  pass "kv-transfer pairing gate, CANN-minor alignment, and Stage A cann tag recommendation"
else
  fail "kv-transfer pairing gate, CANN-minor alignment, and Stage A cann tag recommendation"
fi


if [[ "${FAILS}" -eq 0 ]]; then
  echo "== vendor-libs verification gate self-test =="
  if python3 -B - "${ROOT_DIR}" <<'PY'
import hashlib
import io
import json
import os
import shutil
import struct
import subprocess
import sys
import tarfile
import tempfile

root = sys.argv[1]
validate_script = os.path.join(root, ".auto-sync", "checks", "validate_vendor_libs.sh")
orig_df = os.path.join(root, "pack", "gpustack-operator", "Dockerfile")
orig_prop = os.path.join(root, ".auto-sync", "proposals", "vendor-libs.json")


def run_validate(base_dir: str, cand_dir: str, stage_dir: str = "") -> subprocess.CompletedProcess[str]:
    env = dict(os.environ)
    env["LOOPWRIGHT_BASE_DIR"] = base_dir
    env["LOOPWRIGHT_CANDIDATE_DIR"] = cand_dir
    env["AUTOSYNC_FAST_SELFTEST"] = "true"
    if stage_dir:
        env["AUTOSYNC_STAGE_DIR"] = stage_dir
    else:
        env.pop("AUTOSYNC_STAGE_DIR", None)
    return subprocess.run(
        ["bash", validate_script],
        cwd=cand_dir,
        env=env,
        capture_output=True,
        text=True,
    )


def make_elf_bytes(e_machine: int = 62) -> bytes:
    # Minimal 64-byte ELF64 little-endian ET_DYN header.
    hdr = bytearray(64)
    hdr[0:4] = b"\x7fELF"
    hdr[4] = 2  # ELFCLASS64
    hdr[5] = 1  # ELFDATA2LSB
    hdr[6] = 1  # EV_CURRENT
    struct.pack_into("<HHI", hdr, 16, 3, e_machine, 1)  # ET_DYN, e_machine, EV_CURRENT
    return bytes(hdr)


def build_synthetic_deb(dest_path: str, lib_soname: str, real_name: str, elf_bytes: bytes) -> str:
    # Build a valid ar-format .deb containing debian-binary, control.tar.gz, and data.tar.gz.
    def make_tar_gz(entries: list[tuple[str, bytes | None, str | None]]) -> bytes:
        buf = io.BytesIO()
        with tarfile.open(fileobj=buf, mode="w:gz") as tf:
            for name, payload, linktarget in entries:
                ti = tarfile.TarInfo(name=name)
                ti.mtime = 0
                if linktarget is not None:
                    ti.type = tarfile.SYMTYPE
                    ti.linkname = linktarget
                    ti.mode = 0o777
                    tf.addfile(ti)
                else:
                    assert payload is not None
                    ti.size = len(payload)
                    ti.mode = 0o644
                    tf.addfile(ti, io.BytesIO(payload))
        return buf.getvalue()

    def ar_member(name: str, data: bytes) -> bytes:
        header = f"{name:<16}{0:<12}{0:<6}{0:<6}{100644:<8}{len(data):<10}`\n".encode("ascii")
        pad = b"\n" if len(data) % 2 == 1 else b""
        return header + data + pad

    deb_bin = b"2.0\n"
    ctrl_tgz = make_tar_gz([("./control", b"Package: test\nVersion: 1.0\nArchitecture: amd64\n", None)])
    data_entries: list[tuple[str, bytes | None, str | None]] = [
        (f"./usr/lib/x86_64-linux-gnu/{real_name}", elf_bytes, None),
    ]
    if lib_soname != real_name:
        data_entries.append((f"./usr/lib/x86_64-linux-gnu/{lib_soname}", None, real_name))
    data_tgz = make_tar_gz(data_entries)
    raw = b"!<arch>\n" + ar_member("debian-binary", deb_bin) + ar_member("control.tar.gz", ctrl_tgz) + ar_member("data.tar.gz", data_tgz)
    os.makedirs(os.path.dirname(dest_path), exist_ok=True)
    with open(dest_path, "wb") as f:
        f.write(raw)
    return hashlib.sha256(raw).hexdigest()


# 1. Clean baseline must pass.
res_clean = run_validate(root, root)
if res_clean.returncode != 0:
    raise AssertionError(f"clean baseline failed:\n{res_clean.stdout}\n{res_clean.stderr}")
print("PASS  validate_vendor_libs clean baseline")

with tempfile.TemporaryDirectory(prefix="autosync-vendor-libs-selftest-") as tmp_root:
    base_dir = os.path.join(tmp_root, "base")
    cand_dir = os.path.join(tmp_root, "cand")
    for d in (base_dir, cand_dir):
        os.makedirs(os.path.join(d, "pack", "gpustack-operator"), exist_ok=True)
        os.makedirs(os.path.join(d, ".auto-sync", "proposals"), exist_ok=True)
        shutil.copyfile(orig_df, os.path.join(d, "pack", "gpustack-operator", "Dockerfile"))
        shutil.copyfile(orig_prop, os.path.join(d, ".auto-sync", "proposals", "vendor-libs.json"))

    # 2. Out-of-scope Dockerfile edit (GO_VERSION) must be rejected.
    cand_df = os.path.join(cand_dir, "pack", "gpustack-operator", "Dockerfile")
    df_txt = open(orig_df, "r", encoding="utf-8").read()
    bad_df = df_txt.replace('ARG GO_VERSION="', 'ARG GO_VERSION="9.', 1)
    if bad_df == df_txt:
        raise AssertionError("could not mutate GO_VERSION for negative test")
    open(cand_df, "w", encoding="utf-8").write(bad_df)
    res_bad_arg = run_validate(base_dir, cand_dir)
    if res_bad_arg.returncode == 0:
        raise AssertionError("validate_vendor_libs accepted out-of-scope GO_VERSION diff")
    print("PASS  validate_vendor_libs rejects out-of-scope Dockerfile ARG diff")

    # 3. Valid in-scope INTEL_LEVEL_ZERO_* bump + matching proposal + synthetic staged .deb must pass.
    stage_dir = os.path.join(tmp_root, "stage")
    os.makedirs(os.path.join(stage_dir, "baseline", "pack", "gpustack-operator"), exist_ok=True)
    shutil.copyfile(orig_df, os.path.join(stage_dir, "baseline", "pack", "gpustack-operator", "Dockerfile"))
    new_ver = "1.99.0"
    new_deb = f"libze1_{new_ver}+u24.04_amd64.deb"
    deb_path = os.path.join(stage_dir, "debs", new_deb)
    new_sha = build_synthetic_deb(deb_path, "libze_loader.so.1", "libze_loader.so.1.99.0", make_elf_bytes(62))

    prop_doc = json.load(open(orig_prop, "r", encoding="utf-8"))
    old_ver = prop_doc["packages"]["intel-level-zero"]["version"]
    old_deb = prop_doc["packages"]["intel-level-zero"]["deb"]
    old_sha = prop_doc["packages"]["intel-level-zero"]["sha256"]

    good_df = (
        df_txt
        .replace(f'ARG INTEL_LEVEL_ZERO_VERSION="{old_ver}"', f'ARG INTEL_LEVEL_ZERO_VERSION="{new_ver}"', 1)
        .replace(f'ARG INTEL_LEVEL_ZERO_DEB="{old_deb}"', f'ARG INTEL_LEVEL_ZERO_DEB="{new_deb}"', 1)
        .replace(f'ARG INTEL_LEVEL_ZERO_SHA256="{old_sha}"', f'ARG INTEL_LEVEL_ZERO_SHA256="{new_sha}"', 1)
    )
    open(cand_df, "w", encoding="utf-8").write(good_df)
    prop_doc["versions"]["intel-level-zero"] = new_ver
    prop_doc["packages"]["intel-level-zero"] = {"version": new_ver, "deb": new_deb, "sha256": new_sha}
    for sub in prop_doc["subscriptions"]:
        if isinstance(sub, dict) and sub.get("id") == "intel-level-zero":
            sub["version"] = new_ver
    open(os.path.join(cand_dir, ".auto-sync", "proposals", "vendor-libs.json"), "w", encoding="utf-8").write(
        json.dumps(prop_doc, indent=2) + "\n"
    )
    res_good = run_validate(base_dir, cand_dir, stage_dir)
    if res_good.returncode != 0:
        raise AssertionError(f"valid in-scope bump with staged .deb failed:\n{res_good.stdout}\n{res_good.stderr}")
    print("PASS  validate_vendor_libs accepts valid in-scope bump + staged x86-64 .deb")

    # 4. Wrong ELF arch (aarch64=183) in staged .deb must be rejected.
    bad_arch_sha = build_synthetic_deb(deb_path, "libze_loader.so.1", "libze_loader.so.1.99.0", make_elf_bytes(183))
    bad_arch_df = good_df.replace(new_sha, bad_arch_sha, 1)
    open(cand_df, "w", encoding="utf-8").write(bad_arch_df)
    prop_doc["packages"]["intel-level-zero"]["sha256"] = bad_arch_sha
    open(os.path.join(cand_dir, ".auto-sync", "proposals", "vendor-libs.json"), "w", encoding="utf-8").write(
        json.dumps(prop_doc, indent=2) + "\n"
    )
    res_bad_arch = run_validate(base_dir, cand_dir, stage_dir)
    if res_bad_arch.returncode == 0:
        raise AssertionError("validate_vendor_libs accepted non-x86-64 ELF inside staged .deb")
    print("PASS  validate_vendor_libs rejects non-x86-64 ELF in staged .deb")

    # 5. Staged .deb SHA256 mismatch must be rejected.
    build_synthetic_deb(deb_path, "libze_loader.so.1", "libze_loader.so.1.99.0", make_elf_bytes(62))
    res_bad_sha = run_validate(base_dir, cand_dir, stage_dir)
    if res_bad_sha.returncode == 0:
        raise AssertionError("validate_vendor_libs accepted SHA256 mismatch for staged .deb")
    print("PASS  validate_vendor_libs rejects staged .deb SHA256 mismatch")

    # 6. Asset URL validator rejects non-HTTPS and unexpected hosts while allowing GitHub release hosts.
    sys.path.insert(0, os.path.join(root, ".auto-sync", "checks"))
    import vendor_libs_common  # noqa: E402
    for ok_url in (
        "https://github.com/intel/compute-runtime/releases/download/26.40.40196.8/libze-intel-gpu1_26.40.40196.8-0_amd64.deb",
        "https://objects.githubusercontent.com/github-production-release-asset-123/asset.deb",
        "https://api.github.com/repos/intel/compute-runtime/releases/assets/1",
    ):
        vendor_libs_common.validate_asset_url(ok_url)
    for bad_url in (
        "http://github.com/intel/compute-runtime/releases/download/1/a.deb",
        "https://evil.example.com/libze1_1.35.0+u24.04_amd64.deb",
        "file:///etc/passwd",
    ):
        try:
            vendor_libs_common.validate_asset_url(bad_url)
        except RuntimeError:
            continue
        raise AssertionError(f"validate_asset_url accepted untrusted URL: {bad_url}")
    print("PASS  vendor_libs_common rejects untrusted asset URLs")

    # 7. read_dt_needed must fail closed when readelf is absent from PATH.
    old_path = os.environ.get("PATH")
    try:
        os.environ["PATH"] = ""
        try:
            vendor_libs_common.read_dt_needed("/nonexistent.so")
        except RuntimeError as exc:
            if "readelf" not in str(exc):
                raise AssertionError(f"expected readelf error message, got: {exc}") from exc
        else:
            raise AssertionError("read_dt_needed silently succeeded when readelf was absent")
    finally:
        if old_path is None:
            os.environ.pop("PATH", None)
        else:
            os.environ["PATH"] = old_path
    print("PASS  vendor_libs_common.read_dt_needed fails closed when readelf is absent")
PY
  then
    pass "vendor-libs verification gate behavioral self-test"
  else
    fail "vendor-libs verification gate behavioral self-test"
  fi
fi

echo


echo "== router validator -run alternation names live tests =="
if python3 -B - "${ROOT_DIR}" <<'PY'
import os
import re
import sys

root = sys.argv[1]
references = []
for script_dir in (".auto-sync/checks", ".auto-sync/scripts"):
    abs_dir = os.path.join(root, script_dir)
    for name in sorted(os.listdir(abs_dir)):
        if not name.endswith(".sh"):
            continue
        with open(os.path.join(abs_dir, name), "r", encoding="utf-8") as f:
            txt = f.read()
        for m in re.finditer(r"-run '\^\(?([A-Za-z0-9_|]+)\)?\$'", txt):
            for test_name in m.group(1).split("|"):
                if test_name:
                    references.append((name, test_name))
if not references:
    raise AssertionError("expected at least one go test -run reference under .auto-sync")

go_tests = set()
for cur_root, dirs, files in os.walk(os.path.join(root, "pkg")):
    dirs.sort()
    for fn in sorted(files):
        if not fn.endswith("_test.go"):
            continue
        with open(os.path.join(cur_root, fn), "r", encoding="utf-8") as f:
            for m in re.finditer(r"^func (Test\w+)\(", f.read(), re.MULTILINE):
                go_tests.add(m.group(1))
for script_name, test_name in references:
    if test_name not in go_tests:
        raise AssertionError(f"{script_name}: -run references missing Go test {test_name!r}")
print(f"PASS  {len(references)} -run test names across .auto-sync scripts all exist")
PY
then
  pass "router validator -run alternation names live tests"
else
  fail "router validator -run alternation names live tests"
fi


echo "== router Stage B staging module behavioral self-test =="
TMP_ROUTER_STAG="$(mktemp -d "${TMPDIR:-/tmp}/autosync-router-stag-selftest.XXXXXXXX")"
if python3 -B - "${ROOT_DIR}" "${TMP_ROUTER_STAG}" <<'PY'
import contextlib
import io
import json
import os
import sys

root, tmp = sys.argv[1:3]
sys.path.insert(0, os.path.join(root, ".auto-sync", "checks"))
import router_stage_b_staging as staging


def write_text(rel: str, content: str) -> str:
    path = os.path.join(tmp, rel)
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as f:
        f.write(content)
    return path


def read_text(path: str) -> str:
    with open(path, "r", encoding="utf-8") as f:
        return f.read()


value_go = write_text(
    "staged/pkg/worker/settings/value.go",
    'var ModelDeploymentRouterImage = settings.NewEditable(\n'
    '\t"model-deployment-router-image",\n'
    '\t"Indicates the image a managed router runs.",\n'
    '\tsetting.InitializeFromEnv("gpustack/llm-router:v0.6.4"),\n'
    '\tsetting.AllowContainerImageReference(),\n'
    ')\n'
    'var ModelDeploymentRoutingSidecarImage = settings.NewEditable(\n'
    '\t"model-deployment-routing-sidecar-image",\n'
    '\tsetting.InitializeFromEnv("gpustack/mirrored-llm-d-router-disagg-sidecar:v1.1.0"),\n'
    ')\n',
)
settings_md = write_text(
    "staged/docs/reference/settings.md",
    "| `model-deployment-router-image`<br/>(`GPUSTACK_MODEL_DEPLOYMENT_ROUTER_IMAGE`) | "
    "Effect window: Next trigger<br/>Default: `gpustack/llm-router:v0.6.4`<br/>Usage: runs. |\n",
)
value_test = write_text(
    "staged/pkg/worker/settings/value_test.go",
    '\t\t{\n\t\t\tModelDeploymentRouterImage,\n\t\t\t"gpustack/llm-router:v0.6.4",\n\t\t}\n',
)
router_test = write_text(
    "staged/pkg/worker/controllers/worker/model_deployment_router_test.go",
    "want: testSettingImage(context.Background(), settings.ModelDeploymentRouterImage),\n",
)
render_test = write_text(
    "staged/pkg/worker/controllers/worker/model_deployment_render_test.go",
    'image := "gpustack/mirrored-llm-d-router-disagg-sidecar:v1.1.0"\n',
)
golden_src = os.path.join(tmp, "golden-src")
os.makedirs(golden_src)
with open(os.path.join(golden_src, "runtime-control-a_dst.yaml"), "w", encoding="utf-8") as f:
    f.write(
        "spec:\n"
        "  containers:\n"
        "  - name: router\n"
        "    image: gpustack/llm-router:v0.6.4\n"
        "  - name: canary\n"
        "    image: gpustack/llm-router:v0.6.4-rc1\n"
    )
with open(os.path.join(golden_src, "runtime-control-b_dst.yaml"), "w", encoding="utf-8") as f:
    f.write("spec:\n  containers:\n  - name: engine\n    image: vllm/vllm-openai:v0.25.1\n")
golden_dst = os.path.join(tmp, "staged/pkg/worker/controllers/worker/testdata/golden-render")

report = write_text(
    "report.json",
    json.dumps({
        "stage_b_flags": {"router": True, "proxy": False, "sidecar": False},
        "defaults": {
            "router_image": "gpustack/llm-router:v0.6.4",
            "proxy_image": "gpustack/envoy:v1.0.0",
            "sidecar_image": "gpustack/mirrored-llm-d-router-disagg-sidecar:v1.1.0",
        },
        "targets": {
            "router_image": "gpustack/llm-router:v0.6.5",
            "proxy_image": "gpustack/envoy:v1.0.0",
            "sidecar_image": "gpustack/mirrored-llm-d-router-disagg-sidecar:v1.1.0",
        },
    }),
)

out = io.StringIO()
with contextlib.redirect_stdout(out):
    staging.promote_stage_b_files([
        report, value_go, settings_md, value_test, router_test, render_test, golden_src, golden_dst,
    ])

assert out.getvalue() == (
    "pkg/worker/controllers/worker/testdata/golden-render/runtime-control-a_dst.yaml\n"
), out.getvalue()
assert "setting.InitializeFromEnv(\"gpustack/llm-router:v0.6.5\")" in read_text(value_go)
assert "gpustack/mirrored-llm-d-router-disagg-sidecar:v1.1.0" in read_text(value_go)
assert "Default: `gpustack/llm-router:v0.6.5`" in read_text(settings_md)
assert '"gpustack/llm-router:v0.6.5"' in read_text(value_test)
assert sorted(os.listdir(golden_dst)) == ["runtime-control-a_dst.yaml"]
staged_a = read_text(os.path.join(golden_dst, "runtime-control-a_dst.yaml"))
assert "image: gpustack/llm-router:v0.6.5\n" in staged_a
# A longer ref sharing the promoted ref as prefix must survive untouched.
assert "image: gpustack/llm-router:v0.6.4-rc1\n" in staged_a
assert "v0.6.5-rc1" not in staged_a

value_go_bad = write_text(
    "bad/pkg/worker/settings/value.go",
    'var Unrelated = settings.NewEditable(\n\t"unrelated",\n\tsetting.InitializeFromEnv("x:v1"),\n)\n',
)
golden_dst_bad = os.path.join(tmp, "bad/pkg/worker/controllers/worker/testdata/golden-render")
try:
    staging.promote_stage_b_files([
        report, value_go_bad, settings_md, value_test, router_test, render_test, golden_src, golden_dst_bad,
    ])
except SystemExit as exc:
    if "could not update ModelDeploymentRouterImage" not in str(exc):
        raise AssertionError(f"unexpected fail-closed message: {exc}")
else:
    raise AssertionError("promote_stage_b_files silently succeeded without ModelDeploymentRouterImage")

print("PASS  router Stage B staging: settings, docs, test literals, golden fixtures, fail-closed")
PY
then
  pass "router Stage B staging module behavioral self-test"
else
  fail "router Stage B staging module behavioral self-test"
fi

echo "== slicing partial-clone read-only archive behavioral self-test =="
if python3 - "${ROOT_DIR}" <<'PY'
import json
import os
import shutil
import stat
import subprocess
import sys
import tempfile

root = sys.argv[1]
validate_script = os.path.join(root, ".auto-sync/checks/validate_slicing.sh")
tmp = tempfile.mkdtemp(prefix="autosync-slicing-partial-")


def run(cmd, cwd=None, env=None, check=True):
    return subprocess.run(cmd, cwd=cwd, env=env, text=True, capture_output=True, check=check)


def make_writable_tree(path):
    for cur, dirs, files in os.walk(path):
        os.chmod(cur, os.stat(cur).st_mode | stat.S_IWUSR)
        for name in files:
            p = os.path.join(cur, name)
            if not os.path.islink(p):
                os.chmod(p, os.stat(p).st_mode | stat.S_IWUSR)


try:
    git_env = dict(os.environ)
    git_env.update({
        "GIT_AUTHOR_NAME": "selftest",
        "GIT_AUTHOR_EMAIL": "selftest@example.com",
        "GIT_COMMITTER_NAME": "selftest",
        "GIT_COMMITTER_EMAIL": "selftest@example.com",
    })

    # 1. Build a bare upstream ubs-virt repo supporting partial clone (--filter=blob:none).
    origin_bare = os.path.join(tmp, "ubs-origin.git")
    run(["git", "init", "--bare", origin_bare], env=git_env)
    run(["git", "-C", origin_bare, "config", "uploadpack.allowFilter", "true"], env=git_env)

    seed = os.path.join(tmp, "ubs-seed")
    run(["git", "clone", origin_bare, seed], env=git_env)
    os.makedirs(os.path.join(seed, "ubs-virt-enpu/vcann-rt"), exist_ok=True)
    with open(os.path.join(seed, "ubs-virt-enpu/README.md"), "w", encoding="utf-8") as f:
        f.write("readme v1\n")
    with open(os.path.join(seed, "ubs-virt-enpu/vcann-rt/hello.txt"), "w", encoding="utf-8") as f:
        f.write("line1\nline2\n")
    run(["git", "-C", seed, "add", "."], env=git_env)
    run(["git", "-C", seed, "commit", "-m", "pinned"], env=git_env)
    pinned_ubs = run(["git", "-C", seed, "rev-parse", "HEAD"], env=git_env).stdout.strip()

    # Second commit touches an unrelated sibling file outside vcann-rt (like README.md).
    with open(os.path.join(seed, "ubs-virt-enpu/README.md"), "w", encoding="utf-8") as f:
        f.write("readme v2\n")
    run(["git", "-C", seed, "add", "."], env=git_env)
    run(["git", "-C", seed, "commit", "-m", "update readme"], env=git_env)
    head_ubs = run(["git", "-C", seed, "rev-parse", "HEAD"], env=git_env).stdout.strip()
    run(["git", "-C", seed, "push", "origin", "HEAD:master"], env=git_env)

    # 2. Stage a partial clone checked out at head_ubs and hydrate only vcann-rt at pinned_ubs.
    stage_dir = os.path.join(tmp, "stage")
    ubs_stage = os.path.join(stage_dir, "ubs-virt")
    os.makedirs(stage_dir, exist_ok=True)
    run(
        [
            "git", "-c", "protocol.file.allow=always", "-c", "core.autocrlf=false",
            "clone", "--filter=blob:none", "--no-single-branch", f"file://{origin_bare}", ubs_stage,
        ],
        env=git_env,
    )
    run(["git", "-C", ubs_stage, "checkout", "-f", "-q", head_ubs], env=git_env)
    run(["git", "-C", ubs_stage, "archive", f"{pinned_ubs}:ubs-virt-enpu/vcann-rt"], env=git_env)

    # Confirm the fixture reproduces the promisor bug with root-tree archive under GIT_NO_LAZY_FETCH=1.
    no_lazy_env = dict(git_env, GIT_NO_LAZY_FETCH="1")
    old_arc = run(
        ["git", "-C", ubs_stage, "archive", pinned_ubs, "ubs-virt-enpu/vcann-rt"],
        env=no_lazy_env,
        check=False,
    )
    assert old_arc.returncode != 0, "expected root-tree archive to require missing README.md promisor blob"

    # Make staged .git read-only (matching Loopwright's read-only stage bind mount).
    for cur, dirs, files in os.walk(os.path.join(ubs_stage, ".git")):
        for name in files:
            p = os.path.join(cur, name)
            if not os.path.islink(p):
                os.chmod(p, os.stat(p).st_mode & ~stat.S_IWUSR & ~stat.S_IWGRP & ~stat.S_IWOTH)
        os.chmod(cur, os.stat(cur).st_mode & ~stat.S_IWUSR & ~stat.S_IWGRP & ~stat.S_IWOTH)

    # 3. Build minimal baseline + candidate trees and run validate_slicing.sh offline.
    hami_sha = "5e4d6a6e7620743b7033a191506a5448d3d1e176"
    dockerfile_text = (
        "FROM scratch\n"
        f"ARG LIB_HAMI_CORE_COMMIT={hami_sha}\n"
        f"ARG LIB_UBS_VIRT_ENPU_COMMIT={pinned_ubs}\n"
    )
    patch_text = (
        "--- a/hello.txt\n"
        "+++ b/hello.txt\n"
        "@@ -1,2 +1,2 @@\n"
        " line1\n"
        "-line2\n"
        "+line2-patched\n"
    )
    for tree_name in ("baseline", "candidate"):
        troot = os.path.join(stage_dir, "baseline") if tree_name == "baseline" else os.path.join(tmp, "candidate")
        os.makedirs(os.path.join(troot, "pack/gpustack-operator/external/nvidia"), exist_ok=True)
        os.makedirs(os.path.join(troot, "pack/gpustack-operator/external/ascend/vcann-rt"), exist_ok=True)
        with open(os.path.join(troot, "pack/gpustack-operator/Dockerfile"), "w", encoding="utf-8") as f:
            f.write(dockerfile_text)
        with open(os.path.join(troot, "pack/gpustack-operator/external/nvidia/build-libvgpu.sh"), "w", encoding="utf-8") as f:
            f.write("#!/usr/bin/env bash\nexit 0\n")
        with open(os.path.join(troot, "pack/gpustack-operator/external/ascend/build-libvnpu.sh"), "w", encoding="utf-8") as f:
            f.write("#!/usr/bin/env bash\nexit 0\n")
        with open(os.path.join(troot, "pack/gpustack-operator/external/ascend/vcann-rt/0001-test.patch"), "w", encoding="utf-8") as f:
            f.write(patch_text)

    cand = os.path.join(tmp, "candidate")
    os.makedirs(os.path.join(cand, ".auto-sync/proposals"), exist_ok=True)
    os.makedirs(os.path.join(cand, "hack/check"), exist_ok=True)
    with open(os.path.join(cand, ".auto-sync/proposals/slicing.json"), "w", encoding="utf-8") as f:
        json.dump(
            {
                "schema_version": 1,
                "summary": "selftest",
                "subscriptions": [],
                "versions": {"hami-core": hami_sha, "ubs-virt": pinned_ubs},
            },
            f,
        )
    shutil.copy2(os.path.join(root, "hack/check/symbols.sh"), os.path.join(cand, "hack/check/symbols.sh"))

    val_env = dict(no_lazy_env)
    val_env.pop("LOOPWRIGHT_BASE_DIR", None)
    val_env.update({
        "LOOPWRIGHT_CANDIDATE_DIR": cand,
        "AUTOSYNC_CANDIDATE_ROOT": cand,
        "AUTOSYNC_STAGE_DIR": stage_dir,
        "AUTOSYNC_SLICING_FORCE_XBUILD": "none",
    })
    res = run(["bash", validate_script], cwd=cand, env=val_env, check=False)
    assert res.returncode == 0, f"validate_slicing.sh failed on read-only partial clone:\n{res.stdout}\n{res.stderr}"
    print("PASS  validate_slicing handles read-only partial ubs-virt clone with GIT_NO_LAZY_FETCH=1")
finally:
    make_writable_tree(tmp)
    shutil.rmtree(tmp, ignore_errors=True)
PY
then
  pass "slicing partial-clone read-only archive behavioral self-test"
else
  fail "slicing partial-clone read-only archive behavioral self-test"
fi


echo
echo "Summary: ${PASSES} passed, ${FAILS} failed"
[[ "${FAILS}" -eq 0 ]]
