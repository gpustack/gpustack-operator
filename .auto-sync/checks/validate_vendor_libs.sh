#!/usr/bin/env bash
# .auto-sync/checks/validate_vendor_libs.sh - command.v1 verification gate for vendor-libs-sync.
#
# Enforces the 9-ARG Dockerfile diff guard on pack/gpustack-operator/Dockerfile, validates
# version/filename/SHA256 format and parity with .auto-sync/proposals/vendor-libs.json,
# verifies staged .deb SHA256 checksums, extracted soname symlinks, x86-64 ELF64 headers,
# and ldd closure when staged artifacts are present, and runs isolated intel-libs Docker
# stage verification when Docker is available.
set -euo pipefail

SCRIPT_DIR="$(CDPATH="" cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
# shellcheck source=lib.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib.sh"

autosync::bootstrap_env
cd "${AUTOSYNC_CANDIDATE_ROOT}"

_CLEANUP_DIRS=()

cleanup_on_exit() {
  local d
  for d in "${_CLEANUP_DIRS[@]+"${_CLEANUP_DIRS[@]}"}"; do
    [[ -n "${d}" && -d "${d}" ]] && rm -rf "${d}"
  done
  autosync::cleanup_ephemeral_git "${AUTOSYNC_CANDIDATE_ROOT}"
}
trap cleanup_on_exit EXIT

autosync::ensure_ephemeral_git "${AUTOSYNC_CANDIDATE_ROOT}"

BASELINE_DIR="$(autosync::resolve_baseline_dir "${AUTOSYNC_STAGE_DIR:-}")"
cand_dockerfile="${AUTOSYNC_CANDIDATE_ROOT}/pack/gpustack-operator/Dockerfile"
cand_proposal="${AUTOSYNC_CANDIDATE_ROOT}/.auto-sync/proposals/vendor-libs.json"

if [[ ! -f "${cand_dockerfile}" ]]; then
  printf 'FAIL: candidate Dockerfile is missing: %s\n' "${cand_dockerfile}" >&2
  exit 1
fi

# 1. Shared-file diff guard on pack/gpustack-operator/Dockerfile (9 INTEL_* ARGs only).
base_dockerfile=""
if [[ -n "${BASELINE_DIR}" ]]; then
  base_dockerfile="${BASELINE_DIR}/pack/gpustack-operator/Dockerfile"
  if [[ ! -f "${base_dockerfile}" ]]; then
    printf 'FAIL: baseline Dockerfile is missing: %s\n' "${base_dockerfile}" >&2
    exit 1
  fi
  assert_dockerfile_only_args \
    "${base_dockerfile}" \
    "${cand_dockerfile}" \
    "INTEL_(COMPUTE_RUNTIME|GMMLIB|LEVEL_ZERO)_(VERSION|DEB|SHA256)"
elif [[ -n "${AUTOSYNC_STAGE_DIR:-}" ]]; then
  printf 'FAIL: baseline directory is missing: %s/baseline\n' "${AUTOSYNC_STAGE_DIR}" >&2
  exit 1
elif [[ "${AUTOSYNC_ALLOW_MISSING_STAGE_DIR:-false}" != "true" ]]; then
  printf 'FAIL: LOOPWRIGHT_BASE_DIR or AUTOSYNC_STAGE_DIR must be set (set AUTOSYNC_ALLOW_MISSING_STAGE_DIR=true only for minimal unit tests)\n' >&2
  exit 1
fi

# 2. Validate 9 INTEL_* ARGs, proposal schema/parity, and staged .deb/ELF/soname/ldd invariants.
staged_debs_dir=""
if [[ -n "${AUTOSYNC_STAGE_DIR:-}" && -d "${AUTOSYNC_STAGE_DIR}/debs" ]]; then
  staged_debs_dir="${AUTOSYNC_STAGE_DIR}/debs"
fi

change_flags="$(python3 -B - \
  "${SCRIPT_DIR}" \
  "${cand_dockerfile}" \
  "${cand_proposal}" \
  "${base_dockerfile}" \
  "${staged_debs_dir}" \
  "${AUTOSYNC_STAGE_DIR:-}" \
  "${AUTOSYNC_FAST_SELFTEST:-false}" <<'PY'
import json
import os
import re
import sys
import tempfile

(
    checks_dir,
    cand_df_path,
    cand_prop_path,
    base_df_path,
    staged_debs_dir,
    stage_dir,
    fast_selftest_raw,
) = sys.argv[1:8]

sys.path.insert(0, checks_dir)
import dockerfile_arg  # noqa: E402
import vendor_libs_common  # noqa: E402

fast_selftest = fast_selftest_raw == "true"

VER_RE = re.compile(r"^\d+(?:\.\d+)+$")
SHA256_RE = re.compile(r"^[0-9a-f]{64}$")
CR_DEB_RE = re.compile(r"^libze-intel-gpu1_[0-9A-Za-z._+-]+_amd64\.deb$")
GMM_DEB_RE = re.compile(r"^libigdgmm12_[0-9A-Za-z._+-]+_amd64\.deb$")
LZ_DEB_RE = re.compile(r"^libze1_[0-9A-Za-z._+-]+_amd64\.deb$")


def read_intel_pins(df_path: str) -> dict[str, dict[str, str]]:
    with open(df_path, "r", encoding="utf-8") as f:
        txt = f.read()
    return {
        "intel-compute-runtime": {
            "version": dockerfile_arg.read_dockerfile_arg(txt, "INTEL_COMPUTE_RUNTIME_VERSION", df_path),
            "deb": dockerfile_arg.read_dockerfile_arg(txt, "INTEL_COMPUTE_RUNTIME_DEB", df_path),
            "sha256": dockerfile_arg.read_dockerfile_arg(txt, "INTEL_COMPUTE_RUNTIME_SHA256", df_path),
        },
        "intel-gmmlib": {
            "version": dockerfile_arg.read_dockerfile_arg(txt, "INTEL_GMMLIB_VERSION", df_path),
            "deb": dockerfile_arg.read_dockerfile_arg(txt, "INTEL_GMMLIB_DEB", df_path),
            "sha256": dockerfile_arg.read_dockerfile_arg(txt, "INTEL_GMMLIB_SHA256", df_path),
        },
        "intel-level-zero": {
            "version": dockerfile_arg.read_dockerfile_arg(txt, "INTEL_LEVEL_ZERO_VERSION", df_path),
            "deb": dockerfile_arg.read_dockerfile_arg(txt, "INTEL_LEVEL_ZERO_DEB", df_path),
            "sha256": dockerfile_arg.read_dockerfile_arg(txt, "INTEL_LEVEL_ZERO_SHA256", df_path),
        },
    }


cand_pins = read_intel_pins(cand_df_path)

deb_patterns = {
    "intel-compute-runtime": CR_DEB_RE,
    "intel-gmmlib": GMM_DEB_RE,
    "intel-level-zero": LZ_DEB_RE,
}
expected_sonames = {
    "intel-compute-runtime": "libze_intel_gpu.so.1",
    "intel-gmmlib": "libigdgmm.so.12",
    "intel-level-zero": "libze_loader.so.1",
}

for pkg_id, pin in cand_pins.items():
    if not VER_RE.fullmatch(pin["version"]):
        raise SystemExit(f"FAIL: invalid version for {pkg_id} in Dockerfile: {pin['version']!r}")
    if "/" in pin["deb"] or ".." in pin["deb"] or not deb_patterns[pkg_id].fullmatch(pin["deb"]):
        raise SystemExit(f"FAIL: invalid amd64 .deb filename for {pkg_id} in Dockerfile: {pin['deb']!r}")
    if pin["version"] not in pin["deb"]:
        raise SystemExit(
            f"FAIL: {pkg_id} .deb filename ({pin['deb']!r}) does not contain version ({pin['version']!r})"
        )
    if not SHA256_RE.fullmatch(pin["sha256"]):
        raise SystemExit(f"FAIL: invalid 64-hex lowercase SHA256 for {pkg_id} in Dockerfile: {pin['sha256']!r}")

if not os.path.isfile(cand_prop_path):
    raise SystemExit(f"FAIL: missing proposal artifact: {cand_prop_path}")
with open(cand_prop_path, "r", encoding="utf-8") as f:
    prop = json.load(f)

if not isinstance(prop, dict):
    raise SystemExit("FAIL: vendor-libs.json must be a JSON object")
if isinstance(prop.get("schema_version"), bool) or prop.get("schema_version") != 1:
    raise SystemExit(f"FAIL: vendor-libs.json schema_version must be 1, got {prop.get('schema_version')!r}")
summary = prop.get("summary")
if not isinstance(summary, str) or not summary.strip():
    raise SystemExit("FAIL: vendor-libs.json summary must be a non-empty string")

versions = prop.get("versions")
if not isinstance(versions, dict):
    raise SystemExit("FAIL: vendor-libs.json versions must be a JSON object")
expected_keys = set(cand_pins.keys())
if set(versions.keys()) != expected_keys:
    raise SystemExit(
        f"FAIL: vendor-libs.json versions keys mismatch (got={sorted(versions.keys())}, expected={sorted(expected_keys)})"
    )
for pkg_id, pin in cand_pins.items():
    if versions.get(pkg_id) != pin["version"]:
        raise SystemExit(
            f"FAIL: vendor-libs.json versions.{pkg_id} ({versions.get(pkg_id)!r}) != Dockerfile ({pin['version']!r})"
        )

packages = prop.get("packages")
if not isinstance(packages, dict):
    raise SystemExit("FAIL: vendor-libs.json packages must be a JSON object")
if set(packages.keys()) != expected_keys:
    raise SystemExit(
        f"FAIL: vendor-libs.json packages keys mismatch (got={sorted(packages.keys())}, expected={sorted(expected_keys)})"
    )
for pkg_id, pin in cand_pins.items():
    p_entry = packages.get(pkg_id)
    if not isinstance(p_entry, dict):
        raise SystemExit(f"FAIL: vendor-libs.json packages.{pkg_id} must be an object")
    for field in ("version", "deb", "sha256"):
        if p_entry.get(field) != pin[field]:
            raise SystemExit(
                f"FAIL: vendor-libs.json packages.{pkg_id}.{field} ({p_entry.get(field)!r}) != Dockerfile ({pin[field]!r})"
            )

subscriptions = prop.get("subscriptions")
if not isinstance(subscriptions, list) or not subscriptions:
    raise SystemExit("FAIL: vendor-libs.json subscriptions must be a non-empty JSON array")
sub_ids: set[str] = set()
for item in subscriptions:
    if isinstance(item, str):
        sub_ids.add(item)
    elif isinstance(item, dict):
        sid = str(item.get("id") or "").strip()
        if not sid:
            raise SystemExit("FAIL: vendor-libs.json subscription object missing id")
        sub_ids.add(sid)
        if sid == "intel-compute-runtime":
            if "version" in item and item["version"] != cand_pins["intel-compute-runtime"]["version"]:
                raise SystemExit(
                    f"FAIL: subscription intel-compute-runtime version ({item['version']!r}) != Dockerfile ({cand_pins['intel-compute-runtime']['version']!r})"
                )
            if "gmmlib_version" in item and item["gmmlib_version"] != cand_pins["intel-gmmlib"]["version"]:
                raise SystemExit(
                    f"FAIL: subscription intel-compute-runtime gmmlib_version ({item['gmmlib_version']!r}) != Dockerfile ({cand_pins['intel-gmmlib']['version']!r})"
                )
        elif sid == "intel-level-zero":
            if "version" in item and item["version"] != cand_pins["intel-level-zero"]["version"]:
                raise SystemExit(
                    f"FAIL: subscription intel-level-zero version ({item['version']!r}) != Dockerfile ({cand_pins['intel-level-zero']['version']!r})"
                )
    else:
        raise SystemExit("FAIL: vendor-libs.json subscription entry must be a string or object")

expected_sub_ids = {"intel-compute-runtime", "intel-level-zero"}
if sub_ids != expected_sub_ids:
    raise SystemExit(
        f"FAIL: vendor-libs.json subscriptions IDs mismatch (got={sorted(sub_ids)}, expected={sorted(expected_sub_ids)})"
    )

changed_pkgs: set[str] = set()
if base_df_path and os.path.isfile(base_df_path):
    base_pins = read_intel_pins(base_df_path)
    for pkg_id in expected_keys:
        if base_pins[pkg_id] != cand_pins[pkg_id]:
            changed_pkgs.add(pkg_id)

intel_changed = len(changed_pkgs) > 0


# 3. Verify staged .deb checksums, soname symlinks, x86-64 ELF headers, and static DT_NEEDED.
if changed_pkgs and stage_dir and not fast_selftest:
    for pkg_id in sorted(changed_pkgs):
        expected_deb = os.path.join(stage_dir, "debs", cand_pins[pkg_id]["deb"])
        if not os.path.isfile(expected_deb):
            raise SystemExit(
                f"FAIL: changed package {pkg_id} requires staged .deb at {expected_deb}"
            )

staged_verified = 0
if staged_debs_dir and os.path.isdir(staged_debs_dir):
    with tempfile.TemporaryDirectory(prefix="autosync-vendor-libs-deb-") as ext_root:
        extracted_sonames: set[str] = set()
        real_root = os.path.realpath(ext_root)
        for pkg_id, pin in sorted(cand_pins.items()):
            deb_file = os.path.join(staged_debs_dir, pin["deb"])
            if not os.path.isfile(deb_file):
                continue
            actual_sha = vendor_libs_common.sha256_file(deb_file)
            if actual_sha != pin["sha256"]:
                raise SystemExit(
                    f"FAIL: staged {pin['deb']} SHA256 mismatch: actual={actual_sha} != Dockerfile={pin['sha256']}"
                )
            try:
                vendor_libs_common.extract_deb(deb_file, ext_root)
            except Exception as exc:
                raise SystemExit(f"FAIL: failed to extract staged {pin['deb']}: {exc}") from exc
            soname = expected_sonames[pkg_id]
            soname_path = os.path.join(ext_root, "usr", "lib", "x86_64-linux-gnu", soname)
            if not os.path.lexists(soname_path):
                raise SystemExit(
                    f"FAIL: staged {pin['deb']} is missing usr/lib/x86_64-linux-gnu/{soname}"
                )
            real_so = os.path.realpath(soname_path)
            if not (real_so == real_root or real_so.startswith(real_root + os.sep)):
                raise SystemExit(f"FAIL: {soname} symlink resolves outside extraction root")
            if not os.path.isfile(real_so):
                raise SystemExit(f"FAIL: {soname} does not resolve to a regular file")
            ok_elf, detail_elf = vendor_libs_common.verify_elf_x86_64_so(real_so)
            if not ok_elf:
                raise SystemExit(f"FAIL: {pin['deb']}:{soname}: {detail_elf}")
            # Statically inspect DT_NEEDED without executing ldd on untrusted host binaries.
            # Full dynamic ldd closure runs strictly inside the isolated intel-libs Docker stage.
            if not fast_selftest:
                try:
                    needed = vendor_libs_common.read_dt_needed(real_so)
                except Exception as exc:
                    raise SystemExit(f"FAIL: {pin['deb']}:{soname}: {exc}") from exc
                for dep in needed:
                    if dep.startswith("libigc"):
                        raise SystemExit(
                            f"FAIL: {pin['deb']}:{soname} unexpectedly links against graphics compiler {dep}"
                        )
            extracted_sonames.add(soname)
            staged_verified += 1

print(f"{str(intel_changed).lower()}|{staged_verified}")
PY
)"

intel_changed="${change_flags%%|*}"
staged_verified="${change_flags#*|}"

if [[ "${AUTOSYNC_FAST_SELFTEST:-false}" == "true" ]]; then
  autosync::write_check_out true "validate_vendor_libs passed (fast selftest mode, intel_changed=${intel_changed}, staged_debs=${staged_verified})"
  printf 'OK: validate_vendor_libs passed (fast selftest mode, intel_changed=%s, staged_debs=%s)\n' \
    "${intel_changed}" "${staged_verified}"
  exit 0
fi

# 4. Isolated intel-libs Docker stage verification when pins changed (or forced) and Docker is available.
run_docker_check=false
if [[ "${intel_changed}" == "true" || "${AUTOSYNC_VENDOR_LIBS_FORCE_DOCKER:-false}" == "true" ]]; then
  if [[ "${AUTOSYNC_VENDOR_LIBS_SKIP_DOCKER:-false}" != "true" ]]; then
    run_docker_check=true
  fi
fi

if [[ "${run_docker_check}" == "true" ]]; then
  if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
    if docker buildx version >/dev/null 2>&1; then
      docker buildx build \
        --platform linux/amd64 \
        --target intel-libs \
        -f "${cand_dockerfile}" \
        "${AUTOSYNC_CANDIDATE_ROOT}"
    else
      DOCKER_BUILDKIT=1 docker build \
        --platform linux/amd64 \
        --target intel-libs \
        -f "${cand_dockerfile}" \
        "${AUTOSYNC_CANDIDATE_ROOT}"
    fi
  elif [[ "${GITHUB_ACTIONS:-false}" == "true" || "${AUTOSYNC_VENDOR_LIBS_FORCE_DOCKER:-false}" == "true" ]]; then
    printf 'FAIL: Docker daemon is unavailable for intel-libs stage verification\n' >&2
    exit 1
  else
    printf 'SKIP: Docker daemon is unavailable locally; skipping isolated intel-libs stage build\n' >&2
  fi
fi

autosync::write_check_out true "validate_vendor_libs passed (intel_changed=${intel_changed}, staged_debs=${staged_verified}, docker_checked=${run_docker_check})"
printf 'OK: validate_vendor_libs passed (intel_changed=%s, staged_debs=%s, docker_checked=%s)\n' \
  "${intel_changed}" "${staged_verified}" "${run_docker_check}"
