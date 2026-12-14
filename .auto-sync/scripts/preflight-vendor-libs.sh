#!/usr/bin/env bash
# .auto-sync/scripts/preflight-vendor-libs.sh - Taskpack 2.0 preflight for vendor-libs-sync.
#
# Queries latest eligible upstream intel/compute-runtime and oneapi-src/level-zero GitHub
# releases, dynamically resolves amd64 .deb assets (libze-intel-gpu1, coupled libigdgmm12,
# and Ubuntu 24.04 libze1), downloads candidate packages into $AUTOSYNC_STAGE_DIR/debs,
# computes and verifies SHA256 checksums against upstream .sum files when present, checks
# extracted .so sonames and x86-64 ELF headers, snapshots baselines, and emits Taskpack 2.0
# preflight outputs.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
# shellcheck source=lib-preflight.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib-preflight.sh"
# shellcheck source=../checks/lib.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/../checks/lib.sh"

_PREFLIGHT_TMP_DIRS=()

cleanup_on_exit() {
  local d
  for d in "${_PREFLIGHT_TMP_DIRS[@]+"${_PREFLIGHT_TMP_DIRS[@]}"}"; do
    [[ -n "${d}" && -d "${d}" ]] && rm -rf "${d}"
  done
}
trap cleanup_on_exit EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

repo_root="$(autosync::preflight::repo_root)"
stage_dir="$(autosync::preflight::init_stage "vendor-libs" "${1:-${AUTOSYNC_STAGE_DIR:-}}")"
base_sha="$(git -C "${repo_root}" rev-parse HEAD)"

autosync::preflight::snapshot_baselines "${stage_dir}" \
  "pack/gpustack-operator/Dockerfile" \
  ".auto-sync/proposals/vendor-libs.json"
autosync::preflight::warm_caches "${stage_dir}" --sbin

checks_dir="${SCRIPT_DIR}/../checks"
fixture_dir="${AUTOSYNC_VENDOR_LIBS_FIXTURE_DIR:-}"

python3 -B - \
  "${repo_root}" \
  "${stage_dir}" \
  "${checks_dir}" \
  "${base_sha}" \
  "${fixture_dir}" <<'PY'
import json
import os
import re
import shutil
import sys
import tempfile
import time
import urllib.error
import urllib.request

repo_root, stage_dir, checks_dir, base_sha, fixture_dir = sys.argv[1:6]
sys.path.insert(0, checks_dir)
import dockerfile_arg  # noqa: E402
import vendor_libs_common  # noqa: E402

dockerfile_path = os.path.join(repo_root, "pack/gpustack-operator/Dockerfile")
with open(dockerfile_path, "r", encoding="utf-8") as f:
    dockerfile_txt = f.read()

cur_cr_ver = dockerfile_arg.read_dockerfile_arg(dockerfile_txt, "INTEL_COMPUTE_RUNTIME_VERSION", dockerfile_path)
cur_cr_deb = dockerfile_arg.read_dockerfile_arg(dockerfile_txt, "INTEL_COMPUTE_RUNTIME_DEB", dockerfile_path)
cur_cr_sha = dockerfile_arg.read_dockerfile_arg(dockerfile_txt, "INTEL_COMPUTE_RUNTIME_SHA256", dockerfile_path)
cur_gmm_ver = dockerfile_arg.read_dockerfile_arg(dockerfile_txt, "INTEL_GMMLIB_VERSION", dockerfile_path)
cur_gmm_deb = dockerfile_arg.read_dockerfile_arg(dockerfile_txt, "INTEL_GMMLIB_DEB", dockerfile_path)
cur_gmm_sha = dockerfile_arg.read_dockerfile_arg(dockerfile_txt, "INTEL_GMMLIB_SHA256", dockerfile_path)
cur_lz_ver = dockerfile_arg.read_dockerfile_arg(dockerfile_txt, "INTEL_LEVEL_ZERO_VERSION", dockerfile_path)
cur_lz_deb = dockerfile_arg.read_dockerfile_arg(dockerfile_txt, "INTEL_LEVEL_ZERO_DEB", dockerfile_path)
cur_lz_sha = dockerfile_arg.read_dockerfile_arg(dockerfile_txt, "INTEL_LEVEL_ZERO_SHA256", dockerfile_path)

CR_DEB_RE = re.compile(r"^libze-intel-gpu1_([0-9A-Za-z._+-]+)_amd64\.deb$")
GMM_DEB_RE = re.compile(r"^libigdgmm12_(\d+(?:\.\d+)+)(?:[-+][0-9A-Za-z.+~]+)?_amd64\.deb$")
LZ_DEB_RE = re.compile(r"^libze1_([0-9A-Za-z._+-]*\+u24\.04)_amd64\.deb$")
SUM_ASSET_RE = re.compile(r"(?:\.sum|\.sha256(?:sums?)?|sha256sums?)$", re.IGNORECASE)
SUM_LINE_RE = re.compile(r"^([0-9a-fA-F]{64})\s+\*?(.+)$")
CR_TAG_RE = re.compile(r"^v?(\d+(?:\.\d+)+)$")
LZ_TAG_RE = re.compile(r"^v?(\d+\.\d+\.\d+)$")


def parse_ver_tuple(ver: str) -> tuple[int, ...]:
    cleaned = ver.lstrip("v")
    parts = cleaned.split(".")
    if not all(p.isdigit() for p in parts):
        return (0,)
    return tuple(int(p) for p in parts)


def github_headers() -> dict[str, str]:
    headers = {
        "User-Agent": "gpustack-autosync/1.0",
        "Accept": "application/vnd.github+json",
    }
    tok = os.environ.get("GH_TOKEN") or os.environ.get("GITHUB_TOKEN") or ""
    if tok:
        headers["Authorization"] = f"Bearer {tok}"
    return headers


def fetch_json_with_retry(url: str, backoffs: tuple[float, ...] = (1.0, 2.0)):
    last_exc: Exception | None = None
    for idx in range(len(backoffs) + 1):
        try:
            req = urllib.request.Request(url, headers=github_headers())
            with urllib.request.urlopen(req, timeout=30) as resp:
                return json.loads(resp.read().decode("utf-8"))
        except (urllib.error.URLError, TimeoutError, OSError) as exc:
            last_exc = exc
            if idx < len(backoffs):
                time.sleep(backoffs[idx])
    assert last_exc is not None
    raise last_exc


def load_releases(fixture_name: str, repo_slug: str) -> list[dict]:
    if fixture_dir:
        fp = os.path.join(fixture_dir, fixture_name)
        if not os.path.isfile(fp):
            raise SystemExit(f"FAIL: missing fixture file: {fp}")
        with open(fp, "r", encoding="utf-8") as f:
            raw = json.load(f)
        return raw if isinstance(raw, list) else [raw]
    raw = fetch_json_with_retry(f"https://api.github.com/repos/{repo_slug}/releases?per_page=50")
    if not isinstance(raw, list):
        raise SystemExit(f"FAIL: unexpected GitHub releases response for {repo_slug}")
    return raw


def download_asset(url: str, dst_path: str, asset_name: str) -> bool:
    os.makedirs(os.path.dirname(dst_path), exist_ok=True)
    if fixture_dir:
        local_candidates = []
        if url.startswith("file://"):
            local_candidates.append(url[len("file://"):])
        elif url and "://" not in url:
            local_candidates.append(os.path.join(fixture_dir, url))
        local_candidates.append(os.path.join(fixture_dir, "assets", asset_name))
        for src in local_candidates:
            if os.path.isfile(src):
                shutil.copyfile(src, dst_path)
                return True
        if not url.startswith(("http://", "https://")):
            return False

    vendor_libs_common.validate_asset_url(url)
    opener = vendor_libs_common.build_asset_opener()
    tmp_path = dst_path + ".part"
    backoffs = (1.0, 2.0, 4.0)
    last_exc: Exception | None = None
    for idx in range(len(backoffs) + 1):
        try:
            headers = {"User-Agent": "gpustack-autosync/1.0"}
            tok = os.environ.get("GH_TOKEN") or os.environ.get("GITHUB_TOKEN") or ""
            if tok and url.startswith("https://api.github.com/"):
                headers["Authorization"] = f"Bearer {tok}"
            req = urllib.request.Request(url, headers=headers)
            with opener.open(req, timeout=120) as resp, open(tmp_path, "wb") as out_f:
                shutil.copyfileobj(resp, out_f)
            os.replace(tmp_path, dst_path)
            return True
        except (urllib.error.URLError, TimeoutError, OSError) as exc:
            last_exc = exc
            if os.path.exists(tmp_path):
                os.unlink(tmp_path)
            if idx < len(backoffs):
                time.sleep(backoffs[idx])
    raise RuntimeError(f"failed to download {url}: {last_exc}")


def sha256_file(path: str) -> str:
    return vendor_libs_common.sha256_file(path)


def parse_sum_file(path: str) -> dict[str, str]:
    mapping: dict[str, str] = {}
    with open(path, "r", encoding="utf-8", errors="replace") as f:
        for raw in f:
            line = raw.strip()
            if not line or line.startswith("#"):
                continue
            m = SUM_LINE_RE.match(line)
            if not m:
                continue
            digest = m.group(1).lower()
            fname = os.path.basename(m.group(2).strip().lstrip("./"))
            if fname:
                mapping[fname] = digest
    return mapping


def verify_deb_soname(deb_path: str, expected_soname: str) -> tuple[bool, str]:
    with tempfile.TemporaryDirectory(prefix="autosync-deb-extract-") as ext_root:
        try:
            vendor_libs_common.extract_deb(deb_path, ext_root)
        except Exception as exc:
            return False, f"extraction failed: {exc}"
        libdir = os.path.join(ext_root, "usr", "lib", "x86_64-linux-gnu")
        soname_path = os.path.join(libdir, expected_soname)
        if not os.path.lexists(soname_path):
            return False, f"missing usr/lib/x86_64-linux-gnu/{expected_soname}"
        real_root = os.path.realpath(ext_root)
        real_so = os.path.realpath(soname_path)
        if not (real_so == real_root or real_so.startswith(real_root + os.sep)):
            return False, f"{expected_soname} resolves outside extracted root"
        if not os.path.isfile(real_so):
            return False, f"{expected_soname} does not resolve to a regular file"
        ok, detail = vendor_libs_common.verify_elf_x86_64_so(real_so)
        if not ok:
            return False, f"{expected_soname}: {detail}"
        return True, f"{expected_soname} -> {os.path.basename(real_so)} ({detail})"


def pick_sum_asset(assets: list[dict]) -> dict | None:
    candidates = []
    for a in assets:
        name = str(a.get("name") or "").strip()
        if name and SUM_ASSET_RE.search(name):
            candidates.append(a)
    if not candidates:
        return None
    for a in candidates:
        if str(a.get("name") or "").lower().startswith("ww"):
            return a
    return candidates[0]


def select_compute_runtime(releases: list[dict]):
    parsed = []
    for rel in releases:
        if not isinstance(rel, dict):
            continue
        if rel.get("draft") or rel.get("prerelease"):
            continue
        tag = str(rel.get("tag_name") or "").strip()
        m = CR_TAG_RE.fullmatch(tag)
        if not m:
            continue
        ver = m.group(1)
        assets = [a for a in (rel.get("assets") or []) if isinstance(a, dict)]
        cr_matches = []
        gmm_matches = []
        for a in assets:
            name = str(a.get("name") or "").strip()
            if CR_DEB_RE.fullmatch(name):
                cr_matches.append(a)
            gm = GMM_DEB_RE.fullmatch(name)
            if gm:
                gmm_matches.append((gm.group(1), a))
        cr_asset = None
        if cr_matches:
            exact = [a for a in cr_matches if f"_{ver}" in str(a.get("name") or "")]
            cr_asset = exact[0] if exact else sorted(cr_matches, key=lambda x: str(x.get("name") or ""))[0]
        gmm_ver = ""
        gmm_asset = None
        if gmm_matches:
            gmm_matches.sort(key=lambda pair: parse_ver_tuple(pair[0]), reverse=True)
            gmm_ver, gmm_asset = gmm_matches[0]
        parsed.append({
            "tag": tag,
            "version": ver,
            "cr_asset": cr_asset,
            "gmm_version": gmm_ver,
            "gmm_asset": gmm_asset,
            "sum_asset": pick_sum_asset(assets),
        })
    parsed.sort(key=lambda item: parse_ver_tuple(item["version"]), reverse=True)
    return parsed


def select_level_zero(releases: list[dict]):
    parsed = []
    for rel in releases:
        if not isinstance(rel, dict):
            continue
        if rel.get("draft") or rel.get("prerelease"):
            continue
        tag = str(rel.get("tag_name") or "").strip()
        m = LZ_TAG_RE.fullmatch(tag)
        if not m:
            continue
        ver = m.group(1)
        assets = [a for a in (rel.get("assets") or []) if isinstance(a, dict)]
        lz_matches = [a for a in assets if LZ_DEB_RE.fullmatch(str(a.get("name") or "").strip())]
        lz_asset = None
        if lz_matches:
            exact = [a for a in lz_matches if f"_{ver}" in str(a.get("name") or "")]
            lz_asset = exact[0] if exact else sorted(lz_matches, key=lambda x: str(x.get("name") or ""))[0]
        parsed.append({
            "tag": tag,
            "version": ver,
            "lz_asset": lz_asset,
            "sum_asset": pick_sum_asset(assets),
        })
    parsed.sort(key=lambda item: parse_ver_tuple(item["version"]), reverse=True)
    return parsed


cr_releases = select_compute_runtime(load_releases("compute-runtime-releases.json", "intel/compute-runtime"))
lz_releases = select_level_zero(load_releases("level-zero-releases.json", "oneapi-src/level-zero"))

cr_skipped: list[dict] = []
cr_selected = None
for item in cr_releases:
    if item["cr_asset"] and item["gmm_asset"]:
        cr_selected = item
        break
    if parse_ver_tuple(item["version"]) > parse_ver_tuple(cur_cr_ver):
        missing = []
        if not item["cr_asset"]:
            missing.append("libze-intel-gpu1_*_amd64.deb")
        if not item["gmm_asset"]:
            missing.append("libigdgmm12_*_amd64.deb")
        cr_skipped.append({"version": item["version"], "missing_assets": missing})

lz_skipped: list[dict] = []
lz_selected = None
for item in lz_releases:
    if item["lz_asset"]:
        lz_selected = item
        break
    if parse_ver_tuple(item["version"]) > parse_ver_tuple(cur_lz_ver):
        lz_skipped.append({"version": item["version"], "missing_assets": ["libze1_*+u24.04_amd64.deb"]})

force_mode = (
    os.environ.get("AUTOSYNC_FORCE", "false").strip().lower() == "true"
    or os.environ.get("COMMENT_COMMAND", "").strip() in ("retry", "revise")
)

cr_has_update = bool(
    cr_selected is not None
    and parse_ver_tuple(cr_selected["version"]) > parse_ver_tuple(cur_cr_ver)
)
lz_has_update = bool(
    lz_selected is not None
    and parse_ver_tuple(lz_selected["version"]) > parse_ver_tuple(cur_lz_ver)
)

target_cr = {"version": cur_cr_ver, "deb": cur_cr_deb, "sha256": cur_cr_sha}
target_gmm = {"version": cur_gmm_ver, "deb": cur_gmm_deb, "sha256": cur_gmm_sha}
target_lz = {"version": cur_lz_ver, "deb": cur_lz_deb, "sha256": cur_lz_sha}

cr_status = "up_to_date"
cr_reason = f"already at latest eligible intel/compute-runtime {cur_cr_ver} (gmmlib {cur_gmm_ver})"
if not cr_has_update and cr_skipped:
    cr_status = "held_back"
    cr_reason = (
        f"newer intel/compute-runtime release(s) lack required amd64 .deb assets: "
        f"{', '.join(s['version'] for s in cr_skipped)}"
    )
elif not cr_has_update and cr_selected is None:
    cr_reason = (
        f"no eligible intel/compute-runtime release found in inspected window; "
        f"staying on {cur_cr_ver} (gmmlib {cur_gmm_ver})"
    )

lz_status = "up_to_date"
lz_reason = f"already at latest eligible oneapi-src/level-zero {cur_lz_ver}"
if not lz_has_update and lz_skipped:
    lz_status = "held_back"
    lz_reason = (
        f"newer oneapi-src/level-zero release(s) lack required Ubuntu 24.04 amd64 .deb asset: "
        f"{', '.join(s['version'] for s in lz_skipped)}"
    )
elif not lz_has_update and lz_selected is None:
    lz_reason = (
        f"no eligible oneapi-src/level-zero release found in inspected window; "
        f"staying on {cur_lz_ver}"
    )

staged_debs_dir = os.path.join(stage_dir, "debs")
staged_manifest: dict[str, dict] = {}
verification_notes: dict[str, dict] = {}

need_stage_debs = cr_has_update or lz_has_update or force_mode
if need_stage_debs:
    os.makedirs(staged_debs_dir, exist_ok=True)

    # Stage intel/compute-runtime + coupled libigdgmm12.
    cr_stage_item = cr_selected if cr_has_update else next(
        (it for it in cr_releases if it["version"] == cur_cr_ver and it["cr_asset"] and it["gmm_asset"]),
        None,
    )
    if cr_has_update:
        assert cr_selected is not None
        cr_asset_name = str(cr_selected["cr_asset"]["name"])
        cr_asset_url = str(cr_selected["cr_asset"].get("browser_download_url") or "")
        gmm_asset_name = str(cr_selected["gmm_asset"]["name"])
        gmm_asset_url = str(cr_selected["gmm_asset"].get("browser_download_url") or "")
        cr_dst = os.path.join(staged_debs_dir, cr_asset_name)
        gmm_dst = os.path.join(staged_debs_dir, gmm_asset_name)
        sum_dst = ""
        try:
            if not download_asset(cr_asset_url, cr_dst, cr_asset_name):
                raise RuntimeError(f"missing asset {cr_asset_name}")
            if not download_asset(gmm_asset_url, gmm_dst, gmm_asset_name):
                raise RuntimeError(f"missing asset {gmm_asset_name}")
            cr_sha = sha256_file(cr_dst)
            gmm_sha = sha256_file(gmm_dst)

            sum_info = {"sum_file": "", "cr_verified": "absent", "gmm_verified": "absent"}
            if cr_selected["sum_asset"]:
                sum_name = str(cr_selected["sum_asset"]["name"])
                sum_url = str(cr_selected["sum_asset"].get("browser_download_url") or "")
                sum_dst = os.path.join(staged_debs_dir, sum_name)
                if download_asset(sum_url, sum_dst, sum_name):
                    sum_info["sum_file"] = sum_name
                    sum_map = parse_sum_file(sum_dst)
                    for key, fname, got_sha in (
                        ("cr_verified", cr_asset_name, cr_sha),
                        ("gmm_verified", gmm_asset_name, gmm_sha),
                    ):
                        if fname in sum_map:
                            if sum_map[fname] != got_sha:
                                raise RuntimeError(
                                    f"upstream {sum_name} SHA256 mismatch for {fname}: "
                                    f"expected {sum_map[fname]}, got {got_sha}"
                                )
                            sum_info[key] = "verified"
                        else:
                            sum_info[key] = "not_listed"

            cr_so_ok, cr_so_detail = verify_deb_soname(cr_dst, "libze_intel_gpu.so.1")
            if not cr_so_ok:
                raise RuntimeError(f"{cr_asset_name}: {cr_so_detail}")
            gmm_so_ok, gmm_so_detail = verify_deb_soname(gmm_dst, "libigdgmm.so.12")
            if not gmm_so_ok:
                raise RuntimeError(f"{gmm_asset_name}: {gmm_so_detail}")

            target_cr = {"version": cr_selected["version"], "deb": cr_asset_name, "sha256": cr_sha}
            target_gmm = {"version": cr_selected["gmm_version"], "deb": gmm_asset_name, "sha256": gmm_sha}
            staged_manifest["intel-compute-runtime"] = {
                "deb": cr_asset_name,
                "sha256": cr_sha,
                "soname_check": cr_so_detail,
                "sum_check": sum_info["cr_verified"],
            }
            staged_manifest["intel-gmmlib"] = {
                "deb": gmm_asset_name,
                "sha256": gmm_sha,
                "soname_check": gmm_so_detail,
                "sum_check": sum_info["gmm_verified"],
            }
            verification_notes["intel-compute-runtime"] = sum_info
            cr_status = "available"
            cr_reason = (
                f"intel/compute-runtime {cr_selected['version']} (gmmlib {cr_selected['gmm_version']}) "
                f"downloaded and verified ({cr_so_detail}; {gmm_so_detail})"
            )
        except Exception as exc:
            cr_status = "held_back"
            cr_reason = f"candidate intel/compute-runtime {cr_selected['version']} failed preflight verification: {exc}"
            for p in (cr_dst, gmm_dst, sum_dst):
                if p and os.path.exists(p):
                    os.unlink(p)
    else:
        # Stage current pinned compute-runtime + gmmlib when available so validate can run full ldd closure.
        cr_url = (
            str(cr_stage_item["cr_asset"].get("browser_download_url") or "")
            if cr_stage_item and cr_stage_item["cr_asset"]
            else f"https://github.com/intel/compute-runtime/releases/download/{cur_cr_ver}/{cur_cr_deb}"
        )
        gmm_url = (
            str(cr_stage_item["gmm_asset"].get("browser_download_url") or "")
            if cr_stage_item and cr_stage_item["gmm_asset"]
            else f"https://github.com/intel/compute-runtime/releases/download/{cur_cr_ver}/{cur_gmm_deb}"
        )
        cr_dst = os.path.join(staged_debs_dir, cur_cr_deb)
        gmm_dst = os.path.join(staged_debs_dir, cur_gmm_deb)
        try:
            if download_asset(cr_url, cr_dst, cur_cr_deb) and sha256_file(cr_dst) == cur_cr_sha:
                staged_manifest["intel-compute-runtime"] = {"deb": cur_cr_deb, "sha256": cur_cr_sha}
            elif os.path.exists(cr_dst):
                os.unlink(cr_dst)
            if download_asset(gmm_url, gmm_dst, cur_gmm_deb) and sha256_file(gmm_dst) == cur_gmm_sha:
                staged_manifest["intel-gmmlib"] = {"deb": cur_gmm_deb, "sha256": cur_gmm_sha}
            elif os.path.exists(gmm_dst):
                os.unlink(gmm_dst)
        except Exception as exc:
            print(f"WARN: could not stage unchanged compute-runtime/gmmlib .deb: {exc}", file=sys.stderr)

    # Stage oneapi-src/level-zero.
    lz_stage_item = lz_selected if lz_has_update else next(
        (it for it in lz_releases if it["version"] == cur_lz_ver and it["lz_asset"]),
        None,
    )
    if lz_has_update:
        assert lz_selected is not None
        lz_asset_name = str(lz_selected["lz_asset"]["name"])
        lz_asset_url = str(lz_selected["lz_asset"].get("browser_download_url") or "")
        lz_dst = os.path.join(staged_debs_dir, lz_asset_name)
        lz_sum_dst = ""
        try:
            if not download_asset(lz_asset_url, lz_dst, lz_asset_name):
                raise RuntimeError(f"missing asset {lz_asset_name}")
            lz_sha = sha256_file(lz_dst)

            sum_info = {"sum_file": "", "lz_verified": "absent"}
            if lz_selected["sum_asset"]:
                sum_name = str(lz_selected["sum_asset"]["name"])
                sum_url = str(lz_selected["sum_asset"].get("browser_download_url") or "")
                lz_sum_dst = os.path.join(staged_debs_dir, sum_name)
                if download_asset(sum_url, lz_sum_dst, sum_name):
                    sum_info["sum_file"] = sum_name
                    sum_map = parse_sum_file(lz_sum_dst)
                    if lz_asset_name in sum_map:
                        if sum_map[lz_asset_name] != lz_sha:
                            raise RuntimeError(
                                f"upstream {sum_name} SHA256 mismatch for {lz_asset_name}: "
                                f"expected {sum_map[lz_asset_name]}, got {lz_sha}"
                            )
                        sum_info["lz_verified"] = "verified"
                    else:
                        sum_info["lz_verified"] = "not_listed"

            lz_so_ok, lz_so_detail = verify_deb_soname(lz_dst, "libze_loader.so.1")
            if not lz_so_ok:
                raise RuntimeError(f"{lz_asset_name}: {lz_so_detail}")

            target_lz = {"version": lz_selected["version"], "deb": lz_asset_name, "sha256": lz_sha}
            staged_manifest["intel-level-zero"] = {
                "deb": lz_asset_name,
                "sha256": lz_sha,
                "soname_check": lz_so_detail,
                "sum_check": sum_info["lz_verified"],
            }
            verification_notes["intel-level-zero"] = sum_info
            lz_status = "available"
            lz_reason = f"oneapi-src/level-zero {lz_selected['version']} downloaded and verified ({lz_so_detail})"
        except Exception as exc:
            lz_status = "held_back"
            lz_reason = f"candidate oneapi-src/level-zero {lz_selected['version']} failed preflight verification: {exc}"
            for p in (lz_dst, lz_sum_dst):
                if p and os.path.exists(p):
                    os.unlink(p)
    else:
        lz_url = (
            str(lz_stage_item["lz_asset"].get("browser_download_url") or "")
            if lz_stage_item and lz_stage_item["lz_asset"]
            else f"https://github.com/oneapi-src/level-zero/releases/download/v{cur_lz_ver}/{cur_lz_deb}"
        )
        lz_dst = os.path.join(staged_debs_dir, cur_lz_deb)
        try:
            if download_asset(lz_url, lz_dst, cur_lz_deb) and sha256_file(lz_dst) == cur_lz_sha:
                staged_manifest["intel-level-zero"] = {"deb": cur_lz_deb, "sha256": cur_lz_sha}
            elif os.path.exists(lz_dst):
                os.unlink(lz_dst)
        except Exception as exc:
            print(f"WARN: could not stage unchanged level-zero .deb: {exc}", file=sys.stderr)

    with open(os.path.join(staged_debs_dir, "manifest.json"), "w", encoding="utf-8") as f:
        json.dump({"schemaVersion": 1, "packages": staged_manifest}, f, indent=2)
        f.write("\n")

cr_recent = [it["version"] for it in cr_releases[:5]] or [cur_cr_ver]
lz_recent = [it["version"] for it in lz_releases[:5]] or [cur_lz_ver]

records = [
    {
        "id": "intel-compute-runtime",
        "status": cr_status,
        "version": target_cr["version"],
        **({"currentVersion": cur_cr_ver} if cr_status == "available" else {}),
        "recentVersions": cr_recent,
        "reason": cr_reason,
    },
    {
        "id": "intel-level-zero",
        "status": lz_status,
        "version": target_lz["version"],
        **({"currentVersion": cur_lz_ver} if lz_status == "available" else {}),
        "recentVersions": lz_recent,
        "reason": lz_reason,
    },
]

held_back_upstreams = [r["id"] for r in records if r["status"] == "held_back"]
report = {
    "schemaVersion": 1,
    "base_sha": base_sha,
    "changed": (
        target_cr != {"version": cur_cr_ver, "deb": cur_cr_deb, "sha256": cur_cr_sha}
        or target_gmm != {"version": cur_gmm_ver, "deb": cur_gmm_deb, "sha256": cur_gmm_sha}
        or target_lz != {"version": cur_lz_ver, "deb": cur_lz_deb, "sha256": cur_lz_sha}
    ),
    "current": {
        "intel-compute-runtime": {"version": cur_cr_ver, "deb": cur_cr_deb, "sha256": cur_cr_sha},
        "intel-gmmlib": {"version": cur_gmm_ver, "deb": cur_gmm_deb, "sha256": cur_gmm_sha},
        "intel-level-zero": {"version": cur_lz_ver, "deb": cur_lz_deb, "sha256": cur_lz_sha},
    },
    "target": {
        "intel-compute-runtime": target_cr,
        "intel-gmmlib": target_gmm,
        "intel-level-zero": target_lz,
    },
    "staged_debs": staged_manifest,
    "sum_verification": verification_notes,
    "skipped_releases": {
        "intel-compute-runtime": cr_skipped,
        "intel-level-zero": lz_skipped,
    },
    "held_back_upstreams": held_back_upstreams,
}

with open(os.path.join(stage_dir, "upstream-records.json"), "w", encoding="utf-8") as f:
    json.dump(records, f, indent=2)
    f.write("\n")

with open(os.path.join(stage_dir, "vendor-libs-preflight-report.json"), "w", encoding="utf-8") as f:
    json.dump(report, f, indent=2)
    f.write("\n")
PY

autosync::preflight::apply_force_to_upstream_records "${stage_dir}/upstream-records.json"

autosync::preflight::emit_taskpack_v2 \
  "vendor-libs" "${repo_root}" "${base_sha}" "${stage_dir}" \
  "${stage_dir}/upstream-records.json" "${stage_dir}/vendor-libs-preflight-report.json"

printf 'OK: preflight-vendor-libs staged at %s (base=%s)\n' "${stage_dir}" "${base_sha}"
