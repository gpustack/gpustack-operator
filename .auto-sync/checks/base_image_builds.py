#!/usr/bin/env python3
"""Compute and validate Base Image workflow build recommendations for .auto-sync/.

Maps modified pack/<dir>/ files (Dockerfile, patches, build context) to the exact
inputs of .github/workflows/base-image.yml so Stage A recipe syncs record actionable
`base_image_builds` entries in preflight reports, summaries, and proposal JSON files.
"""

from __future__ import annotations

import json
import os
import re
import shlex
import sys
from typing import Any

CHECKS_DIR = os.path.dirname(os.path.abspath(__file__))
if CHECKS_DIR not in sys.path:
    sys.path.insert(0, CHECKS_DIR)

from dockerfile_arg import has_dockerfile_arg, read_dockerfile_arg  # noqa: E402

WORKFLOW_NAME = "Base Image"

SLICE_IDENTIFIER_RE = re.compile(r"^[a-z0-9][a-z0-9._-]{0,63}$")

VALID_BUMP_LEVELS = ("patch", "minor", "major", "upstream")
COMPOSITE_BUMP_RANK = {"patch": 1, "minor": 2, "major": 3}

# Mapping from pack/<dir> name -> .github/workflows/base-image.yml repository metadata.
PACK_BASE_IMAGE_MAP: dict[str, dict[str, Any]] = {
    "llm-router": {
        "workflow_repository": "llm-router",
        "repository": "gpustack/llm-router",
        "domain": "router",
        "valid_targets": ("",),
        "versioning": "composite",
    },
    "mirrored-mooncake": {
        "workflow_repository": "mirrored-mooncake",
        "repository": "gpustack/mirrored-mooncake",
        "domain": "kv-transfer",
        "valid_targets": ("", "cuda", "cann", "rocm"),
        "versioning": "upstream",
    },
    "model-transfer": {
        "workflow_repository": "model-transfer",
        "repository": "gpustack/model-transfer",
        "domain": "kv-transfer",
        "valid_targets": ("cuda", "rocm", "cann"),
        "versioning": "composite",
    },
    "mirrored-modelexpress-server": {
        "workflow_repository": "mirrored-modelexpress-server",
        "repository": "gpustack/mirrored-modelexpress-server",
        "domain": "kv-transfer",
        "valid_targets": ("",),
        "versioning": "upstream",
    },
}

REPO_TO_WORKFLOW_REPO: dict[str, str] = {
    meta["repository"]: meta["workflow_repository"]
    for meta in PACK_BASE_IMAGE_MAP.values()
}

WORKFLOW_REPO_TO_VALID_TARGETS: dict[str, tuple[str, ...]] = {
    meta["workflow_repository"]: meta["valid_targets"]
    for meta in PACK_BASE_IMAGE_MAP.values()
}

MODEL_TRANSFER_VENDOR_META: dict[str, tuple[str, str, str]] = {
    "cuda": ("nvidia", "CUDA_RUNTIME_IMAGE", "cuda"),
    "rocm": ("amd", "ROCM_RUNTIME_IMAGE", "rocm"),
    "cann": ("ascend", "CANN_RUNTIME_IMAGE", "cann"),
}

LLM_ROUTER_MINOR_VERSION_ARGS: tuple[str, ...] = (
    "LLMD_ROUTER_VERSION",
    "VLLM_ROUTER_VERSION",
    "SGL_ROUTER_VERSION",
    "UBUNTU_VERSION",
    "GO_VERSION",
    "RUST_VERSION",
)

MODEL_TRANSFER_TARGET_VERSION_ARGS: dict[str, tuple[str, ...]] = {
    "cuda": ("NIXL_VERSION", "NIXL_TORCH_VERSION"),
    "rocm": (
        "NIXL_ROCM_VERSION",
        "NIXL_ROCM_REF",
        "NIXL_ROCM_UCX_REF",
        "NIXL_ROCM_TORCH_VERSION",
    ),
    "cann": (),
}

MODEL_TRANSFER_TARGET_IMAGE_ARGS: dict[str, tuple[str, ...]] = {
    "cuda": ("UBUNTU_IMAGE", "CUDA_RUNTIME_IMAGE"),
    "rocm": ("UBUNTU_IMAGE", "ROCM_RUNTIME_IMAGE"),
    "cann": ("UBUNTU_IMAGE", "CANN_RUNTIME_IMAGE"),
}

MODEL_TRANSFER_PREAMBLE_ARG_TARGETS: dict[str, tuple[str, ...]] = {
    "CUDA_RUNTIME_IMAGE": ("cuda",),
    "NIXL_VERSION": ("cuda",),
    "NIXL_TORCH_VERSION": ("cuda",),
    "ROCM_RUNTIME_IMAGE": ("rocm",),
    "NIXL_ROCM_VERSION": ("rocm",),
    "NIXL_ROCM_REF": ("rocm",),
    "NIXL_ROCM_UCX_REF": ("rocm",),
    "NIXL_ROCM_TORCH_VERSION": ("rocm",),
    "CANN_RUNTIME_IMAGE": ("cann",),
    "HIXL_COMMIT": ("cann",),
    "HIXL_CMAKE_COMMIT": ("cann",),
    "CMAKE_MAX_JOBS": ("cann",),
}

MODEL_TRANSFER_STAGE_TARGETS: dict[str, tuple[str, ...]] = {
    "cuda": ("cuda",),
    "nixl-rocm-builder": ("rocm",),
    "rocm": ("rocm",),
    "hixl-host-builder": ("cann",),
    "cann": ("cann",),
    "wheel-builder": ("cuda", "rocm", "cann"),
}

MOONCAKE_ALL_TARGETS: tuple[str, ...] = ("", "cuda", "rocm", "cann")

MOONCAKE_STAGE_TARGETS: dict[str, tuple[str, ...]] = {
    "builder": ("",),
    "mooncake-store": ("",),
    "builder-cuda": ("cuda",),
    "cuda": ("cuda",),
    "builder-rocm": ("rocm",),
    "rocm": ("rocm",),
    "builder-cann": ("cann",),
    "cann": ("cann",),
}

_FROM_RE = re.compile(
    r"^[ \t]*FROM[ \t]+(?:--platform=\S+[ \t]+)?\S+(?:[ \t]+AS[ \t]+([A-Za-z0-9._-]+))?(?:[ \t]+#.*)?[ \t]*$",
    re.IGNORECASE,
)
_HEREDOC_INSTR_RE = re.compile(r"^[ \t]*(?:RUN|COPY)\b", re.IGNORECASE)
_HEREDOC_OPEN_RE = re.compile(
    r"<<(-?)(?!<)[ \t]*(?:'([A-Za-z_][A-Za-z0-9_.-]*)'|\"([A-Za-z_][A-Za-z0-9_.-]*)\"|([A-Za-z_][A-Za-z0-9_.-]*))"
)
_ARG_DEF_RE = re.compile(r"^[ \t]*ARG[ \t]+([A-Z0-9_]+)=(.*)$")
_SEMVER_TAG_RE = re.compile(r"^(.*?)v(\d+)\.(\d+)\.(\d+)(.*)$")


def _read_text(path: str) -> str:
    if not os.path.isfile(path):
        return ""
    with open(path, "r", encoding="utf-8") as f:
        return f.read()


def _extract_value_go_image(root: str, var_name: str) -> str:
    txt = _read_text(os.path.join(root, "pkg", "worker", "settings", "value.go"))
    if not txt:
        return ""
    m = re.search(
        rf'{re.escape(var_name)}\s*=\s*settings\.NewEditable\([^)]*?setting\.InitializeFromEnv\("([^"]+)"\)',
        txt,
        re.DOTALL,
    )
    return m.group(1).strip() if m else ""


def _extract_values_yaml_mt_images(root: str) -> dict[str, str]:
    txt = _read_text(
        os.path.join(root, "deploy", "gpustack-operator", "chart", "values.yaml")
    )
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
            m = re.match(
                r'^    (nvidia|amd|ascend):\s*(?:"([^"]+)"|\'([^\']+)\'|([^\s#]+))',
                raw,
            )
            if m:
                out[m.group(1)] = (m.group(2) or m.group(3) or m.group(4)).strip()
    return out


def parse_semver_tag(tag: str) -> tuple[str, tuple[int, int, int], str] | None:
    """Parse a composite image tag into (prefix, (major, minor, patch), suffix)."""
    m = _SEMVER_TAG_RE.fullmatch(tag.strip())
    if not m:
        return None
    prefix, major, minor, patch, suffix = m.groups()
    return prefix, (int(major), int(minor), int(patch)), suffix


def _bump_semver(tag: str, bump_level: str, fallback: str) -> str:
    parsed = parse_semver_tag(tag)
    if not parsed:
        return fallback
    prefix, (major, minor, patch), suffix = parsed
    if bump_level == "minor":
        return f"{prefix}v{major}.{minor + 1}.0{suffix}"
    return f"{prefix}v{major}.{minor}.{patch + 1}{suffix}"


def _bump_patch_semver(tag: str, fallback: str) -> str:
    return _bump_semver(tag, "patch", fallback)


def _image_tag(image_ref: str) -> str:
    ref_no_digest = image_ref.split("@", 1)[0].strip()
    last_seg = ref_no_digest.split("/")[-1]
    if ":" not in last_seg:
        return ""
    return ref_no_digest.rsplit(":", 1)[1].strip()


def parse_major_minor(raw: str, is_image: bool = False) -> tuple[int, int] | None:
    """Extract numeric (major, minor) from a version string or container image ref."""
    text = _image_tag(raw) if is_image else raw.strip()
    if not text:
        return None
    m = re.match(r"^v?(\d+)\.(\d+)(?:[.\-_+]|$)", text, re.IGNORECASE)
    if m:
        return int(m.group(1)), int(m.group(2))
    m = re.match(
        r"^(?:[A-Za-z][A-Za-z0-9._-]*?[-_])?(?:cann|cuda|rocm|v)(\d+)\.(\d+)(?:[.\-_+]|$)",
        text,
        re.IGNORECASE,
    )
    if m:
        return int(m.group(1)), int(m.group(2))
    return None


def major_or_minor_increased(old_raw: str, new_raw: str, is_image: bool = False) -> bool:
    """Return True when (major, minor) strictly increased from old_raw to new_raw."""
    old_mm = parse_major_minor(old_raw, is_image=is_image)
    new_mm = parse_major_minor(new_raw, is_image=is_image)
    return old_mm is not None and new_mm is not None and new_mm > old_mm


def _parse_minor_tuple(minor_str: str) -> tuple[int, int] | None:
    m = re.fullmatch(r"(\d+)\.(\d+)", minor_str.strip())
    if not m:
        return None
    return int(m.group(1)), int(m.group(2))


def normalize_cann_minor(raw: str) -> str:
    """Normalize a CANN version string (e.g. '9.3.0', '9.3') to 'X.Y'."""
    s = raw.strip()
    if not s:
        return ""
    m = re.match(r"^v?(\d+\.\d+)(?:[.\-_+]|$)", s, re.IGNORECASE)
    return m.group(1) if m else ""


def extract_toolchain_minor_from_image(image_ref: str, vendor_prefix: str = "") -> str:
    """Extract normalized 'X.Y' toolchain minor from a vendor base image reference."""
    tag = _image_tag(image_ref)
    if not tag:
        return ""
    if vendor_prefix:
        pat = rf"^(?:{re.escape(vendor_prefix)}[-_]?)?v?(\d+\.\d+)(?:[.\-_+]|$)"
    else:
        pat = r"^(?:(?:cuda|rocm|cann)[-_]?)?v?(\d+\.\d+)(?:[.\-_+]|$)"
    m = re.match(pat, tag, re.IGNORECASE)
    return m.group(1) if m else ""


def extract_cann_minor_from_image(image_ref: str) -> str:
    """Extract normalized 'X.Y' CANN minor from a CANN_RUNTIME_IMAGE reference."""
    return extract_toolchain_minor_from_image(image_ref, "cann")


def extract_cann_soc_from_image(image_ref: str) -> str:
    """Extract lowercase Ascend SoC token (e.g. '910b', '950', 'a3') from a CANN image tag."""
    tag = _image_tag(image_ref)
    if not tag:
        return ""
    prerelease_re = re.compile(r"^(?:alpha|beta|rc|dev)\d*(?:\.\d+)*$", re.IGNORECASE)
    m = re.search(
        r"-([A-Za-z0-9]+)-(?:ubuntu|debian|openeuler|euleros|py\d)",
        tag,
        re.IGNORECASE,
    )
    if m:
        cand = m.group(1).lower()
        if not prerelease_re.fullmatch(cand):
            return cand
    stripped = re.sub(
        r"^(?:cann[-_]?)?v?\d+(?:\.\d+)+(?:-(?:alpha|beta|rc|dev)[0-9.]*)*-",
        "",
        tag,
        flags=re.IGNORECASE,
    )
    if stripped and stripped != tag:
        tok = stripped.split("-", 1)[0].lower()
        if (
            tok
            and tok not in ("devel", "runtime", "latest")
            and not tok.startswith(("ubuntu", "debian", "openeuler", "euleros", "py"))
            and not prerelease_re.fullmatch(tok)
        ):
            return tok
    return ""


def extract_model_transfer_expected_minors(mt_df: str) -> dict[str, str]:
    """Extract expected vendor toolchain X.Y minors from pack/model-transfer/Dockerfile."""
    out: dict[str, str] = {}
    for _target, (vendor_key, arg_name, prefix) in MODEL_TRANSFER_VENDOR_META.items():
        if not mt_df or not has_dockerfile_arg(mt_df, arg_name):
            continue
        try:
            img = read_dockerfile_arg(mt_df, arg_name, "pack/model-transfer/Dockerfile", allow_empty=True)
        except SystemExit:
            img = ""
        minor = extract_toolchain_minor_from_image(img, prefix)
        if minor:
            out[vendor_key] = minor
    return out


def target_slug(target: str) -> str:
    """Mirror .github/workflows/base-image.yml Validate Inputs slug calculation."""
    slug = re.sub(r"[^a-z0-9.-]", "-", target.lower())
    slug = re.sub(r"-+", "-", slug).strip(".-")
    return slug or "variant"


def format_workflow_command(
    workflow_repo: str,
    tag: str,
    target: str = "",
    alias: str = "",
) -> str:
    parts = [
        "gh",
        "workflow",
        "run",
        f'"{WORKFLOW_NAME}"',
        "-f",
        f"repository={workflow_repo}",
        "-f",
        f"tag={tag}",
    ]
    if target:
        parts.extend(["-f", f"target={target}"])
    if alias:
        parts.extend(["-f", f"alias={alias}"])
    return " ".join(parts)


def _read_arg_from_text(
    txt: str,
    arg_name: str,
    label: str = "Dockerfile",
    default: str = "",
    allow_empty: bool = False,
) -> str:
    if not txt or not has_dockerfile_arg(txt, arg_name):
        return default
    try:
        return read_dockerfile_arg(txt, arg_name, label, allow_empty=allow_empty)
    except SystemExit:
        return default


def _read_arg_safe(
    df_path: str, arg_name: str, default: str = "", allow_empty: bool = False
) -> str:
    return _read_arg_from_text(
        _read_text(df_path), arg_name, df_path, default=default, allow_empty=allow_empty
    )


def _parse_all_dockerfile_args(txt: str) -> dict[str, str]:
    args: dict[str, str] = {}
    for line in txt.splitlines():
        m = _ARG_DEF_RE.match(line)
        if not m:
            continue
        name = m.group(1)
        if name in args:
            continue
        try:
            args[name] = read_dockerfile_arg(line, name, allow_empty=True)
        except SystemExit:
            pass
    return args


def _find_heredoc_openers(
    line: str,
    in_single: bool = False,
    in_double: bool = False,
) -> tuple[list[tuple[str, bool]], bool, bool]:
    """Scan a RUN/COPY line for unquoted heredoc openers, ignoring strings and comments."""
    openers: list[tuple[str, bool]] = []
    i = 0
    n = len(line)
    while i < n:
        ch = line[i]
        if in_single:
            if ch == "'":
                in_single = False
            i += 1
            continue
        if in_double:
            if ch == "\\" and i + 1 < n:
                i += 2
                continue
            if ch == '"':
                in_double = False
            i += 1
            continue
        if ch == "\\" and i + 1 < n:
            i += 2
            continue
        if ch == "'":
            in_single = True
            i += 1
            continue
        if ch == '"':
            in_double = True
            i += 1
            continue
        if ch == "#" and (i == 0 or line[i - 1] in " \t;|&("):
            break
        if ch == "<" and i + 1 < n and line[i + 1] == "<":
            if i + 2 < n and line[i + 2] == "<":
                while i < n and line[i] == "<":
                    i += 1
                continue
            hm = _HEREDOC_OPEN_RE.match(line, i)
            if hm:
                strip_tabs = hm.group(1) == "-"
                delim = hm.group(2) or hm.group(3) or hm.group(4)
                if delim:
                    openers.append((delim, strip_tabs))
                i = hm.end()
                continue
            i += 2
            continue
        i += 1
    return openers, in_single, in_double


def split_dockerfile_stages(txt: str) -> tuple[list[str], dict[str, list[str]]]:
    """Split a Dockerfile into preamble lines and lowercase stage_name -> lines."""
    preamble: list[str] = []
    stages: dict[str, list[str]] = {}
    cur_stage: str | None = None
    unnamed_idx = 0
    pending_heredocs: list[tuple[str, bool]] = []
    in_continuation = False
    in_heredoc_instr = False
    in_single = False
    in_double = False

    def append_line(ln: str) -> None:
        if cur_stage is None:
            preamble.append(ln)
        else:
            stages[cur_stage].append(ln)

    for line in txt.splitlines(keepends=True):
        stripped = line.rstrip("\r\n")
        if pending_heredocs:
            append_line(line)
            delim, strip_tabs = pending_heredocs[0]
            candidate = stripped.lstrip("\t") if strip_tabs else stripped
            if candidate == delim:
                pending_heredocs.pop(0)
            continue

        if not in_continuation:
            m = _FROM_RE.match(stripped)
            if m:
                raw_name = m.group(1)
                if raw_name:
                    cur_stage = raw_name.lower()
                else:
                    cur_stage = f"__stage_{unnamed_idx}"
                    unnamed_idx += 1
                stages.setdefault(cur_stage, []).append(line)
                in_heredoc_instr = False
                in_single = False
                in_double = False
                in_continuation = stripped.rstrip(" \t").endswith("\\")
                continue
            in_heredoc_instr = bool(_HEREDOC_INSTR_RE.match(stripped))
            in_single = False
            in_double = False

        append_line(line)

        if in_heredoc_instr and not stripped.lstrip().startswith("#"):
            openers, in_single, in_double = _find_heredoc_openers(
                stripped, in_single=in_single, in_double=in_double
            )
            pending_heredocs.extend(openers)

        if stripped.lstrip().startswith("#"):
            continue
        in_continuation = stripped.rstrip(" \t").endswith("\\")
        if not in_continuation:
            in_heredoc_instr = False
            in_single = False
            in_double = False

    return preamble, stages


def _parse_preamble_sections(
    preamble_lines: list[str],
) -> tuple[dict[str, str], dict[str, list[str]], list[str]]:
    arg_vals: dict[str, str] = {}
    arg_lines: dict[str, list[str]] = {}
    non_arg_lines: list[str] = []
    for line in preamble_lines:
        m = _ARG_DEF_RE.match(line.rstrip("\r\n"))
        if m:
            name = m.group(1)
            arg_lines.setdefault(name, []).append(line)
            if name not in arg_vals:
                try:
                    arg_vals[name] = read_dockerfile_arg(
                        line.rstrip("\r\n"), name, allow_empty=True
                    )
                except SystemExit:
                    arg_vals[name] = m.group(2).strip()
        else:
            non_arg_lines.append(line)
    return arg_vals, arg_lines, non_arg_lines


def _diff_preamble(base_pre: list[str], cand_pre: list[str]) -> tuple[set[str], bool]:
    base_vals, base_arg_lines, base_non_arg = _parse_preamble_sections(base_pre)
    cand_vals, cand_arg_lines, cand_non_arg = _parse_preamble_sections(cand_pre)
    changed_keys = {
        k
        for k in (set(base_vals) | set(cand_vals))
        if base_vals.get(k) != cand_vals.get(k)
        or base_arg_lines.get(k) != cand_arg_lines.get(k)
    }
    return changed_keys, base_non_arg != cand_non_arg


def derive_mooncake_variant_tag_and_alias(
    target: str,
    version: str,
    df_txt: str,
) -> tuple[str, str]:
    """Derive (recommended_tag, alias) for a mirrored-mooncake target from Dockerfile ARGs."""
    ver = version.strip().lstrip("v") or "0.0.0"
    if not target:
        return f"{ver}-cpu", ""
    if target == "cuda":
        img = _read_arg_from_text(df_txt, "CUDA_RUNTIME_IMAGE") or _read_arg_from_text(
            df_txt, "CUDA_BUILDER_IMAGE"
        )
        minor = extract_toolchain_minor_from_image(img, "cuda")
        return (f"{ver}-cuda{minor}" if minor else f"{ver}-cuda"), ""
    if target == "rocm":
        img = _read_arg_from_text(df_txt, "ROCM_RUNTIME_IMAGE") or _read_arg_from_text(
            df_txt, "ROCM_BUILDER_IMAGE"
        )
        minor = extract_toolchain_minor_from_image(img, "rocm")
        return (f"{ver}-rocm{minor}" if minor else f"{ver}-rocm"), ""
    if target == "cann":
        img = _read_arg_from_text(df_txt, "CANN_RUNTIME_IMAGE") or _read_arg_from_text(
            df_txt, "CANN_BUILDER_IMAGE"
        )
        minor = extract_toolchain_minor_from_image(img, "cann")
        soc = (
            extract_cann_soc_from_image(img)
            or _read_arg_from_text(df_txt, "ASCEND_SOC", allow_empty=True).lower()
            or _read_arg_from_text(df_txt, "SOC", allow_empty=True).lower()
        )
        if minor and soc:
            alias = f"{ver}-cann{minor}-a2" if soc == "910b" else ""
            return f"{ver}-cann{minor}-{soc}", alias
        if minor:
            return f"{ver}-cann{minor}", ""
        return f"{ver}-cann", ""
    return f"{ver}-{target_slug(target)}", ""


def current_default_tag(pack_name: str, target: str, root: str) -> str:
    """Return the currently promoted default image tag from value.go or values.yaml."""
    if pack_name == "llm-router":
        return _image_tag(_extract_value_go_image(root, "ModelDeploymentRouterImage"))
    if pack_name == "mirrored-modelexpress-server":
        return _image_tag(
            _extract_value_go_image(root, "ModelDeploymentModelExpressServerImage")
        )
    if pack_name == "mirrored-mooncake":
        if not target:
            return _image_tag(_extract_value_go_image(root, "KVCacheBackendImage"))
        return ""
    if pack_name == "model-transfer":
        vendor_meta = MODEL_TRANSFER_VENDOR_META.get(target)
        if not vendor_meta:
            return ""
        mt_imgs = _extract_values_yaml_mt_images(root)
        return _image_tag(mt_imgs.get(vendor_meta[0], ""))
    return ""


def _version_sort_key(ver: str) -> list[tuple[int, int, str]]:
    parts = re.findall(r"\d+|[a-zA-Z]+", ver.lstrip("v"))
    key: list[tuple[int, int, str]] = []
    for p in parts:
        if p.isdigit():
            key.append((0, int(p), ""))
        else:
            key.append((1, 0, p.lower()))
    return key


def is_tag_newer(cand_tag: str, cur_tag: str) -> bool:
    """Return True when cand_tag is strictly newer than cur_tag."""
    cand = cand_tag.strip()
    cur = cur_tag.strip()
    if not cand:
        return False
    if not cur:
        return True
    if cand == cur:
        return False
    cand_sv = parse_semver_tag(cand)
    cur_sv = parse_semver_tag(cur)
    if cand_sv and cur_sv and cand_sv[0] == cur_sv[0]:
        if cand_sv[1] != cur_sv[1]:
            return cand_sv[1] > cur_sv[1]
        return _version_sort_key(cand_sv[2]) > _version_sort_key(cur_sv[2])
    cand_head = cand.split("-", 1)[0]
    cur_head = cur.split("-", 1)[0]
    return _version_sort_key(cand_head) > _version_sort_key(cur_head)


def _rewrite_mt_vendor_suffix(bumped: str, vendor_prefix: str, toolchain_minor: str) -> str:
    if not toolchain_minor:
        return bumped
    cand_minor_t = _parse_minor_tuple(toolchain_minor)
    if cand_minor_t is None:
        return bumped
    m_cur = re.search(rf"{re.escape(vendor_prefix)}(\d+\.\d+)", bumped)
    if m_cur:
        cur_minor_t = _parse_minor_tuple(m_cur.group(1))
        if cur_minor_t is not None and cand_minor_t > cur_minor_t:
            return (
                bumped[: m_cur.start()]
                + f"{vendor_prefix}{toolchain_minor}"
                + bumped[m_cur.end() :]
            )
        return bumped
    return re.sub(
        rf"{re.escape(vendor_prefix)}\b",
        f"{vendor_prefix}{toolchain_minor}",
        bumped,
        count=1,
    )


def _recommended_tag_and_alias_for(
    pack_name: str,
    target: str,
    root: str,
    bump_level: str = "patch",
    override_versions: dict[str, str] | None = None,
    override_toolchain_minor: str = "",
) -> tuple[str, str]:
    overrides = override_versions or {}
    df_path = os.path.join(root, "pack", pack_name, "Dockerfile")

    if pack_name == "llm-router":
        cur_img = _extract_value_go_image(root, "ModelDeploymentRouterImage")
        cur_tag = _image_tag(cur_img)
        return _bump_semver(cur_tag, bump_level, "v0.1.0"), ""

    if pack_name == "mirrored-mooncake":
        df_txt = _read_text(df_path)
        ver = (
            overrides.get("mooncake")
            or _read_arg_from_text(df_txt, "MOONCAKE_VERSION", df_path, "")
            or "0.0.0"
        )
        return derive_mooncake_variant_tag_and_alias(target, ver, df_txt)

    if pack_name == "mirrored-modelexpress-server":
        ver = (
            overrides.get("modelexpress")
            or _read_arg_safe(df_path, "MODELEXPRESS_VERSION", "")
            or "v0.1.0"
        )
        return ver, ""

    if pack_name == "model-transfer":
        mt_imgs = _extract_values_yaml_mt_images(root)
        vendor_key, img_arg, vendor_prefix = MODEL_TRANSFER_VENDOR_META.get(
            target, ("", "", "")
        )
        cur_img = mt_imgs.get(vendor_key, "")
        cur_tag = _image_tag(cur_img)
        toolchain_minor = override_toolchain_minor.strip()
        if not toolchain_minor and img_arg:
            runtime_img = _read_arg_safe(df_path, img_arg, "")
            toolchain_minor = extract_toolchain_minor_from_image(
                runtime_img, vendor_prefix
            )
        if cur_tag:
            bumped = _bump_semver(cur_tag, bump_level, "")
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

    return "dev", ""


def _recommended_tag_for(
    pack_name: str,
    target: str,
    root: str,
    override_versions: dict[str, str] | None = None,
    bump_level: str = "patch",
) -> str:
    tag, _ = _recommended_tag_and_alias_for(
        pack_name,
        target,
        root,
        bump_level=bump_level,
        override_versions=override_versions,
    )
    return tag


def _make_entry(
    pack_name: str,
    target: str,
    root: str,
    reason: str,
    bump_level: str,
    override_versions: dict[str, str] | None = None,
    override_toolchain_minor: str = "",
) -> dict[str, str]:
    meta = PACK_BASE_IMAGE_MAP[pack_name]
    wf_repo = meta["workflow_repository"]
    tag, alias = _recommended_tag_and_alias_for(
        pack_name,
        target,
        root,
        bump_level=bump_level,
        override_versions=override_versions,
        override_toolchain_minor=override_toolchain_minor,
    )
    entry: dict[str, str] = {
        "repository": meta["repository"],
        "target": target,
        "recommended_tag": tag,
        "bump_level": bump_level,
        "reason": reason,
        "command": format_workflow_command(wf_repo, tag, target, alias=alias),
    }
    if alias:
        entry["alias"] = alias
    return entry


def _collect_pack_files(root: str, pack_name: str) -> dict[str, bytes]:
    pack_dir = os.path.join(root, "pack", pack_name)
    out: dict[str, bytes] = {}
    if not os.path.isdir(pack_dir):
        return out
    for cur, dirs, files in os.walk(pack_dir, followlinks=False):
        dirs[:] = sorted(d for d in dirs if d != ".git")
        for fn in sorted(files):
            fp = os.path.join(cur, fn)
            if os.path.islink(fp) or not os.path.isfile(fp):
                continue
            rel = os.path.relpath(fp, root).replace(os.sep, "/")
            with open(fp, "rb") as f:
                out[rel] = f.read()
    return out


def _changed_args_summary(base_df: str, cand_df: str) -> list[str]:
    base_args = _parse_all_dockerfile_args(base_df)
    cand_args = _parse_all_dockerfile_args(cand_df)
    changed: list[str] = []
    for k in sorted(set(base_args) | set(cand_args)):
        if base_args.get(k) != cand_args.get(k):
            if k in cand_args:
                val = cand_args[k]
                changed.append(f'{k}=""' if val == "" else f"{k}={val}")
            else:
                changed.append(f"{k} removed")
    return changed


def _infer_model_transfer_targets(
    changed_files: list[str],
    base_df: str,
    cand_df: str,
) -> list[str]:
    targets: set[str] = set()
    df_rel = "pack/model-transfer/Dockerfile"
    for rel in changed_files:
        if rel.startswith("pack/model-transfer/patches/hixl/"):
            targets.add("cann")
        elif rel != df_rel:
            return ["cuda", "rocm", "cann"]

    if df_rel in changed_files:
        base_pre, base_stages = split_dockerfile_stages(base_df)
        cand_pre, cand_stages = split_dockerfile_stages(cand_df)

        changed_pre_args, pre_non_arg_changed = _diff_preamble(base_pre, cand_pre)
        if pre_non_arg_changed:
            return ["cuda", "rocm", "cann"]
        for k in changed_pre_args:
            mapped = MODEL_TRANSFER_PREAMBLE_ARG_TARGETS.get(k)
            if not mapped:
                return ["cuda", "rocm", "cann"]
            targets.update(mapped)

        for stage_name in sorted(set(base_stages) | set(cand_stages)):
            if base_stages.get(stage_name) != cand_stages.get(stage_name):
                mapped = MODEL_TRANSFER_STAGE_TARGETS.get(stage_name)
                if not mapped:
                    return ["cuda", "rocm", "cann"]
                targets.update(mapped)

    ordered = [t for t in ("cuda", "rocm", "cann") if t in targets]
    return ordered or ["cuda", "rocm", "cann"]


def _infer_mooncake_targets(
    changed_files: list[str],
    base_df: str,
    cand_df: str,
) -> list[str]:
    targets: set[str] = set()
    df_rel = "pack/mirrored-mooncake/Dockerfile"
    for rel in changed_files:
        if rel != df_rel:
            return list(MOONCAKE_ALL_TARGETS)

    if df_rel in changed_files:
        base_pre, base_stages = split_dockerfile_stages(base_df)
        cand_pre, cand_stages = split_dockerfile_stages(cand_df)

        changed_pre_args, pre_non_arg_changed = _diff_preamble(base_pre, cand_pre)
        if pre_non_arg_changed:
            return list(MOONCAKE_ALL_TARGETS)
        for k in changed_pre_args:
            if k in ("BUILDER_IMAGE", "RUNTIME_IMAGE", "EFA_INSTALLER_VERSION"):
                targets.add("")
            elif k.startswith("CUDA_"):
                targets.add("cuda")
            elif k.startswith("ROCM_"):
                targets.add("rocm")
            elif k.startswith("CANN_") or k == "ASCEND_TRANSPORT":
                targets.add("cann")
            else:
                return list(MOONCAKE_ALL_TARGETS)

        for stage_name in sorted(set(base_stages) | set(cand_stages)):
            if base_stages.get(stage_name) != cand_stages.get(stage_name):
                mapped = MOONCAKE_STAGE_TARGETS.get(stage_name)
                if not mapped:
                    return list(MOONCAKE_ALL_TARGETS)
                targets.update(mapped)

    ordered = [t for t in MOONCAKE_ALL_TARGETS if t in targets]
    return ordered or list(MOONCAKE_ALL_TARGETS)


def infer_pack_targets(
    pack_name: str,
    changed_files: list[str],
    base_df: str,
    cand_df: str,
) -> list[str]:
    """Infer affected Base Image workflow targets for a pack/<dir>/ diff."""
    if pack_name == "model-transfer":
        return _infer_model_transfer_targets(changed_files, base_df, cand_df)
    if pack_name == "mirrored-mooncake":
        return _infer_mooncake_targets(changed_files, base_df, cand_df)
    return [""]


def _file_owned_by_mt_target(rel: str, target: str) -> bool:
    if rel.startswith("pack/model-transfer/patches/hixl/"):
        return target == "cann"
    return True


def _classify_composite_bump_from_diff(
    pack_name: str,
    target: str,
    base_files: dict[str, bytes],
    cand_files: dict[str, bytes],
    base_df: str,
    cand_df: str,
) -> tuple[str, list[str]]:
    base_args = _parse_all_dockerfile_args(base_df)
    cand_args = _parse_all_dockerfile_args(cand_df)
    triggers: list[str] = []

    if pack_name == "llm-router":
        for k in LLM_ROUTER_MINOR_VERSION_ARGS:
            if k in base_args and k in cand_args:
                if major_or_minor_increased(base_args[k], cand_args[k], is_image=False):
                    triggers.append(f"{k} {base_args[k]} -> {cand_args[k]}")
        for k in sorted(set(cand_args) - set(base_args)):
            if k.endswith("_VERSION"):
                triggers.append(f"added {k}={cand_args[k]}")
        for k in sorted(set(base_args) - set(cand_args)):
            if k.endswith("_VERSION"):
                triggers.append(f"removed {k}")
        for rel in sorted(set(cand_files) - set(base_files)):
            triggers.append(f"added {rel}")
        for rel in sorted(set(base_files) - set(cand_files)):
            triggers.append(f"removed {rel}")
    elif pack_name == "model-transfer":
        for k in MODEL_TRANSFER_TARGET_VERSION_ARGS.get(target, ()):
            if k in base_args and k in cand_args:
                if major_or_minor_increased(base_args[k], cand_args[k], is_image=False):
                    triggers.append(f"{k} {base_args[k]} -> {cand_args[k]}")
        for k in MODEL_TRANSFER_TARGET_IMAGE_ARGS.get(target, ()):
            if k in base_args and k in cand_args:
                if major_or_minor_increased(base_args[k], cand_args[k], is_image=True):
                    old_mm = parse_major_minor(base_args[k], is_image=True)
                    new_mm = parse_major_minor(cand_args[k], is_image=True)
                    assert old_mm is not None and new_mm is not None
                    triggers.append(
                        f"{k} {old_mm[0]}.{old_mm[1]} -> {new_mm[0]}.{new_mm[1]}"
                    )
        for rel in sorted(set(cand_files) - set(base_files)):
            if _file_owned_by_mt_target(rel, target):
                triggers.append(f"added {rel}")
        for rel in sorted(set(base_files) - set(cand_files)):
            if _file_owned_by_mt_target(rel, target):
                triggers.append(f"removed {rel}")

    if triggers:
        return "minor", triggers
    return "patch", []


def _format_diff_reason(
    pack_name: str,
    bump_level: str,
    triggers: list[str],
    change_summary: str,
) -> str:
    if bump_level == "upstream":
        return f"upstream release: {change_summary}"
    if triggers:
        return f"{bump_level} bump ({', '.join(triggers)}): {change_summary}"
    return f"{bump_level} bump: {change_summary}"


def recommend_from_diff(
    baseline_dir: str,
    candidate_dir: str,
    domain: str | None = None,
) -> list[dict[str, str]]:
    """Compute required Base Image builds for modified pack/<dir>/ trees."""
    builds: list[dict[str, str]] = []
    for pack_name, meta in sorted(PACK_BASE_IMAGE_MAP.items()):
        if domain and meta["domain"] != domain:
            continue
        base_files = _collect_pack_files(baseline_dir, pack_name)
        cand_files = _collect_pack_files(candidate_dir, pack_name)
        changed_files = sorted(
            rel
            for rel in (set(base_files) | set(cand_files))
            if base_files.get(rel) != cand_files.get(rel)
        )
        if not changed_files:
            continue

        df_rel = f"pack/{pack_name}/Dockerfile"
        base_df = base_files.get(df_rel, b"").decode("utf-8", errors="replace")
        cand_df = cand_files.get(df_rel, b"").decode("utf-8", errors="replace")
        arg_changes = _changed_args_summary(base_df, cand_df) if df_rel in changed_files else []

        reason_parts: list[str] = []
        if arg_changes:
            reason_parts.append(f"{df_rel} ({', '.join(arg_changes)})")
        elif df_rel in changed_files:
            reason_parts.append(df_rel)
        other_files = [rel for rel in changed_files if rel != df_rel]
        if other_files:
            shown = other_files[:4]
            extra = f" (+{len(other_files) - 4} more)" if len(other_files) > 4 else ""
            reason_parts.append(", ".join(shown) + extra)
        change_summary = "Modified " + "; ".join(reason_parts)

        targets = infer_pack_targets(pack_name, changed_files, base_df, cand_df)

        for target in targets:
            if meta["versioning"] == "upstream":
                bump_level = "upstream"
                triggers: list[str] = []
            else:
                bump_level, triggers = _classify_composite_bump_from_diff(
                    pack_name, target, base_files, cand_files, base_df, cand_df
                )
            reason = _format_diff_reason(pack_name, bump_level, triggers, change_summary)
            builds.append(_make_entry(pack_name, target, candidate_dir, reason, bump_level))

    builds.sort(key=lambda item: (item["repository"], item["target"]))
    return builds


def _default_mt_minor_from_tag(cur_tag: str, vendor_prefix: str) -> str:
    m = re.search(rf"{re.escape(vendor_prefix)}(\d+\.\d+)", cur_tag)
    return m.group(1) if m else ""


def recommend_for_preflight(
    repo_root: str,
    domain: str,
    stage: str,
    drifts: dict[str, bool],
    target_versions: dict[str, str] | None = None,
    *,
    baseline_versions: dict[str, str] | None = None,
    planned_toolchain: dict[str, Any] | None = None,
) -> list[dict[str, str]]:
    """Compute Stage A Base Image build recommendations during preflight."""
    if stage != "recipe_sync":
        return []
    versions = target_versions or {}
    base_vers = baseline_versions or {}
    planned = planned_toolchain or {}
    builds: list[dict[str, str]] = []

    if domain == "router":
        drifted = [
            uid
            for uid in ("llm-d-router", "vllm-router", "sgl-router")
            if drifts.get(uid)
        ]
        if drifted:
            df_path = os.path.join(repo_root, "pack", "llm-router", "Dockerfile")
            df_txt = _read_text(df_path)
            uid_to_arg = {
                "llm-d-router": "LLMD_ROUTER_VERSION",
                "vllm-router": "VLLM_ROUTER_VERSION",
                "sgl-router": "SGL_ROUTER_VERSION",
            }
            minor_triggers: list[str] = []
            for uid in drifted:
                arg_name = uid_to_arg[uid]
                base_v = base_vers.get(uid) or _read_arg_from_text(df_txt, arg_name, df_path)
                cand_v = versions.get(uid, "")
                if base_v and cand_v and major_or_minor_increased(base_v, cand_v, is_image=False):
                    minor_triggers.append(f"{arg_name} {base_v} -> {cand_v}")

            rec_go = str(
                planned.get("recommended_go_version_arg")
                or versions.get("recommended_go_version_arg")
                or ""
            ).strip()
            base_go = base_vers.get("go_version") or _read_arg_from_text(
                df_txt, "GO_VERSION", df_path
            )
            if rec_go and base_go and major_or_minor_increased(base_go, rec_go, is_image=False):
                minor_triggers.append(f"GO_VERSION {base_go} -> {rec_go}")

            for tc_key, tc_arg in (
                ("rust_version", "RUST_VERSION"),
                ("ubuntu_version", "UBUNTU_VERSION"),
            ):
                rec_tc = str(planned.get(tc_key) or "").strip()
                base_tc = base_vers.get(tc_key) or _read_arg_from_text(df_txt, tc_arg, df_path)
                if rec_tc and base_tc and major_or_minor_increased(base_tc, rec_tc, is_image=False):
                    minor_triggers.append(f"{tc_arg} {base_tc} -> {rec_tc}")

            retire_0001 = bool(planned.get("retire_0001_epd_routing"))
            retire_0004 = bool(planned.get("retire_0004_discovery_readiness"))
            if drifts.get("vllm-router"):
                p0001 = os.path.join(
                    repo_root,
                    "pack",
                    "llm-router",
                    "patches",
                    "vllm-router",
                    "0001-epd-routing.patch",
                )
                p0004 = os.path.join(
                    repo_root,
                    "pack",
                    "llm-router",
                    "patches",
                    "vllm-router",
                    "0004-discovery-readiness-and-deselect-removal.patch",
                )
                if retire_0001 and os.path.isfile(p0001):
                    minor_triggers.append("removed 0001-epd-routing.patch")
                if retire_0004 and os.path.isfile(p0004):
                    minor_triggers.append(
                        "removed 0004-discovery-readiness-and-deselect-removal.patch"
                    )

            for retired in planned.get("retired_patches") or ():
                if isinstance(retired, str) and retired.strip():
                    minor_triggers.append(f"removed {retired.strip()}")
            for added in planned.get("added_patches") or ():
                if isinstance(added, str) and added.strip():
                    minor_triggers.append(f"added {added.strip()}")

            bump_level = "minor" if minor_triggers else "patch"
            detail = ", ".join(
                f"{uid}={versions[uid]}" if versions.get(uid) else uid
                for uid in drifted
            )
            base_desc = f"Stage A recipe sync for pack/llm-router/Dockerfile ({detail})"
            reason = _format_diff_reason("llm-router", bump_level, minor_triggers, base_desc)
            builds.append(
                _make_entry(
                    "llm-router",
                    "",
                    repo_root,
                    reason,
                    bump_level,
                    override_versions=versions,
                )
            )
    elif domain == "kv-transfer":
        if drifts.get("mooncake"):
            mc_ver = versions.get("mooncake", "")
            detail = f"MOONCAKE_VERSION={mc_ver}" if mc_ver else "mooncake"
            for mc_target in MOONCAKE_ALL_TARGETS:
                target_desc = f" target {mc_target}" if mc_target else ""
                reason = (
                    f"upstream release: Stage A recipe sync for "
                    f"pack/mirrored-mooncake/Dockerfile{target_desc} ({detail})"
                )
                builds.append(
                    _make_entry(
                        "mirrored-mooncake",
                        mc_target,
                        repo_root,
                        reason,
                        "upstream",
                        override_versions=versions,
                    )
                )

        mt_df_path = os.path.join(repo_root, "pack", "model-transfer", "Dockerfile")
        mt_df_txt = _read_text(mt_df_path)
        mt_imgs = _extract_values_yaml_mt_images(repo_root)

        base_ubuntu = base_vers.get("ubuntu_image") or _read_arg_from_text(
            mt_df_txt, "UBUNTU_IMAGE", mt_df_path
        )
        planned_ubuntu = str(planned.get("ubuntu_image") or "").strip()
        shared_mt_triggers: list[str] = []
        if (
            planned_ubuntu
            and base_ubuntu
            and major_or_minor_increased(base_ubuntu, planned_ubuntu, is_image=True)
        ):
            old_mm = parse_major_minor(base_ubuntu, is_image=True)
            new_mm = parse_major_minor(planned_ubuntu, is_image=True)
            assert old_mm is not None and new_mm is not None
            shared_mt_triggers.append(
                f"UBUNTU_IMAGE {old_mm[0]}.{old_mm[1]} -> {new_mm[0]}.{new_mm[1]}"
            )

        mt_targets: list[tuple[str, list[str], list[str], str]] = []

        if drifts.get("nixl-pypi"):
            cuda_reasons = [
                f"NIXL_VERSION={versions['nixl-pypi']}"
                if versions.get("nixl-pypi")
                else "nixl-pypi"
            ]
            cuda_triggers = list(shared_mt_triggers)
            base_nixl = base_vers.get("nixl-pypi") or _read_arg_from_text(
                mt_df_txt, "NIXL_VERSION", mt_df_path
            )
            if (
                base_nixl
                and versions.get("nixl-pypi")
                and major_or_minor_increased(base_nixl, versions["nixl-pypi"], is_image=False)
            ):
                cuda_triggers.append(f"NIXL_VERSION {base_nixl} -> {versions['nixl-pypi']}")
            df_cuda_minor = extract_toolchain_minor_from_image(
                _read_arg_from_text(mt_df_txt, "CUDA_RUNTIME_IMAGE", mt_df_path), "cuda"
            )
            planned_cuda_minor = normalize_cann_minor(
                str(planned.get("cuda_minor") or "")
            ) or extract_toolchain_minor_from_image(
                str(planned.get("cuda_runtime_image") or ""), "cuda"
            )
            eff_cuda_minor = planned_cuda_minor or df_cuda_minor
            cur_cuda_minor = _default_mt_minor_from_tag(
                _image_tag(mt_imgs.get("nvidia", "")), "cuda"
            )
            base_cuda_minor = base_vers.get("cuda_minor") or cur_cuda_minor or df_cuda_minor
            if (
                eff_cuda_minor
                and base_cuda_minor
                and (_parse_minor_tuple(eff_cuda_minor) or (0, 0))
                > (_parse_minor_tuple(base_cuda_minor) or (0, 0))
            ):
                cuda_triggers.append(
                    f"CUDA_RUNTIME_IMAGE {base_cuda_minor} -> {eff_cuda_minor}"
                )
            mt_targets.append(("cuda", cuda_reasons, cuda_triggers, planned_cuda_minor))

        rocm_reasons: list[str] = []
        if drifts.get("nixl-rocm") or drifts.get("nixl-pypi"):
            rocm_reasons.append(
                f"NIXL_ROCM_REF={versions['nixl-rocm']}"
                if versions.get("nixl-rocm")
                else "nixl-rocm"
            )
        if drifts.get("ucx-rocm"):
            rocm_reasons.append(
                f"NIXL_ROCM_UCX_REF={versions['ucx-rocm']}"
                if versions.get("ucx-rocm")
                else "ucx-rocm"
            )
        if rocm_reasons:
            rocm_triggers = list(shared_mt_triggers)
            base_nixl_rocm_ver = base_vers.get("nixl-rocm-version") or _read_arg_from_text(
                mt_df_txt, "NIXL_ROCM_VERSION", mt_df_path
            )
            base_nixl_rocm_ref = base_vers.get("nixl-rocm") or _read_arg_from_text(
                mt_df_txt, "NIXL_ROCM_REF", mt_df_path
            )
            base_ucx_rocm_ref = base_vers.get("ucx-rocm") or _read_arg_from_text(
                mt_df_txt, "NIXL_ROCM_UCX_REF", mt_df_path
            )
            if (
                base_nixl_rocm_ver
                and versions.get("nixl-pypi")
                and major_or_minor_increased(
                    base_nixl_rocm_ver, versions["nixl-pypi"], is_image=False
                )
            ):
                rocm_triggers.append(
                    f"NIXL_ROCM_VERSION {base_nixl_rocm_ver} -> {versions['nixl-pypi']}"
                )
            elif (
                base_nixl_rocm_ref
                and versions.get("nixl-rocm")
                and major_or_minor_increased(
                    base_nixl_rocm_ref, versions["nixl-rocm"], is_image=False
                )
            ):
                rocm_triggers.append(
                    f"NIXL_ROCM_REF {base_nixl_rocm_ref} -> {versions['nixl-rocm']}"
                )
            if (
                base_ucx_rocm_ref
                and versions.get("ucx-rocm")
                and major_or_minor_increased(
                    base_ucx_rocm_ref, versions["ucx-rocm"], is_image=False
                )
            ):
                rocm_triggers.append(
                    f"NIXL_ROCM_UCX_REF {base_ucx_rocm_ref} -> {versions['ucx-rocm']}"
                )
            df_rocm_minor = extract_toolchain_minor_from_image(
                _read_arg_from_text(mt_df_txt, "ROCM_RUNTIME_IMAGE", mt_df_path), "rocm"
            )
            planned_rocm_minor = normalize_cann_minor(
                str(planned.get("rocm_minor") or "")
            ) or extract_toolchain_minor_from_image(
                str(planned.get("rocm_runtime_image") or ""), "rocm"
            )
            eff_rocm_minor = planned_rocm_minor or df_rocm_minor
            cur_rocm_minor = _default_mt_minor_from_tag(
                _image_tag(mt_imgs.get("amd", "")), "rocm"
            )
            base_rocm_minor = base_vers.get("rocm_minor") or cur_rocm_minor or df_rocm_minor
            if (
                eff_rocm_minor
                and base_rocm_minor
                and (_parse_minor_tuple(eff_rocm_minor) or (0, 0))
                > (_parse_minor_tuple(base_rocm_minor) or (0, 0))
            ):
                rocm_triggers.append(
                    f"ROCM_RUNTIME_IMAGE {base_rocm_minor} -> {eff_rocm_minor}"
                )
            mt_targets.append(("rocm", rocm_reasons, rocm_triggers, planned_rocm_minor))

        cann_reasons: list[str] = []
        if drifts.get("hixl"):
            cann_reasons.append(
                f"HIXL_COMMIT={versions['hixl']}" if versions.get("hixl") else "hixl"
            )
        if drifts.get("gpustack-runner"):
            cann_reasons.append("gpustack-runner HIXL patch parity")
        if cann_reasons:
            cann_triggers = list(shared_mt_triggers)
            df_cann_minor = extract_cann_minor_from_image(
                _read_arg_from_text(mt_df_txt, "CANN_RUNTIME_IMAGE", mt_df_path)
            )
            planned_cann_minor = normalize_cann_minor(
                str(
                    planned.get("runner_cann_minor")
                    or versions.get("runner_cann_minor")
                    or ""
                )
            )
            cur_cann_minor = _default_mt_minor_from_tag(
                _image_tag(mt_imgs.get("ascend", "")), "cann"
            )
            base_cann_minor = base_vers.get("cann_minor") or df_cann_minor
            eff_cann_minor = planned_cann_minor or df_cann_minor

            if (
                planned_cann_minor
                and base_cann_minor
                and (_parse_minor_tuple(planned_cann_minor) or (0, 0))
                > (_parse_minor_tuple(base_cann_minor) or (0, 0))
            ):
                cann_triggers.append(
                    f"CANN_RUNTIME_IMAGE {base_cann_minor} -> {planned_cann_minor}"
                )
            elif (
                eff_cann_minor
                and cur_cann_minor
                and (_parse_minor_tuple(eff_cann_minor) or (0, 0))
                > (_parse_minor_tuple(cur_cann_minor) or (0, 0))
            ):
                cann_triggers.append(
                    f"CANN_RUNTIME_IMAGE {cur_cann_minor} -> {eff_cann_minor}"
                )
            mt_targets.append(("cann", cann_reasons, cann_triggers, planned_cann_minor))

        for target, reasons, triggers, tc_override in mt_targets:
            bump_level = "minor" if triggers else "patch"
            base_desc = (
                f"Stage A recipe sync for pack/model-transfer/Dockerfile "
                f"target {target} ({', '.join(reasons)})"
            )
            reason = _format_diff_reason("model-transfer", bump_level, triggers, base_desc)
            builds.append(
                _make_entry(
                    "model-transfer",
                    target,
                    repo_root,
                    reason,
                    bump_level,
                    override_versions=versions,
                    override_toolchain_minor=tc_override,
                )
            )

        if drifts.get("modelexpress"):
            mx_ver = versions.get("modelexpress", "")
            detail = f"MODELEXPRESS_VERSION={mx_ver}" if mx_ver else "modelexpress"
            reason = (
                f"upstream release: Stage A recipe sync for "
                f"pack/mirrored-modelexpress-server/Dockerfile ({detail})"
            )
            builds.append(
                _make_entry(
                    "mirrored-modelexpress-server",
                    "",
                    repo_root,
                    reason,
                    "upstream",
                    override_versions=versions,
                )
            )

    builds.sort(key=lambda item: (item["repository"], item["target"]))
    return builds


def _validate_command(
    cmd: str,
    wf_repo: str,
    tag: str,
    target: str,
    alias: str = "",
) -> str | None:
    try:
        tokens = shlex.split(cmd)
    except ValueError as exc:
        return f"command is not valid shell syntax: {exc}"
    if len(tokens) < 4 or tokens[:4] != ["gh", "workflow", "run", WORKFLOW_NAME]:
        return f'command must invoke `gh workflow run "{WORKFLOW_NAME}" ...`, got {cmd!r}'
    inputs: dict[str, str] = {}
    i = 4
    while i < len(tokens):
        tok = tokens[i]
        if tok in ("-f", "--raw-field", "-F", "--field"):
            if i + 1 >= len(tokens) or "=" not in tokens[i + 1]:
                return f"malformed {tok} input in command: {cmd!r}"
            k, v = tokens[i + 1].split("=", 1)
            inputs[k] = v
            i += 2
            continue
        i += 1
    if inputs.get("repository") != wf_repo:
        return f"command repository input ({inputs.get('repository')!r}) != expected {wf_repo!r}"
    if inputs.get("tag") != tag:
        return f"command tag input ({inputs.get('tag')!r}) != recommended_tag {tag!r}"
    if target:
        if inputs.get("target") != target:
            return f"command target input ({inputs.get('target')!r}) != expected {target!r}"
    else:
        if inputs.get("target", "") != "":
            return f"command must not set non-empty target input for default-stage build (got {inputs.get('target')!r})"
    if alias:
        if inputs.get("alias") != alias:
            return f"command alias input ({inputs.get('alias')!r}) != expected alias {alias!r}"
    else:
        if inputs.get("alias", "") != "":
            return f"command must not set non-empty alias input when alias is empty (got {inputs.get('alias')!r})"
    return None


def validate_proposal_builds(
    baseline_dir: str,
    candidate_dir: str,
    proposal_path: str,
    domain: str,
) -> list[dict[str, str]]:
    """Validate proposal base_image_builds against modified pack/* files."""
    expected = recommend_from_diff(baseline_dir, candidate_dir, domain=domain)
    if not os.path.isfile(proposal_path):
        raise SystemExit(f"FAIL: missing proposal artifact: {proposal_path}")
    with open(proposal_path, "r", encoding="utf-8") as f:
        prop = json.load(f)
    if not isinstance(prop, dict):
        raise SystemExit(f"FAIL: {proposal_path} must be a JSON object")

    raw_builds = prop.get("base_image_builds")
    if raw_builds is None:
        if expected:
            missing_desc = ", ".join(
                f"{b['repository']}(target={b['target'] or 'default'})" for b in expected
            )
            raise SystemExit(
                f"FAIL: {proposal_path} missing base_image_builds for modified pack/* files; "
                f"required: {missing_desc}"
            )
        return expected

    if not isinstance(raw_builds, list):
        raise SystemExit(f"FAIL: {proposal_path} base_image_builds must be a JSON array")

    if not expected:
        if raw_builds:
            raise SystemExit(
                f"FAIL: {proposal_path} base_image_builds must be empty when no mapped pack/* files changed"
            )
        return expected

    expected_by_key = {(b["repository"], b["target"]): b for b in expected}
    seen_keys: set[tuple[str, str]] = set()
    for idx, item in enumerate(raw_builds):
        if not isinstance(item, dict):
            raise SystemExit(
                f"FAIL: {proposal_path} base_image_builds[{idx}] must be a JSON object"
            )
        repo = item.get("repository")
        target = item.get("target")
        tag = item.get("recommended_tag")
        bump_level = item.get("bump_level")
        raw_alias = item.get("alias")
        reason = item.get("reason")
        cmd = item.get("command")

        if not isinstance(repo, str) or repo not in REPO_TO_WORKFLOW_REPO:
            raise SystemExit(
                f"FAIL: {proposal_path} base_image_builds[{idx}].repository ({repo!r}) "
                f"must be one of {sorted(REPO_TO_WORKFLOW_REPO)}"
            )
        wf_repo = REPO_TO_WORKFLOW_REPO[repo]
        valid_targets = WORKFLOW_REPO_TO_VALID_TARGETS[wf_repo]
        if not isinstance(target, str) or target not in valid_targets:
            raise SystemExit(
                f"FAIL: {proposal_path} base_image_builds[{idx}].target ({target!r}) "
                f"for {repo} must be one of {list(valid_targets)}"
            )
        if not isinstance(tag, str) or not tag.strip():
            raise SystemExit(
                f"FAIL: {proposal_path} base_image_builds[{idx}].recommended_tag must be a non-empty string"
            )
        tag = tag.strip()
        if not SLICE_IDENTIFIER_RE.fullmatch(tag):
            raise SystemExit(
                f"FAIL: {proposal_path} base_image_builds[{idx}].recommended_tag ({tag!r}) "
                f"must match {SLICE_IDENTIFIER_RE.pattern}"
            )
        if target:
            slug = target_slug(target)
            if slug not in tag:
                raise SystemExit(
                    f"FAIL: {proposal_path} base_image_builds[{idx}].recommended_tag ({tag!r}) "
                    f"must contain target slug {slug!r} per .github/workflows/base-image.yml"
                )
        if not isinstance(bump_level, str) or bump_level not in VALID_BUMP_LEVELS:
            raise SystemExit(
                f"FAIL: {proposal_path} base_image_builds[{idx}].bump_level ({bump_level!r}) "
                f"must be one of {list(VALID_BUMP_LEVELS)}"
            )
        if raw_alias is not None and not isinstance(raw_alias, str):
            raise SystemExit(
                f"FAIL: {proposal_path} base_image_builds[{idx}].alias must be a string when present"
            )
        got_alias = (raw_alias or "").strip()
        if got_alias:
            if not SLICE_IDENTIFIER_RE.fullmatch(got_alias):
                raise SystemExit(
                    f"FAIL: {proposal_path} base_image_builds[{idx}].alias ({got_alias!r}) "
                    f"must match {SLICE_IDENTIFIER_RE.pattern}"
                )
            if target:
                slug = target_slug(target)
                if slug not in got_alias:
                    raise SystemExit(
                        f"FAIL: {proposal_path} base_image_builds[{idx}].alias ({got_alias!r}) "
                        f"must contain target slug {slug!r} per .github/workflows/base-image.yml"
                    )
        if not isinstance(reason, str) or not reason.strip():
            raise SystemExit(
                f"FAIL: {proposal_path} base_image_builds[{idx}].reason must be a non-empty string"
            )
        if not isinstance(cmd, str) or not cmd.strip():
            raise SystemExit(
                f"FAIL: {proposal_path} base_image_builds[{idx}].command must be a non-empty string"
            )

        key = (repo, target)
        if key in seen_keys:
            raise SystemExit(
                f"FAIL: {proposal_path} base_image_builds has duplicate entry for {repo} target={target!r}"
            )
        seen_keys.add(key)

        exp = expected_by_key.get(key)
        if exp is not None:
            exp_bump = exp["bump_level"]
            exp_tag = exp["recommended_tag"]
            exp_alias = exp.get("alias", "")

            if exp_bump == "upstream":
                if bump_level != "upstream":
                    raise SystemExit(
                        f"FAIL: {proposal_path} base_image_builds[{idx}].bump_level ({bump_level!r}) "
                        f"must be 'upstream' for {repo}"
                    )
                if tag != exp_tag:
                    raise SystemExit(
                        f"FAIL: {proposal_path} base_image_builds[{idx}].recommended_tag ({tag!r}) "
                        f"!= expected upstream tag {exp_tag!r}"
                    )
            else:
                if bump_level not in COMPOSITE_BUMP_RANK:
                    raise SystemExit(
                        f"FAIL: {proposal_path} base_image_builds[{idx}].bump_level ({bump_level!r}) "
                        f"must be one of ['patch', 'minor', 'major'] for composite image {repo}"
                    )
                if COMPOSITE_BUMP_RANK[bump_level] < COMPOSITE_BUMP_RANK[exp_bump]:
                    raise SystemExit(
                        f"FAIL: {proposal_path} base_image_builds[{idx}].bump_level ({bump_level!r}) "
                        f"downgrades required {exp_bump!r} bump for {repo} target={target or 'default'}"
                    )
                exp_sv = parse_semver_tag(exp_tag)
                got_sv = parse_semver_tag(tag)
                if exp_sv is not None:
                    if got_sv is None:
                        raise SystemExit(
                            f"FAIL: {proposal_path} base_image_builds[{idx}].recommended_tag ({tag!r}) "
                            f"must match SemVer format like {exp_tag!r}"
                        )
                    if got_sv[0] != exp_sv[0] or got_sv[2] != exp_sv[2]:
                        raise SystemExit(
                            f"FAIL: {proposal_path} base_image_builds[{idx}].recommended_tag ({tag!r}) "
                            f"must preserve prefix/suffix of {exp_tag!r}"
                        )
                    if got_sv[1] < exp_sv[1]:
                        raise SystemExit(
                            f"FAIL: {proposal_path} base_image_builds[{idx}].recommended_tag ({tag!r}) "
                            f"downgrades computed minimum tag {exp_tag!r}"
                        )
                    if bump_level == "patch" and got_sv[1][:2] != exp_sv[1][:2]:
                        raise SystemExit(
                            f"FAIL: {proposal_path} base_image_builds[{idx}].recommended_tag ({tag!r}) "
                            f"exceeds patch bump ceiling for v{exp_sv[1][0]}.{exp_sv[1][1]}.x"
                        )
                    if bump_level == "minor":
                        if exp_bump == "patch":
                            min_minor = (exp_sv[1][0], exp_sv[1][1] + 1, 0)
                            if got_sv[1] < min_minor:
                                raise SystemExit(
                                    f"FAIL: {proposal_path} base_image_builds[{idx}].recommended_tag ({tag!r}) "
                                    f"is below minor bump floor v{min_minor[0]}.{min_minor[1]}.0"
                                )
                        if got_sv[1][0] != exp_sv[1][0]:
                            raise SystemExit(
                                f"FAIL: {proposal_path} base_image_builds[{idx}].recommended_tag ({tag!r}) "
                                f"exceeds minor bump ceiling for v{exp_sv[1][0]}.x.y"
                            )
                    if bump_level == "major":
                        min_major = (exp_sv[1][0] + 1, 0, 0)
                        if got_sv[1] < min_major:
                            raise SystemExit(
                                f"FAIL: {proposal_path} base_image_builds[{idx}].recommended_tag ({tag!r}) "
                                f"is below major bump floor v{min_major[0]}.0.0"
                            )

            if exp_alias:
                if not got_alias:
                    raise SystemExit(
                        f"FAIL: {proposal_path} base_image_builds[{idx}].alias is required "
                        f"(expected {exp_alias!r}) for {repo} target={target or 'default'}"
                    )
                if got_alias != exp_alias:
                    raise SystemExit(
                        f"FAIL: {proposal_path} base_image_builds[{idx}].alias ({got_alias!r}) "
                        f"!= expected {exp_alias!r}"
                    )
            elif got_alias:
                raise SystemExit(
                    f"FAIL: {proposal_path} base_image_builds[{idx}].alias ({got_alias!r}) "
                    f"is unexpected when expected alias is empty for {repo} target={target or 'default'}"
                )

        cmd_err = _validate_command(cmd, wf_repo, tag, target, alias=got_alias)
        if cmd_err:
            raise SystemExit(f"FAIL: {proposal_path} base_image_builds[{idx}]: {cmd_err}")

    expected_keys = set(expected_by_key.keys())
    missing = sorted(expected_keys - seen_keys)
    if missing:
        missing_str = ", ".join(f"{r}(target={t or 'default'})" for r, t in missing)
        raise SystemExit(
            f"FAIL: {proposal_path} base_image_builds missing required build recommendation(s): {missing_str}"
        )
    extra = sorted(seen_keys - expected_keys)
    if extra:
        extra_str = ", ".join(f"{r}(target={t or 'default'})" for r, t in extra)
        raise SystemExit(
            f"FAIL: {proposal_path} base_image_builds has unexpected build recommendation(s): {extra_str}"
        )
    return expected


def main(argv: list[str]) -> int:
    args = argv[1:]
    if not args:
        raise SystemExit(
            "usage: base_image_builds.py diff <baseline_dir> <candidate_dir> [--domain <domain>]\n"
            "       base_image_builds.py validate <baseline_dir> <candidate_dir> <proposal_json> --domain <domain>"
        )
    mode = args[0]
    rest = args[1:]
    domain: str | None = None
    positional: list[str] = []
    i = 0
    while i < len(rest):
        if rest[i] == "--domain":
            if i + 1 >= len(rest):
                raise SystemExit("FAIL: --domain requires a value")
            domain = rest[i + 1].strip()
            i += 2
            continue
        positional.append(rest[i])
        i += 1

    if mode == "diff":
        if len(positional) != 2:
            raise SystemExit("FAIL: diff requires <baseline_dir> <candidate_dir>")
        builds = recommend_from_diff(positional[0], positional[1], domain=domain)
        print(json.dumps(builds, indent=2))
        return 0

    if mode == "validate":
        if len(positional) != 3 or not domain:
            raise SystemExit(
                "FAIL: validate requires <baseline_dir> <candidate_dir> <proposal_json> --domain <domain>"
            )
        validate_proposal_builds(positional[0], positional[1], positional[2], domain)
        return 0

    raise SystemExit(f"FAIL: unknown mode: {mode!r}")


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
