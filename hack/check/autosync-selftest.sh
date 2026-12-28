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
for scan_dir in "${ROOT_DIR}/.auto-sync" "${ROOT_DIR}/.auto-gate"; do
  if [[ -d "${scan_dir}" ]]; then
    while IFS= read -r f; do
      [[ -n "${f}" ]] && SH_FILES+=("${f}")
    done < <(find "${scan_dir}" -type f -name '*.sh' | sort)
  fi
done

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
for scan_dir in "${ROOT_DIR}/.auto-sync" "${ROOT_DIR}/.auto-gate"; do
  if [[ -d "${scan_dir}" ]]; then
    while IFS= read -r pf; do
      [[ -n "${pf}" ]] && PY_FILES+=("${pf}")
    done < <(find "${scan_dir}" -type f -name '*.py' | sort)
  fi
done

TMP_PYCACHE="$(mktemp -d)"
for pf in "${PY_FILES[@]}"; do
  rel="${pf#"${ROOT_DIR}/"}"
  if PYTHONPYCACHEPREFIX="${TMP_PYCACHE}" python3 -B -m py_compile "${pf}"; then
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

wf_run_name = str(wf_doc.get("run-name") or "")
if "Auto Sync" not in wf_run_name or "inputs.domain" not in wf_run_name:
    raise AssertionError(
        f"auto-sync.yml: run-name must expose inputs.domain under Auto Sync, got {wf_run_name!r}"
    )

print("PASS  workflow .github/workflows/auto-sync.yml")

if len(seen_lockfiles) != 7:
    raise AssertionError(f"expected 7 .auto-sync digest lockfiles, checked {len(seen_lockfiles)}")


def check_no_interpolation(node: object, label: str) -> None:
    if isinstance(node, str):
        if "${" in node:
            raise AssertionError(f"{label}: unexpected '${{...}}' interpolation token in {node!r}")
    elif isinstance(node, list):
        for idx, item in enumerate(node):
            check_no_interpolation(item, f"{label}[{idx}]")
    elif isinstance(node, dict):
        for k, v in node.items():
            check_no_interpolation(v, f"{label}.{k}")


ag_dir = os.path.join(root, ".auto-gate")
if not os.path.isdir(ag_dir):
    raise AssertionError("missing .auto-gate directory")
for req_rel in (
    ".auto-gate/suite.yaml",
    ".auto-gate/taskpack.yaml",
    ".auto-gate/digests.lock.json",
    ".auto-gate/instructions.md",
    ".auto-gate/scripts/extract_base_image_slices.py",
    ".auto-gate/scripts/promote_stage_b.py",
    ".auto-gate/checks/validate_repair.py",
    ".auto-gate/checks/validate_repair.sh",
    ".github/workflows/auto-gate.yml",
    ".github/workflows/base-image.yml",
):
    check_repo_file(req_rel, req_rel)

ag_suite_rel = ".auto-gate/suite.yaml"
ag_suite_doc = load_yaml(os.path.join(root, ag_suite_rel))
if not isinstance(ag_suite_doc, dict):
    raise AssertionError(f"{ag_suite_rel}: expected YAML mapping")
if ag_suite_doc.get("apiVersion") != "loopwright.dev/v1alpha1":
    raise AssertionError(f"{ag_suite_rel}: apiVersion must be loopwright.dev/v1alpha1")
if ag_suite_doc.get("kind") != "TaskpackSuite":
    raise AssertionError(f"{ag_suite_rel}: kind must be TaskpackSuite")
check_no_interpolation(ag_suite_doc, ag_suite_rel)

ag_suite_spec = ag_suite_doc.get("spec")
if not isinstance(ag_suite_spec, dict):
    raise AssertionError(f"{ag_suite_rel}: missing spec mapping")
ag_domains = ag_suite_spec.get("domains")
if not isinstance(ag_domains, list) or not any(
    isinstance(d, dict) and d.get("id") == "base-image-gate" and d.get("taskpack") == ".auto-gate/taskpack.yaml"
    for d in ag_domains
):
    raise AssertionError(f"{ag_suite_rel}: spec.domains must declare base-image-gate -> .auto-gate/taskpack.yaml")
ag_handoffs = ag_suite_spec.get("handoffs")
if not isinstance(ag_handoffs, list) or len(ag_handoffs) != 1:
    raise AssertionError(f"{ag_suite_rel}: expected 1 spec.handoffs entry, got {ag_handoffs!r}")
handoff = ag_handoffs[0]
if not isinstance(handoff, dict):
    raise AssertionError(f"{ag_suite_rel}: handoff must be a mapping")
handoff_on = handoff.get("on") if "on" in handoff else handoff.get(True)
if handoff_on != "pull_request.merged":
    raise AssertionError(f"{ag_suite_rel}: handoff.on must be 'pull_request.merged', got {handoff_on!r}")
if handoff.get("domain") != "base-image-gate":
    raise AssertionError(f"{ag_suite_rel}: handoff.domain must be 'base-image-gate'")
if handoff.get("mode") != "workflow-dispatch":
    raise AssertionError(f"{ag_suite_rel}: handoff.mode must be 'workflow-dispatch'")
if handoff.get("workflow") != ".github/workflows/base-image.yml":
    raise AssertionError(f"{ag_suite_rel}: handoff.workflow must target .github/workflows/base-image.yml")
if handoff.get("ref") != "main":
    raise AssertionError(f"{ag_suite_rel}: handoff.ref must be 'main'")
if handoff.get("chainInputName") != "loopwright_chain":
    raise AssertionError(f"{ag_suite_rel}: handoff.chainInputName must be 'loopwright_chain'")
if (handoff.get("staticInputs") or {}).get("heavy") != "auto":
    raise AssertionError(f"{ag_suite_rel}: handoff.staticInputs.heavy must be 'auto'")
print(f"PASS  suite {ag_suite_rel}")

ag_tp_rel = ".auto-gate/taskpack.yaml"
ag_tp_doc = load_yaml(os.path.join(root, ag_tp_rel))
if not isinstance(ag_tp_doc, dict):
    raise AssertionError(f"{ag_tp_rel}: expected YAML mapping")
if ag_tp_doc.get("apiVersion") != "loopwright.dev/v1alpha1":
    raise AssertionError(f"{ag_tp_rel}: apiVersion must be loopwright.dev/v1alpha1")
if ag_tp_doc.get("kind") != "Taskpack":
    raise AssertionError(f"{ag_tp_rel}: kind must be Taskpack")
if (ag_tp_doc.get("metadata") or {}).get("name") != "base-image-gate":
    raise AssertionError(f"{ag_tp_rel}: metadata.name must be 'base-image-gate'")
check_no_interpolation(ag_tp_doc, ag_tp_rel)

ag_spec = ag_tp_doc.get("spec")
if not isinstance(ag_spec, dict):
    raise AssertionError(f"{ag_tp_rel}: missing spec mapping")
ag_goal = ag_spec.get("goal")
if not isinstance(ag_goal, dict) or not ag_goal:
    raise AssertionError(f"{ag_tp_rel}: missing spec.goal mapping")
for g_key, g_val in ag_goal.items():
    if not isinstance(g_val, str) or not g_val.strip() or "\n" in g_val or "\r" in g_val:
        raise AssertionError(f"{ag_tp_rel}: spec.goal.{g_key} must be a non-empty single-line string")

ag_pub = ag_spec.get("publication") or {}
title_tpl = ag_pub.get("titleTemplate")
if not isinstance(title_tpl, str) or not title_tpl.strip() or "\n" in title_tpl or "\r" in title_tpl:
    raise AssertionError(f"{ag_tp_rel}: spec.publication.titleTemplate must be a non-empty single-line string")

ag_exec = ag_spec.get("execution") or {}
if ag_exec.get("mode") != "strict":
    raise AssertionError(f"{ag_tp_rel}: spec.execution.mode must be 'strict'")
ag_dig = ag_exec.get("digests") or {}
if ag_dig.get("pinDigests") is not True:
    raise AssertionError(f"{ag_tp_rel}: spec.execution.digests.pinDigests must be true")
if ag_dig.get("lockfile") != ".auto-gate/digests.lock.json":
    raise AssertionError(f"{ag_tp_rel}: spec.execution.digests.lockfile must be '.auto-gate/digests.lock.json'")

ag_sandbox = ag_spec.get("sandbox") or {}
if ag_sandbox.get("networkMode") != "none":
    raise AssertionError(f"{ag_tp_rel}: spec.sandbox.networkMode must be 'none'")

ag_scope = ag_spec.get("scope") or {}
ag_writable = ag_scope.get("writable")
ag_protected = ag_scope.get("protected")
if not isinstance(ag_writable, list) or not ag_writable:
    raise AssertionError(f"{ag_tp_rel}: spec.scope.writable must be non-empty")
if not isinstance(ag_protected, list) or not ag_protected:
    raise AssertionError(f"{ag_tp_rel}: spec.scope.protected must be non-empty")
for idx, pat in enumerate(ag_writable):
    check_scope_glob(pat, f"{ag_tp_rel} spec.scope.writable[{idx}]")
for idx, pat in enumerate(ag_protected):
    check_scope_glob(pat, f"{ag_tp_rel} spec.scope.protected[{idx}]")

ag_rc = ag_spec.get("repairChain") or {}
if ag_rc.get("enabled") is not True:
    raise AssertionError(f"{ag_tp_rel}: spec.repairChain.enabled must be true")
if ag_rc.get("maxRepairIterations") != 3:
    raise AssertionError(f"{ag_tp_rel}: spec.repairChain.maxRepairIterations must be 3")
if ag_rc.get("maxRepairPrsPer24h") != 6:
    raise AssertionError(f"{ag_tp_rel}: spec.repairChain.maxRepairPrsPer24h must be 6")
if ag_rc.get("requireDisplayTitleChain") is not True:
    raise AssertionError(f"{ag_tp_rel}: spec.repairChain.requireDisplayTitleChain must be true")
if ag_rc.get("emitBreakoutArtifact") is not True:
    raise AssertionError(f"{ag_tp_rel}: spec.repairChain.emitBreakoutArtifact must be true")

ag_slices = (ag_spec.get("outputs") or {}).get("slices") or {}
if ag_slices.get("kind") != "script":
    raise AssertionError(f"{ag_tp_rel}: spec.outputs.slices.kind must be 'script'")
if ag_slices.get("script") != ".auto-gate/scripts/extract_base_image_slices.py":
    raise AssertionError(f"{ag_tp_rel}: spec.outputs.slices.script mismatch: {ag_slices.get('script')!r}")
slices_script_full = check_repo_file(ag_slices.get("script"), f"{ag_tp_rel} spec.outputs.slices.script")
if not os.access(slices_script_full, os.X_OK):
    raise AssertionError(f"{ag_tp_rel}: slices script must be executable")

ag_triggers = ag_spec.get("triggers") or {}
if "/auto-gate" not in (ag_triggers.get("commentPrefixes") or []):
    raise AssertionError(f"{ag_tp_rel}: spec.triggers.commentPrefixes must include '/auto-gate'")

ag_checks = (ag_spec.get("verification") or {}).get("localChecks") or []
ag_cmd_scripts = [
    (chk.get("parameters") or {}).get("script")
    for chk in ag_checks
    if isinstance(chk, dict) and chk.get("implementation") == "command.v1"
]
if ".auto-gate/checks/validate_repair.sh" not in ag_cmd_scripts:
    raise AssertionError(f"{ag_tp_rel}: verification.localChecks must invoke .auto-gate/checks/validate_repair.sh")
val_repair_full = check_repo_file(".auto-gate/checks/validate_repair.sh", ag_tp_rel)
if not os.access(val_repair_full, os.X_OK):
    raise AssertionError(".auto-gate/checks/validate_repair.sh must be executable")
print(f"PASS  taskpack {ag_tp_rel}")

ag_lock_rel = ".auto-gate/digests.lock.json"
ag_lock = json.load(open(os.path.join(root, ag_lock_rel), "r", encoding="utf-8"))
if ag_lock.get("taskpack") != "base-image-gate":
    raise AssertionError(f"{ag_lock_rel}: taskpack {ag_lock.get('taskpack')!r} != 'base-image-gate'")
ag_lock_entries = ag_lock.get("entries") or []
if not ag_lock_entries:
    raise AssertionError(f"{ag_lock_rel}: expected non-empty entries")
for entry in ag_lock_entries:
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
            f"{ag_lock_rel}: digest drift for {epath} ({ekind}): lockfile={ewant[:12]} != actual={egot[:12]}"
        )
print(f"PASS  lockfile {ag_lock_rel}")

bi_wf_path = os.path.join(root, ".github", "workflows", "base-image.yml")
bi_doc = load_yaml(bi_wf_path)
if not isinstance(bi_doc, dict):
    raise AssertionError("base-image.yml: expected YAML mapping")
bi_on = bi_doc.get("on") if "on" in bi_doc else bi_doc.get(True)
bi_inputs = ((bi_on or {}).get("workflow_dispatch") or {}).get("inputs") or {}
if "loopwright_chain" not in bi_inputs:
    raise AssertionError("base-image.yml: missing workflow_dispatch input loopwright_chain")
bi_run_name = str(bi_doc.get("run-name") or "")
if "inputs.loopwright_chain" not in bi_run_name or "loopwright_chain:" not in bi_run_name:
    raise AssertionError("base-image.yml: run-name must format loopwright_chain marker")
bi_val_steps = [
    s for s in ((bi_doc.get("jobs") or {}).get("expand-matrix") or {}).get("steps") or []
    if isinstance(s, dict) and s.get("name") == "Validate Inputs"
]
if len(bi_val_steps) != 1:
    raise AssertionError("base-image.yml: expected Validate Inputs step")
bi_val_run = str(bi_val_steps[0].get("run") or "")
if "^[A-Za-z0-9._-]{1,128}$" not in bi_val_run:
    raise AssertionError("base-image.yml: Validate Inputs must validate loopwright_chain regex")
print("PASS  workflow .github/workflows/base-image.yml")

ag_wf_path = os.path.join(root, ".github", "workflows", "auto-gate.yml")
ag_wf_doc = load_yaml(ag_wf_path)
if not isinstance(ag_wf_doc, dict):
    raise AssertionError("auto-gate.yml: expected YAML mapping")
ag_perms = ag_wf_doc.get("permissions")
if ag_perms != {"contents": "read", "pull-requests": "read", "actions": "read"}:
    raise AssertionError(f"auto-gate.yml: top-level permissions must be minimal read-only, got {ag_perms!r}")

ag_jobs = ag_wf_doc.get("jobs") or {}
disp_job = ag_jobs.get("dispatch-base-image") or {}
disp_steps = disp_job.get("steps") or []
disp_co = [s for s in disp_steps if isinstance(s, dict) and str(s.get("uses") or "").startswith("actions/checkout@")]
if len(disp_co) != 1 or (disp_co[0].get("with") or {}).get("fetch-depth") != 0:
    raise AssertionError("auto-gate.yml: dispatch-base-image checkout must set fetch-depth: 0")
disp_lw = [s for s in disp_steps if isinstance(s, dict) and str(s.get("uses") or "").startswith("gpustack/loopwright@")]
if len(disp_lw) != 1:
    raise AssertionError("auto-gate.yml: dispatch-base-image must have one gpustack/loopwright step")
disp_with = disp_lw[0].get("with") or {}
if disp_with.get("suite-path") != ".auto-gate/suite.yaml" or str(disp_with.get("resolve-suite-only")).lower() != "true":
    raise AssertionError("auto-gate.yml: dispatch-base-image must set suite-path and resolve-suite-only: 'true'")
if str(disp_with.get("allow-privileged-execution")).lower() != "false" or str(disp_with.get("allow-workflow-writes")).lower() != "false":
    raise AssertionError("auto-gate.yml: dispatch-base-image must disable privileged execution and workflow writes")

rep_job = ag_jobs.get("repair-base-image") or {}
rep_conc = rep_job.get("concurrency") or {}
rep_conc_group = str(rep_conc.get("group") or "")
if (
    "github.repository" not in rep_conc_group
    or "-auto-gate-repair" not in rep_conc_group
    or "'supersede'" in rep_conc_group
    or rep_conc.get("cancel-in-progress") is not False
):
    raise AssertionError(
        f"auto-gate.yml: repair-base-image concurrency must use single serialized -auto-gate-repair group without cancellation, got {rep_conc!r}"
    )
rep_if = str(rep_job.get("if") or "")
for req_guard in (
    "head_branch",
    "head_repository.full_name == github.repository",
    "loopwright_chain:",
    "/auto-gate status",
):
    if req_guard not in rep_if:
        raise AssertionError(f"auto-gate.yml: repair-base-image.if missing guard {req_guard!r}")
rep_steps = rep_job.get("steps") or []
rep_fetch = [s for s in rep_steps if isinstance(s, dict) and s.get("name") == "Fetch PR head"]
rep_fetch_run = str(rep_fetch[0].get("run") or "") if len(rep_fetch) == 1 else ""
if len(rep_fetch) != 1 or "EXPECTED_PR_HEAD_SHA" not in rep_fetch_run or "loopwright/repair/" not in rep_fetch_run:
    raise AssertionError("auto-gate.yml: repair-base-image Fetch PR head must enforce EXPECTED_PR_HEAD_SHA and loopwright/repair/ branch")
rep_ready = [s for s in rep_steps if isinstance(s, dict) and s.get("name") == "Check chain readiness before supersede"]
if len(rep_ready) != 1 or rep_ready[0].get("id") != "chain_ready":
    raise AssertionError("auto-gate.yml: repair-base-image must have Check chain readiness before supersede step with id chain_ready")
rep_ready_run = str(rep_ready[0].get("run") or "")
if "promote_stage_b.py" not in rep_ready_run or "--check-ready-only" not in rep_ready_run:
    raise AssertionError("auto-gate.yml: Check chain readiness before supersede must invoke promote_stage_b.py --check-ready-only")
rep_lw = [s for s in rep_steps if isinstance(s, dict) and str(s.get("uses") or "").startswith("gpustack/loopwright@")]
if len(rep_lw) != 1:
    raise AssertionError("auto-gate.yml: repair-base-image must have one gpustack/loopwright step")
if "steps.chain_ready.outputs.ready != 'true'" not in str(rep_lw[0].get("if") or ""):
    raise AssertionError("auto-gate.yml: repair-base-image Loopwright step must gate supersede on steps.chain_ready.outputs.ready")
rep_with = rep_lw[0].get("with") or {}
if rep_with.get("taskpack-path") != ".auto-gate/taskpack.yaml":
    raise AssertionError("auto-gate.yml: repair-base-image must set taskpack-path: .auto-gate/taskpack.yaml")
if str(rep_with.get("allow-privileged-execution")).lower() != "false" or str(rep_with.get("allow-workflow-writes")).lower() != "false":
    raise AssertionError("auto-gate.yml: repair-base-image must disable privileged execution and workflow writes")
if str(rep_with.get("allow-custom-base-url")).lower() != "true":
    raise AssertionError("auto-gate.yml: repair-base-image must set allow-custom-base-url: 'true'")
if rep_with.get("provider-token-env") != "LOOPWRIGHT_PROVIDER_TOKEN":
    raise AssertionError("auto-gate.yml: repair-base-image must set provider-token-env: LOOPWRIGHT_PROVIDER_TOKEN")

prom_job = ag_jobs.get("promote-stage-b") or {}
prom_needs = prom_job.get("needs") or []
if "repair-base-image" not in prom_needs:
    raise AssertionError("auto-gate.yml: promote-stage-b must declare needs: [repair-base-image]")
prom_conc = prom_job.get("concurrency") or {}
if not prom_conc.get("group") or prom_conc.get("cancel-in-progress") is not False:
    raise AssertionError("auto-gate.yml: promote-stage-b must configure serialized concurrency group")
prom_if = str(prom_job.get("if") or "")
for req_guard in ("conclusion == 'success'", "head_branch", "head_repository.full_name == github.repository", "loopwright_chain:"):
    if req_guard not in prom_if:
        raise AssertionError(f"auto-gate.yml: promote-stage-b.if missing guard {req_guard!r}")
prom_steps = prom_job.get("steps") or []
prom_app_tok = [s for s in prom_steps if isinstance(s, dict) and str(s.get("uses") or "").startswith("actions/create-github-app-token@")]
if (
    len(prom_app_tok) != 1
    or prom_app_tok[0].get("uses") != "actions/create-github-app-token@v2"
    or (prom_app_tok[0].get("with") or {}).get("permission-actions") != "write"
):
    raise AssertionError("auto-gate.yml: promote-stage-b must use actions/create-github-app-token@v2 with permission-actions: write")
prom_runs = " ".join(str(s.get("run") or "") for s in prom_steps if isinstance(s, dict))
if ".auto-gate/scripts/promote_stage_b.py" not in prom_runs:
    raise AssertionError("auto-gate.yml: promote-stage-b must invoke .auto-gate/scripts/promote_stage_b.py")
for wf_rel, wf_abs in (
    (".github/workflows/base-image.yml", bi_wf_path),
    (".github/workflows/auto-gate.yml", ag_wf_path),
    (".github/workflows/auto-sync.yml", workflow_path),
):
    raw_wf = open(wf_abs, "r", encoding="utf-8").read()
    if re.search(r"&&\s*(?:''|\"\")", raw_wf):
        raise AssertionError(f"{wf_rel}: must not use falsy ternary `&& ''` expression")
print("PASS  workflow .github/workflows/auto-gate.yml")
PY
then
  pass "TaskpackSuite, Taskpack 2.0 manifests, digests, memory, proposals, holds, and workflow static checks"
else
  fail "TaskpackSuite, Taskpack 2.0 manifests, digests, memory, proposals, holds, and workflow static checks"
fi

echo "== validate_repair.sh on repository checkout =="
if env -u LOOPWRIGHT_BASE_DIR LOOPWRIGHT_CANDIDATE_DIR="${ROOT_DIR}" bash "${ROOT_DIR}/.auto-gate/checks/validate_repair.sh"; then
  pass "validate_repair.sh passes on repository checkout"
else
  fail "validate_repair.sh passes on repository checkout"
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
if diff_builds[0]["recommended_tag"] != "v0.2.0-cann9.3-a5":
    raise AssertionError(f"expected v0.2.0-cann9.3-a5 from diff, got {diff_builds[0]!r}")
if diff_builds[0].get("bump_level") != "minor":
    raise AssertionError(f"expected bump_level='minor' from diff, got {diff_builds[0]!r}")

pf_builds = recommend_for_preflight(
    bib_cand,
    "kv-transfer",
    "recipe_sync",
    {"gpustack-runner": True},
    {},
)
if len(pf_builds) != 1 or pf_builds[0]["recommended_tag"] != "v0.2.0-cann9.3-a5":
    raise AssertionError(f"expected v0.2.0-cann9.3-a5 from preflight, got {pf_builds!r}")
if pf_builds[0].get("bump_level") != "minor":
    raise AssertionError(f"expected bump_level='minor' from preflight, got {pf_builds[0]!r}")
print("PASS  base_image_builds.py Stage A cann9.3-a5 minor tag recommendation")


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
if python3 -B - "${ROOT_DIR}" <<'PY'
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


echo "== base_image_builds.py table-driven behavioral self-test =="
if python3 -B - "${ROOT_DIR}" <<'PY'
import json
import os
import re
import sys
import tempfile

root = sys.argv[1]
sys.path.insert(0, os.path.join(root, ".auto-sync", "checks"))
from base_image_builds import (
    format_workflow_command,
    is_tag_newer,
    recommend_from_diff,
    split_dockerfile_stages,
    validate_proposal_builds,
)


def read_text(path: str) -> str:
    with open(path, "r", encoding="utf-8") as fh:
        return fh.read()


def write_text(path: str, content: str) -> None:
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as fh:
        fh.write(content)


def set_arg(df_txt: str, name: str, value: str, quoted: bool = False) -> str:
    rendered = f'"{value}"' if quoted else value
    out, count = re.subn(
        rf'^(ARG {re.escape(name)}=)(?:"[^"]*"|\'[^\']*\'|\S*)',
        rf"\g<1>{rendered}",
        df_txt,
        count=1,
        flags=re.MULTILINE,
    )
    if count != 1:
        raise AssertionError(f"failed to set ARG {name}")
    return out


VALUE_GO_FIXTURE = (
    'package settings\n\n'
    'var ModelDeploymentRouterImage = settings.NewEditable(\n'
    '\t"model-deployment-router-image",\n'
    '\tsetting.InitializeFromEnv("gpustack/llm-router:v0.6.4"),\n'
    ')\n'
    'var KVCacheBackendImage = settings.NewEditable(\n'
    '\t"kv-cache-backend-image",\n'
    '\tsetting.InitializeFromEnv("gpustack/mirrored-mooncake:0.3.14-cpu"),\n'
    ')\n'
    'var ModelDeploymentModelExpressServerImage = settings.NewEditable(\n'
    '\t"model-deployment-modelexpress-server-image",\n'
    '\tsetting.InitializeFromEnv("gpustack/mirrored-modelexpress-server:v0.9.0"),\n'
    ')\n'
)

VALUES_YAML_FIXTURE = (
    "modelTransfer:\n"
    "  images:\n"
    "    nvidia: gpustack/model-transfer:v0.1.1-cuda12.9\n"
    "    amd: gpustack/model-transfer:v0.1.1-rocm7.2\n"
    "    ascend: gpustack/model-transfer:v0.1.1-cann9.2-a5\n"
)

llm_df_raw = read_text(os.path.join(root, "pack/llm-router/Dockerfile"))
llm_df_base = llm_df_raw
llm_df_base = set_arg(llm_df_base, "UBUNTU_VERSION", "24.04")
llm_df_base = set_arg(llm_df_base, "GO_VERSION", "1.26-bookworm")
llm_df_base = set_arg(llm_df_base, "RUST_VERSION", "1.94-bookworm")
llm_df_base = set_arg(llm_df_base, "LLMD_ROUTER_VERSION", "v1.1.0")
llm_df_base = set_arg(llm_df_base, "LLMD_ROUTER_COMMIT", "", quoted=True)
llm_df_base = set_arg(llm_df_base, "VLLM_ROUTER_VERSION", "v0.1.18")
llm_df_base = set_arg(llm_df_base, "VLLM_ROUTER_COMMIT", "", quoted=True)
llm_df_base = set_arg(llm_df_base, "SGL_ROUTER_VERSION", "router-v0.1.0")
llm_df_base = set_arg(
    llm_df_base,
    "SGL_ROUTER_COMMIT",
    "1111111111111111111111111111111111111111",
)

mt_df_raw = read_text(os.path.join(root, "pack/model-transfer/Dockerfile"))
mt_df_base = mt_df_raw
mt_df_base = set_arg(mt_df_base, "UBUNTU_IMAGE", "ubuntu:24.04", quoted=True)
mt_df_base = set_arg(mt_df_base, "CUDA_RUNTIME_IMAGE", "nvidia/cuda:12.9.1-runtime-ubuntu24.04", quoted=True)
mt_df_base = set_arg(mt_df_base, "NIXL_VERSION", "1.6.0", quoted=True)
mt_df_base = set_arg(mt_df_base, "ROCM_RUNTIME_IMAGE", "rocm/dev-ubuntu-24.04:7.2.3", quoted=True)
mt_df_base = set_arg(mt_df_base, "NIXL_ROCM_VERSION", "1.6.0", quoted=True)
mt_df_base = set_arg(mt_df_base, "NIXL_ROCM_REF", "v1.6.0", quoted=True)
mt_df_base = set_arg(mt_df_base, "CANN_RUNTIME_IMAGE", "quay.io/ascend/cann:9.2.0-950-ubuntu22.04-py3.12", quoted=True)
mt_df_base = set_arg(mt_df_base, "HIXL_COMMIT", "60dbe9d1d7d9a7eef04bc3dbf84edbad2188230a", quoted=True)

mc_df_raw = read_text(os.path.join(root, "pack/mirrored-mooncake/Dockerfile"))
mc_df_base = mc_df_raw
mc_df_base = set_arg(mc_df_base, "MOONCAKE_VERSION", "0.3.14", quoted=True)
mc_df_base = set_arg(mc_df_base, "CUDA_RUNTIME_IMAGE", "nvidia/cuda:13.0.3-runtime-ubuntu22.04", quoted=True)
mc_df_base = set_arg(mc_df_base, "ROCM_RUNTIME_IMAGE", "rocm/dev-ubuntu-22.04:7.2.3", quoted=True)
mc_df_base = set_arg(mc_df_base, "CANN_RUNTIME_IMAGE", "quay.io/ascend/cann:9.1.1-910b-ubuntu22.04-py3.12", quoted=True)

with tempfile.TemporaryDirectory(prefix="autosync-bib-selftest-") as tmp:
    # 1. llm-router bump rules.
    router_cases = [
        ("upstream-minor", lambda df: set_arg(df, "LLMD_ROUTER_VERSION", "v1.2.0"), [], [], "minor", "v0.7.0"),
        ("upstream-major-never-auto-major", lambda df: set_arg(df, "LLMD_ROUTER_VERSION", "v2.0.0"), [], [], "minor", "v0.7.0"),
        ("upstream-patch", lambda df: set_arg(df, "LLMD_ROUTER_VERSION", "v1.1.1"), [], [], "patch", "v0.6.5"),
        ("upstream-4part-patch", lambda df: set_arg(df, "VLLM_ROUTER_VERSION", "v0.1.18.1"), [], [], "patch", "v0.6.5"),
        ("commit-pin-move", lambda df: set_arg(df, "SGL_ROUTER_COMMIT", "2222222222222222222222222222222222222222"), [], [], "patch", "v0.6.5"),
        ("commit-to-tag-graduation", lambda df: set_arg(df, "SGL_ROUTER_COMMIT", "", quoted=True), [], [], "patch", "v0.6.5"),
        ("go-minor", lambda df: set_arg(df, "GO_VERSION", "1.27-bookworm"), [], [], "minor", "v0.7.0"),
        ("rust-minor", lambda df: set_arg(df, "RUST_VERSION", "1.95-bookworm"), [], [], "minor", "v0.7.0"),
        ("ubuntu-minor", lambda df: set_arg(df, "UBUNTU_VERSION", "24.10"), [], [], "minor", "v0.7.0"),
        ("patch-add", lambda df: df, [("pack/llm-router/patches/vllm-router/0099-new.patch", "--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\n")], [], "minor", "v0.7.0"),
        ("patch-retire", lambda df: df, [], ["pack/llm-router/patches/vllm-router/0001-existing.patch"], "minor", "v0.7.0"),
    ]
    for name, mutate_df, extra_cand_files, removed_files, want_bump, want_tag in router_cases:
        cdir = os.path.join(tmp, f"router-{name}")
        bdir, ddir = os.path.join(cdir, "base"), os.path.join(cdir, "cand")
        for tree in (bdir, ddir):
            write_text(os.path.join(tree, "pkg/worker/settings/value.go"), VALUE_GO_FIXTURE)
            write_text(os.path.join(tree, "pack/llm-router/patches/vllm-router/0001-existing.patch"), "--- a/a\n+++ b/a\n@@ -1 +1 @@\n-1\n+2\n")
        write_text(os.path.join(bdir, "pack/llm-router/Dockerfile"), llm_df_base)
        write_text(os.path.join(ddir, "pack/llm-router/Dockerfile"), mutate_df(llm_df_base))
        for rel, body in extra_cand_files:
            write_text(os.path.join(ddir, rel), body)
        for rel in removed_files:
            os.remove(os.path.join(ddir, rel))
        got = recommend_from_diff(bdir, ddir, domain="router")
        if len(got) != 1:
            raise AssertionError(f"llm-router/{name}: expected 1 build, got {got!r}")
        if got[0]["bump_level"] != want_bump or got[0]["recommended_tag"] != want_tag:
            raise AssertionError(
                f"llm-router/{name}: expected ({want_bump}, {want_tag}), got ({got[0]['bump_level']}, {got[0]['recommended_tag']})"
            )
        if got[0]["bump_level"] == "major":
            raise AssertionError(f"llm-router/{name}: auto-bumped major unexpectedly")
    from base_image_builds import _bump_semver
    if _bump_semver("v0.6.5", "major", "v0.1.0") != "v1.0.0":
        raise AssertionError("_bump_semver major bump failed")
    print(f"PASS  base_image_builds.py llm-router table ({len(router_cases)} cases)")

    # 2. model-transfer per-target, suffix derivation, UBUNTU_IMAGE, and heredoc isolation.
    def replace_once(txt: str, old: str, new: str) -> str:
        if old not in txt:
            raise AssertionError(f"missing anchor {old!r} in model-transfer Dockerfile")
        return txt.replace(old, new, 1)

    mt_cases = [
        ("cuda-patch", lambda df: set_arg(df, "NIXL_VERSION", "1.6.1", quoted=True), [("cuda", "patch", "v0.1.2-cuda12.9")]),
        ("cuda-minor", lambda df: set_arg(df, "NIXL_VERSION", "1.7.0", quoted=True), [("cuda", "minor", "v0.2.0-cuda12.9")]),
        ("cuda-runtime-suffix", lambda df: set_arg(df, "CUDA_RUNTIME_IMAGE", "nvidia/cuda:13.0.0-runtime-ubuntu24.04", quoted=True), [("cuda", "minor", "v0.2.0-cuda13.0")]),
        ("rocm-patch", lambda df: set_arg(set_arg(df, "NIXL_ROCM_VERSION", "1.6.1", quoted=True), "NIXL_ROCM_REF", "v1.6.1", quoted=True), [("rocm", "patch", "v0.1.2-rocm7.2")]),
        ("rocm-runtime-suffix", lambda df: set_arg(df, "ROCM_RUNTIME_IMAGE", "rocm/dev-ubuntu-24.04:7.3.0", quoted=True), [("rocm", "minor", "v0.2.0-rocm7.3")]),
        ("cann-patch", lambda df: set_arg(df, "HIXL_COMMIT", "cf8617188bbcc48e5eeca27572ea27bb80622da4", quoted=True), [("cann", "patch", "v0.1.2-cann9.2-a5")]),
        ("cann-runtime-suffix", lambda df: set_arg(df, "CANN_RUNTIME_IMAGE", "quay.io/ascend/cann:9.3.0-beta.2-950-ubuntu22.04-py3.12", quoted=True), [("cann", "minor", "v0.2.0-cann9.3-a5")]),
        ("ubuntu-minor-all", lambda df: set_arg(df, "UBUNTU_IMAGE", "ubuntu:24.10", quoted=True), [
            ("cann", "minor", "v0.2.0-cann9.2-a5"),
            ("cuda", "minor", "v0.2.0-cuda12.9"),
            ("rocm", "minor", "v0.2.0-rocm7.2"),
        ]),
        ("cuda-heredoc-inside", lambda df: replace_once(df, 'print("NIXL CUDA 12 package and API surface checks passed")', 'print("NIXL CUDA 12 updated check")'), [("cuda", "patch", "v0.1.2-cuda12.9")]),
        ("cuda-after-heredoc", lambda df: replace_once(df, 'FROM ${ROCM_RUNTIME_IMAGE} AS nixl-rocm-builder', '# cuda trailing note\nFROM ${ROCM_RUNTIME_IMAGE} AS nixl-rocm-builder'), [("cuda", "patch", "v0.1.2-cuda12.9")]),
        ("rocm-heredoc-inside", lambda df: replace_once(df, 'print("NIXL ROCm package and API surface checks passed")', 'print("NIXL ROCm updated check")'), [("rocm", "patch", "v0.1.2-rocm7.2")]),
        ("rocm-after-heredoc", lambda df: replace_once(df, 'FROM ${CANN_RUNTIME_IMAGE} AS hixl-host-builder', '# rocm trailing note\nFROM ${CANN_RUNTIME_IMAGE} AS hixl-host-builder'), [("rocm", "patch", "v0.1.2-rocm7.2")]),
        ("cann-heredoc-inside", lambda df: replace_once(df, 'print("HIXL Python ABI, MemDesc.local_only, and API surface checks passed with vendor driver stub")', 'print("HIXL Python ABI updated check")'), [("cann", "patch", "v0.1.2-cann9.2-a5")]),
        ("cann-after-heredoc", lambda df: df + "\n# cann trailing note\n", [("cann", "patch", "v0.1.2-cann9.2-a5")]),
    ]
    for name, mutate_df, want_rows in mt_cases:
        cdir = os.path.join(tmp, f"mt-{name}")
        bdir, ddir = os.path.join(cdir, "base"), os.path.join(cdir, "cand")
        for tree in (bdir, ddir):
            write_text(os.path.join(tree, "deploy/gpustack-operator/chart/values.yaml"), VALUES_YAML_FIXTURE)
        write_text(os.path.join(bdir, "pack/model-transfer/Dockerfile"), mt_df_base)
        write_text(os.path.join(ddir, "pack/model-transfer/Dockerfile"), mutate_df(mt_df_base))
        got = recommend_from_diff(bdir, ddir, domain="kv-transfer")
        got_rows = [(b["target"], b["bump_level"], b["recommended_tag"]) for b in got]
        if got_rows != want_rows:
            raise AssertionError(f"model-transfer/{name}: expected {want_rows!r}, got {got_rows!r}")
    print(f"PASS  base_image_builds.py model-transfer table ({len(mt_cases)} cases)")

    # 3. mirrored-mooncake 4 variants, alias rules, and single-vendor isolation.
    mc_ver_dir = os.path.join(tmp, "mc-version")
    mc_b, mc_c = os.path.join(mc_ver_dir, "base"), os.path.join(mc_ver_dir, "cand")
    write_text(os.path.join(mc_b, "pack/mirrored-mooncake/Dockerfile"), mc_df_base)
    write_text(os.path.join(mc_c, "pack/mirrored-mooncake/Dockerfile"), set_arg(mc_df_base, "MOONCAKE_VERSION", "0.3.15", quoted=True))
    mc_builds = recommend_from_diff(mc_b, mc_c, domain="kv-transfer")
    mc_by_t = {b["target"]: b for b in mc_builds}
    if sorted(mc_by_t) != ["", "cann", "cuda", "rocm"]:
        raise AssertionError(f"mirrored-mooncake version bump expected 4 targets, got {sorted(mc_by_t)!r}")
    if mc_by_t[""]["recommended_tag"] != "0.3.15-cpu" or "alias" in mc_by_t[""]:
        raise AssertionError(f"unexpected default mooncake entry: {mc_by_t['']!r}")
    if mc_by_t["cuda"]["recommended_tag"] != "0.3.15-cuda13.0":
        raise AssertionError(f"unexpected cuda mooncake entry: {mc_by_t['cuda']!r}")
    if mc_by_t["rocm"]["recommended_tag"] != "0.3.15-rocm7.2":
        raise AssertionError(f"unexpected rocm mooncake entry: {mc_by_t['rocm']!r}")
    cann_entry = mc_by_t["cann"]
    if (
        cann_entry["recommended_tag"] != "0.3.15-cann9.1-910b"
        or cann_entry.get("alias") != "0.3.15-cann9.1-a2"
        or "-f alias=0.3.15-cann9.1-a2" not in cann_entry["command"]
    ):
        raise AssertionError(f"unexpected cann 910b mooncake entry: {cann_entry!r}")

    # Single-vendor ARG and stage isolation + non-910b SoC omits alias.
    mc_iso_cases = [
        ("cuda-arg", set_arg(mc_df_base, "CUDA_RUNTIME_IMAGE", "nvidia/cuda:13.1.0-runtime-ubuntu22.04", quoted=True), ["cuda"], "0.3.14-cuda13.1", ""),
        ("rocm-stage", mc_df_base.replace("FROM ${ROCM_RUNTIME_IMAGE} AS rocm", "FROM ${ROCM_RUNTIME_IMAGE} AS rocm\n# rocm tweak", 1), ["rocm"], "0.3.14-rocm7.2", ""),
        ("cann-non-910b", set_arg(mc_df_base, "CANN_RUNTIME_IMAGE", "quay.io/ascend/cann:9.3.0-950-ubuntu22.04-py3.12", quoted=True), ["cann"], "0.3.14-cann9.3-950", ""),
    ]
    for name, cand_df, want_targets, want_tag, want_alias in mc_iso_cases:
        idir = os.path.join(tmp, f"mc-{name}")
        ib, ic = os.path.join(idir, "base"), os.path.join(idir, "cand")
        write_text(os.path.join(ib, "pack/mirrored-mooncake/Dockerfile"), mc_df_base)
        write_text(os.path.join(ic, "pack/mirrored-mooncake/Dockerfile"), cand_df)
        got = recommend_from_diff(ib, ic, domain="kv-transfer")
        if [b["target"] for b in got] != want_targets:
            raise AssertionError(f"mirrored-mooncake/{name}: expected targets {want_targets!r}, got {got!r}")
        if got[0]["recommended_tag"] != want_tag:
            raise AssertionError(f"mirrored-mooncake/{name}: expected tag {want_tag!r}, got {got[0]!r}")
        if want_alias:
            if got[0].get("alias") != want_alias or f"-f alias={want_alias}" not in got[0]["command"]:
                raise AssertionError(f"mirrored-mooncake/{name}: expected alias {want_alias!r}, got {got[0]!r}")
        else:
            if got[0].get("alias") or "-f alias=" in got[0]["command"]:
                raise AssertionError(f"mirrored-mooncake/{name}: expected omitted alias, got {got[0]!r}")
    print("PASS  base_image_builds.py mirrored-mooncake variants, alias, and isolation")

    # 4. validate_proposal_builds accept & reject contracts.
    vp_patch_b = os.path.join(tmp, "vp-patch/base")
    vp_patch_c = os.path.join(tmp, "vp-patch/cand")
    for tree in (vp_patch_b, vp_patch_c):
        write_text(os.path.join(tree, "pkg/worker/settings/value.go"), VALUE_GO_FIXTURE)
    write_text(os.path.join(vp_patch_b, "pack/llm-router/Dockerfile"), llm_df_base)
    write_text(os.path.join(vp_patch_c, "pack/llm-router/Dockerfile"), set_arg(llm_df_base, "LLMD_ROUTER_VERSION", "v1.1.1"))

    vp_minor_b = os.path.join(tmp, "vp-minor/base")
    vp_minor_c = os.path.join(tmp, "vp-minor/cand")
    for tree in (vp_minor_b, vp_minor_c):
        write_text(os.path.join(tree, "pkg/worker/settings/value.go"), VALUE_GO_FIXTURE)
    write_text(os.path.join(vp_minor_b, "pack/llm-router/Dockerfile"), llm_df_base)
    write_text(os.path.join(vp_minor_c, "pack/llm-router/Dockerfile"), set_arg(llm_df_base, "LLMD_ROUTER_VERSION", "v1.2.0"))

    def check_val(label: str, bdir: str, cdir: str, domain: str, builds: list[dict], expect_ok: bool, err_sub: str = "") -> None:
        ppath = os.path.join(tmp, f"prop-{label}.json")
        write_text(ppath, json.dumps({"schema_version": 1, "base_image_builds": builds}, indent=2) + "\n")
        try:
            validate_proposal_builds(bdir, cdir, ppath, domain)
        except SystemExit as exc:
            if expect_ok:
                raise AssertionError(f"validate_proposal_builds/{label} unexpectedly failed: {exc}") from exc
            if err_sub and err_sub not in str(exc):
                raise AssertionError(f"validate_proposal_builds/{label}: expected {err_sub!r} in {str(exc)!r}")
            return
        if not expect_ok:
            raise AssertionError(f"validate_proposal_builds/{label} unexpectedly succeeded")

    router_patch_entry = recommend_from_diff(vp_patch_b, vp_patch_c, domain="router")[0]
    router_minor_entry = recommend_from_diff(vp_minor_b, vp_minor_c, domain="router")[0]

    check_val("router-exact", vp_patch_b, vp_patch_c, "router", [router_patch_entry], True)
    check_val(
        "router-upgrade-patch-to-minor",
        vp_patch_b,
        vp_patch_c,
        "router",
        [{
            **router_patch_entry,
            "bump_level": "minor",
            "recommended_tag": "v0.7.0",
            "command": format_workflow_command("llm-router", "v0.7.0"),
        }],
        True,
    )
    check_val(
        "router-upgrade-minor-to-major",
        vp_minor_b,
        vp_minor_c,
        "router",
        [{
            **router_minor_entry,
            "bump_level": "major",
            "recommended_tag": "v1.0.0",
            "command": format_workflow_command("llm-router", "v1.0.0"),
        }],
        True,
    )
    check_val("router-downgrade-bump", vp_minor_b, vp_minor_c, "router", [router_patch_entry], False, "downgrades")
    check_val(
        "router-downgrade-tag",
        vp_minor_b,
        vp_minor_c,
        "router",
        [{
            **router_minor_entry,
            "recommended_tag": "v0.6.5",
            "command": format_workflow_command("llm-router", "v0.6.5"),
        }],
        False,
        "downgrades",
    )
    missing_bump = {k: v for k, v in router_patch_entry.items() if k != "bump_level"}
    check_val("router-missing-bump", vp_patch_b, vp_patch_c, "router", [missing_bump], False, "bump_level")
    check_val(
        "router-invalid-bump",
        vp_patch_b,
        vp_patch_c,
        "router",
        [{**router_patch_entry, "bump_level": "bogus"}],
        False,
        "bump_level",
    )
    check_val(
        "router-upstream-on-composite",
        vp_patch_b,
        vp_patch_c,
        "router",
        [{**router_patch_entry, "bump_level": "upstream"}],
        False,
        "composite",
    )

    # Mooncake alias checks in validate_proposal_builds.
    mc_all_expected = recommend_from_diff(mc_b, mc_c, domain="kv-transfer")
    check_val("mooncake-exact", mc_b, mc_c, "kv-transfer", mc_all_expected, True)

    mc_no_alias = []
    for item in mc_all_expected:
        if item["target"] == "cann":
            stripped = {k: v for k, v in item.items() if k != "alias"}
            stripped["command"] = format_workflow_command("mirrored-mooncake", item["recommended_tag"], "cann")
            mc_no_alias.append(stripped)
        else:
            mc_no_alias.append(item)
    check_val("mooncake-missing-alias", mc_b, mc_c, "kv-transfer", mc_no_alias, False, "alias is required")

    mc_bad_slug_alias = []
    for item in mc_all_expected:
        if item["target"] == "cann":
            mc_bad_slug_alias.append({
                **item,
                "alias": "0.3.15-a2",
                "command": format_workflow_command("mirrored-mooncake", item["recommended_tag"], "cann", alias="0.3.15-a2"),
            })
        else:
            mc_bad_slug_alias.append(item)
    check_val("mooncake-alias-missing-slug", mc_b, mc_c, "kv-transfer", mc_bad_slug_alias, False, "target slug")

    mc_cmd_missing_alias = []
    for item in mc_all_expected:
        if item["target"] == "cann":
            mc_cmd_missing_alias.append({
                **item,
                "command": format_workflow_command("mirrored-mooncake", item["recommended_tag"], "cann"),
            })
        else:
            mc_cmd_missing_alias.append(item)
    check_val("mooncake-cmd-missing-alias", mc_b, mc_c, "kv-transfer", mc_cmd_missing_alias, False, "command alias input")

    # 5. Review regressions: empty-alias rejection, tag format, bump ceiling, split_dockerfile_stages, is_tag_newer.
    check_val(
        "router-unexpected-alias",
        vp_patch_b,
        vp_patch_c,
        "router",
        [{
            **router_patch_entry,
            "alias": "v0.6.5",
            "command": format_workflow_command("llm-router", "v0.6.5", alias="v0.6.5"),
        }],
        False,
        "unexpected when expected alias is empty",
    )
    mc_non910b_b = os.path.join(tmp, "mc-cann-non-910b/base")
    mc_non910b_c = os.path.join(tmp, "mc-cann-non-910b/cand")
    write_text(os.path.join(mc_non910b_b, "pack/mirrored-mooncake/Dockerfile"), mc_df_base)
    write_text(
        os.path.join(mc_non910b_c, "pack/mirrored-mooncake/Dockerfile"),
        set_arg(mc_df_base, "CANN_RUNTIME_IMAGE", "quay.io/ascend/cann:9.3.0-950-ubuntu22.04-py3.12", quoted=True),
    )
    mc_non910b_entry = recommend_from_diff(mc_non910b_b, mc_non910b_c, domain="kv-transfer")[0]
    check_val(
        "mooncake-unexpected-alias-non-910b",
        mc_non910b_b,
        mc_non910b_c,
        "kv-transfer",
        [{
            **mc_non910b_entry,
            "alias": "0.3.14-cann9.3-a2",
            "command": format_workflow_command(
                "mirrored-mooncake", mc_non910b_entry["recommended_tag"], "cann", alias="0.3.14-cann9.3-a2"
            ),
        }],
        False,
        "unexpected when expected alias is empty",
    )
    check_val(
        "router-uppercase-tag",
        vp_patch_b,
        vp_patch_c,
        "router",
        [{
            **router_patch_entry,
            "recommended_tag": "V0.6.5",
            "command": format_workflow_command("llm-router", "V0.6.5"),
        }],
        False,
        "must match",
    )
    check_val(
        "router-patch-exceeds-ceiling",
        vp_patch_b,
        vp_patch_c,
        "router",
        [{
            **router_patch_entry,
            "bump_level": "patch",
            "recommended_tag": "v2.0.0",
            "command": format_workflow_command("llm-router", "v2.0.0"),
        }],
        False,
        "exceeds patch bump ceiling",
    )
    check_val(
        "router-minor-exceeds-ceiling",
        vp_minor_b,
        vp_minor_c,
        "router",
        [{
            **router_minor_entry,
            "bump_level": "minor",
            "recommended_tag": "v1.0.0",
            "command": format_workflow_command("llm-router", "v1.0.0"),
        }],
        False,
        "exceeds minor bump ceiling",
    )
    print("PASS  base_image_builds.py validate_proposal_builds contracts")

    split_cases = [
        (
            "quoted-bitshift",
            (
                "FROM ubuntu:24.04 AS wheel-builder\n"
                'RUN python3 -c "mask = 1 << width"\n'
                "FROM ubuntu:24.04 AS cuda\n"
                "RUN echo ok\n"
            ),
            ["wheel-builder", "cuda"],
            {"wheel-builder": 2, "cuda": 2},
        ),
        (
            "hyphen-heredoc",
            (
                "FROM ubuntu:24.04 AS builder\n"
                "RUN <<EOF-PATCH\n"
                "FROM ignored-inside-heredoc\n"
                "EOF-PATCH\n"
                "FROM ubuntu:24.04 AS runtime\n"
                "RUN echo done\n"
            ),
            ["builder", "runtime"],
            {"builder": 4, "runtime": 2},
        ),
        (
            "from-trailing-comment",
            (
                "FROM nvidia/cuda:13.0.0-runtime-ubuntu24.04 AS cuda # CUDA runtime stage\n"
                "RUN echo cuda\n"
            ),
            ["cuda"],
            {"cuda": 2},
        ),
    ]
    for label, df_txt, want_stages, want_counts in split_cases:
        _, got_stages = split_dockerfile_stages(df_txt)
        if list(got_stages.keys()) != want_stages:
            raise AssertionError(
                f"split_dockerfile_stages/{label}: expected stages {want_stages!r}, got {list(got_stages.keys())!r}"
            )
        for st_name, exp_len in want_counts.items():
            if len(got_stages[st_name]) != exp_len:
                raise AssertionError(
                    f"split_dockerfile_stages/{label}[{st_name}]: expected {exp_len} lines, got {len(got_stages[st_name])}"
                )

    tag_order_cases = [
        ("v0.2.0-cuda13.0", "v0.2.0-cuda12.9", True),
        ("v0.2.0-cuda12.9", "v0.2.0-cuda13.0", False),
        ("v0.2.0-cuda13.0", "v0.2.0-cuda13.0", False),
        ("v0.2.0-cuda12.10", "v0.2.0-cuda12.9", True),
        ("v0.2.0-cuda12.9", "v0.2.0-cuda12.10", False),
    ]
    for cand_t, cur_t, want_newer in tag_order_cases:
        got_newer = is_tag_newer(cand_t, cur_t)
        if got_newer is not want_newer:
            raise AssertionError(f"is_tag_newer({cand_t!r}, {cur_t!r}): expected {want_newer!r}, got {got_newer!r}")
    print(f"PASS  base_image_builds.py split_dockerfile_stages ({len(split_cases)} cases) and is_tag_newer ({len(tag_order_cases)} cases)")
PY
then
  pass "base_image_builds.py table-driven behavioral self-test"
else
  fail "base_image_builds.py table-driven behavioral self-test"
fi


echo "== preflight parity and discover_newer_mt_tags behavioral self-test =="
if python3 -B - "${ROOT_DIR}" <<'PY'
import ast
import os
import re
import sys
import tempfile

root = sys.argv[1]
sys.path.insert(0, os.path.join(root, ".auto-sync", "checks"))
from base_image_builds import recommend_for_preflight, recommend_from_diff


def read_text(path: str) -> str:
    with open(path, "r", encoding="utf-8") as fh:
        return fh.read()


def write_text(path: str, content: str) -> None:
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as fh:
        fh.write(content)


def set_arg(df_txt: str, name: str, value: str, quoted: bool = False) -> str:
    rendered = f'"{value}"' if quoted else value
    out, count = re.subn(
        rf'^(ARG {re.escape(name)}=)(?:"[^"]*"|\'[^\']*\'|\S*)',
        rf"\g<1>{rendered}",
        df_txt,
        count=1,
        flags=re.MULTILINE,
    )
    if count != 1:
        raise AssertionError(f"failed to set ARG {name}")
    return out


VALUE_GO_FIXTURE = (
    'package settings\n\n'
    'var ModelDeploymentRouterImage = settings.NewEditable(\n'
    '\t"model-deployment-router-image",\n'
    '\tsetting.InitializeFromEnv("gpustack/llm-router:v0.6.4"),\n'
    ')\n'
)

VALUES_YAML_FIXTURE = (
    "modelTransfer:\n"
    "  images:\n"
    "    nvidia: gpustack/model-transfer:v0.1.1-cuda12.9\n"
    "    amd: gpustack/model-transfer:v0.1.1-rocm7.2\n"
    "    ascend: gpustack/model-transfer:v0.1.1-cann9.2-a5\n"
)

llm_df_base = read_text(os.path.join(root, "pack/llm-router/Dockerfile"))
llm_df_base = set_arg(llm_df_base, "GO_VERSION", "1.26-bookworm")
llm_df_base = set_arg(llm_df_base, "LLMD_ROUTER_VERSION", "v1.1.0")
llm_df_base = set_arg(llm_df_base, "VLLM_ROUTER_VERSION", "v0.1.18")

mt_df_base = read_text(os.path.join(root, "pack/model-transfer/Dockerfile"))
mt_df_base = set_arg(mt_df_base, "CANN_RUNTIME_IMAGE", "quay.io/ascend/cann:9.2.0-950-ubuntu22.04-py3.12", quoted=True)
mt_df_base = set_arg(mt_df_base, "HIXL_COMMIT", "60dbe9d1d7d9a7eef04bc3dbf84edbad2188230a", quoted=True)

with tempfile.TemporaryDirectory(prefix="autosync-pf-parity-") as tmp:
    # 1. runner_cann_minor_drift parity.
    cann_b, cann_c = os.path.join(tmp, "cann/base"), os.path.join(tmp, "cann/cand")
    for tree in (cann_b, cann_c):
        write_text(os.path.join(tree, "deploy/gpustack-operator/chart/values.yaml"), VALUES_YAML_FIXTURE)
    write_text(os.path.join(cann_b, "pack/model-transfer/Dockerfile"), mt_df_base)
    mt_df_93 = set_arg(mt_df_base, "CANN_RUNTIME_IMAGE", "quay.io/ascend/cann:9.3.0-beta.2-950-ubuntu22.04-py3.12", quoted=True)
    mt_df_93 = set_arg(mt_df_93, "HIXL_COMMIT", "cf8617188bbcc48e5eeca27572ea27bb80622da4", quoted=True)
    write_text(os.path.join(cann_c, "pack/model-transfer/Dockerfile"), mt_df_93)

    diff_cann = recommend_from_diff(cann_b, cann_c, domain="kv-transfer")
    pf_cann = recommend_for_preflight(
        cann_b,
        "kv-transfer",
        "recipe_sync",
        {"gpustack-runner": True, "hixl": True},
        {"hixl": "cf8617188bbcc48e5eeca27572ea27bb80622da4"},
        planned_toolchain={"runner_cann_minor": "9.3"},
    )
    if (
        len(diff_cann) != 1
        or len(pf_cann) != 1
        or (diff_cann[0]["target"], diff_cann[0]["recommended_tag"], diff_cann[0]["bump_level"])
        != (pf_cann[0]["target"], pf_cann[0]["recommended_tag"], pf_cann[0]["bump_level"])
        or pf_cann[0]["recommended_tag"] != "v0.2.0-cann9.3-a5"
        or pf_cann[0]["bump_level"] != "minor"
    ):
        raise AssertionError(f"runner_cann_minor_drift mismatch: diff={diff_cann!r} pf={pf_cann!r}")

    # 2. recommended_go_version_arg minor bump parity.
    go_b, go_c = os.path.join(tmp, "go/base"), os.path.join(tmp, "go/cand")
    for tree in (go_b, go_c):
        write_text(os.path.join(tree, "pkg/worker/settings/value.go"), VALUE_GO_FIXTURE)
    write_text(os.path.join(go_b, "pack/llm-router/Dockerfile"), llm_df_base)
    llm_go_cand = set_arg(set_arg(llm_df_base, "GO_VERSION", "1.27-bookworm"), "LLMD_ROUTER_VERSION", "v1.1.1")
    write_text(os.path.join(go_c, "pack/llm-router/Dockerfile"), llm_go_cand)

    diff_go = recommend_from_diff(go_b, go_c, domain="router")
    pf_go = recommend_for_preflight(
        go_b,
        "router",
        "recipe_sync",
        {"llm-d-router": True},
        {"llm-d-router": "v1.1.1"},
        planned_toolchain={"recommended_go_version_arg": "1.27-bookworm"},
    )
    if (
        (diff_go[0]["recommended_tag"], diff_go[0]["bump_level"])
        != (pf_go[0]["recommended_tag"], pf_go[0]["bump_level"])
        or pf_go[0]["bump_level"] != "minor"
        or pf_go[0]["recommended_tag"] != "v0.7.0"
    ):
        raise AssertionError(f"recommended_go_version_arg mismatch: diff={diff_go!r} pf={pf_go!r}")

    # 3. Retired vllm-router patches respecting patch-file existence.
    retire_cases = [
        ("retire_0001_epd_routing", "pack/llm-router/patches/vllm-router/0001-epd-routing.patch"),
        ("retire_0004_discovery_readiness", "pack/llm-router/patches/vllm-router/0004-discovery-readiness-and-deselect-removal.patch"),
    ]
    for flag_name, patch_rel in retire_cases:
        for exists in (True, False):
            rdir = os.path.join(tmp, f"retire-{flag_name}-{exists}")
            rb, rc = os.path.join(rdir, "base"), os.path.join(rdir, "cand")
            for tree in (rb, rc):
                write_text(os.path.join(tree, "pkg/worker/settings/value.go"), VALUE_GO_FIXTURE)
            write_text(os.path.join(rb, "pack/llm-router/Dockerfile"), llm_df_base)
            write_text(os.path.join(rc, "pack/llm-router/Dockerfile"), set_arg(llm_df_base, "VLLM_ROUTER_VERSION", "v0.1.18.1"))
            if exists:
                write_text(os.path.join(rb, patch_rel), "--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\n")
            diff_r = recommend_from_diff(rb, rc, domain="router")
            pf_r = recommend_for_preflight(
                rb,
                "router",
                "recipe_sync",
                {"vllm-router": True},
                {"vllm-router": "v0.1.18.1"},
                planned_toolchain={flag_name: True},
            )
            want_bump = "minor" if exists else "patch"
            want_tag = "v0.7.0" if exists else "v0.6.5"
            if (
                (diff_r[0]["bump_level"], diff_r[0]["recommended_tag"]) != (want_bump, want_tag)
                or (pf_r[0]["bump_level"], pf_r[0]["recommended_tag"]) != (want_bump, want_tag)
            ):
                raise AssertionError(
                    f"{flag_name} (exists={exists}): want ({want_bump}, {want_tag}), diff={diff_r!r}, pf={pf_r!r}"
                )
    print("PASS  recommend_for_preflight parity with recommend_from_diff")

# 4. Load discover_newer_mt_tags directly from .auto-sync/scripts/preflight-kv-transfer.sh.
pf_sh = read_text(os.path.join(root, ".auto-sync/scripts/preflight-kv-transfer.sh"))
heredoc_m = re.search(r"python3\s+-B\s+-[^\n]*<<'PY'\n(.*?)\nPY\n", pf_sh, re.DOTALL)
if not heredoc_m:
    raise AssertionError("could not locate embedded Python block in preflight-kv-transfer.sh")
pf_ast = ast.parse(heredoc_m.group(1), filename="preflight-kv-transfer.sh")
wanted_fns = {"extract_ref_tag", "discover_newer_mt_tags"}
fn_nodes = [n for n in pf_ast.body if isinstance(n, ast.FunctionDef) and n.name in wanted_fns]
if {n.name for n in fn_nodes} != wanted_fns:
    raise AssertionError(f"missing functions in preflight-kv-transfer.sh: found {[n.name for n in fn_nodes]!r}")
ns = {"re": re}
exec(compile(ast.Module(body=fn_nodes, type_ignores=[]), "preflight-kv-transfer.sh", "exec"), ns)
discover_newer_mt_tags = ns["discover_newer_mt_tags"]

mt_discover_cases = [
    (
        "cross-major-cuda13",
        {"nvidia": "gpustack/model-transfer:v0.1.1-cuda12.9"},
        ["v0.1.2-cuda12.9", "v0.2.0-cuda13.0"],
        {"nvidia": "13.0"},
        {"nvidia": "v0.2.0-cuda13.0"},
    ),
    (
        "minor-bump-same-flavor",
        {"nvidia": "gpustack/model-transfer:v0.1.2-cuda12.9"},
        ["v0.1.2-cuda12.9", "v0.2.0-cuda12.9"],
        {"nvidia": "12.9"},
        {"nvidia": "v0.2.0-cuda12.9"},
    ),
    (
        "reject-cross-soc-910b-for-a5",
        {"ascend": "gpustack/model-transfer:v0.1.1-cann9.2-a5"},
        ["v0.2.0-cann9.3-910b", "v0.2.0-cann9.3-a3"],
        {"ascend": "9.3"},
        {},
    ),
    (
        "accept-matching-soc-a5",
        {"ascend": "gpustack/model-transfer:v0.1.1-cann9.2-a5"},
        ["v0.2.0-cann9.3-910b", "v0.2.0-cann9.3-a5"],
        {"ascend": "9.3"},
        {"ascend": "v0.2.0-cann9.3-a5"},
    ),
]
for label, cur_imgs, tags, exp_minors, want in mt_discover_cases:
    got = discover_newer_mt_tags(cur_imgs, tags, exp_minors)
    if got != want:
        raise AssertionError(f"discover_newer_mt_tags/{label}: expected {want!r}, got {got!r}")
print(f"PASS  discover_newer_mt_tags ({len(mt_discover_cases)} cases from preflight-kv-transfer.sh)")
PY
then
  pass "preflight parity and discover_newer_mt_tags behavioral self-test"
else
  fail "preflight parity and discover_newer_mt_tags behavioral self-test"
fi


echo "== extract_base_image_slices.py behavioral self-test =="
if python3 -B - "${ROOT_DIR}" <<'PY'
import json
import os
import re
import subprocess
import sys
import tempfile

root = sys.argv[1]
extractor_script = os.path.join(root, ".auto-gate/scripts/extract_base_image_slices.py")
sys.path.insert(0, os.path.join(root, ".auto-sync", "checks"))
from base_image_builds import SLICE_IDENTIFIER_RE


def read_text(path: str) -> str:
    with open(path, "r", encoding="utf-8") as fh:
        return fh.read()


def write_text(path: str, content: str) -> None:
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as fh:
        fh.write(content)


def set_arg(df_txt: str, name: str, value: str, quoted: bool = False) -> str:
    rendered = f'"{value}"' if quoted else value
    out, count = re.subn(
        rf'^(ARG {re.escape(name)}=)(?:"[^"]*"|\'[^\']*\'|\S*)',
        rf"\g<1>{rendered}",
        df_txt,
        count=1,
        flags=re.MULTILINE,
    )
    if count != 1:
        raise AssertionError(f"failed to set ARG {name}")
    return out


git_env = {
    **os.environ,
    "GIT_AUTHOR_NAME": "selftest",
    "GIT_AUTHOR_EMAIL": "selftest@example.com",
    "GIT_COMMITTER_NAME": "selftest",
    "GIT_COMMITTER_EMAIL": "selftest@example.com",
}


def git(repo: str, *args: str) -> str:
    res = subprocess.run(
        ["git", "-C", repo, *args],
        env=git_env,
        capture_output=True,
        text=True,
        check=True,
    )
    return res.stdout.strip()


def run_extractor(repo: str, changed_files: list[str], merge_sha: str, base_sha: str) -> list[dict]:
    payload = {
        "version": 1,
        "changedFiles": changed_files,
        "repository": "gpustack/gpustack-operator",
        "baseRevision": base_sha,
        "mergeCommitSha": merge_sha,
    }
    res = subprocess.run(
        [sys.executable, "-B", extractor_script, "--repo-root", repo],
        input=json.dumps(payload),
        capture_output=True,
        text=True,
        check=False,
    )
    if res.returncode != 0:
        raise AssertionError(f"extractor failed ({res.returncode}): {res.stderr}")
    slices = json.loads(res.stdout)
    if not isinstance(slices, list):
        raise AssertionError(f"extractor must output JSON list, got {slices!r}")
    for item in slices:
        if not isinstance(item, dict):
            raise AssertionError(f"slice item must be dict, got {item!r}")
        for k, v in item.items():
            if not isinstance(k, str) or not isinstance(v, str) or not v:
                raise AssertionError(f"invalid or empty slice field {k!r}={v!r} in {item!r}")
            if not SLICE_IDENTIFIER_RE.fullmatch(k) or not SLICE_IDENTIFIER_RE.fullmatch(v):
                raise AssertionError(f"slice field fails SLICE_IDENTIFIER_RE: {k!r}={v!r}")
    return slices


VALUE_GO_BASE = (
    'package settings\n\n'
    'var ModelDeploymentRouterImage = settings.NewEditable(\n'
    '\t"model-deployment-router-image",\n'
    '\tsetting.InitializeFromEnv("gpustack/llm-router:v0.6.4"),\n'
    ')\n'
    'var KVCacheBackendImage = settings.NewEditable(\n'
    '\t"kv-cache-backend-image",\n'
    '\tsetting.InitializeFromEnv("gpustack/mirrored-mooncake:0.3.14-cpu"),\n'
    ')\n'
    'var ModelDeploymentModelExpressServerImage = settings.NewEditable(\n'
    '\t"model-deployment-modelexpress-server-image",\n'
    '\tsetting.InitializeFromEnv("gpustack/mirrored-modelexpress-server:v0.9.0"),\n'
    ')\n'
)

VALUES_YAML_BASE = (
    "modelTransfer:\n"
    "  images:\n"
    "    nvidia: gpustack/model-transfer:v0.1.1-cuda12.9\n"
    "    amd: gpustack/model-transfer:v0.1.1-rocm7.2\n"
    "    ascend: gpustack/model-transfer:v0.1.1-cann9.2-a5\n"
)

llm_df = set_arg(read_text(os.path.join(root, "pack/llm-router/Dockerfile")), "LLMD_ROUTER_VERSION", "v1.1.0")
mt_df = read_text(os.path.join(root, "pack/model-transfer/Dockerfile"))
mt_df = set_arg(mt_df, "CUDA_RUNTIME_IMAGE", "nvidia/cuda:12.9.1-runtime-ubuntu24.04", quoted=True)
mt_df = set_arg(mt_df, "CANN_RUNTIME_IMAGE", "quay.io/ascend/cann:9.2.0-950-ubuntu22.04-py3.12", quoted=True)
mt_df = set_arg(mt_df, "HIXL_COMMIT", "60dbe9d1d7d9a7eef04bc3dbf84edbad2188230a", quoted=True)
mc_df = read_text(os.path.join(root, "pack/mirrored-mooncake/Dockerfile"))
mc_df = set_arg(mc_df, "MOONCAKE_VERSION", "0.3.14", quoted=True)
mc_df = set_arg(mc_df, "CUDA_RUNTIME_IMAGE", "nvidia/cuda:13.0.3-runtime-ubuntu22.04", quoted=True)
mc_df = set_arg(mc_df, "ROCM_RUNTIME_IMAGE", "rocm/dev-ubuntu-22.04:7.2.3", quoted=True)
mc_df = set_arg(mc_df, "CANN_RUNTIME_IMAGE", "quay.io/ascend/cann:9.1.1-910b-ubuntu22.04-py3.12", quoted=True)

with tempfile.TemporaryDirectory(prefix="autosync-slices-selftest-") as repo:
    git(repo, "init", "-b", "main")
    write_text(os.path.join(repo, "pkg/worker/settings/value.go"), VALUE_GO_BASE)
    write_text(os.path.join(repo, "deploy/gpustack-operator/chart/values.yaml"), VALUES_YAML_BASE)
    write_text(os.path.join(repo, "docs/reference/settings.md"), "settings baseline\n")
    write_text(os.path.join(repo, "pack/llm-router/Dockerfile"), llm_df)
    write_text(os.path.join(repo, "pack/model-transfer/Dockerfile"), mt_df)
    write_text(os.path.join(repo, "pack/mirrored-mooncake/Dockerfile"), mc_df)
    write_text(os.path.join(repo, ".auto-sync/proposals/router.json"), json.dumps({"schema_version": 1, "stage": "tag_promotion", "base_image_builds": []}) + "\n")
    write_text(os.path.join(repo, ".auto-sync/proposals/kv-transfer.json"), json.dumps({"schema_version": 1, "stage": "tag_promotion", "base_image_builds": []}) + "\n")
    git(repo, "add", ".")
    git(repo, "commit", "-m", "base")
    sha_base = git(repo, "rev-parse", "HEAD")

    # 1. Stage A router minor bump.
    llm_df_stage_a = set_arg(llm_df, "LLMD_ROUTER_VERSION", "v1.2.0")
    write_text(os.path.join(repo, "pack/llm-router/Dockerfile"), llm_df_stage_a)
    write_text(
        os.path.join(repo, ".auto-sync/proposals/router.json"),
        json.dumps({
            "schema_version": 1,
            "stage": "recipe_sync",
            "base_image_builds": [{
                "repository": "gpustack/llm-router",
                "target": "",
                "recommended_tag": "v0.7.0",
                "bump_level": "minor",
            }],
        }) + "\n",
    )
    git(repo, "add", ".")
    git(repo, "commit", "-m", "stage a router")
    sha_router_a = git(repo, "rev-parse", "HEAD")

    got_router_a = run_extractor(repo, ["pack/llm-router/Dockerfile", ".auto-sync/proposals/router.json"], sha_router_a, sha_base)
    if got_router_a != [{"repository": "llm-router", "tag": "v0.7.0"}]:
        raise AssertionError(f"Stage A router slices mismatch: {got_router_a!r}")

    # 2. Tier 1 repair PR preserves intended minor tag v0.7.0 even though diff alone is patch-like.
    write_text(os.path.join(repo, "pack/llm-router/Dockerfile"), llm_df_stage_a + "\n# repair tweak\n")
    git(repo, "add", ".")
    git(repo, "commit", "-m", "tier 1 router repair")
    sha_router_t1 = git(repo, "rev-parse", "HEAD")

    got_t1 = run_extractor(repo, ["pack/llm-router/Dockerfile"], sha_router_t1, sha_router_a)
    if got_t1 != [{"repository": "llm-router", "tag": "v0.7.0"}]:
        raise AssertionError(f"Tier 1 repair should preserve v0.7.0, got {got_t1!r}")

    # 3. Stage B PR modifying only value.go / values.yaml / docs/ returns [].
    write_text(os.path.join(repo, "docs/reference/settings.md"), "settings updated\n")
    git(repo, "add", ".")
    git(repo, "commit", "-m", "stage b docs only")
    sha_stage_b = git(repo, "rev-parse", "HEAD")
    got_stage_b = run_extractor(
        repo,
        ["pkg/worker/settings/value.go", "deploy/gpustack-operator/chart/values.yaml", "docs/reference/settings.md"],
        sha_stage_b,
        sha_router_t1,
    )
    if got_stage_b != []:
        raise AssertionError(f"Stage B PR should emit [], got {got_stage_b!r}")

    # 4. Stage A kv-transfer: mirrored-mooncake 4 variants (with cann alias) + model-transfer cuda & cann.
    mc_df_a = set_arg(mc_df, "MOONCAKE_VERSION", "0.3.15", quoted=True)
    mt_df_a = set_arg(mt_df, "CUDA_RUNTIME_IMAGE", "nvidia/cuda:13.0.0-runtime-ubuntu24.04", quoted=True)
    mt_df_a = set_arg(mt_df_a, "CANN_RUNTIME_IMAGE", "quay.io/ascend/cann:9.3.0-beta.2-950-ubuntu22.04-py3.12", quoted=True)
    write_text(os.path.join(repo, "pack/mirrored-mooncake/Dockerfile"), mc_df_a)
    write_text(os.path.join(repo, "pack/model-transfer/Dockerfile"), mt_df_a)
    write_text(
        os.path.join(repo, ".auto-sync/proposals/kv-transfer.json"),
        json.dumps({
            "schema_version": 1,
            "stage": "recipe_sync",
            "base_image_builds": [
                {"repository": "gpustack/mirrored-mooncake", "target": "", "recommended_tag": "0.3.15-cpu", "bump_level": "upstream"},
                {"repository": "gpustack/mirrored-mooncake", "target": "cuda", "recommended_tag": "0.3.15-cuda13.0", "bump_level": "upstream"},
                {"repository": "gpustack/mirrored-mooncake", "target": "rocm", "recommended_tag": "0.3.15-rocm7.2", "bump_level": "upstream"},
                {"repository": "gpustack/mirrored-mooncake", "target": "cann", "recommended_tag": "0.3.15-cann9.1-910b", "alias": "0.3.15-cann9.1-a2", "bump_level": "upstream"},
                {"repository": "gpustack/model-transfer", "target": "cuda", "recommended_tag": "v0.2.0-cuda13.0", "bump_level": "minor"},
                {"repository": "gpustack/model-transfer", "target": "cann", "recommended_tag": "v0.2.0-cann9.3-a5", "bump_level": "minor"},
            ],
        }) + "\n",
    )
    git(repo, "add", ".")
    git(repo, "commit", "-m", "stage a kv-transfer")
    sha_kv_a = git(repo, "rev-parse", "HEAD")

    got_kv_a = run_extractor(
        repo,
        ["pack/mirrored-mooncake/Dockerfile", "pack/model-transfer/Dockerfile", ".auto-sync/proposals/kv-transfer.json"],
        sha_kv_a,
        sha_stage_b,
    )
    want_kv_a = [
        {"repository": "mirrored-mooncake", "tag": "0.3.15-cpu"},
        {"alias": "0.3.15-cann9.1-a2", "repository": "mirrored-mooncake", "tag": "0.3.15-cann9.1-910b", "target": "cann"},
        {"repository": "mirrored-mooncake", "tag": "0.3.15-cuda13.0", "target": "cuda"},
        {"repository": "mirrored-mooncake", "tag": "0.3.15-rocm7.2", "target": "rocm"},
        {"repository": "model-transfer", "tag": "v0.2.0-cann9.3-a5", "target": "cann"},
        {"repository": "model-transfer", "tag": "v0.2.0-cuda13.0", "target": "cuda"},
    ]
    if got_kv_a != want_kv_a:
        raise AssertionError(f"Stage A kv-transfer slices mismatch:\nwant={want_kv_a!r}\ngot ={got_kv_a!r}")

    # 5. Tier 2: partial Stage B promotes cuda and wipes base_image_builds to [];
    #    repair PR on cann recovers unpromoted v0.2.0-cann9.3-a5 from git history.
    values_partial_b = VALUES_YAML_BASE.replace("v0.1.1-cuda12.9", "v0.2.0-cuda13.0")
    write_text(os.path.join(repo, "deploy/gpustack-operator/chart/values.yaml"), values_partial_b)
    write_text(
        os.path.join(repo, ".auto-sync/proposals/kv-transfer.json"),
        json.dumps({"schema_version": 1, "stage": "tag_promotion", "base_image_builds": []}) + "\n",
    )
    git(repo, "add", ".")
    git(repo, "commit", "-m", "partial stage b promotes cuda only")
    sha_partial_b = git(repo, "rev-parse", "HEAD")

    write_text(os.path.join(repo, "pack/model-transfer/Dockerfile"), mt_df_a + "\n# cann tier2 repair\n")
    git(repo, "add", ".")
    git(repo, "commit", "-m", "tier 2 cann repair")
    sha_cann_t2 = git(repo, "rev-parse", "HEAD")

    got_t2 = run_extractor(repo, ["pack/model-transfer/Dockerfile"], sha_cann_t2, sha_partial_b)
    if got_t2 != [{"repository": "model-transfer", "tag": "v0.2.0-cann9.3-a5", "target": "cann"}]:
        raise AssertionError(f"Tier 2 repair should recover v0.2.0-cann9.3-a5, got {got_t2!r}")

    # 6. Tier 3: once v0.2.0-cann9.3-a5 is promoted in values.yaml, subsequent cann edit falls back to diff bump (v0.2.1-cann9.3-a5).
    values_full_b = values_partial_b.replace("v0.1.1-cann9.2-a5", "v0.2.0-cann9.3-a5")
    write_text(os.path.join(repo, "deploy/gpustack-operator/chart/values.yaml"), values_full_b)
    git(repo, "add", ".")
    git(repo, "commit", "-m", "full stage b promotes cann")
    sha_full_b = git(repo, "rev-parse", "HEAD")

    write_text(os.path.join(repo, "pack/model-transfer/Dockerfile"), mt_df_a + "\n# cann tier3 follow-up\n")
    git(repo, "add", ".")
    git(repo, "commit", "-m", "tier 3 cann patch edit")
    sha_cann_t3 = git(repo, "rev-parse", "HEAD")

    got_t3 = run_extractor(repo, ["pack/model-transfer/Dockerfile"], sha_cann_t3, sha_full_b)
    if got_t3 != [{"repository": "model-transfer", "tag": "v0.2.1-cann9.3-a5", "target": "cann"}]:
        raise AssertionError(f"Tier 3 fallback should compute v0.2.1-cann9.3-a5, got {got_t3!r}")

    # 7. Stale toolchain proposal entries fall through to Tier 3 when repair PR bumps runtime images.
    write_text(os.path.join(repo, "deploy/gpustack-operator/chart/values.yaml"), VALUES_YAML_BASE)
    write_text(os.path.join(repo, "pack/model-transfer/Dockerfile"), mt_df)
    mc_df_0315 = set_arg(mc_df, "MOONCAKE_VERSION", "0.3.15", quoted=True)
    write_text(os.path.join(repo, "pack/mirrored-mooncake/Dockerfile"), mc_df_0315)
    write_text(
        os.path.join(repo, ".auto-sync/proposals/kv-transfer.json"),
        json.dumps({
            "schema_version": 1,
            "stage": "recipe_sync",
            "base_image_builds": [
                {"repository": "gpustack/model-transfer", "target": "cuda", "recommended_tag": "v0.2.0-cuda12.9", "bump_level": "minor"},
                {"repository": "gpustack/mirrored-mooncake", "target": "cann", "recommended_tag": "0.3.15-cann9.1-910b", "alias": "0.3.15-cann9.1-a2", "bump_level": "upstream"},
            ],
        }) + "\n",
    )
    git(repo, "add", ".")
    git(repo, "commit", "-m", "stale toolchain proposal baseline")
    sha_stale_base = git(repo, "rev-parse", "HEAD")

    write_text(
        os.path.join(repo, "pack/model-transfer/Dockerfile"),
        set_arg(mt_df, "CUDA_RUNTIME_IMAGE", "nvidia/cuda:13.0.0-runtime-ubuntu24.04", quoted=True),
    )
    mc_df_bump = set_arg(mc_df_0315, "CANN_RUNTIME_IMAGE", "quay.io/ascend/cann:9.2.0-910b-ubuntu22.04-py3.12", quoted=True)
    write_text(os.path.join(repo, "pack/mirrored-mooncake/Dockerfile"), mc_df_bump)
    git(repo, "add", ".")
    git(repo, "commit", "-m", "repair bumps runtime toolchain images")
    sha_toolchain_repair = git(repo, "rev-parse", "HEAD")

    got_stale = run_extractor(
        repo,
        ["pack/model-transfer/Dockerfile", "pack/mirrored-mooncake/Dockerfile"],
        sha_toolchain_repair,
        sha_stale_base,
    )
    want_stale = [
        {"alias": "0.3.15-cann9.2-a2", "repository": "mirrored-mooncake", "tag": "0.3.15-cann9.2-910b", "target": "cann"},
        {"repository": "model-transfer", "tag": "v0.2.0-cuda13.0", "target": "cuda"},
    ]
    if got_stale != want_stale:
        raise AssertionError(
            f"Stale toolchain entries should fall through to Tier 3:\nwant={want_stale!r}\ngot ={got_stale!r}"
        )

    # Malformed stdin fails cleanly with exit 1 and one-line stderr (no raw traceback).
    bad_proc = subprocess.run(
        [sys.executable, "-B", extractor_script],
        input="{not-valid-json",
        text=True,
        capture_output=True,
        check=False,
    )
    if bad_proc.returncode != 1 or "extract_base_image_slices failed:" not in bad_proc.stderr or "Traceback" in bad_proc.stderr:
        raise AssertionError(f"expected clean exit 1 on bad JSON, got rc={bad_proc.returncode} stderr={bad_proc.stderr!r}")

    # Dot-prefixed non-pack paths are not stripped by removeprefix('./').
    dot_slices = run_extractor(repo, [".pack/llm-router/Dockerfile", "..pack/llm-router/Dockerfile"], sha_toolchain_repair, sha_stale_base)
    if dot_slices != []:
        raise AssertionError(f"dot-prefixed non-pack paths must emit [], got {dot_slices!r}")

print("PASS  extract_base_image_slices.py Stage A, Stage B, Tier 1, Tier 2, Tier 3, toolchain freshness")
PY
then
  pass "extract_base_image_slices.py behavioral self-test"
else
  fail "extract_base_image_slices.py behavioral self-test"
fi


echo "== validate_repair.py positive and negative behavioral self-test =="
if python3 -B - "${ROOT_DIR}" <<'PY'
import os
import re
import shutil
import sys
import tempfile
from pathlib import Path

root = Path(sys.argv[1])
sys.path.insert(0, str(root / ".auto-gate" / "checks"))
import validate_repair  # noqa: E402


def copy_mapped_packs(src_root: Path, dst_root: Path) -> None:
    for pack_name in validate_repair.MAPPED_PACK_DIRS:
        shutil.copytree(src_root / "pack" / pack_name, dst_root / "pack" / pack_name)


def mutate_file(path: Path, fn) -> None:
    txt = path.read_text(encoding="utf-8")
    new_txt = fn(txt)
    if new_txt == txt:
        raise AssertionError(f"mutation produced no change in {path}")
    path.write_text(new_txt, encoding="utf-8")


with tempfile.TemporaryDirectory(prefix="autosync-val-repair-") as tmp_str:
    tmp = Path(tmp_str)
    base_dir = tmp / "base"
    copy_mapped_packs(root, base_dir)

    # Positive: clean copy passes with and without base_dir.
    clean_dir = tmp / "clean"
    copy_mapped_packs(root, clean_dir)
    validate_repair.validate_candidate(clean_dir, base_dir)
    validate_repair.validate_candidate(clean_dir, None)

    def mut_conflict(c: Path) -> None:
        mutate_file(
            c / "pack/llm-router/Dockerfile",
            lambda s: s + "\n<<<<<<< HEAD\n# a\n=======\n# b\n>>>>>>> main\n",
        )

    def mut_trailer(c: Path) -> None:
        mutate_file(
            c / "pack/llm-router/Dockerfile",
            lambda s: s + "\n# Loopwright-Chain: chain-123\n",
        )

    def mut_broken_patch(c: Path) -> None:
        mutate_file(
            c / "pack/model-transfer/patches/hixl/001_channel_generation.patch",
            lambda s: s.replace("--- ", "=== ", 1),
        )

    def mut_frozen_gw_ver(c: Path) -> None:
        mutate_file(
            c / "pack/llm-router/Dockerfile",
            lambda s: re.sub(
                r"^(ARG SGLANG_GATEWAY_VERSION=)\S+",
                r"\g<1>gateway-v0.3.2",
                s,
                count=1,
                flags=re.MULTILINE,
            ),
        )

    def mut_frozen_gw_patch(c: Path) -> None:
        gw_patches = sorted((c / "pack/llm-router/patches/sglang-gateway").glob("*.patch"))
        if not gw_patches:
            raise AssertionError("missing sglang-gateway patch fixture")
        mutate_file(gw_patches[0], lambda s: s + "\n# illegal edit\n")

    def make_sgl_observer_mut(marker: str):
        def _mut(c: Path) -> None:
            changed = False
            for pf in sorted((c / "pack/llm-router/patches/sgl-router").glob("*.patch")):
                txt = pf.read_text(encoding="utf-8")
                if marker in txt:
                    pf.write_text(txt.replace(marker, "REMOVED_MARKER"), encoding="utf-8")
                    changed = True
            if not changed:
                raise AssertionError(f"observer marker {marker!r} not found in sgl-router patches")
        return _mut

    def mut_vram_on(c: Path) -> None:
        mutate_file(
            c / "pack/mirrored-mooncake/Dockerfile",
            lambda s: s.replace('"-DUSE_VRAM_SEGMENT=OFF"', '"-DUSE_VRAM_SEGMENT=ON"', 1),
        )

    def mut_mooncake_case(c: Path) -> None:
        mutate_file(
            c / "pack/mirrored-mooncake/Dockerfile",
            lambda s: re.sub(
                r'^(ARG MOONCAKE_VERSION=)"[^"]+"',
                r'\g<1>"0.9.99"',
                s,
                count=1,
                flags=re.MULTILINE,
            ),
        )

    def mut_hixl_marker(c: Path) -> None:
        mutate_file(
            c / "pack/model-transfer/Dockerfile",
            lambda s: s.replace("HIXL_DATADIST_MISMATCH", "HIXL_OTHER_ERR"),
        )

    def mut_nixl_rocm_mismatch(c: Path) -> None:
        mutate_file(
            c / "pack/model-transfer/Dockerfile",
            lambda s: re.sub(
                r'^(ARG NIXL_ROCM_VERSION=)"[^"]+"',
                r'\g<1>"9.9.9"',
                s,
                count=1,
                flags=re.MULTILINE,
            ),
        )

    def mut_mx_prerelease(c: Path) -> None:
        mutate_file(
            c / "pack/mirrored-modelexpress-server/Dockerfile",
            lambda s: re.sub(
                r"^(ARG MODELEXPRESS_VERSION=)\S+",
                r"\g<1>v0.9.0-rc1",
                s,
                count=1,
                flags=re.MULTILINE,
            ),
        )

    def mut_dup_mx_arg(c: Path) -> None:
        mutate_file(
            c / "pack/mirrored-modelexpress-server/Dockerfile",
            lambda s: s + "\nARG MODELEXPRESS_VERSION=v0.9.1\n",
        )

    def make_patch_marker_mut(rel_dir: str, marker: str):
        def _mut(c: Path) -> None:
            changed = False
            for pf in sorted((c / rel_dir).glob("*.patch")):
                txt = pf.read_text(encoding="utf-8")
                if marker in txt:
                    pf.write_text(txt.replace(marker, "REMOVED_MARKER"), encoding="utf-8")
                    changed = True
            if not changed:
                raise AssertionError(f"marker {marker!r} not found under {rel_dir}")
        return _mut

    def mut_drop_sgl_gw_copy(c: Path) -> None:
        mutate_file(
            c / "pack/llm-router/Dockerfile",
            lambda s: re.sub(
                r"^\s*COPY\s+--from=sglang-gateway-builder\s+/out/sgl-model-gateway\s+/usr/local/bin/sgl-model-gateway\s*$",
                "# removed gateway copy",
                s,
                count=1,
                flags=re.MULTILINE,
            ),
        )

    def mut_broken_mooncake_patch(c: Path) -> None:
        p = c / "pack/mirrored-mooncake/patches/001-broken.patch"
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text("not a unified diff\n", encoding="utf-8")

    neg_cases = [
        ("git-conflict-marker", mut_conflict, "conflict markers", True),
        ("loopwright-trailer", mut_trailer, "Loopwright trailers", True),
        ("broken-unified-diff", mut_broken_patch, "unified diff", True),
        ("frozen-sglang-gateway-version", mut_frozen_gw_ver, "SGLANG_GATEWAY_VERSION is frozen", True),
        ("frozen-sglang-gateway-patch", mut_frozen_gw_patch, "sglang-gateway is frozen", True),
        ("drop-observer-struct", make_sgl_observer_mut("struct ObserverRouter"), "struct ObserverRouter", True),
        ("drop-observer-mod", make_sgl_observer_mut("pub mod observer;"), "pub mod observer;", True),
        ("drop-observer-endpoint", make_sgl_observer_mut("/observer/endpoints"), "/observer/endpoints", True),
        ("drop-llmd-observer", make_patch_marker_mut("pack/llm-router/patches/llm-d", "pkg/epp/observer"), "pkg/epp/observer", True),
        ("drop-vllm-observer", make_patch_marker_mut("pack/llm-router/patches/vllm-router", "pub mod observer;"), "pub mod observer;", True),
        ("drop-sgl-gateway-copy-no-basedir", mut_drop_sgl_gw_copy, "COPY --from=sglang-gateway-builder", False),
        ("mooncake-vram-on", mut_vram_on, "USE_VRAM_SEGMENT=ON", True),
        ("mooncake-broken-case-arm", mut_mooncake_case, "MOONCAKE_VERSION", True),
        ("broken-mooncake-patch", mut_broken_mooncake_patch, "unified diff", True),
        ("missing-hixl-marker", mut_hixl_marker, "HIXL_DATADIST_MISMATCH", True),
        ("nixl-rocm-mismatch", mut_nixl_rocm_mismatch, "must match CUDA NIXL_VERSION", True),
        ("modelexpress-prerelease", mut_mx_prerelease, "MODELEXPRESS_VERSION must be a stable non-prerelease", True),
        ("duplicate-modelexpress-arg", mut_dup_mx_arg, "duplicate ARG MODELEXPRESS_VERSION=", True),
    ]

    for label, mut_fn, err_sub, use_base_dir in neg_cases:
        cand = tmp / f"neg-{label}"
        copy_mapped_packs(root, cand)
        mut_fn(cand)
        try:
            validate_repair.validate_candidate(cand, base_dir if use_base_dir else None)
        except ValueError as exc:
            if err_sub not in str(exc):
                raise AssertionError(f"validate_repair/{label}: expected {err_sub!r} in {str(exc)!r}") from exc
        else:
            raise AssertionError(f"validate_repair/{label}: unexpectedly passed")

print(f"PASS  validate_repair.py clean copy + {len(neg_cases)} fail-closed negative cases")
PY
then
  pass "validate_repair.py positive and negative behavioral self-test"
else
  fail "validate_repair.py positive and negative behavioral self-test"
fi


echo "== promote_stage_b.py behavioral self-test =="
if python3 -B - "${ROOT_DIR}" <<'PY'
import json
import os
import sys
import tempfile

root = sys.argv[1]
sys.path.insert(0, os.path.join(root, ".auto-gate", "scripts"))
import promote_stage_b as psb  # noqa: E402


class FakeClient:
    def __init__(self, base_runs, autosync_runs=None, jobs_by_run_id=None, forbid_autosync=False):
        self.base_runs = list(base_runs)
        self.autosync_runs = list(autosync_runs or [])
        self.jobs_by_run_id = dict(jobs_by_run_id or {})
        self.forbid_autosync = forbid_autosync
        self.autosync_queries = 0
        self.dispatches = []

    def list_workflow_runs(self, repository, workflow_file, *, branch="main", event=None, per_page=100):
        if workflow_file == psb.BASE_IMAGE_WORKFLOW:
            return self.base_runs
        if workflow_file == psb.AUTO_SYNC_WORKFLOW:
            self.autosync_queries += 1
            if self.forbid_autosync:
                raise AssertionError("check_chain_ready must not query auto-sync.yml")
            return self.autosync_runs
        raise AssertionError(f"unexpected workflow query: {workflow_file}")

    def list_run_jobs(self, repository, run_id, *, per_page=100):
        return list(self.jobs_by_run_id.get(run_id, []))

    def dispatch_workflow(self, repository, workflow_file, *, ref="main", inputs=None):
        self.dispatches.append((repository, workflow_file, ref, dict(inputs or {})))


def mk_run(
    run_id: int,
    title: str,
    status: str = "completed",
    conclusion: str | None = "success",
    created_at: str = "2026-12-28T10:00:00Z",
    updated_at: str | None = None,
    event: str = "workflow_dispatch",
    head_branch: str = "main",
) -> dict:
    return {
        "id": run_id,
        "run_number": run_id,
        "run_attempt": 1,
        "display_title": title,
        "status": status,
        "conclusion": conclusion,
        "created_at": created_at,
        "updated_at": updated_at or created_at,
        "event": event,
        "head_branch": head_branch,
    }


# 1. parse_display_title valid, invalid, and manual runs.
title_cases = [
    (
        "Base Image model-transfer/cann:v0.2.0-cann9.3-a5 (loopwright_chain:chain-123)",
        psb.ParsedDisplayTitle("model-transfer", "cann", "v0.2.0-cann9.3-a5", "chain-123"),
    ),
    (
        "Base Image llm-router:v0.7.0 (loopwright_chain:chain_456.1)",
        psb.ParsedDisplayTitle("llm-router", "", "v0.7.0", "chain_456.1"),
    ),
    ("Base Image llm-router:v0.7.0", None),
    ("Base Image LLM-Router:v0.7.0 (loopwright_chain:abc)", None),
    ("Base Image llm-router:v0.7.0 (loopwright_chain:bad space)", None),
    ("", None),
]
for raw_title, want in title_cases:
    got = psb.parse_display_title(raw_title)
    if got != want:
        raise AssertionError(f"parse_display_title({raw_title!r}): expected {want!r}, got {got!r}")

# 2. repository_to_domain mapping.
domain_cases = [
    ("llm-router", "router"),
    ("model-transfer", "kv-transfer"),
    ("mirrored-mooncake", "kv-transfer"),
    ("mirrored-modelexpress-server", "kv-transfer"),
    ("ssh-server", None),
    ("thead-ppu-devel", None),
]
for repo_name, want_dom in domain_cases:
    got_dom = psb.repository_to_domain(repo_name)
    if got_dom != want_dom:
        raise AssertionError(f"repository_to_domain({repo_name!r}): expected {want_dom!r}, got {got_dom!r}")

# 3. End-to-end promotion scenarios.
REPO = "gpustack/gpustack-operator"
t_router = "Base Image llm-router:v0.7.0 (loopwright_chain:ch-router)"
t_cuda = "Base Image model-transfer/cuda:v0.2.0-cuda13.0 (loopwright_chain:ch-kv)"
t_cann = "Base Image model-transfer/cann:v0.2.0-cann9.3-a5 (loopwright_chain:ch-kv)"

scenarios = [
    (
        "router-all-green",
        t_router,
        101,
        [mk_run(101, t_router, "completed", "success", "2026-12-28T10:00:00Z")],
        [],
        None,
        "dispatched",
        "router",
        1,
    ),
    (
        "kv-transfer-all-green",
        t_cann,
        202,
        [
            mk_run(201, t_cuda, "completed", "success", "2026-12-28T10:00:00Z"),
            mk_run(202, t_cann, "completed", "success", "2026-12-28T10:01:00Z"),
        ],
        [],
        None,
        "dispatched",
        "kv-transfer",
        1,
    ),
    (
        "queued-sibling-defers",
        t_cuda,
        201,
        [
            mk_run(201, t_cuda, "completed", "success", "2026-12-28T10:00:00Z"),
            mk_run(202, t_cann, "queued", None, "2026-12-28T10:00:30Z"),
        ],
        [],
        None,
        "deferred",
        "kv-transfer",
        0,
    ),
    (
        "in-progress-sibling-defers",
        t_cuda,
        201,
        [
            mk_run(201, t_cuda, "completed", "success", "2026-12-28T10:00:00Z"),
            mk_run(202, t_cann, "in_progress", None, "2026-12-28T10:00:30Z"),
        ],
        [],
        None,
        "deferred",
        "kv-transfer",
        0,
    ),
    (
        "two-failed-one-repaired-defers",
        t_cuda,
        203,
        [
            mk_run(201, t_cuda, "completed", "failure", "2026-12-28T10:00:00Z"),
            mk_run(202, t_cann, "completed", "failure", "2026-12-28T10:01:00Z"),
            mk_run(203, t_cuda, "completed", "success", "2026-12-28T10:05:00Z"),
        ],
        [],
        None,
        "deferred",
        "kv-transfer",
        0,
    ),
    (
        "two-failed-both-retried-green-dispatches",
        t_cann,
        204,
        [
            mk_run(201, t_cuda, "completed", "failure", "2026-12-28T10:00:00Z"),
            mk_run(202, t_cann, "completed", "failure", "2026-12-28T10:01:00Z"),
            mk_run(203, t_cuda, "completed", "success", "2026-12-28T10:05:00Z"),
            mk_run(204, t_cann, "completed", "success", "2026-12-28T10:06:00Z"),
        ],
        [],
        None,
        "dispatched",
        "kv-transfer",
        1,
    ),
    (
        "dedup-skip-active-autosync-domain",
        t_cann,
        202,
        [
            mk_run(201, t_cuda, "completed", "success", "2026-12-28T10:00:00Z"),
            mk_run(202, t_cann, "completed", "success", "2026-12-28T10:01:00Z"),
        ],
        [mk_run(301, "Auto Sync (kv-transfer)", "in_progress", None, "2026-12-28T10:01:30Z")],
        None,
        "skipped",
        "kv-transfer",
        0,
    ),
    (
        "dedup-skip-succeeded-after-latest-sibling-all",
        t_cann,
        202,
        [
            mk_run(201, t_cuda, "completed", "success", "2026-12-28T10:00:00Z"),
            mk_run(202, t_cann, "completed", "success", "2026-12-28T10:01:00Z"),
        ],
        [mk_run(302, "Auto Sync (all)", "completed", "success", "2026-12-28T10:02:00Z")],
        None,
        "skipped",
        "kv-transfer",
        0,
    ),
    (
        "dedup-dispatch-when-prior-predates-latest-sibling",
        t_cann,
        202,
        [
            mk_run(201, t_cuda, "completed", "success", "2026-12-28T10:00:00Z"),
            mk_run(202, t_cann, "completed", "success", "2026-12-28T10:05:00Z"),
        ],
        [mk_run(303, "Auto Sync (kv-transfer)", "completed", "success", "2026-12-28T09:50:00Z")],
        None,
        "dispatched",
        "kv-transfer",
        1,
    ),
    (
        "generic-title-no-job-match-does-not-suppress-kv",
        t_cann,
        202,
        [
            mk_run(201, t_cuda, "completed", "success", "2026-12-28T10:00:00Z"),
            mk_run(202, t_cann, "completed", "success", "2026-12-28T10:01:00Z"),
        ],
        [mk_run(304, "Auto Sync", "completed", "success", "2026-12-28T10:02:00Z")],
        {304: [{"name": "auto-sync (router)"}]},
        "dispatched",
        "kv-transfer",
        1,
    ),
    (
        "other-domain-title-router-does-not-suppress-kv",
        t_cann,
        202,
        [
            mk_run(201, t_cuda, "completed", "success", "2026-12-28T10:00:00Z"),
            mk_run(202, t_cann, "completed", "success", "2026-12-28T10:01:00Z"),
        ],
        [mk_run(305, "Auto Sync (router)", "in_progress", None, "2026-12-28T10:02:00Z")],
        None,
        "dispatched",
        "kv-transfer",
        1,
    ),
    (
        "generic-title-with-matching-job-skips-kv",
        t_cann,
        202,
        [
            mk_run(201, t_cuda, "completed", "success", "2026-12-28T10:00:00Z"),
            mk_run(202, t_cann, "completed", "success", "2026-12-28T10:01:00Z"),
        ],
        [mk_run(306, "Auto Sync", "completed", "success", "2026-12-28T10:02:00Z")],
        {306: [{"name": "auto-sync (kv-transfer)"}]},
        "skipped",
        "kv-transfer",
        0,
    ),
]

for bad_conc in ("cancelled", "startup_failure", "timed_out"):
    scenarios.append(
        (
            f"non-success-{bad_conc}-defers",
            t_cuda,
            201,
            [
                mk_run(201, t_cuda, "completed", "success", "2026-12-28T10:00:00Z"),
                mk_run(202, t_cann, "completed", bad_conc, "2026-12-28T10:01:00Z"),
            ],
            [],
            None,
            "deferred",
            "kv-transfer",
            0,
        )
    )

for name, title, run_id, base_runs, as_runs, jobs_map, want_action, want_domain, want_dispatches in scenarios:
    cli = FakeClient(base_runs, as_runs, jobs_by_run_id=jobs_map)
    res = psb.promote_stage_b(
        repository=REPO,
        display_title=title,
        client=cli,
        workflow_run_id=run_id,
    )
    if res["action"] != want_action or res["domain"] != want_domain:
        raise AssertionError(
            f"promote_stage_b/{name}: expected ({want_action}, {want_domain}), got ({res['action']}, {res['domain']}): {res['reason']}"
        )
    if len(cli.dispatches) != want_dispatches:
        raise AssertionError(
            f"promote_stage_b/{name}: expected {want_dispatches} dispatch(es), got {cli.dispatches!r}"
        )
    if want_dispatches == 1 and cli.dispatches[0] != (REPO, "auto-sync.yml", "main", {"domain": want_domain}):
        raise AssertionError(f"promote_stage_b/{name}: unexpected dispatch payload {cli.dispatches[0]!r}")

# 4. Cross-chain slice recovery and fail-closed boundaries in evaluate_chain_runs.
t_cuda_c0 = "Base Image model-transfer/cuda:v0.2.0-cuda13.0 (loopwright_chain:ch-c0)"
t_cann_c0 = "Base Image model-transfer/cann:v0.2.0-cann9.3-a5 (loopwright_chain:ch-c0)"
t_cuda_c1_same = "Base Image model-transfer/cuda:v0.2.0-cuda13.0 (loopwright_chain:ch-c1)"
t_cuda_c1_diff_tag = "Base Image model-transfer/cuda:v0.2.1-cuda13.0 (loopwright_chain:ch-c1)"

cross_chain_cases = [
    (
        "recover-exact-tag-newer-success",
        "ch-c0",
        [
            mk_run(401, t_cuda_c0, "completed", "failure", "2026-12-28T10:00:00Z"),
            mk_run(402, t_cann_c0, "completed", "success", "2026-12-28T10:01:00Z"),
            mk_run(403, t_cuda_c1_same, "completed", "success", "2026-12-28T10:05:00Z"),
        ],
        True,
        "2026-12-28T10:05:00Z",
        403,
        "ch-c1",
    ),
    (
        "reject-mismatched-tag",
        "ch-c0",
        [
            mk_run(401, t_cuda_c0, "completed", "failure", "2026-12-28T10:00:00Z"),
            mk_run(402, t_cann_c0, "completed", "success", "2026-12-28T10:01:00Z"),
            mk_run(403, t_cuda_c1_diff_tag, "completed", "success", "2026-12-28T10:05:00Z"),
        ],
        False,
        None,
        None,
        None,
    ),
    (
        "reject-cancelled-c1",
        "ch-c0",
        [
            mk_run(401, t_cuda_c0, "completed", "failure", "2026-12-28T10:00:00Z"),
            mk_run(402, t_cann_c0, "completed", "success", "2026-12-28T10:01:00Z"),
            mk_run(403, t_cuda_c1_same, "completed", "cancelled", "2026-12-28T10:05:00Z"),
        ],
        False,
        None,
        None,
        None,
    ),
    (
        "reject-in-progress-c1",
        "ch-c0",
        [
            mk_run(401, t_cuda_c0, "completed", "failure", "2026-12-28T10:00:00Z"),
            mk_run(402, t_cann_c0, "completed", "success", "2026-12-28T10:01:00Z"),
            mk_run(403, t_cuda_c1_same, "in_progress", None, "2026-12-28T10:05:00Z"),
        ],
        False,
        None,
        None,
        None,
    ),
    (
        "reject-older-c1",
        "ch-c0",
        [
            mk_run(401, t_cuda_c0, "completed", "failure", "2026-12-28T10:00:00Z"),
            mk_run(402, t_cann_c0, "completed", "success", "2026-12-28T10:01:00Z"),
            mk_run(403, t_cuda_c1_same, "completed", "success", "2026-12-28T09:50:00Z"),
        ],
        False,
        None,
        None,
        None,
    ),
    (
        "reject-cancelled-c0-slice",
        "ch-c0",
        [
            mk_run(401, t_cuda_c0, "completed", "cancelled", "2026-12-28T10:00:00Z"),
            mk_run(402, t_cann_c0, "completed", "success", "2026-12-28T10:01:00Z"),
            mk_run(403, t_cuda_c1_same, "completed", "success", "2026-12-28T10:05:00Z"),
        ],
        False,
        None,
        None,
        None,
    ),
]

for cname, cid, runs, want_ready, want_ts, want_rec_id, want_rec_chain in cross_chain_cases:
    got_ready, eval_reason, got_ts, got_summary = psb.evaluate_chain_runs(
        cid, "kv-transfer", runs, default_branch="main"
    )
    if got_ready is not want_ready:
        raise AssertionError(f"evaluate_chain_runs/{cname}: expected ready={want_ready!r}, got {got_ready!r} ({eval_reason})")
    if want_ready:
        if got_ts != want_ts:
            raise AssertionError(f"evaluate_chain_runs/{cname}: expected latest_updated_at={want_ts!r}, got {got_ts!r}")
        rec_entry = got_summary.get("model-transfer/cuda") or {}
        if rec_entry.get("recovered_by_run_id") != want_rec_id or rec_entry.get("recovered_chain_id") != want_rec_chain:
            raise AssertionError(f"evaluate_chain_runs/{cname}: unexpected recovery metadata {rec_entry!r}")

# 5. check_chain_ready and --check-ready-only CLI without touching auto-sync.yml.
ready_cases = [
    (
        "ready-true",
        t_cann,
        202,
        [
            mk_run(201, t_cuda, "completed", "success", "2026-12-28T10:00:00Z"),
            mk_run(202, t_cann, "completed", "success", "2026-12-28T10:01:00Z"),
        ],
        True,
    ),
    (
        "ready-false-sibling-running",
        t_cann,
        202,
        [
            mk_run(201, t_cuda, "in_progress", None, "2026-12-28T10:00:00Z"),
            mk_run(202, t_cann, "completed", "success", "2026-12-28T10:01:00Z"),
        ],
        False,
    ),
]
orig_gh_client = psb.GitHubClient
orig_gh_output = os.environ.get("GITHUB_OUTPUT")
orig_gh_token = os.environ.get("GITHUB_TOKEN")
try:
    for rname, rtitle, rrun_id, rbase_runs, want_ready in ready_cases:
        cli_ready = FakeClient(rbase_runs, forbid_autosync=True)
        res_ready = psb.check_chain_ready(
            repository=REPO,
            display_title=rtitle,
            client=cli_ready,
            workflow_run_id=rrun_id,
        )
        if res_ready["ready"] is not want_ready or cli_ready.autosync_queries != 0 or cli_ready.dispatches:
            raise AssertionError(f"check_chain_ready/{rname}: unexpected result {res_ready!r}")

        with tempfile.NamedTemporaryFile("w+", encoding="utf-8", delete=True) as gh_out:
            os.environ["GITHUB_OUTPUT"] = gh_out.name
            os.environ["GITHUB_TOKEN"] = "selftest-token"

            def _make_fake_client(*args, _runs=rbase_runs, **kwargs):
                return FakeClient(_runs, forbid_autosync=True)

            psb.GitHubClient = _make_fake_client
            rc = psb.main([
                "--repository", REPO,
                "--display-title", rtitle,
                "--workflow-run-id", str(rrun_id),
                "--check-ready-only",
            ])
            if rc != 0:
                raise AssertionError(f"--check-ready-only/{rname}: expected exit 0, got {rc}")
            gh_out.seek(0)
            out_txt = gh_out.read()
            exp_line = f"ready={'true' if want_ready else 'false'}\n"
            if exp_line not in out_txt:
                raise AssertionError(f"--check-ready-only/{rname}: expected {exp_line!r} in GITHUB_OUTPUT, got {out_txt!r}")
finally:
    psb.GitHubClient = orig_gh_client
    if orig_gh_output is None:
        os.environ.pop("GITHUB_OUTPUT", None)
    else:
        os.environ["GITHUB_OUTPUT"] = orig_gh_output
    if orig_gh_token is None:
        os.environ.pop("GITHUB_TOKEN", None)
    else:
        os.environ["GITHUB_TOKEN"] = orig_gh_token

print(
    f"PASS  promote_stage_b.py title/domain + {len(scenarios)} promotion + "
    f"{len(cross_chain_cases)} cross-chain + {len(ready_cases)} check-ready-only scenarios"
)
PY
then
  pass "promote_stage_b.py behavioral self-test"
else
  fail "promote_stage_b.py behavioral self-test"
fi


echo
echo "Summary: ${PASSES} passed, ${FAILS} failed"
[[ "${FAILS}" -eq 0 ]]
