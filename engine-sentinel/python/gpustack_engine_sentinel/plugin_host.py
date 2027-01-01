"""Pure-stdlib fail-closed host loader for staged ForgeEnginePlugin/v1 bundles."""

from __future__ import annotations

import asyncio
import contextlib
import hashlib
import hmac
import importlib
import inspect
import json
import logging
import os
import re
import stat
import sys
import threading
import time
import uuid
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from .protocol import (
    ENV_FORGE_ENGINE_PLUGIN_DIR,
    ENV_KERNEL_ARTIFACT_DIR,
    FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION,
    OPTIONAL_ENGINE_PLUGIN_METHODS,
    REQUIRED_ENGINE_PLUGIN_METHODS,
    EnginePluginLoadError,
)

LOGGER = logging.getLogger(__name__)
UNSUPPORTED_KERNEL_ARTIFACT_ERROR = "unsupported_kernel_artifact"

PLUGIN_MANIFEST_FILENAME = "forge-engine-plugin.yaml"
PLUGIN_CHECKSUMS_FILENAME = "checksums.sha256"
PLUGIN_PYTHON_SUBDIR = "python"
PLUGIN_KIND = "ForgeEnginePlugin"

MAX_MANIFEST_BYTES = 1 * 1024 * 1024
MAX_PLUGIN_FILE_BYTES = 16 * 1024 * 1024
MAX_PLUGIN_TOTAL_BYTES = 32 * 1024 * 1024
MAX_PLUGIN_FILES = 1024
MAX_YAML_DEPTH = 16

_API_VERSION_RE = re.compile(r"^[a-z0-9.-]+/v1(?:alpha1|beta1)?$")
_ENTRYPOINT_RE = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*$")
_SHA256_HEX_RE = re.compile(r"^[a-f0-9]{64}$")
_CHECKSUM_LINE_RE = re.compile(r"^([a-f0-9]{64})[ \t]+\*?(.+)$")
_FORBIDDEN_KEY_NAMES = frozenset({"__proto__", "prototype", "constructor"})
_FORBIDDEN_EXTENSIONS = frozenset(
    {
        ".so",
        ".db",
        ".sqlite",
        ".sqlite3",
        ".cubin",
        ".hsaco",
        ".pyc",
        ".pyo",
        ".dll",
        ".dylib",
        ".exe",
    }
)
_ELF_MAGIC = b"\x7fELF"


@dataclass(frozen=True)
class LoadedEnginePlugin:
    """Verified, immutable handle to an active ForgeEnginePlugin/v1 bundle."""

    plugin_dir: Path
    protocol_version: str
    entrypoint: str
    manifest: dict[str, Any]
    discover_and_probe: Callable[[Any, dict[str, Any]], dict[str, Any]]
    build_stock_callable: Callable[..., Callable[..., Any]]
    generate_inputs: Callable[..., tuple[tuple[Any, ...], dict[str, Any]]]
    install_dispatch: Callable[[Any, dict[str, Any], Any], dict[str, Any]]
    apply_artifact: Callable[..., Any] | None = None
    revert_artifact: Callable[..., Any] | None = None
    resolve_launch_contract: Callable[..., Mapping[str, Any]] | None = None
    collect_post_deploy_diagnostics: Callable[..., Mapping[str, Any]] | None = None
    introspect_execution_topology: Callable[..., Mapping[str, Any]] | None = None
    resolve_dispatch_policy: Callable[..., Mapping[str, Any]] | None = None
    verify_dispatch_admissibility: Callable[..., Mapping[str, Any]] | None = None
    worker_probe_rpc: Callable[..., Any] | None = None
    on_model_loaded: Callable[..., Any] | None = None


def _fail(code: str, message: str, plugin_dir: Path | str | None = None) -> None:
    raise EnginePluginLoadError(
        code,
        message,
        plugin_dir=str(plugin_dir) if plugin_dir is not None else None,
    )


def _normalize_rel_path(raw: str, *, plugin_dir: Path, label: str) -> str:
    if not isinstance(raw, str) or not raw:
        _fail(
            "path_traversal", f"{label} must be a non-empty relative path", plugin_dir
        )
    if raw != raw.strip():
        _fail(
            "path_traversal", f"{label} {raw!r} has surrounding whitespace", plugin_dir
        )
    for ch in raw:
        if ord(ch) < 0x20 or ord(ch) == 0x7F or ch == "\\":
            _fail(
                "path_traversal",
                f"{label} {raw!r} contains forbidden characters",
                plugin_dir,
            )
    if raw.startswith("/"):
        _fail("path_traversal", f"{label} {raw!r} must not be absolute", plugin_dir)
    normalized = raw.removeprefix("./")
    if not normalized or normalized.startswith("/") or normalized.endswith("/"):
        _fail(
            "path_traversal",
            f"{label} {raw!r} is not a clean relative path",
            plugin_dir,
        )
    parts = normalized.split("/")
    for seg in parts:
        if seg in ("", ".", ".."):
            _fail(
                "path_traversal",
                f"{label} {raw!r} contains invalid segment {seg!r}",
                plugin_dir,
            )
    return "/".join(parts)


def _normalize_sha256_digest(raw: Any, *, plugin_dir: Path, label: str) -> str:
    if not isinstance(raw, str) or not raw.strip():
        _fail(
            "checksum_invalid", f"{label} must be a non-empty sha256 digest", plugin_dir
        )
    val = raw.strip()
    hex_part = val.removeprefix("sha256:")
    if _SHA256_HEX_RE.match(hex_part) is None:
        _fail(
            "checksum_invalid",
            f"{label} {raw!r} must be lowercase 64-char sha256 hex",
            plugin_dir,
        )
    return f"sha256:{hex_part}"


def _is_forbidden_filename(filename: str) -> bool:
    lower = filename.lower()
    if ".so." in lower:
        return True
    return any(lower.endswith(ext) for ext in _FORBIDDEN_EXTENSIONS)


def _strip_yaml_comment(line: str) -> str:
    in_single = False
    in_double = False
    escaped = False
    for i, ch in enumerate(line):
        if escaped:
            escaped = False
            continue
        if in_double:
            if ch == "\\":
                escaped = True
            elif ch == '"':
                in_double = False
            continue
        if in_single:
            if ch == "'":
                in_single = False
            continue
        if ch == '"':
            in_double = True
        elif ch == "'":
            in_single = True
        elif ch == "#" and (i == 0 or line[i - 1] == " "):
            return line[:i].rstrip(" ")
    return line.rstrip(" ")


def _parse_yaml_scalar(raw: str, *, plugin_dir: Path) -> Any:
    s = raw.strip()
    if not s:
        return ""
    if s.startswith(("&", "*", "!", "%")):
        _fail(
            "manifest_invalid",
            f"unsupported YAML directive/anchor/tag in {raw!r}",
            plugin_dir,
        )
    if s[0] == '"':
        if len(s) < 2 or s[-1] != '"':
            _fail(
                "manifest_invalid",
                f"unterminated double-quoted string {raw!r}",
                plugin_dir,
            )
        try:
            return json.loads(s)
        except json.JSONDecodeError as exc:
            _fail(
                "manifest_invalid",
                f"invalid double-quoted string {raw!r}: {exc}",
                plugin_dir,
            )
    if s[0] == "'":
        if len(s) < 2 or s[-1] != "'":
            _fail(
                "manifest_invalid",
                f"unterminated single-quoted string {raw!r}",
                plugin_dir,
            )
        inner = s[1:-1]
        # YAML single-quoted strings escape single quotes by doubling them.
        return inner.replace("''", "'")
    if s.startswith(("[", "{")):
        return _parse_yaml_flow(s, plugin_dir=plugin_dir)
    lower = s.lower()
    if lower in ("null", "~"):
        return None
    if lower == "true":
        return True
    if lower == "false":
        return False
    if re.match(r"^[+-]?\d+$", s):
        return int(s)
    if re.match(r"^[+-]?(?:\d+\.\d*|\.\d+)(?:[eE][+-]?\d+)?$", s):
        return float(s)
    return s


def _split_flow_items(inner: str, *, plugin_dir: Path) -> list[str]:
    items: list[str] = []
    buf: list[str] = []
    depth = 0
    in_single = False
    in_double = False
    escaped = False
    for ch in inner:
        if escaped:
            buf.append(ch)
            escaped = False
            continue
        if in_double:
            buf.append(ch)
            if ch == "\\":
                escaped = True
            elif ch == '"':
                in_double = False
            continue
        if in_single:
            buf.append(ch)
            if ch == "'":
                in_single = False
            continue
        if ch == '"':
            in_double = True
            buf.append(ch)
        elif ch == "'":
            in_single = True
            buf.append(ch)
        elif ch in "[{":
            depth += 1
            buf.append(ch)
        elif ch in "]}":
            depth -= 1
            if depth < 0:
                _fail(
                    "manifest_invalid",
                    "unbalanced brackets in flow collection",
                    plugin_dir,
                )
            buf.append(ch)
        elif ch == "," and depth == 0:
            items.append("".join(buf).strip())
            buf = []
        else:
            buf.append(ch)
    if in_single or in_double or depth != 0:
        _fail(
            "manifest_invalid", "unterminated flow collection in manifest", plugin_dir
        )
    tail = "".join(buf).strip()
    if tail:
        items.append(tail)
    return items


def _split_key_value(entry: str, *, plugin_dir: Path) -> tuple[str, str]:
    in_single = False
    in_double = False
    escaped = False
    for i, ch in enumerate(entry):
        if escaped:
            escaped = False
            continue
        if in_double:
            if ch == "\\":
                escaped = True
            elif ch == '"':
                in_double = False
            continue
        if in_single:
            if ch == "'":
                in_single = False
            continue
        if ch == '"':
            in_double = True
        elif ch == "'":
            in_single = True
        elif ch == ":" and (i + 1 == len(entry) or entry[i + 1] == " "):
            raw_key = entry[:i].strip()
            raw_val = entry[i + 1 :].strip()
            key_val = _parse_yaml_scalar(raw_key, plugin_dir=plugin_dir)
            if not isinstance(key_val, str) or not key_val:
                _fail(
                    "manifest_invalid",
                    f"mapping key must be non-empty string, got {raw_key!r}",
                    plugin_dir,
                )
            if key_val in _FORBIDDEN_KEY_NAMES or key_val == "<<":
                _fail(
                    "manifest_invalid", f"forbidden mapping key {key_val!r}", plugin_dir
                )
            return key_val, raw_val
    _fail(
        "manifest_invalid",
        f"expected 'key: value' mapping line, got {entry!r}",
        plugin_dir,
    )
    raise AssertionError("unreachable")


def _parse_yaml_flow(text: str, *, plugin_dir: Path, depth: int = 0) -> Any:
    if depth > MAX_YAML_DEPTH:
        _fail("manifest_invalid", "YAML nesting depth exceeds limit", plugin_dir)
    s = text.strip()
    if s.startswith("[") and s.endswith("]"):
        inner = s[1:-1].strip()
        if not inner:
            return []
        return [
            _parse_yaml_scalar(part, plugin_dir=plugin_dir)
            for part in _split_flow_items(inner, plugin_dir=plugin_dir)
        ]
    if s.startswith("{") and s.endswith("}"):
        inner = s[1:-1].strip()
        if not inner:
            return {}
        out: dict[str, Any] = {}
        for part in _split_flow_items(inner, plugin_dir=plugin_dir):
            key, val_str = _split_key_value(part, plugin_dir=plugin_dir)
            if key in out:
                _fail(
                    "manifest_invalid",
                    f"duplicate key {key!r} in flow mapping",
                    plugin_dir,
                )
            out[key] = (
                _parse_yaml_scalar(val_str, plugin_dir=plugin_dir) if val_str else None
            )
        return out
    _fail("manifest_invalid", f"malformed flow collection {text!r}", plugin_dir)
    return None


def _tokenize_yaml_lines(text: str, *, plugin_dir: Path) -> list[tuple[int, str]]:
    tokens: list[tuple[int, str]] = []
    seen_content = False
    for lineno, raw_line in enumerate(text.splitlines(), start=1):
        if "\t" in raw_line:
            stripped_leading = raw_line.lstrip(" ")
            if "\t" in raw_line[: len(raw_line) - len(stripped_leading)]:
                _fail(
                    "manifest_invalid",
                    f"line {lineno}: tab indentation is forbidden in YAML manifest",
                    plugin_dir,
                )
        cleaned = _strip_yaml_comment(raw_line)
        if not cleaned.strip():
            continue
        stripped = cleaned.lstrip(" ")
        indent = len(cleaned) - len(stripped)
        if stripped == "---":
            if seen_content:
                _fail(
                    "manifest_invalid",
                    "multi-document YAML manifests are forbidden",
                    plugin_dir,
                )
            continue
        if stripped == "...":
            break
        seen_content = True
        tokens.append((indent, stripped))
    return tokens


def _parse_yaml_block(
    tokens: list[tuple[int, str]],
    index: int,
    base_indent: int,
    *,
    plugin_dir: Path,
    depth: int,
) -> tuple[Any, int]:
    if depth > MAX_YAML_DEPTH:
        _fail("manifest_invalid", "YAML nesting depth exceeds limit", plugin_dir)
    if index >= len(tokens):
        return {}, index
    first_indent, first_content = tokens[index]
    if first_indent < base_indent:
        return {}, index
    if first_content == "-" or first_content.startswith("- "):
        return _parse_yaml_list(
            tokens, index, first_indent, plugin_dir=plugin_dir, depth=depth
        )
    return _parse_yaml_mapping(
        tokens, index, first_indent, plugin_dir=plugin_dir, depth=depth
    )


def _parse_yaml_list(
    tokens: list[tuple[int, str]],
    index: int,
    list_indent: int,
    *,
    plugin_dir: Path,
    depth: int,
) -> tuple[list[Any], int]:
    items: list[Any] = []
    while index < len(tokens):
        indent, content = tokens[index]
        if indent < list_indent:
            break
        if indent != list_indent:
            _fail(
                "manifest_invalid",
                f"inconsistent list indentation at {content!r}",
                plugin_dir,
            )
        if not (content == "-" or content.startswith("- ")):
            break
        rest = content[1:].lstrip(" ")
        index += 1
        if not rest:
            if index < len(tokens) and tokens[index][0] > list_indent:
                child, index = _parse_yaml_block(
                    tokens,
                    index,
                    tokens[index][0],
                    plugin_dir=plugin_dir,
                    depth=depth + 1,
                )
                items.append(child)
            else:
                items.append(None)
            continue
        if _looks_like_inline_mapping(rest):
            key, val_str = _split_key_value(rest, plugin_dir=plugin_dir)
            entry: dict[str, Any] = {}
            if val_str:
                entry[key] = _parse_yaml_scalar(val_str, plugin_dir=plugin_dir)
            elif index < len(tokens) and tokens[index][0] > list_indent:
                child, index = _parse_yaml_block(
                    tokens,
                    index,
                    tokens[index][0],
                    plugin_dir=plugin_dir,
                    depth=depth + 1,
                )
                entry[key] = child
            else:
                entry[key] = None
            if index < len(tokens) and tokens[index][0] > list_indent:
                more, index = _parse_yaml_mapping(
                    tokens,
                    index,
                    tokens[index][0],
                    plugin_dir=plugin_dir,
                    depth=depth + 1,
                )
                for mk, mv in more.items():
                    if mk in entry:
                        _fail(
                            "manifest_invalid",
                            f"duplicate key {mk!r} in list item mapping",
                            plugin_dir,
                        )
                    entry[mk] = mv
            items.append(entry)
        else:
            items.append(_parse_yaml_scalar(rest, plugin_dir=plugin_dir))
    return items, index


def _looks_like_inline_mapping(text: str) -> bool:
    if text.startswith(('"', "'", "[", "{")):
        return False
    in_single = False
    in_double = False
    for i, ch in enumerate(text):
        if in_double:
            if ch == '"':
                in_double = False
            continue
        if in_single:
            if ch == "'":
                in_single = False
            continue
        if ch == '"':
            in_double = True
        elif ch == "'":
            in_single = True
        elif ch == ":" and (i + 1 == len(text) or text[i + 1] == " "):
            return True
    return False


def _parse_yaml_mapping(
    tokens: list[tuple[int, str]],
    index: int,
    map_indent: int,
    *,
    plugin_dir: Path,
    depth: int,
) -> tuple[dict[str, Any], int]:
    mapping: dict[str, Any] = {}
    while index < len(tokens):
        indent, content = tokens[index]
        if indent < map_indent:
            break
        if indent != map_indent:
            _fail(
                "manifest_invalid",
                f"inconsistent mapping indentation at {content!r}",
                plugin_dir,
            )
        if content == "-" or content.startswith("- "):
            break
        key, val_str = _split_key_value(content, plugin_dir=plugin_dir)
        if key in mapping:
            _fail(
                "manifest_invalid",
                f"duplicate key {key!r} in YAML manifest",
                plugin_dir,
            )
        index += 1
        if val_str:
            mapping[key] = _parse_yaml_scalar(val_str, plugin_dir=plugin_dir)
        elif index < len(tokens) and tokens[index][0] > map_indent:
            child, index = _parse_yaml_block(
                tokens, index, tokens[index][0], plugin_dir=plugin_dir, depth=depth + 1
            )
            mapping[key] = child
        elif (
            index < len(tokens)
            and tokens[index][0] == map_indent
            and (tokens[index][1] == "-" or tokens[index][1].startswith("- "))
        ):
            # YAML permits sequence items indented at the same column as their mapping key.
            child, index = _parse_yaml_list(
                tokens, index, map_indent, plugin_dir=plugin_dir, depth=depth + 1
            )
            mapping[key] = child
        else:
            mapping[key] = None
    return mapping, index


def _check_json_object_pairs(
    pairs: list[tuple[str, Any]], *, plugin_dir: Path
) -> dict[str, Any]:
    out: dict[str, Any] = {}
    for key, val in pairs:
        if key in _FORBIDDEN_KEY_NAMES:
            _fail("manifest_invalid", f"forbidden JSON key {key!r}", plugin_dir)
        if key in out:
            _fail("manifest_invalid", f"duplicate JSON key {key!r}", plugin_dir)
        out[key] = val
    return out


def _parse_manifest_text(text: str, *, plugin_dir: Path) -> dict[str, Any]:
    for ch in text:
        code = ord(ch)
        if code == 0 or (code < 0x20 and ch not in ("\n", "\r", "\t")) or code == 0x7F:
            _fail(
                "manifest_invalid",
                "manifest contains forbidden control characters",
                plugin_dir,
            )
    stripped = text.strip()
    if not stripped:
        _fail("manifest_invalid", "forge-engine-plugin.yaml is empty", plugin_dir)
    if stripped.startswith("{"):
        try:
            parsed = json.loads(
                stripped,
                object_pairs_hook=lambda pairs: _check_json_object_pairs(
                    pairs, plugin_dir=plugin_dir
                ),
            )
        except json.JSONDecodeError as exc:
            _fail("manifest_invalid", f"invalid JSON manifest: {exc}", plugin_dir)
        if not isinstance(parsed, dict):
            _fail(
                "manifest_invalid", "manifest root must be a mapping object", plugin_dir
            )
        return parsed

    tokens = _tokenize_yaml_lines(text, plugin_dir=plugin_dir)
    if not tokens:
        _fail("manifest_invalid", "forge-engine-plugin.yaml has no content", plugin_dir)
    root, next_idx = _parse_yaml_block(
        tokens, 0, tokens[0][0], plugin_dir=plugin_dir, depth=0
    )
    if next_idx != len(tokens):
        _fail(
            "manifest_invalid",
            "trailing unparsed lines in forge-engine-plugin.yaml",
            plugin_dir,
        )
    if not isinstance(root, dict):
        _fail("manifest_invalid", "manifest root must be a YAML mapping", plugin_dir)
    return root


def _read_regular_file_bounded(
    path: Path, *, max_bytes: int, plugin_dir: Path, label: str
) -> bytes:
    try:
        st = os.lstat(path)
    except OSError as exc:
        _fail("manifest_invalid", f"unable to stat {label}: {exc}", plugin_dir)
    if stat.S_ISLNK(st.st_mode):
        _fail("symlink_forbidden", f"{label} must not be a symlink", plugin_dir)
    if not stat.S_ISREG(st.st_mode):
        _fail("forbidden_file_type", f"{label} must be a regular file", plugin_dir)
    if st.st_size > max_bytes:
        _fail(
            "size_limit_exceeded", f"{label} exceeds {max_bytes} byte limit", plugin_dir
        )
    with path.open("rb") as fh:
        data = fh.read(max_bytes + 1)
    if len(data) > max_bytes:
        _fail(
            "size_limit_exceeded", f"{label} exceeds {max_bytes} byte limit", plugin_dir
        )
    return data


def _parse_checksums_file(checksums_path: Path, *, plugin_dir: Path) -> dict[str, str]:
    raw = _read_regular_file_bounded(
        checksums_path,
        max_bytes=MAX_MANIFEST_BYTES,
        plugin_dir=plugin_dir,
        label=PLUGIN_CHECKSUMS_FILENAME,
    )
    try:
        text = raw.decode("utf-8")
    except UnicodeDecodeError as exc:
        _fail(
            "checksum_invalid",
            f"checksums.sha256 is not valid UTF-8: {exc}",
            plugin_dir,
        )
    out: dict[str, str] = {}
    for lineno, line in enumerate(text.splitlines(), start=1):
        stripped = line.strip()
        if not stripped or stripped.startswith("#"):
            continue
        match = _CHECKSUM_LINE_RE.match(stripped)
        if match is None:
            _fail(
                "checksum_invalid",
                f"checksums.sha256 line {lineno} is malformed",
                plugin_dir,
            )
        digest = f"sha256:{match.group(1)}"
        rel = _normalize_rel_path(
            match.group(2).strip(),
            plugin_dir=plugin_dir,
            label=f"checksums.sha256:{lineno}",
        )
        if rel in out and out[rel] != digest:
            _fail(
                "checksum_mismatch",
                f"conflicting checksums.sha256 entries for {rel!r}",
                plugin_dir,
            )
        out[rel] = digest
    return out


def _validate_manifest_schema(
    manifest: dict[str, Any], *, plugin_dir: Path
) -> tuple[str, dict[str, str], set[str]]:
    api_version = manifest.get("apiVersion")
    if not isinstance(api_version, str) or _API_VERSION_RE.match(api_version) is None:
        _fail(
            "manifest_invalid",
            f"invalid apiVersion {api_version!r}",
            plugin_dir,
        )
    kind = manifest.get("kind")
    if kind != PLUGIN_KIND:
        _fail(
            "manifest_invalid",
            f"unsupported kind {kind!r}, want {PLUGIN_KIND!r}",
            plugin_dir,
        )
    spec = manifest.get("spec")
    if not isinstance(spec, dict):
        _fail("manifest_invalid", "manifest spec must be a mapping", plugin_dir)

    protocol_version = spec.get("protocolVersion")
    if protocol_version != FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION:
        _fail(
            "protocol_version_mismatch",
            f"unsupported protocolVersion {protocol_version!r}, want {FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION!r}",
            plugin_dir,
        )

    entrypoint = spec.get("entrypoint")
    if (
        not isinstance(entrypoint, str)
        or len(entrypoint) > 256
        or _ENTRYPOINT_RE.match(entrypoint) is None
        or any(
            seg.startswith("__") and seg.endswith("__") for seg in entrypoint.split(".")
        )
    ):
        _fail(
            "entrypoint_invalid",
            f"invalid spec.entrypoint {entrypoint!r}",
            plugin_dir,
        )

    methods = spec.get("methods")
    if not isinstance(methods, list) or not all(isinstance(m, str) for m in methods):
        _fail(
            "missing_methods", "spec.methods must be a list of method names", plugin_dir
        )
    method_set = set(methods)
    missing_methods = [m for m in REQUIRED_ENGINE_PLUGIN_METHODS if m not in method_set]
    if missing_methods:
        _fail(
            "missing_methods",
            f"spec.methods is missing required methods: {', '.join(missing_methods)}",
            plugin_dir,
        )

    raw_optional_methods = spec.get("optionalMethods")
    optional_method_set: set[str] = set()
    if raw_optional_methods is not None:
        if not isinstance(raw_optional_methods, list) or not all(
            isinstance(m, str) and m.strip() for m in raw_optional_methods
        ):
            _fail(
                "manifest_invalid",
                "spec.optionalMethods must be a list of non-empty method names when provided",
                plugin_dir,
            )
        optional_method_set = set(raw_optional_methods)
    declared_methods = method_set | optional_method_set

    spec_checksums: dict[str, str] = {}
    raw_checksums = spec.get("checksums")
    if raw_checksums is not None:
        if not isinstance(raw_checksums, dict):
            _fail(
                "checksum_invalid",
                "spec.checksums must be a mapping when provided",
                plugin_dir,
            )
        for raw_path, raw_digest in raw_checksums.items():
            rel = _normalize_rel_path(
                str(raw_path),
                plugin_dir=plugin_dir,
                label="spec.checksums path",
            )
            spec_checksums[rel] = _normalize_sha256_digest(
                raw_digest,
                plugin_dir=plugin_dir,
                label=f"spec.checksums[{rel!r}]",
            )

    return entrypoint, spec_checksums, declared_methods


def _merge_expected_checksums(
    spec_checksums: dict[str, str],
    file_checksums: dict[str, str],
    *,
    plugin_dir: Path,
) -> dict[str, str]:
    merged: dict[str, str] = {}

    def _canonical_key(rel: str) -> str:
        if rel == PLUGIN_MANIFEST_FILENAME or rel.startswith(
            f"{PLUGIN_PYTHON_SUBDIR}/"
        ):
            return rel
        # Allow spec.checksums keys relative to python/ when unambiguous.
        if (plugin_dir / PLUGIN_PYTHON_SUBDIR / rel).exists() and not (
            plugin_dir / rel
        ).exists():
            return f"{PLUGIN_PYTHON_SUBDIR}/{rel}"
        return rel

    for source_map in (spec_checksums, file_checksums):
        for rel, digest in source_map.items():
            canon = _canonical_key(rel)
            if canon in merged and not hmac.compare_digest(merged[canon], digest):
                _fail(
                    "checksum_mismatch",
                    f"checksum conflict between spec.checksums and {PLUGIN_CHECKSUMS_FILENAME} for {canon!r}",
                    plugin_dir,
                )
            merged[canon] = digest

    if not merged:
        _fail(
            "checksum_invalid",
            "plugin bundle must provide spec.checksums or checksums.sha256 covering python/",
            plugin_dir,
        )
    return merged


def _walk_and_verify_python_tree(
    plugin_dir: Path,
    expected_checksums: dict[str, str],
    manifest_raw: bytes,
) -> set[str]:
    python_dir = plugin_dir / PLUGIN_PYTHON_SUBDIR
    try:
        py_st = os.lstat(python_dir)
    except OSError as exc:
        _fail(
            "manifest_invalid",
            f"missing python/ directory in plugin bundle: {exc}",
            plugin_dir,
        )
    if stat.S_ISLNK(py_st.st_mode):
        _fail(
            "symlink_forbidden", "python/ directory must not be a symlink", plugin_dir
        )
    if not stat.S_ISDIR(py_st.st_mode):
        _fail("manifest_invalid", "python/ must be a directory", plugin_dir)

    verified_files: set[str] = set()
    total_bytes = 0
    file_count = 0

    def _walk(cur_dir: Path, rel_prefix: str) -> None:
        nonlocal total_bytes, file_count
        entries = sorted(os.scandir(cur_dir), key=lambda e: e.name)
        for entry in entries:
            name = entry.name
            rel_path = f"{rel_prefix}/{name}"
            try:
                st = os.lstat(entry.path)
            except OSError as exc:
                _fail(
                    "manifest_invalid", f"unable to stat {rel_path}: {exc}", plugin_dir
                )
            if stat.S_ISLNK(st.st_mode):
                _fail(
                    "symlink_forbidden",
                    f"symlink forbidden at {rel_path!r}",
                    plugin_dir,
                )
            if stat.S_ISDIR(st.st_mode):
                if name == "__pycache__":
                    _fail(
                        "forbidden_binary",
                        f"__pycache__ directory forbidden at {rel_path!r}",
                        plugin_dir,
                    )
                _walk(Path(entry.path), rel_path)
                continue
            if not stat.S_ISREG(st.st_mode):
                _fail(
                    "forbidden_file_type",
                    f"non-regular file forbidden at {rel_path!r}",
                    plugin_dir,
                )
            if _is_forbidden_filename(name):
                _fail(
                    "forbidden_binary",
                    f"forbidden file extension at {rel_path!r}",
                    plugin_dir,
                )

            file_count += 1
            if file_count > MAX_PLUGIN_FILES:
                _fail(
                    "size_limit_exceeded",
                    f"plugin file count exceeds {MAX_PLUGIN_FILES}",
                    plugin_dir,
                )
            data = _read_regular_file_bounded(
                Path(entry.path),
                max_bytes=MAX_PLUGIN_FILE_BYTES,
                plugin_dir=plugin_dir,
                label=rel_path,
            )
            total_bytes += len(data)
            if total_bytes > MAX_PLUGIN_TOTAL_BYTES:
                _fail(
                    "size_limit_exceeded",
                    f"plugin total size exceeds {MAX_PLUGIN_TOTAL_BYTES} bytes",
                    plugin_dir,
                )
            if data.startswith(_ELF_MAGIC):
                _fail(
                    "forbidden_binary",
                    f"ELF binary magic forbidden at {rel_path!r}",
                    plugin_dir,
                )

            expected = expected_checksums.get(rel_path)
            if expected is None:
                _fail(
                    "unlisted_file",
                    f"file {rel_path!r} is not listed in plugin checksum manifest",
                    plugin_dir,
                )
            actual = f"sha256:{hashlib.sha256(data).hexdigest()}"
            if not hmac.compare_digest(actual, expected):
                _fail(
                    "checksum_mismatch",
                    f"SHA-256 mismatch for {rel_path!r}: got {actual}, expected {expected}",
                    plugin_dir,
                )
            verified_files.add(rel_path)

    _walk(python_dir, PLUGIN_PYTHON_SUBDIR)

    if not verified_files:
        _fail(
            "manifest_invalid",
            "plugin python/ directory contains no verified files",
            plugin_dir,
        )

    # Verify every listed checksum entry exists and matches disk.
    manifest_digest = f"sha256:{hashlib.sha256(manifest_raw).hexdigest()}"
    for rel_path, expected_digest in expected_checksums.items():
        if rel_path in verified_files:
            continue
        if rel_path == PLUGIN_MANIFEST_FILENAME:
            if not hmac.compare_digest(manifest_digest, expected_digest):
                _fail(
                    "checksum_mismatch",
                    f"SHA-256 mismatch for {PLUGIN_MANIFEST_FILENAME}",
                    plugin_dir,
                )
            continue
        target = plugin_dir / rel_path
        # Check every intermediate path segment for symlinks before reading.
        walk_part = plugin_dir
        for seg in rel_path.split("/")[:-1]:
            walk_part = walk_part / seg
            try:
                seg_st = os.lstat(walk_part)
            except OSError:
                _fail(
                    "checksum_mismatch",
                    f"checksum manifest lists missing path {rel_path!r}",
                    plugin_dir,
                )
            if stat.S_ISLNK(seg_st.st_mode):
                _fail(
                    "symlink_forbidden",
                    f"symlink forbidden in path {rel_path!r}",
                    plugin_dir,
                )
            if not stat.S_ISDIR(seg_st.st_mode):
                _fail(
                    "forbidden_file_type",
                    f"non-directory parent in path {rel_path!r}",
                    plugin_dir,
                )
        if not target.exists() and not os.path.islink(target):
            _fail(
                "checksum_mismatch",
                f"checksum manifest lists missing file {rel_path!r}",
                plugin_dir,
            )
        if _is_forbidden_filename(target.name):
            _fail(
                "forbidden_binary",
                f"forbidden file extension at {rel_path!r}",
                plugin_dir,
            )
        data = _read_regular_file_bounded(
            target,
            max_bytes=MAX_PLUGIN_FILE_BYTES,
            plugin_dir=plugin_dir,
            label=rel_path,
        )
        if data.startswith(_ELF_MAGIC):
            _fail(
                "forbidden_binary",
                f"ELF binary magic forbidden at {rel_path!r}",
                plugin_dir,
            )
        actual = f"sha256:{hashlib.sha256(data).hexdigest()}"
        if not hmac.compare_digest(actual, expected_digest):
            _fail(
                "checksum_mismatch",
                f"SHA-256 mismatch for {rel_path!r}: got {actual}, expected {expected_digest}",
                plugin_dir,
            )

    return verified_files


_PLUGIN_IMPORT_LOCK = threading.Lock()
_LOADED_PLUGIN_DIGESTS: dict[str, tuple[str, str]] = {}


def _compute_bundle_digest(
    expected_checksums: Mapping[str, str], verified_files: set[str]
) -> str:
    h = hashlib.sha256()
    for rel in sorted(verified_files):
        h.update(rel.encode("utf-8"))
        h.update(b"\x00")
        h.update(str(expected_checksums.get(rel, "")).encode("ascii"))
        h.update(b"\n")
    return h.hexdigest()


def _import_verified_entrypoint(
    plugin_dir: Path,
    entrypoint: str,
    verified_files: set[str],
    bundle_digest: str,
) -> Any:
    parts = entrypoint.split(".")
    rel_module = f"{PLUGIN_PYTHON_SUBDIR}/{'/'.join(parts)}.py"
    rel_pkg_init = f"{PLUGIN_PYTHON_SUBDIR}/{'/'.join(parts)}/__init__.py"
    if rel_module not in verified_files and rel_pkg_init not in verified_files:
        _fail(
            "entrypoint_invalid",
            f"entrypoint {entrypoint!r} does not resolve to a verified file under python/",
            plugin_dir,
        )

    python_dir = (plugin_dir / PLUGIN_PYTHON_SUBDIR).resolve()
    python_dir_str = str(python_dir)
    top_pkg = parts[0]

    with _PLUGIN_IMPORT_LOCK:
        # Evict cached plugin modules if the top-level package came from a different dir
        # or if the verified content digest at the same path changed.
        content_changed = _LOADED_PLUGIN_DIGESTS.get(top_pkg) != (
            python_dir_str,
            bundle_digest,
        )
        for mod_name in list(sys.modules):
            if mod_name == top_pkg or mod_name.startswith(f"{top_pkg}."):
                if content_changed:
                    sys.modules.pop(mod_name, None)
                    continue
                mod_obj = sys.modules.get(mod_name)
                mod_file = getattr(mod_obj, "__file__", None)
                inside_dir = False
                if mod_file:
                    try:
                        Path(mod_file).resolve().relative_to(python_dir)
                        inside_dir = True
                    except ValueError:
                        inside_dir = False
                if not inside_dir:
                    sys.modules.pop(mod_name, None)

        prev_dont_write = sys.dont_write_bytecode
        inserted_path = False
        try:
            sys.dont_write_bytecode = True
            if python_dir_str not in sys.path:
                sys.path.insert(0, python_dir_str)
                inserted_path = True
            importlib.invalidate_caches()
            module = importlib.import_module(entrypoint)
        except Exception as exc:
            _fail(
                "import_failed",
                f"failed importing entrypoint {entrypoint!r}: {exc}",
                plugin_dir,
            )
        finally:
            sys.dont_write_bytecode = prev_dont_write
            if inserted_path:
                with contextlib.suppress(ValueError):
                    sys.path.remove(python_dir_str)

        mod_file = getattr(module, "__file__", None)
        if not mod_file:
            _fail(
                "entrypoint_invalid",
                f"imported entrypoint {entrypoint!r} has no __file__ inside verified python/",
                plugin_dir,
            )
        resolved_file = Path(mod_file).resolve()
        try:
            resolved_file.relative_to(python_dir)
        except ValueError:
            _fail(
                "entrypoint_invalid",
                f"imported entrypoint {entrypoint!r} resolved outside verified python/: {resolved_file}",
                plugin_dir,
            )
        _LOADED_PLUGIN_DIGESTS[top_pkg] = (python_dir_str, bundle_digest)
        return module


def load_engine_plugin(
    plugin_dir: str | Path | None = None,
    *,
    env: Mapping[str, str] | None = None,
) -> LoadedEnginePlugin | None:
    """Validate forge-engine-plugin.yaml + SHA-256 checksums fail-closed and return the plugin.

    Returns None cleanly when GPUSTACK_FORGE_ENGINE_PLUGIN_DIR is unset/empty, the directory
    does not exist, or no forge-engine-plugin.yaml is staged inside the directory.
    Raises EnginePluginLoadError on any schema, protocol, checksum, or filesystem violation.
    """
    if plugin_dir is None:
        source_env = env if env is not None else os.environ
        raw_dir = source_env.get(ENV_FORGE_ENGINE_PLUGIN_DIR, "").strip()
        if not raw_dir:
            return None
        root = Path(raw_dir)
    else:
        raw_dir = str(plugin_dir).strip()
        if not raw_dir:
            return None
        root = Path(raw_dir)

    if not root.exists() and not os.path.islink(root):
        return None
    try:
        root_st = os.lstat(root)
    except OSError as exc:
        _fail("manifest_invalid", f"unable to stat plugin dir: {exc}", root)
    if stat.S_ISLNK(root_st.st_mode):
        _fail("symlink_forbidden", "plugin root directory must not be a symlink", root)
    if not stat.S_ISDIR(root_st.st_mode):
        _fail("manifest_invalid", "plugin root path is not a directory", root)

    manifest_path = root / PLUGIN_MANIFEST_FILENAME
    if not manifest_path.exists() and not os.path.islink(manifest_path):
        return None

    manifest_raw = _read_regular_file_bounded(
        manifest_path,
        max_bytes=MAX_MANIFEST_BYTES,
        plugin_dir=root,
        label=PLUGIN_MANIFEST_FILENAME,
    )
    try:
        manifest_text = manifest_raw.decode("utf-8")
    except UnicodeDecodeError as exc:
        _fail(
            "manifest_invalid",
            f"forge-engine-plugin.yaml is not valid UTF-8: {exc}",
            root,
        )

    manifest = _parse_manifest_text(manifest_text, plugin_dir=root)
    entrypoint, spec_checksums, declared_methods = _validate_manifest_schema(
        manifest, plugin_dir=root
    )

    file_checksums: dict[str, str] = {}
    checksums_path = root / PLUGIN_CHECKSUMS_FILENAME
    if checksums_path.exists() or os.path.islink(checksums_path):
        file_checksums = _parse_checksums_file(checksums_path, plugin_dir=root)

    expected_checksums = _merge_expected_checksums(
        spec_checksums, file_checksums, plugin_dir=root
    )
    verified_files = _walk_and_verify_python_tree(
        root, expected_checksums, manifest_raw
    )
    bundle_digest = _compute_bundle_digest(expected_checksums, verified_files)
    module = _import_verified_entrypoint(
        root, entrypoint, verified_files, bundle_digest
    )

    callables: dict[str, Callable[..., Any]] = {}
    missing_callables: list[str] = []
    for method_name in REQUIRED_ENGINE_PLUGIN_METHODS:
        fn = getattr(module, method_name, None)
        if not callable(fn):
            missing_callables.append(method_name)
        else:
            callables[method_name] = fn
    if missing_callables:
        _fail(
            "missing_methods",
            f"entrypoint {entrypoint!r} is missing callable methods: {', '.join(missing_callables)}",
            root,
        )

    optional_callables: dict[str, Callable[..., Any] | None] = {}
    for method_name in OPTIONAL_ENGINE_PLUGIN_METHODS:
        fn = getattr(module, method_name, None)
        if fn is None:
            if method_name in declared_methods:
                _fail(
                    "missing_methods",
                    f"entrypoint {entrypoint!r} declared optional method {method_name!r} but it is missing or None",
                    root,
                )
            optional_callables[method_name] = None
        elif callable(fn):
            optional_callables[method_name] = fn
        else:
            _fail(
                "missing_methods",
                f"entrypoint {entrypoint!r} defines non-callable optional method {method_name!r}",
                root,
            )

    return LoadedEnginePlugin(
        plugin_dir=root.resolve(),
        protocol_version=FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION,
        entrypoint=entrypoint,
        manifest=manifest,
        discover_and_probe=callables["discover_and_probe"],
        build_stock_callable=callables["build_stock_callable"],
        generate_inputs=callables["generate_inputs"],
        install_dispatch=callables["install_dispatch"],
        apply_artifact=optional_callables["apply_artifact"],
        revert_artifact=optional_callables["revert_artifact"],
        resolve_launch_contract=optional_callables["resolve_launch_contract"],
        collect_post_deploy_diagnostics=optional_callables[
            "collect_post_deploy_diagnostics"
        ],
        introspect_execution_topology=optional_callables[
            "introspect_execution_topology"
        ],
        resolve_dispatch_policy=optional_callables["resolve_dispatch_policy"],
        verify_dispatch_admissibility=optional_callables[
            "verify_dispatch_admissibility"
        ],
        worker_probe_rpc=optional_callables["worker_probe_rpc"],
        on_model_loaded=optional_callables["on_model_loaded"],
    )


_PROCESS_STATE_LOCK = threading.Lock()
_PLUGIN_MUTATION_LOCK = threading.Lock()
_PROCESS_WORKER_BOOT_ID = str(uuid.uuid4())
_PROCESS_WORKER_RANK = 0
_PROCESS_KERNEL_REPORT: dict[str, Any] = {}
_PROCESS_ACTIVE_PLUGIN: LoadedEnginePlugin | None = None
_DIAGNOSTICS_CACHE_TTL_SECONDS = 5.0
_DIAGNOSTICS_CACHE_MONO: float = 0.0
_DIAGNOSTICS_CACHE_VALUE: dict[str, Any] | None = None
_PLUGIN_RPC_TIMEOUT_SECONDS = 30.0
_PLUGIN_DIAGNOSTICS_TIMEOUT_SECONDS = 5.0
_ASYNC_TIMEOUT_ERRORS: tuple[type[BaseException], ...] = (
    TimeoutError,
    asyncio.TimeoutError,
)


def _clear_active_plugin() -> None:
    """Clear the cached active plugin and diagnostics cache under lock."""
    global _PROCESS_ACTIVE_PLUGIN, _DIAGNOSTICS_CACHE_MONO, _DIAGNOSTICS_CACHE_VALUE
    with _PROCESS_STATE_LOCK:
        _PROCESS_ACTIVE_PLUGIN = None
        _DIAGNOSTICS_CACHE_MONO = 0.0
        _DIAGNOSTICS_CACHE_VALUE = None


def reset_process_plugin_state() -> None:
    """Clear in-process plugin dispatch report cache (used by tests)."""
    global _PROCESS_WORKER_RANK, _PROCESS_ACTIVE_PLUGIN
    global _DIAGNOSTICS_CACHE_MONO, _DIAGNOSTICS_CACHE_VALUE
    with _PROCESS_STATE_LOCK:
        _PROCESS_WORKER_RANK = 0
        _PROCESS_KERNEL_REPORT.clear()
        _PROCESS_ACTIVE_PLUGIN = None
        _DIAGNOSTICS_CACHE_MONO = 0.0
        _DIAGNOSTICS_CACHE_VALUE = None


def set_process_worker_identity(
    *, rank: int | None = None, worker_boot_id: str | None = None
) -> None:
    """Record current worker rank and boot ID for plugin report enrichment."""
    global _PROCESS_WORKER_RANK, _PROCESS_WORKER_BOOT_ID
    with _PROCESS_STATE_LOCK:
        if rank is not None:
            _PROCESS_WORKER_RANK = int(rank)
        if worker_boot_id:
            _PROCESS_WORKER_BOOT_ID = str(worker_boot_id)


def get_process_worker_boot_id() -> str:
    """Return this process's stable worker_boot_id."""
    with _PROCESS_STATE_LOCK:
        return _PROCESS_WORKER_BOOT_ID


def record_process_kernel_report(report: Mapping[str, Any] | None) -> None:
    """Store the latest plugin-reported kernel status for /ready and /runtime_config."""
    global _DIAGNOSTICS_CACHE_MONO, _DIAGNOSTICS_CACHE_VALUE
    with _PROCESS_STATE_LOCK:
        _PROCESS_KERNEL_REPORT.clear()
        if isinstance(report, Mapping):
            _PROCESS_KERNEL_REPORT.update(dict(report))
        _DIAGNOSTICS_CACHE_MONO = 0.0
        _DIAGNOSTICS_CACHE_VALUE = None


def get_process_kernel_report(*, engine: str | None = None) -> dict[str, Any]:
    """Return the latest plugin-reported kernel status for this process, or {} when inactive."""
    global _DIAGNOSTICS_CACHE_MONO, _DIAGNOSTICS_CACHE_VALUE
    del engine
    now = time.monotonic()
    with _PROCESS_STATE_LOCK:
        report = dict(_PROCESS_KERNEL_REPORT)
        plugin = _PROCESS_ACTIVE_PLUGIN
        cached_diag = (
            dict(_DIAGNOSTICS_CACHE_VALUE)
            if _DIAGNOSTICS_CACHE_VALUE is not None
            and (now - _DIAGNOSTICS_CACHE_MONO) < _DIAGNOSTICS_CACHE_TTL_SECONDS
            else None
        )
    if not report:
        raw_dir = os.environ.get(ENV_KERNEL_ARTIFACT_DIR, "").strip()
        if raw_dir and _read_artifact_manifest_dict(raw_dir) is None:
            report = {
                "loaded_kernel_keys": [],
                "kernel_load_error": UNSUPPORTED_KERNEL_ARTIFACT_ERROR,
            }
    # Never mix stale healthy diagnostics into an error report.
    if report.get("kernel_load_error"):
        return report
    if cached_diag is not None:
        if cached_diag:
            report["plugin_post_deploy_diagnostics"] = cached_diag
        return report
    if plugin is not None and callable(plugin.collect_post_deploy_diagnostics):
        try:
            diag = plugin.collect_post_deploy_diagnostics()
            diag_dict = dict(diag) if isinstance(diag, Mapping) else {}
            with _PROCESS_STATE_LOCK:
                if _PROCESS_ACTIVE_PLUGIN is plugin:
                    _DIAGNOSTICS_CACHE_VALUE = dict(diag_dict)
                    _DIAGNOSTICS_CACHE_MONO = time.monotonic()
            if diag_dict:
                report["plugin_post_deploy_diagnostics"] = diag_dict
        except Exception:
            LOGGER.debug("Plugin collect_post_deploy_diagnostics failed", exc_info=True)
    return report


def _sum_int_counters(a: Mapping[str, Any], b: Mapping[str, Any]) -> dict[str, int]:
    keys = set(a.keys()) | set(b.keys())
    out: dict[str, int] = {}
    for k in sorted(keys):
        av = a.get(k, 0)
        bv = b.get(k, 0)
        ai = int(av) if isinstance(av, int) and not isinstance(av, bool) else 0
        bi = int(bv) if isinstance(bv, int) and not isinstance(bv, bool) else 0
        out[str(k)] = max(0, ai) + max(0, bi)
    return out


def aggregate_kernel_reports(
    rank_reports: Sequence[Mapping[str, Any]],
) -> dict[str, Any]:
    """Aggregate per-rank plugin kernel reports into one summary for /ready and /runtime_config."""
    present = [dict(r) for r in rank_reports if isinstance(r, Mapping) and r]
    if not present:
        return {}

    key_sets: list[set[str]] = []
    digests: list[str] = []
    errors: list[str] = []
    summed_stats: dict[str, dict[str, int]] = {}
    summed_by_format: dict[str, dict[str, int]] = {}
    worker_ranks: list[dict[str, Any]] = []
    seen_boots: set[str] = set()
    latest_diag: dict[str, Any] | None = None

    for rep in present:
        raw_keys = rep.get("loaded_kernel_keys")
        if isinstance(raw_keys, list):
            key_sets.append({str(k) for k in raw_keys if isinstance(k, str) and k})
        raw_dig = rep.get("dispatch_manifest_digest")
        if isinstance(raw_dig, str) and raw_dig.strip():
            digests.append(raw_dig.strip())
        raw_err = rep.get("kernel_load_error")
        if isinstance(raw_err, str) and raw_err.strip():
            errors.append(raw_err.strip())
        raw_stats = rep.get("kernel_dispatch_stats")
        if isinstance(raw_stats, Mapping):
            for k, v in raw_stats.items():
                if isinstance(v, Mapping):
                    ks = str(k)
                    summed_stats[ks] = (
                        _sum_int_counters(summed_stats[ks], v)
                        if ks in summed_stats
                        else _sum_int_counters({}, v)
                    )
        raw_fmt = rep.get("kernel_dispatch_by_format")
        if isinstance(raw_fmt, Mapping):
            for fmt, v in raw_fmt.items():
                if isinstance(v, Mapping):
                    fs = str(fmt)
                    summed_by_format[fs] = (
                        _sum_int_counters(summed_by_format[fs], v)
                        if fs in summed_by_format
                        else _sum_int_counters({}, v)
                    )
        raw_diag = rep.get("plugin_post_deploy_diagnostics")
        if isinstance(raw_diag, Mapping) and raw_diag:
            latest_diag = dict(raw_diag)
        raw_workers = rep.get("worker_ranks")
        if isinstance(raw_workers, list):
            for item in raw_workers:
                if not isinstance(item, Mapping):
                    continue
                bid = str(item.get("worker_boot_id") or "")
                if bid and bid in seen_boots:
                    continue
                if bid:
                    seen_boots.add(bid)
                worker_ranks.append(dict(item))
                w_diag = item.get("plugin_post_deploy_diagnostics")
                if isinstance(w_diag, Mapping) and w_diag and latest_diag is None:
                    latest_diag = dict(w_diag)

    common_keys = sorted(set.intersection(*key_sets)) if key_sets else []
    out: dict[str, Any] = {"loaded_kernel_keys": common_keys}
    if digests:
        unique_digests = sorted(set(digests))
        out["dispatch_manifest_digest"] = unique_digests[0]
        if len(unique_digests) > 1 and not errors:
            errors.append(UNSUPPORTED_KERNEL_ARTIFACT_ERROR)
    if errors:
        out["kernel_load_error"] = errors[0]
    if summed_stats:
        out["kernel_dispatch_stats"] = {
            k: summed_stats[k] for k in sorted(summed_stats)
        }
    if summed_by_format:
        out["kernel_dispatch_by_format"] = {
            k: summed_by_format[k] for k in sorted(summed_by_format)
        }
    if worker_ranks:
        out["worker_ranks"] = worker_ranks
    if latest_diag:
        out["plugin_post_deploy_diagnostics"] = latest_diag
    return out


def _read_artifact_manifest_dict(
    artifact_dir: str | None = None,
) -> dict[str, Any] | None:
    raw_dir = (artifact_dir or os.environ.get(ENV_KERNEL_ARTIFACT_DIR, "")).strip()
    if not raw_dir:
        return None
    manifest_path = Path(raw_dir) / "dispatch-manifest.json"
    if not manifest_path.is_file():
        return None
    try:
        data = json.loads(manifest_path.read_text(encoding="utf-8"))
        return data if isinstance(data, dict) else None
    except (OSError, json.JSONDecodeError):
        return None


def delegate_worker_probe_rpc(
    worker: Any,
    *,
    engine: str,
    op: str,
    payload: Mapping[str, Any],
) -> dict[str, Any]:
    """Delegate a rank-0 worker probe RPC to an override handler or the staged ForgeEnginePlugin/v1."""
    global _PROCESS_ACTIVE_PLUGIN
    rpc_payload = dict(payload) if isinstance(payload, Mapping) else {}
    handler = getattr(worker, "_gpustack_plugin_probe_rpc", None)
    if callable(handler):
        try:
            res = handler(op, rpc_payload)
        except Exception as exc:
            LOGGER.warning(
                "Worker _gpustack_plugin_probe_rpc failed for %s op=%s",
                engine,
                op,
                exc_info=True,
            )
            return {
                "ok": False,
                "error_code": "probe_worker_error",
                "message": str(exc),
            }
        return dict(res) if isinstance(res, Mapping) else {"ok": True, "result": res}

    raw_dir = os.environ.get(ENV_FORGE_ENGINE_PLUGIN_DIR, "").strip()
    if not raw_dir:
        return {
            "ok": False,
            "error_code": "engine_plugin_required",
            "message": "ENGINE_PLUGIN_REQUIRED: ForgeEnginePlugin/v1 bundle not staged in worker",
        }

    active_plugin: LoadedEnginePlugin | None = None
    if not os.path.islink(raw_dir):
        resolved_dir = Path(raw_dir).resolve()
        with _PROCESS_STATE_LOCK:
            cached = _PROCESS_ACTIVE_PLUGIN
        if cached is not None and cached.plugin_dir == resolved_dir:
            active_plugin = cached

    if active_plugin is None:
        try:
            active_plugin = load_engine_plugin(raw_dir)
        except EnginePluginLoadError as exc:
            return {
                "ok": False,
                "error_code": "engine_plugin_load_error",
                "message": str(exc),
            }
        if active_plugin is not None:
            with _PROCESS_STATE_LOCK:
                _PROCESS_ACTIVE_PLUGIN = active_plugin

    if active_plugin is None:
        return {
            "ok": False,
            "error_code": "engine_plugin_required",
            "message": "ENGINE_PLUGIN_REQUIRED: ForgeEnginePlugin/v1 bundle not staged in worker",
        }

    if callable(active_plugin.worker_probe_rpc):
        try:
            res = active_plugin.worker_probe_rpc(worker, engine, op, rpc_payload)
        except Exception as exc:
            LOGGER.warning(
                "ForgeEnginePlugin/v1 worker_probe_rpc failed for %s op=%s",
                engine,
                op,
                exc_info=True,
            )
            return {
                "ok": False,
                "error_code": "probe_worker_error",
                "message": str(exc),
            }
        return dict(res) if isinstance(res, Mapping) else {"ok": True, "result": res}

    return {
        "ok": False,
        "error_code": "unsupported_engine_version",
        "message": f"Loaded ForgeEnginePlugin/v1 does not expose worker_probe_rpc for {engine}",
    }


def attach_plugin_model_runner_hook(
    mod: Any,
    *,
    target_name: str,
    engine: str,
    class_names: tuple[str, ...],
) -> None:
    """Wrap model-runner load_model to delegate kernel dispatch to the :ro-mounted plugin."""
    global _PROCESS_ACTIVE_PLUGIN
    if mod is None:
        return
    try:
        plugin = load_engine_plugin()
    except EnginePluginLoadError as exc:
        record_process_kernel_report(
            {
                "loaded_kernel_keys": [],
                "kernel_load_error": f"engine_plugin_load_error:{exc.code}",
            }
        )
        return
    if plugin is None:
        return

    with _PROCESS_STATE_LOCK:
        _PROCESS_ACTIVE_PLUGIN = plugin

    for cls_name in class_names:
        runner_cls = getattr(mod, cls_name, None)
        if not isinstance(runner_cls, type):
            continue
        orig_load = getattr(runner_cls, "load_model", None)
        if not callable(orig_load) or getattr(
            orig_load, "_gpustack_plugin_wrapped", False
        ):
            continue

        def _make_wrapped(
            orig_fn: Callable[..., Any],
            eng: str,
            tgt: str,
            active_plugin: LoadedEnginePlugin,
        ) -> Callable[..., Any]:
            def _wrapped_load_model(self: Any, *args: Any, **kwargs: Any) -> Any:
                manifest = _read_artifact_manifest_dict()
                artifact_dir = os.environ.get(ENV_KERNEL_ARTIFACT_DIR, "").strip()
                if isinstance(manifest, dict) and manifest:
                    try:
                        active_plugin.install_dispatch(
                            {
                                "engine": eng,
                                "target": tgt,
                                "model_runner": self,
                                "model": None,
                                "phase": "pre_load",
                                "artifact_dir": artifact_dir,
                            },
                            manifest,
                            None,
                        )
                    except Exception:
                        LOGGER.warning(
                            "ForgeEnginePlugin/v1 pre_load install_dispatch failed on %s",
                            tgt,
                            exc_info=True,
                        )
                result = orig_fn(self, *args, **kwargs)
                if isinstance(manifest, dict) and manifest:
                    try:
                        post_res = active_plugin.install_dispatch(
                            {
                                "engine": eng,
                                "target": tgt,
                                "model_runner": self,
                                "model": getattr(self, "model", None),
                                "phase": "post_load",
                                "artifact_dir": artifact_dir,
                            },
                            manifest,
                            None,
                        )
                        if isinstance(post_res, Mapping):
                            record_process_kernel_report(post_res)
                    except Exception:
                        LOGGER.warning(
                            "ForgeEnginePlugin/v1 post_load install_dispatch failed on %s",
                            tgt,
                            exc_info=True,
                        )
                elif not manifest and callable(active_plugin.on_model_loaded):
                    try:
                        active_plugin.on_model_loaded(
                            {
                                "engine": eng,
                                "target": tgt,
                                "model_runner": self,
                                "model": getattr(self, "model", None),
                                "phase": "post_load",
                            }
                        )
                    except Exception:
                        LOGGER.warning(
                            "ForgeEnginePlugin/v1 post_load on_model_loaded failed on %s",
                            tgt,
                            exc_info=True,
                        )
                return result

            _wrapped_load_model._gpustack_plugin_wrapped = True  # type: ignore[attr-defined]
            return _wrapped_load_model

        try:
            runner_cls.load_model = _make_wrapped(  # type: ignore[attr-defined]
                orig_load, engine, target_name, plugin
            )
        except Exception:
            LOGGER.debug(
                "Could not wrap %s.load_model for plugin dispatch",
                cls_name,
                exc_info=True,
            )


async def _invoke_plugin_callable(
    fn: Callable[..., Any],
    *args: Any,
    timeout: float,
) -> Any:
    """Execute a sync or async plugin callable without stalling the ASGI event loop."""
    if inspect.iscoroutinefunction(fn):
        return await asyncio.wait_for(fn(*args), timeout=timeout)
    res = await asyncio.wait_for(asyncio.to_thread(fn, *args), timeout=timeout)
    if inspect.isawaitable(res):
        return await asyncio.wait_for(res, timeout=timeout)
    return res


def _has_report_fields(mapping: Mapping[str, Any]) -> bool:
    return any(
        k in mapping
        for k in (
            "loaded_kernel_keys",
            "dispatch_manifest_digest",
            "kernel_load_error",
            "kernel_dispatch_stats",
        )
    )


class _PluginMutationBusyError(RuntimeError):
    """Raised when an earlier apply/revert plugin mutation is still in flight."""


def _close_abandoned_awaitable(obj: Any) -> None:
    """Close an abandoned awaitable/coroutine without raising or leaking exceptions."""
    close_fn = getattr(obj, "close", None)
    if not callable(close_fn):
        return
    try:
        close_fn()
    except Exception:
        LOGGER.debug("Failed closing abandoned plugin awaitable", exc_info=True)


async def _invoke_plugin_mutation(
    fn: Callable[..., Any],
    *args: Any,
    timeout: float,
) -> Any:
    """Serialize sync/async plugin mutations with single-flight protection.

    Acquires _PLUGIN_MUTATION_LOCK before invoking fn and keeps it held
    continuously across any returned awaitable. If a previous timed-out sync
    call is still running on a worker thread, non-blocking acquisition fails
    fast with _PluginMutationBusyError so mutations never interleave.
    """
    if not _PLUGIN_MUTATION_LOCK.acquire(blocking=False):
        raise _PluginMutationBusyError

    if inspect.iscoroutinefunction(fn):
        try:
            return await asyncio.wait_for(fn(*args), timeout=timeout)
        finally:
            _PLUGIN_MUTATION_LOCK.release()

    handoff_lock = threading.Lock()
    timed_out = False
    handed_off_awaitable = False
    handed_off_obj: Any = None

    def _run_sync() -> Any:
        nonlocal handed_off_awaitable, handed_off_obj
        release_in_thread = True
        try:
            res = fn(*args)
            if inspect.isawaitable(res):
                should_close = False
                with handoff_lock:
                    if timed_out:
                        should_close = True
                    else:
                        handed_off_awaitable = True
                        handed_off_obj = res
                        release_in_thread = False
                if should_close:
                    _close_abandoned_awaitable(res)
                    return None
            return res
        finally:
            if release_in_thread:
                _PLUGIN_MUTATION_LOCK.release()

    try:
        res = await asyncio.wait_for(asyncio.to_thread(_run_sync), timeout=timeout)
    except BaseException:
        with handoff_lock:
            timed_out = True
            must_release = handed_off_awaitable
            abandoned = handed_off_obj
            handed_off_awaitable = False
            handed_off_obj = None
        if must_release:
            try:
                _close_abandoned_awaitable(abandoned)
            finally:
                _PLUGIN_MUTATION_LOCK.release()
        raise

    if handed_off_awaitable:
        try:
            return await asyncio.wait_for(res, timeout=timeout)
        finally:
            _PLUGIN_MUTATION_LOCK.release()
    return res


async def delegate_apply_artifact(
    body: Any,
    *,
    engine: str,
    backend: Any,
    plugin_dir: str | Path | None = None,
    timeout_seconds: float = _PLUGIN_RPC_TIMEOUT_SECONDS,
) -> tuple[int, dict[str, Any]]:
    """Delegate POST /gpustack/v1/apply-artifact to the :ro-mounted ForgeEnginePlugin/v1."""
    global _PROCESS_ACTIVE_PLUGIN
    try:
        plugin = await asyncio.to_thread(load_engine_plugin, plugin_dir)
    except EnginePluginLoadError as exc:
        return (
            500,
            {
                "applied": False,
                "supported": False,
                "error": "engine_plugin_load_error",
                "plugin_error_code": exc.code,
                "message": str(exc),
            },
        )
    if plugin is None:
        return (
            501,
            {
                "applied": False,
                "supported": False,
                "plugin_active": False,
                "error": "engine_plugin_not_mounted",
                "message": "No ForgeEnginePlugin/v1 bundle is mounted; apply-artifact is unsupported",
            },
        )

    ctx = {"engine": engine, "backend": backend}
    payload = body if isinstance(body, dict) else {}
    handler = plugin.apply_artifact
    try:
        if handler is not None:
            res = await _invoke_plugin_mutation(
                handler, ctx, payload, timeout=timeout_seconds
            )
        else:
            manifest = (
                payload.get("manifest")
                if isinstance(payload.get("manifest"), dict)
                else payload
            )
            res = await _invoke_plugin_mutation(
                plugin.install_dispatch, ctx, manifest, None, timeout=timeout_seconds
            )
    except _PluginMutationBusyError:
        return (
            409,
            {
                "applied": False,
                "supported": True,
                "plugin_active": True,
                "error": "plugin_mutation_in_progress",
                "message": "Another plugin apply/revert operation is still in flight",
            },
        )
    except _ASYNC_TIMEOUT_ERRORS:
        LOGGER.warning(
            "ForgeEnginePlugin/v1 apply_artifact timed out after %.1fs", timeout_seconds
        )
        _clear_active_plugin()
        record_process_kernel_report(
            {"loaded_kernel_keys": [], "kernel_load_error": "plugin_apply_timeout"}
        )
        return (
            504,
            {
                "applied": False,
                "supported": True,
                "plugin_active": True,
                "error": "plugin_apply_timeout",
                "message": f"Plugin apply_artifact exceeded {timeout_seconds}s timeout",
            },
        )
    except Exception as exc:
        LOGGER.warning("ForgeEnginePlugin/v1 apply_artifact failed", exc_info=True)
        _clear_active_plugin()
        record_process_kernel_report(
            {"loaded_kernel_keys": [], "kernel_load_error": "plugin_apply_failed"}
        )
        return (
            500,
            {
                "applied": False,
                "supported": True,
                "plugin_active": True,
                "error": "plugin_apply_failed",
                "message": str(exc),
            },
        )

    out = dict(res) if isinstance(res, Mapping) else {"result": res}
    out.setdefault("applied", True)
    out.setdefault("supported", True)
    out.setdefault("plugin_active", True)
    if out.get("applied") is False:
        _clear_active_plugin()
        err_report = (
            dict(out)
            if _has_report_fields(out)
            else {
                "loaded_kernel_keys": [],
                "kernel_load_error": str(out.get("error") or "plugin_apply_failed"),
            }
        )
        record_process_kernel_report(err_report)
        return 500, out

    with _PROCESS_STATE_LOCK:
        _PROCESS_ACTIVE_PLUGIN = plugin
    if _has_report_fields(out):
        record_process_kernel_report(out)
    return 200, out


async def delegate_revert_artifact(
    body: Any,
    *,
    engine: str,
    backend: Any,
    plugin_dir: str | Path | None = None,
    timeout_seconds: float = _PLUGIN_RPC_TIMEOUT_SECONDS,
) -> tuple[int, dict[str, Any]]:
    """Delegate POST /gpustack/v1/revert-artifact to the :ro-mounted ForgeEnginePlugin/v1."""
    try:
        plugin = await asyncio.to_thread(load_engine_plugin, plugin_dir)
    except EnginePluginLoadError as exc:
        return (
            500,
            {
                "reverted": False,
                "supported": False,
                "error": "engine_plugin_load_error",
                "plugin_error_code": exc.code,
                "message": str(exc),
            },
        )
    if plugin is None:
        return (
            501,
            {
                "reverted": False,
                "supported": False,
                "plugin_active": False,
                "error": "engine_plugin_not_mounted",
                "message": "No ForgeEnginePlugin/v1 bundle is mounted; revert-artifact is unsupported",
            },
        )
    if plugin.revert_artifact is None:
        return (
            501,
            {
                "reverted": False,
                "supported": False,
                "plugin_active": True,
                "error": "unsupported_plugin_operation",
                "message": "Mounted ForgeEnginePlugin/v1 bundle does not implement revert_artifact",
            },
        )
    ctx = {"engine": engine, "backend": backend}
    payload = body if isinstance(body, dict) else {}
    try:
        res = await _invoke_plugin_mutation(
            plugin.revert_artifact, ctx, payload, timeout=timeout_seconds
        )
    except _PluginMutationBusyError:
        return (
            409,
            {
                "reverted": False,
                "supported": True,
                "plugin_active": True,
                "error": "plugin_mutation_in_progress",
                "message": "Another plugin apply/revert operation is still in flight",
            },
        )
    except _ASYNC_TIMEOUT_ERRORS:
        LOGGER.warning(
            "ForgeEnginePlugin/v1 revert_artifact timed out after %.1fs",
            timeout_seconds,
        )
        _clear_active_plugin()
        record_process_kernel_report(
            {"loaded_kernel_keys": [], "kernel_load_error": "plugin_revert_timeout"}
        )
        return (
            504,
            {
                "reverted": False,
                "supported": True,
                "plugin_active": True,
                "error": "plugin_revert_timeout",
                "message": f"Plugin revert_artifact exceeded {timeout_seconds}s timeout",
            },
        )
    except Exception as exc:
        LOGGER.warning("ForgeEnginePlugin/v1 revert_artifact failed", exc_info=True)
        _clear_active_plugin()
        record_process_kernel_report(
            {"loaded_kernel_keys": [], "kernel_load_error": "plugin_revert_failed"}
        )
        return (
            500,
            {
                "reverted": False,
                "supported": True,
                "plugin_active": True,
                "error": "plugin_revert_failed",
                "message": str(exc),
            },
        )

    out = dict(res) if isinstance(res, Mapping) else {"result": res}
    out.setdefault("reverted", True)
    out.setdefault("supported", True)
    out.setdefault("plugin_active", True)
    if out.get("reverted") is True:
        _clear_active_plugin()
        record_process_kernel_report({})
        return 200, out

    _clear_active_plugin()
    if _has_report_fields(out):
        record_process_kernel_report(out)
    else:
        record_process_kernel_report(
            {
                "loaded_kernel_keys": [],
                "kernel_load_error": str(out.get("error") or "plugin_revert_failed"),
            }
        )
    return 500, out


async def delegate_diagnostics(
    *,
    engine: str,
    backend: Any,
    plugin_dir: str | Path | None = None,
    timeout_seconds: float = _PLUGIN_DIAGNOSTICS_TIMEOUT_SECONDS,
) -> tuple[int, dict[str, Any]]:
    """Delegate GET /gpustack/v1/diagnostics to the :ro-mounted ForgeEnginePlugin/v1."""
    try:
        plugin = await asyncio.to_thread(load_engine_plugin, plugin_dir)
    except EnginePluginLoadError as exc:
        return (
            500,
            {
                "supported": False,
                "plugin_active": False,
                "error": "engine_plugin_load_error",
                "plugin_error_code": exc.code,
                "message": str(exc),
                "diagnostics": {},
            },
        )
    if plugin is None:
        return (
            200,
            {
                "supported": False,
                "plugin_active": False,
                "diagnostics": {},
            },
        )
    if plugin.collect_post_deploy_diagnostics is None:
        return (
            200,
            {
                "supported": False,
                "plugin_active": True,
                "diagnostics": {},
            },
        )
    fn = plugin.collect_post_deploy_diagnostics
    pass_ctx = False
    try:
        sig = inspect.signature(fn)
        pass_ctx = len(sig.parameters) > 0
    except (TypeError, ValueError):
        pass_ctx = False
    try:
        if pass_ctx:
            res = await _invoke_plugin_callable(
                fn, {"engine": engine, "backend": backend}, timeout=timeout_seconds
            )
        else:
            res = await _invoke_plugin_callable(fn, timeout=timeout_seconds)
    except _ASYNC_TIMEOUT_ERRORS:
        LOGGER.warning(
            "ForgeEnginePlugin/v1 collect_post_deploy_diagnostics timed out after %.1fs",
            timeout_seconds,
        )
        return (
            504,
            {
                "supported": True,
                "plugin_active": True,
                "error": "plugin_diagnostics_timeout",
                "message": f"Plugin diagnostics exceeded {timeout_seconds}s timeout",
                "diagnostics": {},
            },
        )
    except Exception as exc:
        LOGGER.warning(
            "ForgeEnginePlugin/v1 collect_post_deploy_diagnostics failed", exc_info=True
        )
        return (
            500,
            {
                "supported": True,
                "plugin_active": True,
                "error": "plugin_diagnostics_failed",
                "message": str(exc),
                "diagnostics": {},
            },
        )
    diag = dict(res) if isinstance(res, Mapping) else {}
    return (
        200,
        {
            "supported": True,
            "plugin_active": True,
            "diagnostics": diag,
        },
    )
