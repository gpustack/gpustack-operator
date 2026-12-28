"""Offline static validator for auto-gate Base Image repair candidates."""

from __future__ import annotations

import argparse
import fnmatch
import os
import re
import subprocess
import sys
from pathlib import Path
from typing import Callable

sys.dont_write_bytecode = True

MAPPED_PACK_DIRS: tuple[str, ...] = (
    "llm-router",
    "model-transfer",
    "mirrored-mooncake",
    "mirrored-modelexpress-server",
)

FROZEN_SGLANG_GATEWAY_VERSION = "gateway-v0.3.1"

CONFLICT_MARKER_RE = re.compile(r"^(?:<{7}|={7}|>{7})(?:\s|$)", re.MULTILINE)
REPAIR_TRAILER_RE = re.compile(
    r"^\s*(?:#\s*)?Loopwright-[A-Za-z0-9-]+\s*:",
    re.IGNORECASE | re.MULTILINE,
)
HUNK_HEADER_RE = re.compile(r"^@@ -\d+(?:,\d+)? \+\d+(?:,\d+)? @@", re.MULTILINE)
COMMIT_SHA_RE = re.compile(r"^[0-9a-fA-F]{7,40}$")
STABLE_SEMVER_RE = re.compile(r"^[0-9]+\.[0-9]+\.[0-9]+$")
STABLE_V_SEMVER_RE = re.compile(r"^v[0-9]+\.[0-9]+\.[0-9]+$")

REQUIRED_ARGS_BY_PACK: dict[str, tuple[str, ...]] = {
    "llm-router": (
        "UBUNTU_VERSION",
        "GO_VERSION",
        "RUST_VERSION",
        "LLMD_ROUTER_VERSION",
        "VLLM_ROUTER_VERSION",
        "SGLANG_GATEWAY_VERSION",
        "SGL_ROUTER_VERSION",
    ),
    "model-transfer": (
        "UBUNTU_IMAGE",
        "CUDA_RUNTIME_IMAGE",
        "NIXL_VERSION",
        "NIXL_TORCH_VERSION",
        "ROCM_RUNTIME_IMAGE",
        "NIXL_ROCM_VERSION",
        "NIXL_ROCM_REF",
        "NIXL_ROCM_UCX_REF",
        "NIXL_ROCM_TORCH_VERSION",
        "CANN_RUNTIME_IMAGE",
        "HIXL_COMMIT",
        "HIXL_CMAKE_COMMIT",
    ),
    "mirrored-mooncake": (
        "BUILDER_IMAGE",
        "RUNTIME_IMAGE",
        "CUDA_BUILDER_IMAGE",
        "CUDA_RUNTIME_IMAGE",
        "CANN_BUILDER_IMAGE",
        "CANN_RUNTIME_IMAGE",
        "ROCM_BUILDER_IMAGE",
        "ROCM_RUNTIME_IMAGE",
        "MOONCAKE_VERSION",
        "EFA_INSTALLER_VERSION",
    ),
    "mirrored-modelexpress-server": (
        "MODELEXPRESS_VERSION",
    ),
}

LLM_ROUTER_OPTIONAL_COMMIT_ARGS: tuple[str, ...] = (
    "LLMD_ROUTER_COMMIT",
    "VLLM_ROUTER_COMMIT",
    "SGL_ROUTER_COMMIT",
)


def _require(condition: bool, message: str) -> None:
    if not condition:
        raise ValueError(message)


def _load_dockerfile_arg_helpers(
    base_dir: Path | None,
) -> tuple[Callable[[str, str], bool], Callable[..., str]]:
    candidates: list[Path] = []
    resolved = Path(__file__).resolve()
    if len(resolved.parents) > 2:
        candidates.append(resolved.parents[2] / ".auto-sync" / "checks")
    if base_dir is not None:
        candidates.append(base_dir / ".auto-sync" / "checks")

    for checks_dir in candidates:
        if (checks_dir / "dockerfile_arg.py").is_file():
            if str(checks_dir) not in sys.path:
                sys.path.insert(0, str(checks_dir))
            try:
                from dockerfile_arg import has_dockerfile_arg, read_dockerfile_arg
            except ImportError as exc:
                raise ValueError(
                    f"failed to import dockerfile_arg.py from {checks_dir}: {exc}"
                ) from exc

            return has_dockerfile_arg, read_dockerfile_arg

    raise ValueError("unable to locate trusted .auto-sync/checks/dockerfile_arg.py")


def _read_arg_checked(
    read_dockerfile_arg: Callable[..., str],
    txt: str,
    name: str,
    label: str,
    *,
    allow_empty: bool = False,
) -> str:
    try:
        return read_dockerfile_arg(txt, name, label, allow_empty=allow_empty).strip()
    except SystemExit as exc:
        raise ValueError(str(exc)) from exc


def _strip_unquoted_comment(line: str) -> str:
    in_single = False
    in_double = False
    escaped = False
    for idx, ch in enumerate(line):
        if escaped:
            escaped = False
            continue
        if ch == "\\" and not in_single:
            escaped = True
            continue
        if ch == "'" and not in_double:
            in_single = not in_single
            continue
        if ch == '"' and not in_single:
            in_double = not in_double
            continue
        if ch == "#" and not in_single and not in_double:
            return line[:idx]
    return line


def _validate_pack_trees_for_markers(root: Path) -> None:
    for pack_name in MAPPED_PACK_DIRS:
        pack_dir = root / "pack" / pack_name
        _require(pack_dir.is_dir(), f"missing required pack directory: pack/{pack_name}")
        for entry in sorted(pack_dir.rglob("*")):
            if entry.is_symlink():
                rel = entry.relative_to(root).as_posix()
                raise ValueError(f"symbolic link is forbidden under pack/: {rel}")
            if not entry.is_file():
                continue
            rel = entry.relative_to(root).as_posix()
            text = entry.read_text(encoding="utf-8", errors="strict")
            _require(
                not CONFLICT_MARKER_RE.search(text),
                f"{rel} contains Git conflict markers",
            )
            _require(
                not REPAIR_TRAILER_RE.search(text),
                f"{rel} must not embed Loopwright trailers",
            )


def _count_arg_assignments(df_text: str, arg_name: str) -> int:
    """Count value-assigning `ARG <NAME>=...` declarations, ignoring bare stage imports."""
    count = 0
    arg_line_re = re.compile(r"^[ \t]*ARG[ \t]+(.+)$", re.IGNORECASE)
    prefix = f"{arg_name}="
    for raw_line in df_text.splitlines():
        code = _strip_unquoted_comment(raw_line).strip()
        match = arg_line_re.match(code)
        if not match:
            continue
        for _, tok in _tokenize_shell_words(match.group(1)):
            if tok.startswith(prefix):
                count += 1
    return count


def _validate_dockerfiles_and_args(
    root: Path,
    has_dockerfile_arg: Callable[[str, str], bool],
    read_dockerfile_arg: Callable[..., str],
) -> dict[str, str]:
    texts: dict[str, str] = {}
    for pack_name in MAPPED_PACK_DIRS:
        df = root / "pack" / pack_name / "Dockerfile"
        rel = df.relative_to(root).as_posix()
        _require(df.is_file() and not df.is_symlink(), f"missing Dockerfile: {rel}")
        text = df.read_text(encoding="utf-8", errors="strict")
        _require(bool(text.strip()), f"{rel} must not be empty")
        has_from = any(
            line.lstrip().upper().startswith("FROM ") for line in text.splitlines()
        )
        _require(has_from, f"{rel} is missing a FROM instruction")
        for arg_name in REQUIRED_ARGS_BY_PACK[pack_name]:
            arg_count = _count_arg_assignments(text, arg_name)
            _require(
                arg_count <= 1,
                f"duplicate ARG {arg_name}= declaration in {rel} (found {arg_count})",
            )
            _read_arg_checked(read_dockerfile_arg, text, arg_name, rel)
        texts[pack_name] = text

    llm_df = texts["llm-router"]
    _require(
        not has_dockerfile_arg(llm_df, "SGLANG_GATEWAY_COMMIT"),
        "pack/llm-router/Dockerfile must not declare SGLANG_GATEWAY_COMMIT",
    )
    for commit_arg in LLM_ROUTER_OPTIONAL_COMMIT_ARGS:
        commit_count = _count_arg_assignments(llm_df, commit_arg)
        _require(
            commit_count <= 1,
            f"duplicate ARG {commit_arg}= declaration in pack/llm-router/Dockerfile (found {commit_count})",
        )
        if has_dockerfile_arg(llm_df, commit_arg):
            val = _read_arg_checked(
                read_dockerfile_arg,
                llm_df,
                commit_arg,
                "pack/llm-router/Dockerfile",
                allow_empty=True,
            )
            if val:
                _require(
                    bool(COMMIT_SHA_RE.fullmatch(val)),
                    f"invalid commit SHA in ARG {commit_arg}={val!r} in pack/llm-router/Dockerfile",
                )
    return texts


def _validate_patch_file(root: Path, patch_file: Path) -> None:
    rel = patch_file.relative_to(root).as_posix()
    _require(
        patch_file.is_file() and not patch_file.is_symlink(),
        f"patch must be a regular file: {rel}",
    )
    text = patch_file.read_text(encoding="utf-8", errors="strict")
    _require(bool(text.strip()), f"patch must not be empty: {rel}")

    lines = text.splitlines()
    has_file_pair = False
    for idx in range(len(lines) - 1):
        if lines[idx].startswith("--- ") and lines[idx + 1].startswith("+++ "):
            has_file_pair = True
            break
    _require(
        has_file_pair,
        f"patch is missing paired unified diff '--- '/'+++ ' headers: {rel}",
    )
    _require(
        bool(HUNK_HEADER_RE.search(text)),
        f"patch is missing unified diff '@@ ' hunk header: {rel}",
    )


def _validate_patches(root: Path) -> None:
    patch_roots = (
        root / "pack" / "llm-router" / "patches",
        root / "pack" / "model-transfer" / "patches",
    )
    for patches_root in patch_roots:
        _require(
            patches_root.is_dir(),
            f"missing patches directory: {patches_root.relative_to(root).as_posix()}",
        )
        patch_files = sorted(patches_root.rglob("*.patch"))
        _require(
            len(patch_files) > 0,
            f"no *.patch files found under {patches_root.relative_to(root).as_posix()}",
        )
        for patch_file in patch_files:
            _validate_patch_file(root, patch_file)

    optional_patch_roots = (
        root / "pack" / "mirrored-mooncake",
        root / "pack" / "mirrored-modelexpress-server",
    )
    for optional_root in optional_patch_roots:
        if not optional_root.is_dir():
            continue
        for patch_file in sorted(optional_root.rglob("*.patch")):
            _validate_patch_file(root, patch_file)


def _extract_stage_section(df_text: str, target_stage: str) -> list[str]:
    from_re = re.compile(
        r"^\s*FROM\s+(?:--platform=\S+\s+)?\S+(?:\s+AS\s+([A-Za-z0-9._-]+))?",
        re.IGNORECASE,
    )
    cur_stage: str | None = None
    out: list[str] = []
    for line in df_text.splitlines():
        match = from_re.match(line)
        if match:
            cur_stage = (match.group(1) or "").lower()
            if cur_stage == target_stage.lower():
                out.append(line)
            continue
        if cur_stage == target_stage.lower():
            out.append(line)
    return out


def _collect_dir_bytes(directory: Path) -> dict[str, bytes]:
    out: dict[str, bytes] = {}
    for entry in sorted(directory.rglob("*")):
        if entry.is_symlink():
            raise ValueError(f"symbolic link is forbidden: {entry}")
        if entry.is_file():
            rel = entry.relative_to(directory).as_posix()
            out[rel] = entry.read_bytes()
    return out


def _validate_llm_router_invariants(
    root: Path,
    base_dir: Path | None,
    llm_df: str,
    read_dockerfile_arg: Callable[..., str],
) -> None:
    sglang_ver = _read_arg_checked(
        read_dockerfile_arg,
        llm_df,
        "SGLANG_GATEWAY_VERSION",
        "pack/llm-router/Dockerfile",
    )
    _require(
        sglang_ver == FROZEN_SGLANG_GATEWAY_VERSION,
        f"SGLANG_GATEWAY_VERSION is frozen at {FROZEN_SGLANG_GATEWAY_VERSION}, found {sglang_ver!r}",
    )

    cand_gw_patches = root / "pack" / "llm-router" / "patches" / "sglang-gateway"
    _require(
        cand_gw_patches.is_dir(),
        "missing frozen directory pack/llm-router/patches/sglang-gateway",
    )
    cand_gw_files = _collect_dir_bytes(cand_gw_patches)
    _require(
        len(cand_gw_files) > 0,
        "pack/llm-router/patches/sglang-gateway must not be empty",
    )
    gw_combined = "\n".join(
        data.decode("utf-8", errors="replace") for data in cand_gw_files.values()
    )
    _require(
        "struct ObserverRouter" in gw_combined,
        "pack/llm-router/patches/sglang-gateway missing struct ObserverRouter",
    )

    if base_dir is not None:
        base_gw_patches = base_dir / "pack" / "llm-router" / "patches" / "sglang-gateway"
        _require(
            base_gw_patches.is_dir(),
            "missing baseline pack/llm-router/patches/sglang-gateway",
        )
        _require(
            _collect_dir_bytes(base_gw_patches) == cand_gw_files,
            "pack/llm-router/patches/sglang-gateway is frozen and must not be modified",
        )
        base_llm_df_path = base_dir / "pack" / "llm-router" / "Dockerfile"
        if base_llm_df_path.is_file():
            base_stage = _extract_stage_section(
                base_llm_df_path.read_text(encoding="utf-8", errors="strict"),
                "sglang-gateway-builder",
            )
            cand_stage = _extract_stage_section(llm_df, "sglang-gateway-builder")
            _require(
                base_stage == cand_stage,
                "sglang-gateway-builder stage in pack/llm-router/Dockerfile is frozen and must not be modified",
            )
    elif (root / ".git").exists():
        proc = subprocess.run(  # noqa: S603 - fixed git executable and constant pathspec.
            [
                "git",
                "-C",
                str(root),
                "status",
                "--porcelain",
                "--",
                "pack/llm-router/patches/sglang-gateway",
            ],  # noqa: S607
            capture_output=True,
            text=True,
            check=False,
            timeout=10,
        )
        if proc.returncode == 0:
            _require(
                proc.stdout.strip() == "",
                "pack/llm-router/patches/sglang-gateway is frozen and has uncommitted modifications",
            )

    sgl_router_dir = root / "pack" / "llm-router" / "patches" / "sgl-router"
    _require(
        sgl_router_dir.is_dir(),
        "missing pack/llm-router/patches/sgl-router directory",
    )
    sgl_patches = sorted(sgl_router_dir.glob("*.patch"))
    _require(
        len(sgl_patches) > 0,
        "pack/llm-router/patches/sgl-router must contain at least one *.patch file",
    )
    sgl_combined = "\n".join(
        pf.read_text(encoding="utf-8", errors="strict") for pf in sgl_patches
    )
    for marker in ("struct ObserverRouter", "pub mod observer;", "/observer/endpoints"):
        _require(
            marker in sgl_combined,
            f"pack/llm-router/patches/sgl-router/ missing required observer marker {marker!r}",
        )

    llmd_dir = root / "pack" / "llm-router" / "patches" / "llm-d"
    _require(
        llmd_dir.is_dir(),
        "missing pack/llm-router/patches/llm-d directory",
    )
    llmd_patches = sorted(llmd_dir.glob("*.patch"))
    _require(
        len(llmd_patches) > 0,
        "pack/llm-router/patches/llm-d must contain at least one *.patch file",
    )
    llmd_combined = "\n".join(
        pf.read_text(encoding="utf-8", errors="strict") for pf in llmd_patches
    )
    for marker in ("pkg/epp/observer", "ObserverSnapshot"):
        _require(
            marker in llmd_combined,
            f"pack/llm-router/patches/llm-d/ missing required observer marker {marker!r}",
        )

    vllm_router_dir = root / "pack" / "llm-router" / "patches" / "vllm-router"
    _require(
        vllm_router_dir.is_dir(),
        "missing pack/llm-router/patches/vllm-router directory",
    )
    vllm_patches = sorted(vllm_router_dir.glob("*.patch"))
    _require(
        len(vllm_patches) > 0,
        "pack/llm-router/patches/vllm-router must contain at least one *.patch file",
    )
    vllm_combined = "\n".join(
        pf.read_text(encoding="utf-8", errors="strict") for pf in vllm_patches
    )
    for marker in ("pub mod observer;", "/observer/endpoints"):
        _require(
            marker in vllm_combined,
            f"pack/llm-router/patches/vllm-router/ missing required observer marker {marker!r}",
        )

    gw_copy_re = re.compile(
        r"^\s*COPY\s+--from=sglang-gateway-builder\s+/out/sgl-model-gateway\s+/usr/local/bin/sgl-model-gateway\s*$",
        re.IGNORECASE,
    )
    has_gw_copy = any(
        gw_copy_re.match(_strip_unquoted_comment(line))
        for line in llm_df.splitlines()
        if not line.lstrip().startswith("#")
    )
    _require(
        has_gw_copy,
        "pack/llm-router/Dockerfile must retain executable COPY --from=sglang-gateway-builder /out/sgl-model-gateway /usr/local/bin/sgl-model-gateway",
    )


def _parse_mooncake_case_arms(
    snippet: str,
    start_line: int,
) -> list[tuple[list[str], list[str]]]:
    arms: list[tuple[list[str], list[str]]] = []
    in_arm = False
    cur_pats: list[str] = []
    cur_body: list[str] = []
    for raw_line in snippet.splitlines()[1:-1]:
        st = raw_line.strip()
        if not st or st.startswith("#"):
            continue
        if not in_arm:
            _require(
                ")" in st,
                f"unexpected shell syntax inside MOONCAKE_VERSION case block at line {start_line}: {st!r}",
            )
            pat_raw, rest = st.split(")", 1)
            _require(
                not any(tok in pat_raw for tok in ("$(", "`", ";", "&")),
                f"unsafe shell construct in MOONCAKE_VERSION case arm at line {start_line}: {pat_raw!r}",
            )
            pats: list[str] = []
            for p in pat_raw.split("|"):
                p = p.strip()
                if (p.startswith('"') and p.endswith('"')) or (
                    p.startswith("'") and p.endswith("'")
                ):
                    p = p[1:-1]
                _require(
                    bool(p) and bool(re.fullmatch(r"[A-Za-z0-9.*?_-]+", p)),
                    f"unsupported glob pattern {p!r} in MOONCAKE_VERSION case arm at line {start_line}",
                )
                pats.append(p)
            cur_pats = pats
            cur_body = []
            rest = rest.strip()
            if rest.endswith(";;"):
                stmt = rest[:-2].strip()
                if stmt:
                    cur_body.append(stmt)
                arms.append((cur_pats, cur_body))
                in_arm = False
            else:
                if rest:
                    cur_body.append(rest)
                in_arm = True
        else:
            if st.endswith(";;"):
                stmt = st[:-2].strip()
                if stmt:
                    cur_body.append(stmt)
                arms.append((cur_pats, cur_body))
                in_arm = False
            else:
                cur_body.append(st)
    _require(
        not in_arm,
        f"unterminated MOONCAKE_VERSION case arm (;;) at line {start_line}",
    )
    return arms


def _tokenize_shell_words(text: str) -> list[tuple[str, str]]:
    words: list[tuple[str, str]] = []
    raw_buf: list[str] = []
    val_buf: list[str] = []
    in_single = False
    in_double = False
    escaped = False
    has_token = False
    for ch in text:
        if escaped:
            raw_buf.append(ch)
            val_buf.append(ch)
            escaped = False
            has_token = True
            continue
        if in_single:
            raw_buf.append(ch)
            if ch == "'":
                in_single = False
            else:
                val_buf.append(ch)
            has_token = True
            continue
        if in_double:
            raw_buf.append(ch)
            if ch == "\\":
                escaped = True
            elif ch == '"':
                in_double = False
            else:
                val_buf.append(ch)
            has_token = True
            continue
        if ch == "\\":
            raw_buf.append(ch)
            escaped = True
            has_token = True
        elif ch == "'":
            raw_buf.append(ch)
            in_single = True
            has_token = True
        elif ch == '"':
            raw_buf.append(ch)
            in_double = True
            has_token = True
        elif ch.isspace():
            if has_token:
                words.append(("".join(raw_buf), "".join(val_buf)))
                raw_buf, val_buf, has_token = [], [], False
        else:
            raw_buf.append(ch)
            val_buf.append(ch)
            has_token = True
    if has_token:
        words.append(("".join(raw_buf), "".join(val_buf)))
    return words


def _validate_mooncake_invariants(
    mc_df: str,
    read_dockerfile_arg: Callable[..., str],
) -> None:
    pinned = _read_arg_checked(
        read_dockerfile_arg,
        mc_df,
        "MOONCAKE_VERSION",
        "pack/mirrored-mooncake/Dockerfile",
    )

    lines = mc_df.splitlines(keepends=True)
    release_guards: list[tuple[int, str]] = []
    context_blocks: list[tuple[int, str]] = []
    i = 0
    while i < len(lines):
        if re.match(r'^\s*case\s+"\$\{MOONCAKE_VERSION\}"\s+in\b', lines[i]):
            start_line = i + 1
            buf = [lines[i]]
            i += 1
            while i < len(lines) and not re.match(r"^\s*esac\b", lines[i]):
                buf.append(lines[i])
                i += 1
            _require(
                i < len(lines),
                f"unterminated MOONCAKE_VERSION case block at line {start_line}",
            )
            buf.append(lines[i])
            snippet = "".join(buf)
            if "exit 1" in snippet and "unrecognized release" in snippet:
                release_guards.append((start_line, snippet))
            if "context_manager.cpp" in snippet:
                context_blocks.append((start_line, snippet))
        i += 1

    _require(
        len(release_guards) >= 4,
        f"pack/mirrored-mooncake/Dockerfile expected at least 4 MOONCAKE_VERSION release-guard case blocks, found {len(release_guards)}",
    )
    _require(
        len(context_blocks) >= 1,
        "pack/mirrored-mooncake/Dockerfile missing 5th MOONCAKE_VERSION context_manager.cpp case block",
    )

    for start_line, snippet in release_guards:
        arms = _parse_mooncake_case_arms(snippet, start_line)
        matched_arm = None
        for pats, body in arms:
            if any(fnmatch.fnmatchcase(pinned, pat) for pat in pats):
                matched_arm = (pats, body)
                break
        _require(
            matched_arm is not None,
            f'MOONCAKE_VERSION="{pinned}" did not match any arm in release-guard case block at line {start_line}',
        )
        m_pats, m_body = matched_arm
        _require(
            m_pats != ["*"]
            and not any(re.search(r"\bexit\s+[1-9]\d*\b", ln) for ln in m_body),
            f'MOONCAKE_VERSION="{pinned}" rejected by release-guard case block at line {start_line}',
        )

    for start_line, snippet in context_blocks:
        arms = _parse_mooncake_case_arms(snippet, start_line)
        explicit_patterns = [pat for pats, _ in arms for pat in pats if pat != "*"]
        _require(
            bool(explicit_patterns),
            f"context_manager.cpp case block at line {start_line} has no explicit version arms",
        )
        _require(
            any(fnmatch.fnmatchcase(pinned, pat) for pat in explicit_patterns),
            f'MOONCAKE_VERSION="{pinned}" is not handled by an explicit arm in context_manager.cpp case block at line {start_line}',
        )

    # Enforce USE_VRAM_SEGMENT=OFF file-wide and wired into builder-cuda cmake configure.
    on_re = re.compile(
        r'(?:^|[^A-Za-z0-9_])(?:-D\s*)?USE_VRAM_SEGMENT(?::[A-Za-z_][A-Za-z0-9_]*)?\s*=\s*["\']?(?:ON|TRUE|YES|1)(?:\b|$)',
        re.IGNORECASE,
    )
    for lineno, raw_line in enumerate(lines, 1):
        code = _strip_unquoted_comment(raw_line)
        _require(
            not on_re.search(code),
            f"pack/mirrored-mooncake/Dockerfile:{lineno} contains executable USE_VRAM_SEGMENT=ON; must keep USE_VRAM_SEGMENT=OFF",
        )

    stages: dict[str, list[tuple[int, str]]] = {}
    cur_stage = ""
    from_as_re = re.compile(r"^\s*FROM\b.*?\bAS\s+([A-Za-z0-9_.-]+)", re.IGNORECASE)
    from_bare_re = re.compile(r"^\s*FROM\b", re.IGNORECASE)
    for lineno, raw_line in enumerate(lines, 1):
        code = _strip_unquoted_comment(raw_line)
        m_as = from_as_re.match(code)
        if m_as:
            cur_stage = m_as.group(1)
            stages.setdefault(cur_stage, [])
            continue
        if from_bare_re.match(code):
            cur_stage = ""
            continue
        if cur_stage:
            stages[cur_stage].append((lineno, raw_line))

    _require(
        "builder-cuda" in stages,
        "pack/mirrored-mooncake/Dockerfile missing builder-cuda stage",
    )

    cuda_lines = stages["builder-cuda"]
    run_blocks: list[list[str]] = []
    idx = 0
    heredoc_re = re.compile(
        r"^\s*RUN\b.*?<<-?\s*['\"]?([A-Za-z0-9_]+)['\"]?\s*(?:#.*)?$", re.IGNORECASE
    )
    run_re = re.compile(r"^\s*RUN\b(.*)$", re.IGNORECASE)
    while idx < len(cuda_lines):
        _, raw = cuda_lines[idx]
        m_hd = heredoc_re.match(raw)
        if m_hd:
            tag = m_hd.group(1)
            idx += 1
            body: list[str] = []
            while idx < len(cuda_lines):
                _, b_raw = cuda_lines[idx]
                if b_raw.strip() == tag:
                    idx += 1
                    break
                body.append(b_raw)
                idx += 1
            run_blocks.append(body)
            continue
        m_run = run_re.match(raw)
        if m_run:
            body = [m_run.group(1)]
            while body[-1].rstrip("\r\n").endswith("\\") and idx + 1 < len(cuda_lines):
                idx += 1
                body.append(cuda_lines[idx][1])
            run_blocks.append(body)
        idx += 1

    standalone_off_re = re.compile(
        r'^-DUSE_VRAM_SEGMENT(?::[A-Za-z_][A-Za-z0-9_]*)?=(?:"OFF"|\'OFF\'|OFF)$'
    )
    bare_off_re = re.compile(
        r'^USE_VRAM_SEGMENT(?::[A-Za-z_][A-Za-z0-9_]*)?=(?:"OFF"|\'OFF\'|OFF)$'
    )
    standalone_var_re = re.compile(
        r"^\$(?:\{([A-Za-z_][A-Za-z0-9_]*)\}|([A-Za-z_][A-Za-z0-9_]*))$"
    )
    assign_re = re.compile(
        r"^(?:(?:then|else|do|export|local)\s+)*([A-Za-z_][A-Za-z0-9_]*)=(.*)$"
    )
    unset_re = re.compile(
        r"^(?:(?:then|else|do)\s+)*unset(?:\s+-[vf])*((?:\s+[A-Za-z_][A-Za-z0-9_]*)+)\s*$"
    )
    cmake_cfg_re = re.compile(
        r"^(?:(?:then|else|do|time|exec)\s+)*(?:[A-Za-z_][A-Za-z0-9_]*=\S+\s+)*cmake\s+(?!--build\b)(.+)$"
    )

    def strip_outer_quotes(tok: str) -> str:
        while len(tok) >= 2 and tok[0] == tok[-1] and tok[0] in ("'", '"'):
            tok = tok[1:-1]
        return tok

    def strip_outer_double_quotes(tok: str) -> str:
        while len(tok) >= 2 and tok[0] == '"' and tok[-1] == '"':
            tok = tok[1:-1]
        return tok

    def has_standalone_off(words: list[tuple[str, str]]) -> bool:
        unquoted = [val for _, val in words if val]
        for w_idx, tok in enumerate(unquoted):
            if standalone_off_re.fullmatch(tok):
                return True
            if (
                tok == "-D"
                and w_idx + 1 < len(unquoted)
                and bare_off_re.fullmatch(unquoted[w_idx + 1])
            ):
                return True
        return False

    def is_single_standalone_off(words: list[tuple[str, str]]) -> bool:
        unquoted = [val for _, val in words if val]
        return len(unquoted) == 1 and bool(standalone_off_re.fullmatch(unquoted[0]))

    def standalone_var_refs(words: list[tuple[str, str]]) -> tuple[set[str], set[str]]:
        u_refs: set[str] = set()
        dq_refs: set[str] = set()
        for raw_w, _ in words:
            m_u = standalone_var_re.fullmatch(raw_w)
            if m_u:
                u_refs.add(m_u.group(1) or m_u.group(2))
                continue
            stripped = strip_outer_double_quotes(raw_w)
            if stripped != raw_w:
                m_dq = standalone_var_re.fullmatch(stripped)
                if m_dq:
                    dq_refs.add(m_dq.group(1) or m_dq.group(2))
        return u_refs, dq_refs

    saw_cmake_configure = False
    for block in run_blocks:
        logical_lines: list[str] = []
        cur = ""
        for raw_ln in block:
            stripped = _strip_unquoted_comment(raw_ln).rstrip("\r\n")
            part = stripped.lstrip() if cur else stripped
            if part.endswith("\\") and not part.endswith("\\\\"):
                cur += part[:-1] + " "
            else:
                cur += part
                if cur.strip():
                    logical_lines.append(cur.strip())
                cur = ""
        if cur.strip():
            logical_lines.append(cur.strip())

        single_off_vars: set[str] = set()
        multi_off_vars: set[str] = set()
        if_stack: list[list[object]] = []

        def branch_active() -> bool:
            for frame in if_stack:
                kind, _, _, in_else = frame
                if kind == "vram_pos" and in_else:
                    return False
                if kind == "vram_neg" and not in_else:
                    return False
            return True

        for ln in logical_lines:
            for stmt in re.split(r"(?:;|&&|\|\|)", ln):
                st = stmt.strip()
                if not st:
                    continue
                if re.match(r"^if\s+", st):
                    cond = re.sub(r"^if\s+", "", st).strip()
                    if "USE_VRAM_SEGMENT" in cond and re.search(r"\bgrep\b", cond):
                        kind = "vram_neg" if re.match(r"^!\s*", cond) else "vram_pos"
                    else:
                        kind = "other"
                    if_stack.append(
                        [kind, (set(single_off_vars), set(multi_off_vars)), None, False]
                    )
                    continue
                if st == "then":
                    continue
                if re.match(r"^then\s+", st):
                    st = re.sub(r"^then\s+", "", st).strip()
                if st == "else" or re.match(r"^else\s+", st):
                    if if_stack:
                        frame = if_stack[-1]
                        frame[2] = (set(single_off_vars), set(multi_off_vars))
                        frame[3] = True
                        pre_s, pre_m = frame[1]  # type: ignore[misc]
                        single_off_vars, multi_off_vars = set(pre_s), set(pre_m)
                    if st == "else":
                        continue
                    st = re.sub(r"^else\s+", "", st).strip()
                if st == "fi":
                    if if_stack:
                        kind, pre_state, then_state, in_else = if_stack.pop()
                        if kind == "vram_pos":
                            if in_else and then_state is not None:
                                single_off_vars = set(then_state[0])  # type: ignore[index]
                                multi_off_vars = set(then_state[1])  # type: ignore[index]
                        elif kind == "vram_neg":
                            if not in_else:
                                single_off_vars = set(pre_state[0])  # type: ignore[index]
                                multi_off_vars = set(pre_state[1])  # type: ignore[index]
                        else:
                            if in_else and then_state is not None:
                                single_off_vars = set(then_state[0]) & set(single_off_vars)  # type: ignore[index]
                                multi_off_vars = set(then_state[1]) & set(multi_off_vars)  # type: ignore[index]
                            else:
                                single_off_vars = set(pre_state[0]) & set(single_off_vars)  # type: ignore[index]
                                multi_off_vars = set(pre_state[1]) & set(multi_off_vars)  # type: ignore[index]
                    continue
                if not branch_active():
                    continue
                m_unset = unset_re.match(st)
                if m_unset:
                    for var_name in m_unset.group(1).split():
                        single_off_vars.discard(var_name)
                        multi_off_vars.discard(var_name)
                    continue
                m_asgn = assign_re.match(st)
                if m_asgn:
                    var_name, rhs = m_asgn.group(1), m_asgn.group(2)
                    rhs_raw = rhs.strip()
                    rhs_single_quoted = (
                        len(rhs_raw) >= 2 and rhs_raw[0] == "'" and rhs_raw[-1] == "'"
                    )
                    rhs_words = _tokenize_shell_words(strip_outer_quotes(rhs_raw))
                    next_single = False
                    next_multi = False
                    if is_single_standalone_off(rhs_words):
                        next_single = True
                    elif has_standalone_off(rhs_words):
                        next_multi = True
                    elif (not rhs_single_quoted) and not cmake_cfg_re.match(st):
                        u_refs, dq_refs = standalone_var_refs(rhs_words)
                        all_refs = u_refs | dq_refs
                        if len(rhs_words) == 1 and (all_refs & single_off_vars):
                            next_single = True
                        elif (u_refs & (single_off_vars | multi_off_vars)) or (
                            dq_refs & single_off_vars
                        ):
                            next_multi = True
                    single_off_vars.discard(var_name)
                    multi_off_vars.discard(var_name)
                    if next_single:
                        single_off_vars.add(var_name)
                    elif next_multi:
                        multi_off_vars.add(var_name)
                m_cmake = cmake_cfg_re.match(st)
                if m_cmake:
                    saw_cmake_configure = True
                    cmake_args = m_cmake.group(1)
                    cmake_cmd_only = re.split(r"(?:&&|\|\||;|\|)", cmake_args, maxsplit=1)[0]
                    cmake_words = _tokenize_shell_words(cmake_cmd_only)
                    direct_off = has_standalone_off(cmake_words)
                    u_refs, dq_refs = standalone_var_refs(cmake_words)
                    var_off = bool(
                        (u_refs & (single_off_vars | multi_off_vars))
                        or (dq_refs & single_off_vars)
                    )
                    _require(
                        direct_off or var_off,
                        "builder-cuda cmake configure in pack/mirrored-mooncake/Dockerfile must wire -DUSE_VRAM_SEGMENT=OFF",
                    )

    _require(
        saw_cmake_configure,
        "no cmake configure invocation found in builder-cuda of pack/mirrored-mooncake/Dockerfile",
    )


def _validate_model_transfer_and_modelexpress_invariants(
    mt_df: str,
    mx_df: str,
    read_dockerfile_arg: Callable[..., str],
) -> None:
    mt_label = "pack/model-transfer/Dockerfile"
    executable_mt = "\n".join(
        _strip_unquoted_comment(ln)
        for ln in mt_df.splitlines()
        if not ln.lstrip().startswith("#")
    )
    for marker in ("libllm_datadist", "HIXL_DATADIST_MISMATCH", "HIXL_PYTHON_MISMATCH"):
        _require(
            marker in executable_mt,
            f"{mt_label} missing required HIXL symbol-pairing gate marker {marker!r}",
        )

    nixl_ver = _read_arg_checked(read_dockerfile_arg, mt_df, "NIXL_VERSION", mt_label)
    nixl_rocm_ver = _read_arg_checked(
        read_dockerfile_arg, mt_df, "NIXL_ROCM_VERSION", mt_label
    )
    nixl_rocm_ref = _read_arg_checked(
        read_dockerfile_arg, mt_df, "NIXL_ROCM_REF", mt_label
    )
    nixl_rocm_ucx_ref = _read_arg_checked(
        read_dockerfile_arg, mt_df, "NIXL_ROCM_UCX_REF", mt_label
    )

    _require(
        bool(STABLE_SEMVER_RE.fullmatch(nixl_ver)),
        f"NIXL_VERSION must be a stable non-prerelease SemVer X.Y.Z, got {nixl_ver!r}",
    )
    _require(
        bool(STABLE_SEMVER_RE.fullmatch(nixl_rocm_ver)),
        f"NIXL_ROCM_VERSION must be a stable non-prerelease SemVer X.Y.Z, got {nixl_rocm_ver!r}",
    )
    _require(
        nixl_rocm_ver == nixl_ver,
        f"NIXL_ROCM_VERSION ({nixl_rocm_ver!r}) must match CUDA NIXL_VERSION ({nixl_ver!r})",
    )
    _require(
        bool(STABLE_V_SEMVER_RE.fullmatch(nixl_rocm_ref)),
        f"NIXL_ROCM_REF must be a stable non-prerelease SemVer tag vX.Y.Z, got {nixl_rocm_ref!r}",
    )
    _require(
        nixl_rocm_ref == f"v{nixl_rocm_ver}",
        f"NIXL_ROCM_REF ({nixl_rocm_ref!r}) must equal 'v' + NIXL_ROCM_VERSION ({f'v{nixl_rocm_ver}'!r})",
    )
    _require(
        bool(STABLE_V_SEMVER_RE.fullmatch(nixl_rocm_ucx_ref)),
        f"NIXL_ROCM_UCX_REF must be a stable non-prerelease SemVer tag vX.Y.Z, got {nixl_rocm_ucx_ref!r}",
    )

    mx_label = "pack/mirrored-modelexpress-server/Dockerfile"
    mx_ver = _read_arg_checked(
        read_dockerfile_arg, mx_df, "MODELEXPRESS_VERSION", mx_label
    )
    _require(
        bool(STABLE_V_SEMVER_RE.fullmatch(mx_ver)),
        f"MODELEXPRESS_VERSION must be a stable non-prerelease SemVer tag vX.Y.Z, got {mx_ver!r}",
    )
    executable_mx = "\n".join(
        _strip_unquoted_comment(ln)
        for ln in mx_df.splitlines()
        if not ln.lstrip().startswith("#")
    )
    _require(
        bool(re.search(r"\bcargo\s+build\b[^\n]*--locked\b", executable_mx)),
        f"{mx_label} must retain cargo build --locked",
    )


def validate_candidate(root: Path, base_dir: Path | None = None) -> None:
    """Validate an auto-gate Base Image repair candidate directory offline."""
    _require(root.is_dir(), f"candidate directory missing: {root}")
    has_dockerfile_arg, read_dockerfile_arg = _load_dockerfile_arg_helpers(base_dir)
    _validate_pack_trees_for_markers(root)
    dockerfiles = _validate_dockerfiles_and_args(
        root, has_dockerfile_arg, read_dockerfile_arg
    )
    _validate_patches(root)
    _validate_llm_router_invariants(
        root, base_dir, dockerfiles["llm-router"], read_dockerfile_arg
    )
    _validate_mooncake_invariants(dockerfiles["mirrored-mooncake"], read_dockerfile_arg)
    _validate_model_transfer_and_modelexpress_invariants(
        dockerfiles["model-transfer"],
        dockerfiles["mirrored-modelexpress-server"],
        read_dockerfile_arg,
    )


def main(argv: list[str] | None = None) -> int:
    default_root = os.environ.get("LOOPWRIGHT_CANDIDATE_DIR", "").strip() or os.getcwd()
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--root",
        "--candidate-dir",
        dest="root",
        type=Path,
        default=Path(default_root),
        help="Path to the candidate repository checkout.",
    )
    parser.add_argument(
        "--base",
        "--base-dir",
        dest="base",
        type=Path,
        default=None,
        help="Optional path to the baseline repository snapshot.",
    )
    args = parser.parse_args(argv)
    base_dir = args.base
    if base_dir is None:
        env_base = os.environ.get("LOOPWRIGHT_BASE_DIR", "").strip()
        if env_base:
            base_dir = Path(env_base)

    try:
        validate_candidate(args.root.resolve(), base_dir.resolve() if base_dir else None)
    except (OSError, UnicodeDecodeError, ValueError) as exc:
        print(f"auto-gate repair validation failed: {exc}", file=sys.stderr)
        return 1
    print("auto-gate repair static checks passed")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
