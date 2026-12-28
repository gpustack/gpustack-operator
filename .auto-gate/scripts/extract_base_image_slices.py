#!/usr/bin/env python3
"""Deterministically derive Base Image workflow slices from a merged PR diff.

Invoked by Loopwright TaskpackSuite `spec.outputs.slices` (`kind: script`) with
stripped environment and JSON stdin:
  {"version": 1, "changedFiles": [...], "repository": "...",
   "baseRevision": "...", "mergeCommitSha": "..."}

Prints a deterministic JSON array of slice objects matching
`.github/workflows/base-image.yml` workflow_dispatch inputs (`repository`, `tag`,
optional `target`, optional `alias`), where every key and value strictly satisfies
Loopwright's `SLICE_IDENTIFIER_PATTERN` (`^[a-z0-9][a-z0-9._-]{0,63}$`).
"""

from __future__ import annotations

import argparse
import json
import re
import subprocess
import sys
from pathlib import Path
from typing import Any

sys.dont_write_bytecode = True

CHECKS_DIR = Path(__file__).resolve().parents[2] / ".auto-sync" / "checks"
if str(CHECKS_DIR) not in sys.path:
    sys.path.insert(0, str(CHECKS_DIR))

from base_image_builds import (  # noqa: E402
    MODEL_TRANSFER_VENDOR_META,
    PACK_BASE_IMAGE_MAP,
    SLICE_IDENTIFIER_RE,
    _bump_semver,
    _classify_composite_bump_from_diff,
    _collect_pack_files,
    _image_tag,
    _rewrite_mt_vendor_suffix,
    current_default_tag,
    derive_mooncake_variant_tag_and_alias,
    extract_toolchain_minor_from_image,
    infer_pack_targets,
    is_tag_newer,
    target_slug,
)
from dockerfile_arg import has_dockerfile_arg, read_dockerfile_arg  # noqa: E402

HEX_SHA_RE = re.compile(r"^[0-9a-fA-F]{7,40}$")
HISTORY_DEPTH = 20


def _git_run(
    repo_root: Path,
    args: list[str],
    *,
    text: bool = True,
) -> subprocess.CompletedProcess[Any] | None:
    try:
        proc = subprocess.run(  # noqa: S603 - fixed git executable and validated arguments.
            ["git", "-C", str(repo_root), *args],  # noqa: S607
            capture_output=True,
            text=text,
            check=False,
            timeout=10,
        )
    except (OSError, subprocess.SubprocessError):
        return None
    if proc.returncode != 0:
        return None
    return proc


def _git_commit_exists(repo_root: Path, rev: str) -> bool:
    return _git_run(repo_root, ["cat-file", "-e", f"{rev}^{{commit}}"]) is not None


def _git_show_bytes(repo_root: Path, rev_spec: str) -> bytes | None:
    proc = _git_run(repo_root, ["show", rev_spec], text=False)
    if proc is None:
        return None
    return bytes(proc.stdout)


def _git_show_text(repo_root: Path, rev_spec: str) -> str | None:
    data = _git_show_bytes(repo_root, rev_spec)
    if data is None:
        return None
    return data.decode("utf-8", errors="replace")


def _read_repo_text(repo_root: Path, rel_path: str, rev: str | None) -> str:
    if rev is not None:
        return _git_show_text(repo_root, f"{rev}:{rel_path}") or ""
    full = repo_root / rel_path
    if not full.is_file():
        return ""
    return full.read_text(encoding="utf-8", errors="replace")


def _read_pack_files(
    repo_root: Path,
    pack_name: str,
    rev: str | None,
) -> dict[str, bytes]:
    if rev is None:
        return _collect_pack_files(str(repo_root), pack_name)
    proc = _git_run(
        repo_root,
        ["ls-tree", "-r", "--name-only", rev, "--", f"pack/{pack_name}"],
        text=True,
    )
    if proc is None:
        return {}
    out: dict[str, bytes] = {}
    for raw_line in proc.stdout.splitlines():
        rel = raw_line.strip()
        if not rel:
            continue
        blob = _git_show_bytes(repo_root, f"{rev}:{rel}")
        if blob is not None:
            out[rel] = blob
    return out


def _extract_value_go_image_from_text(txt: str, var_name: str) -> str:
    if not txt:
        return ""
    match = re.search(
        rf'{re.escape(var_name)}\s*=\s*settings\.NewEditable\([^)]*?setting\.InitializeFromEnv\("([^"]+)"\)',
        txt,
        re.DOTALL,
    )
    return match.group(1).strip() if match else ""


def _extract_values_yaml_mt_images_from_text(txt: str) -> dict[str, str]:
    if not txt:
        return {}
    out: dict[str, str] = {}
    in_mt = False
    in_images = False
    for raw in txt.splitlines():
        if raw.strip() == "" or raw.lstrip().startswith("#"):
            continue
        if not raw.startswith(" "):
            in_mt = raw == "modelTransfer:" or raw.startswith("modelTransfer: ")
            in_images = False
        elif in_mt and re.match(r"^  [A-Za-z0-9_-]+:", raw):
            in_images = raw == "  images:" or raw.startswith("  images: ")
        elif in_mt and in_images:
            match = re.match(
                r'^    (nvidia|amd|ascend):\s*(?:"([^"]+)"|\'([^\']+)\'|([^\s#]+))',
                raw,
            )
            if match:
                out[match.group(1)] = (
                    match.group(2) or match.group(3) or match.group(4)
                ).strip()
    return out


def _current_default_tag_at(
    pack_name: str,
    target: str,
    repo_root: Path,
    rev: str | None,
) -> str:
    if rev is None:
        return current_default_tag(pack_name, target, str(repo_root))
    if pack_name == "llm-router":
        vg = _read_repo_text(repo_root, "pkg/worker/settings/value.go", rev)
        return _image_tag(_extract_value_go_image_from_text(vg, "ModelDeploymentRouterImage"))
    if pack_name == "mirrored-modelexpress-server":
        vg = _read_repo_text(repo_root, "pkg/worker/settings/value.go", rev)
        return _image_tag(
            _extract_value_go_image_from_text(vg, "ModelDeploymentModelExpressServerImage")
        )
    if pack_name == "mirrored-mooncake":
        if not target:
            vg = _read_repo_text(repo_root, "pkg/worker/settings/value.go", rev)
            return _image_tag(_extract_value_go_image_from_text(vg, "KVCacheBackendImage"))
        return ""
    if pack_name == "model-transfer":
        vendor_meta = MODEL_TRANSFER_VENDOR_META.get(target)
        if not vendor_meta:
            return ""
        vy = _read_repo_text(
            repo_root, "deploy/gpustack-operator/chart/values.yaml", rev
        )
        return _image_tag(_extract_values_yaml_mt_images_from_text(vy).get(vendor_meta[0], ""))
    return ""


def _read_arg_safe(df_txt: str, arg_name: str, label: str = "Dockerfile") -> str:
    if not df_txt or not has_dockerfile_arg(df_txt, arg_name):
        return ""
    try:
        return read_dockerfile_arg(df_txt, arg_name, label, allow_empty=True).strip()
    except SystemExit:
        return ""


def _load_proposal_json(
    repo_root: Path,
    domain: str,
    rev: str | None,
) -> dict[str, Any] | None:
    rel = f".auto-sync/proposals/{domain}.json"
    raw = _read_repo_text(repo_root, rel, rev)
    if not raw.strip():
        return None
    try:
        obj = json.loads(raw)
    except json.JSONDecodeError:
        return None
    return obj if isinstance(obj, dict) else None


def _match_proposal_entry(
    prop_obj: dict[str, Any] | None,
    full_repo: str,
    workflow_repo: str,
    target: str,
) -> tuple[str, str] | None:
    if not isinstance(prop_obj, dict):
        return None
    builds = prop_obj.get("base_image_builds")
    if not isinstance(builds, list):
        return None
    for item in builds:
        if not isinstance(item, dict):
            continue
        item_repo = str(item.get("repository") or "").strip()
        if item_repo not in (full_repo, workflow_repo):
            continue
        item_target = str(item.get("target") or "").strip()
        if item_target != target:
            continue
        tag = str(item.get("recommended_tag") or "").strip()
        alias = str(item.get("alias") or "").strip()
        if not tag or not SLICE_IDENTIFIER_RE.fullmatch(tag):
            continue
        if target and target_slug(target) not in tag:
            continue
        if alias:
            if not SLICE_IDENTIFIER_RE.fullmatch(alias):
                continue
            if target and target_slug(target) not in alias:
                continue
        return tag, alias
    return None


def _entry_valid_for_pack(
    pack_name: str,
    target: str,
    tag: str,
    alias: str,
    cur_default: str,
    cand_df: str,
    *,
    require_newer: bool,
) -> bool:
    if pack_name == "mirrored-mooncake":
        mc_ver = _read_arg_safe(cand_df, "MOONCAKE_VERSION").lstrip("v")
        if mc_ver:
            exp_tag, exp_alias = derive_mooncake_variant_tag_and_alias(
                target, mc_ver, cand_df
            )
            if tag != exp_tag or alias != exp_alias:
                return False
        if require_newer and cur_default and not is_tag_newer(tag, cur_default):
            return False
        return True
    if pack_name == "model-transfer":
        vendor_meta = MODEL_TRANSFER_VENDOR_META.get(target)
        if vendor_meta:
            _, img_arg, vendor_prefix = vendor_meta
            runtime_img = _read_arg_safe(cand_df, img_arg) if img_arg else ""
            exp_minor = extract_toolchain_minor_from_image(runtime_img, vendor_prefix)
            if exp_minor and vendor_prefix:
                token_re = re.compile(
                    rf"(?<![a-z0-9]){re.escape(vendor_prefix)}{re.escape(exp_minor)}(?![0-9])"
                )
                if not token_re.search(tag):
                    return False
        if require_newer and cur_default and not is_tag_newer(tag, cur_default):
            return False
        return True
    if pack_name == "mirrored-modelexpress-server":
        mx_ver = _read_arg_safe(cand_df, "MODELEXPRESS_VERSION")
        if mx_ver and tag != mx_ver:
            return False
        if require_newer and cur_default and not is_tag_newer(tag, cur_default):
            return False
        return True
    if require_newer and cur_default and not is_tag_newer(tag, cur_default):
        return False
    return True


def _resolve_tier2_from_history(
    repo_root: Path,
    pack_name: str,
    domain: str,
    full_repo: str,
    workflow_repo: str,
    target: str,
    cur_default: str,
    cand_df: str,
    target_rev: str | None,
) -> tuple[str, str] | None:
    proposal_rel = f".auto-sync/proposals/{domain}.json"
    start_rev = target_rev if target_rev is not None else "HEAD"
    if not _git_commit_exists(repo_root, start_rev):
        return None
    proc = _git_run(
        repo_root,
        [
            "log",
            "--first-parent",
            "-n",
            str(HISTORY_DEPTH + 1),
            "--format=%H",
            start_rev,
            "--",
            proposal_rel,
        ],
        text=True,
    )
    if proc is None:
        return None

    checked = 0
    for line in proc.stdout.splitlines():
        commit_sha = line.strip()
        if not commit_sha or not HEX_SHA_RE.fullmatch(commit_sha):
            continue
        if target_rev is not None and commit_sha.lower() == target_rev.lower():
            continue
        if checked >= HISTORY_DEPTH:
            break
        checked += 1

        hist_prop = _load_proposal_json(repo_root, domain, commit_sha)
        if not isinstance(hist_prop, dict):
            continue
        if hist_prop.get("stage") == "tag_promotion":
            continue
        matched = _match_proposal_entry(hist_prop, full_repo, workflow_repo, target)
        if matched is None:
            continue
        tag, alias = matched
        if not _entry_valid_for_pack(
            pack_name,
            target,
            tag,
            alias,
            cur_default,
            cand_df,
            require_newer=True,
        ):
            continue
        if pack_name == "mirrored-mooncake" and target:
            cpu_default = _current_default_tag_at(
                "mirrored-mooncake", "", repo_root, target_rev
            )
            mc_ver = _read_arg_safe(cand_df, "MOONCAKE_VERSION").lstrip("v")
            if cpu_default and mc_ver and not is_tag_newer(f"{mc_ver}-cpu", cpu_default):
                continue
        return tag, alias
    return None


def _compute_tier3_tag_and_alias(
    pack_name: str,
    target: str,
    base_files: dict[str, bytes],
    cand_files: dict[str, bytes],
    base_df: str,
    cand_df: str,
    cur_default: str,
) -> tuple[str, str]:
    if pack_name == "mirrored-mooncake":
        ver = _read_arg_safe(cand_df, "MOONCAKE_VERSION") or "0.0.0"
        return derive_mooncake_variant_tag_and_alias(target, ver, cand_df)

    if pack_name == "mirrored-modelexpress-server":
        ver = _read_arg_safe(cand_df, "MODELEXPRESS_VERSION") or "v0.1.0"
        return ver, ""

    bump_level, _ = _classify_composite_bump_from_diff(
        pack_name, target, base_files, cand_files, base_df, cand_df
    )

    if pack_name == "llm-router":
        return _bump_semver(cur_default, bump_level, "v0.1.0"), ""

    if pack_name == "model-transfer":
        _, img_arg, vendor_prefix = MODEL_TRANSFER_VENDOR_META.get(
            target, ("", "", "")
        )
        runtime_img = _read_arg_safe(cand_df, img_arg) if img_arg else ""
        toolchain_minor = extract_toolchain_minor_from_image(runtime_img, vendor_prefix)
        if cur_default:
            bumped = _bump_semver(cur_default, bump_level, "")
            if bumped and target_slug(target) in bumped:
                if vendor_prefix and toolchain_minor:
                    bumped = _rewrite_mt_vendor_suffix(
                        bumped, vendor_prefix, toolchain_minor
                    )
                return bumped, ""
        if target == "cann" and toolchain_minor:
            return f"v0.1.0-cann{toolchain_minor}-a5", ""
        if vendor_prefix and toolchain_minor:
            return f"v0.1.0-{vendor_prefix}{toolchain_minor}", ""
        return f"v0.1.0-{target_slug(target)}", ""

    raise ValueError(f"unsupported pack repository: {pack_name!r}")


def _validate_slice_object(slice_obj: dict[str, str]) -> dict[str, str]:
    validated: dict[str, str] = {}
    for key in sorted(slice_obj):
        val = slice_obj[key]
        if not SLICE_IDENTIFIER_RE.fullmatch(key):
            raise ValueError(f"invalid slice key {key!r}")
        if not isinstance(val, str) or not SLICE_IDENTIFIER_RE.fullmatch(val):
            raise ValueError(f"invalid slice value {val!r} for key {key!r}")
        validated[key] = val
    return validated


def _resolve_target_and_parent_revs(
    repo_root: Path,
    merge_commit_sha: str | None,
    base_revision: str | None,
) -> tuple[str | None, str | None]:
    target_rev: str | None = None
    if (
        merge_commit_sha
        and HEX_SHA_RE.fullmatch(merge_commit_sha)
        and _git_commit_exists(repo_root, merge_commit_sha)
    ):
        target_rev = merge_commit_sha

    parent_rev: str | None = None
    if target_rev is not None:
        if _git_commit_exists(repo_root, f"{target_rev}^1"):
            parent_rev = f"{target_rev}^1"
        elif (
            base_revision
            and HEX_SHA_RE.fullmatch(base_revision)
            and _git_commit_exists(repo_root, base_revision)
        ):
            parent_rev = base_revision
    else:
        if (
            base_revision
            and HEX_SHA_RE.fullmatch(base_revision)
            and _git_commit_exists(repo_root, base_revision)
        ):
            parent_rev = base_revision
    return target_rev, parent_rev


def extract_slices(
    repo_root: Path,
    changed_files: list[str],
    *,
    merge_commit_sha: str | None = None,
    base_revision: str | None = None,
) -> list[dict[str, str]]:
    """Return sorted, deduplicated Base Image workflow slices for changed files."""
    by_pack: dict[str, list[str]] = {}
    for raw_path in changed_files:
        rel = raw_path.strip().removeprefix("./")
        if not rel:
            continue
        for pack_name in PACK_BASE_IMAGE_MAP:
            prefix = f"pack/{pack_name}/"
            if rel.startswith(prefix):
                by_pack.setdefault(pack_name, []).append(rel)
                break

    if not by_pack:
        return []

    target_rev, fixed_parent_rev = _resolve_target_and_parent_revs(
        repo_root, merge_commit_sha, base_revision
    )

    proposal_cache: dict[str, dict[str, Any] | None] = {}
    raw_slices: list[dict[str, str]] = []

    for pack_name in sorted(by_pack):
        meta = PACK_BASE_IMAGE_MAP[pack_name]
        wf_repo = str(meta["workflow_repository"])
        full_repo = str(meta["repository"])
        domain = str(meta["domain"])
        pack_changed = sorted(set(by_pack[pack_name]))

        cand_files = _read_pack_files(repo_root, pack_name, target_rev)
        if fixed_parent_rev is not None:
            base_files = _read_pack_files(repo_root, pack_name, fixed_parent_rev)
        elif target_rev is None and _git_commit_exists(repo_root, "HEAD"):
            head_files = _read_pack_files(repo_root, pack_name, "HEAD")
            if head_files != cand_files:
                base_files = head_files
            elif _git_commit_exists(repo_root, "HEAD^1"):
                base_files = _read_pack_files(repo_root, pack_name, "HEAD^1")
            else:
                base_files = head_files
        else:
            base_files = {}

        df_rel = f"pack/{pack_name}/Dockerfile"
        base_df = base_files.get(df_rel, b"").decode("utf-8", errors="replace")
        cand_df = cand_files.get(df_rel, b"").decode("utf-8", errors="replace")
        if not cand_df:
            cand_df = _read_repo_text(repo_root, df_rel, target_rev)

        targets = infer_pack_targets(pack_name, pack_changed, base_df, cand_df)

        if domain not in proposal_cache:
            proposal_cache[domain] = _load_proposal_json(repo_root, domain, target_rev)
        active_prop = proposal_cache[domain]

        for target in targets:
            cur_default = _current_default_tag_at(
                pack_name, target, repo_root, target_rev
            )

            resolved: tuple[str, str] | None = None

            # Tier 1: active proposal at mergeCommitSha / working tree.
            tier1 = _match_proposal_entry(active_prop, full_repo, wf_repo, target)
            if tier1 is not None and _entry_valid_for_pack(
                pack_name,
                target,
                tier1[0],
                tier1[1],
                cur_default,
                cand_df,
                require_newer=(meta["versioning"] == "composite"),
            ):
                resolved = tier1

            # Tier 2: bounded first-parent git history fallback.
            if resolved is None:
                resolved = _resolve_tier2_from_history(
                    repo_root,
                    pack_name,
                    domain,
                    full_repo,
                    wf_repo,
                    target,
                    cur_default,
                    cand_df,
                    target_rev,
                )

            # Tier 3: deterministic F1 diff fallback.
            if resolved is None:
                resolved = _compute_tier3_tag_and_alias(
                    pack_name,
                    target,
                    base_files,
                    cand_files,
                    base_df,
                    cand_df,
                    cur_default,
                )

            tag, alias = resolved
            slice_obj: dict[str, str] = {
                "repository": wf_repo,
                "tag": tag,
            }
            if target:
                slice_obj["target"] = target
            if alias:
                slice_obj["alias"] = alias
            raw_slices.append(_validate_slice_object(slice_obj))

    deduped: list[dict[str, str]] = []
    seen: set[str] = set()
    for item in sorted(
        raw_slices,
        key=lambda s: (
            s["repository"],
            s.get("target", ""),
            s["tag"],
            s.get("alias", ""),
        ),
    ):
        key = json.dumps(item, sort_keys=True, separators=(",", ":"))
        if key not in seen:
            seen.add(key)
            deduped.append(item)
    return deduped


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--repo-root",
        type=Path,
        default=None,
        help="Optional repository root override (defaults to current working directory).",
    )
    args = parser.parse_args(argv)
    repo_root = (args.repo_root or Path.cwd()).resolve()

    raw = sys.stdin.read()
    if not raw.strip():
        print("[]")
        return 0
    try:
        payload = json.loads(raw)
        if not isinstance(payload, dict):
            raise TypeError("slice extractor stdin payload must be a JSON object")
        raw_files = payload.get("changedFiles")
        if not isinstance(raw_files, list) or not all(
            isinstance(item, str) for item in raw_files
        ):
            raise TypeError(
                "slice extractor stdin payload must include string list changedFiles"
            )

        merge_sha = payload.get("mergeCommitSha")
        base_rev = payload.get("baseRevision")
        slices = extract_slices(
            repo_root,
            raw_files,
            merge_commit_sha=merge_sha if isinstance(merge_sha, str) else None,
            base_revision=base_rev if isinstance(base_rev, str) else None,
        )
    except (json.JSONDecodeError, TypeError, ValueError) as exc:
        print(f"extract_base_image_slices failed: {exc}", file=sys.stderr)
        return 1
    print(json.dumps(slices, separators=(",", ":")))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
