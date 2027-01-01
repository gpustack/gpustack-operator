"""Tests for pure-stdlib fail-closed ForgeEnginePlugin/v1 host loader."""

from __future__ import annotations

import ast
import hashlib
import json
import sys
from pathlib import Path

import pytest

from gpustack_engine_sentinel import plugin_host
from gpustack_engine_sentinel.plugin_host import (
    PLUGIN_CHECKSUMS_FILENAME,
    PLUGIN_MANIFEST_FILENAME,
    LoadedEnginePlugin,
    load_engine_plugin,
)
from gpustack_engine_sentinel.protocol import (
    ENV_FORGE_ENGINE_PLUGIN_DIR,
    FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION,
    EnginePluginLoadError,
)

_SAMPLE_PLUGIN_CODE = """
def discover_and_probe(engine_ctx, budget):
    return {"capture_units": [], "diagnostics": {"source": "sample"}}

def build_stock_callable(capture_unit):
    return lambda *args, **kwargs: args[0]

def generate_inputs(capture_unit, bucket_axes, *, stress_profile=None, device=None, seed=0):
    return ((), {})

def install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter):
    return {"installed": True}
""".lstrip()


def _sha256_hex(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def _stage_plugin_bundle(
    root: Path,
    *,
    pkg_name: str = "sample_engine_plugin",
    module_code: str = _SAMPLE_PLUGIN_CODE,
    manifest_format: str = "yaml",
    include_spec_checksums: bool = True,
    include_checksums_file: bool = True,
    api_version: str = "forger.example.io/v1alpha1",
    kind: str = "ForgeEnginePlugin",
    protocol_version: str = FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION,
    methods: list[str] | None = None,
    optional_methods: list[str] | object | None = None,
) -> Path:
    root.mkdir(parents=True, exist_ok=True)
    pkg_dir = root / "python" / pkg_name
    pkg_dir.mkdir(parents=True, exist_ok=True)
    init_file = pkg_dir / "__init__.py"
    entry_file = pkg_dir / "entry.py"
    init_bytes = b'"""Sample plugin package."""\n'
    entry_bytes = module_code.encode("utf-8")
    init_file.write_bytes(init_bytes)
    entry_file.write_bytes(entry_bytes)

    rel_init = f"python/{pkg_name}/__init__.py"
    rel_entry = f"python/{pkg_name}/entry.py"
    init_hex = _sha256_hex(init_bytes)
    entry_hex = _sha256_hex(entry_bytes)
    method_list = (
        methods
        if methods is not None
        else [
            "discover_and_probe",
            "build_stock_callable",
            "generate_inputs",
            "install_dispatch",
        ]
    )

    if manifest_format == "json":
        doc: dict[str, object] = {
            "apiVersion": api_version,
            "kind": kind,
            "metadata": {"name": pkg_name, "version": "1.0.0"},
            "spec": {
                "protocolVersion": protocol_version,
                "entrypoint": f"{pkg_name}.entry",
                "methods": method_list,
            },
        }
        if optional_methods is not None:
            doc["spec"]["optionalMethods"] = optional_methods  # type: ignore[index]
        if include_spec_checksums:
            doc["spec"]["checksums"] = {  # type: ignore[index]
                rel_init: f"sha256:{init_hex}",
                rel_entry: f"sha256:{entry_hex}",
            }
        manifest_text = json.dumps(doc, indent=2) + "\n"
    else:
        lines = [
            "---",
            f"apiVersion: {api_version}",
            f"kind: {kind}",
            "metadata:",
            f"  name: {pkg_name}",
            '  version: "1.0.0" # quoted semver',
            "spec:",
            f"  protocolVersion: {protocol_version}",
            f"  entrypoint: {pkg_name}.entry",
            "  methods:",
        ]
        for m in method_list:
            lines.append(f"    - {m}")
        if optional_methods is not None:
            if isinstance(optional_methods, list):
                lines.append("  optionalMethods:")
                for om in optional_methods:
                    lines.append(f"    - {om}")
            else:
                lines.append(f"  optionalMethods: {optional_methods}")
        if include_spec_checksums:
            lines.append("  checksums:")
            lines.append(f"    {rel_init}: sha256:{init_hex}")
            lines.append(f"    {rel_entry}: sha256:{entry_hex}")
        manifest_text = "\n".join(lines) + "\n"

    manifest_path = root / PLUGIN_MANIFEST_FILENAME
    manifest_path.write_text(manifest_text, encoding="utf-8")

    if include_checksums_file:
        cs_lines = [
            f"{init_hex}  {rel_init}",
            f"{entry_hex}  {rel_entry}",
            f"{_sha256_hex(manifest_path.read_bytes())}  {PLUGIN_MANIFEST_FILENAME}",
        ]
        (root / PLUGIN_CHECKSUMS_FILENAME).write_text(
            "\n".join(cs_lines) + "\n", encoding="utf-8"
        )
    return root


def test_plugin_host_uses_pure_stdlib_only() -> None:
    src_path = Path(plugin_host.__file__).resolve()
    tree = ast.parse(src_path.read_text(encoding="utf-8"))
    stdlib = set(sys.stdlib_module_names)
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            for alias in node.names:
                top = alias.name.split(".", 1)[0]
                assert top in stdlib, f"Non-stdlib import {top!r} in plugin_host.py"
        elif isinstance(node, ast.ImportFrom):
            if node.level > 0:
                continue
            assert node.module is not None
            top = node.module.split(".", 1)[0]
            assert top in stdlib, f"Non-stdlib import {top!r} in plugin_host.py"


def test_load_returns_none_when_unset_missing_or_empty(tmp_path: Path) -> None:
    assert load_engine_plugin(env={}) is None
    assert load_engine_plugin(env={ENV_FORGE_ENGINE_PLUGIN_DIR: "   "}) is None
    assert load_engine_plugin(tmp_path / "does-not-exist") is None

    empty_dir = tmp_path / "empty_staging"
    empty_dir.mkdir()
    assert load_engine_plugin(empty_dir) is None
    assert load_engine_plugin(env={ENV_FORGE_ENGINE_PLUGIN_DIR: str(empty_dir)}) is None


@pytest.mark.parametrize("manifest_format", ["yaml", "json"])
def test_load_valid_bundle_yaml_and_json(tmp_path: Path, manifest_format: str) -> None:
    pkg = f"valid_plugin_{manifest_format}"
    root = _stage_plugin_bundle(
        tmp_path / manifest_format,
        pkg_name=pkg,
        manifest_format=manifest_format,
    )
    loaded = load_engine_plugin(env={ENV_FORGE_ENGINE_PLUGIN_DIR: str(root)})
    assert isinstance(loaded, LoadedEnginePlugin)
    assert loaded.protocol_version == FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION
    assert loaded.entrypoint == f"{pkg}.entry"
    assert loaded.discover_and_probe(None, {})["diagnostics"]["source"] == "sample"
    assert loaded.build_stock_callable({})(42) == 42
    assert loaded.generate_inputs({}, {}) == ((), {})
    assert loaded.install_dispatch(None, {}, None) == {"installed": True}

    # Loading a second time must still succeed cleanly (no __pycache__/.pyc pollution).
    loaded_again = load_engine_plugin(root)
    assert loaded_again is not None
    assert not list((root / "python").rglob("*.pyc"))


def test_load_accepts_checksums_sha256_only_without_spec_checksums(
    tmp_path: Path,
) -> None:
    root = _stage_plugin_bundle(
        tmp_path / "sha_file_only",
        pkg_name="sha_file_only_plugin",
        include_spec_checksums=False,
        include_checksums_file=True,
    )
    loaded = load_engine_plugin(root)
    assert loaded is not None
    assert loaded.entrypoint == "sha_file_only_plugin.entry"


def test_load_fails_closed_on_protocol_and_schema_violations(tmp_path: Path) -> None:
    bad_proto = _stage_plugin_bundle(
        tmp_path / "bad_proto",
        pkg_name="bad_proto_plugin",
        protocol_version="gpustack-forge-engine-plugin/v2",
    )
    with pytest.raises(EnginePluginLoadError) as exc_proto:
        load_engine_plugin(bad_proto)
    assert exc_proto.value.code == "protocol_version_mismatch"

    bad_kind = _stage_plugin_bundle(
        tmp_path / "bad_kind",
        pkg_name="bad_kind_plugin",
        kind="WrongKind",
    )
    with pytest.raises(EnginePluginLoadError) as exc_kind:
        load_engine_plugin(bad_kind)
    assert exc_kind.value.code == "manifest_invalid"

    missing_method = _stage_plugin_bundle(
        tmp_path / "missing_method",
        pkg_name="missing_method_plugin",
        methods=["discover_and_probe", "build_stock_callable", "generate_inputs"],
    )
    with pytest.raises(EnginePluginLoadError) as exc_method:
        load_engine_plugin(missing_method)
    assert exc_method.value.code == "missing_methods"

    missing_callable = _stage_plugin_bundle(
        tmp_path / "missing_callable",
        pkg_name="missing_callable_plugin",
        module_code="def discover_and_probe(a, b): return {}\n",
    )
    with pytest.raises(EnginePluginLoadError) as exc_call:
        load_engine_plugin(missing_callable)
    assert exc_call.value.code == "missing_methods"


def test_load_fails_closed_on_yaml_security_hazards(tmp_path: Path) -> None:
    # Tabs in indentation
    tab_dir = tmp_path / "tabs"
    tab_dir.mkdir()
    (tab_dir / PLUGIN_MANIFEST_FILENAME).write_text(
        "apiVersion: x.io/v1alpha1\nkind: ForgeEnginePlugin\nspec:\n\tprotocolVersion: gpustack-forge-engine-plugin/v1\n",
        encoding="utf-8",
    )
    with pytest.raises(EnginePluginLoadError) as exc_tab:
        load_engine_plugin(tab_dir)
    assert exc_tab.value.code == "manifest_invalid"

    # YAML anchors/tags
    tag_dir = tmp_path / "tags"
    tag_dir.mkdir()
    (tag_dir / PLUGIN_MANIFEST_FILENAME).write_text(
        "apiVersion: x.io/v1alpha1\nkind: !!python/object:os.system\n",
        encoding="utf-8",
    )
    with pytest.raises(EnginePluginLoadError) as exc_tag:
        load_engine_plugin(tag_dir)
    assert exc_tag.value.code == "manifest_invalid"

    # __proto__ pollution key in JSON
    proto_dir = tmp_path / "proto_key"
    proto_dir.mkdir()
    (proto_dir / PLUGIN_MANIFEST_FILENAME).write_text(
        '{"__proto__": {}, "apiVersion": "x.io/v1alpha1", "kind": "ForgeEnginePlugin"}',
        encoding="utf-8",
    )
    with pytest.raises(EnginePluginLoadError) as exc_proto_key:
        load_engine_plugin(proto_dir)
    assert exc_proto_key.value.code == "manifest_invalid"


def test_load_fails_closed_on_checksum_tampering_and_unlisted_files(
    tmp_path: Path,
) -> None:
    tampered = _stage_plugin_bundle(tmp_path / "tampered", pkg_name="tampered_plugin")
    (tampered / "python" / "tampered_plugin" / "entry.py").write_text(
        _SAMPLE_PLUGIN_CODE + "\n# tampered\n", encoding="utf-8"
    )
    with pytest.raises(EnginePluginLoadError) as exc_tamper:
        load_engine_plugin(tampered)
    assert exc_tamper.value.code == "checksum_mismatch"

    unlisted = _stage_plugin_bundle(tmp_path / "unlisted", pkg_name="unlisted_plugin")
    (unlisted / "python" / "unlisted_plugin" / "extra.py").write_text(
        "x = 1\n", encoding="utf-8"
    )
    with pytest.raises(EnginePluginLoadError) as exc_unlisted:
        load_engine_plugin(unlisted)
    assert exc_unlisted.value.code == "unlisted_file"


def test_load_fails_closed_on_symlinks_traversal_elf_and_forbidden_extensions(
    tmp_path: Path,
) -> None:
    # Symlink inside python/
    sym_root = _stage_plugin_bundle(tmp_path / "symlink", pkg_name="sym_plugin")
    outside = tmp_path / "outside.py"
    outside.write_text("x = 1\n", encoding="utf-8")
    (sym_root / "python" / "sym_plugin" / "link.py").symlink_to(outside)
    with pytest.raises(EnginePluginLoadError) as exc_sym:
        load_engine_plugin(sym_root)
    assert exc_sym.value.code == "symlink_forbidden"

    # Path traversal in spec.checksums
    trav_root = _stage_plugin_bundle(tmp_path / "trav", pkg_name="trav_plugin")
    manifest = trav_root / PLUGIN_MANIFEST_FILENAME
    manifest.write_text(
        manifest.read_text(encoding="utf-8")
        + f"    ../outside.py: sha256:{'a' * 64}\n",
        encoding="utf-8",
    )
    with pytest.raises(EnginePluginLoadError) as exc_trav:
        load_engine_plugin(trav_root)
    assert exc_trav.value.code == "path_traversal"

    # ELF magic disguised as .py
    elf_root = _stage_plugin_bundle(tmp_path / "elf", pkg_name="elf_plugin")
    elf_file = elf_root / "python" / "elf_plugin" / "entry.py"
    elf_bytes = b"\x7fELF\x02\x01\x01\x00" + b"\x00" * 32
    elf_file.write_bytes(elf_bytes)
    elf_hex = _sha256_hex(elf_bytes)
    init_hex = _sha256_hex(
        (elf_root / "python" / "elf_plugin" / "__init__.py").read_bytes()
    )
    (elf_root / PLUGIN_MANIFEST_FILENAME).write_text(
        json.dumps(
            {
                "apiVersion": "forger.example.io/v1alpha1",
                "kind": "ForgeEnginePlugin",
                "spec": {
                    "protocolVersion": FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION,
                    "entrypoint": "elf_plugin.entry",
                    "methods": [
                        "discover_and_probe",
                        "build_stock_callable",
                        "generate_inputs",
                        "install_dispatch",
                    ],
                    "checksums": {
                        "python/elf_plugin/__init__.py": f"sha256:{init_hex}",
                        "python/elf_plugin/entry.py": f"sha256:{elf_hex}",
                    },
                },
            }
        ),
        encoding="utf-8",
    )
    (elf_root / PLUGIN_CHECKSUMS_FILENAME).unlink()
    with pytest.raises(EnginePluginLoadError) as exc_elf:
        load_engine_plugin(elf_root)
    assert exc_elf.value.code == "forbidden_binary"

    # Forbidden extensions (.so, .db, .sqlite, .cubin, .hsaco, .pyc)
    for ext in (".so", ".db", ".sqlite", ".cubin", ".hsaco", ".pyc"):
        ext_root = _stage_plugin_bundle(
            tmp_path / f"ext_{ext.lstrip('.')}",
            pkg_name=f"ext_{ext.lstrip('.')}_plugin",
        )
        bad_file = (
            ext_root / "python" / f"ext_{ext.lstrip('.')}_plugin" / f"artifact{ext}"
        )
        bad_file.write_bytes(b"payload")
        with pytest.raises(EnginePluginLoadError) as exc_ext:
            load_engine_plugin(ext_root)
        assert exc_ext.value.code == "forbidden_binary"


def test_load_evicts_stale_sys_modules_on_same_path_bundle_replacement(
    tmp_path: Path,
) -> None:
    bundle_dir = tmp_path / "re_staged_plugin"
    v1_code = (
        "def discover_and_probe(ctx, budget): return {'version': 1}\n"
        "def build_stock_callable(cu): return lambda x: x\n"
        "def generate_inputs(cu, axes, **kw): return ([], {})\n"
        "def install_dispatch(ctx, manifest, adapter): return None\n"
    )
    v2_code = (
        "def discover_and_probe(ctx, budget): return {'version': 2}\n"
        "def build_stock_callable(cu): return lambda x: x\n"
        "def generate_inputs(cu, axes, **kw): return ([], {})\n"
        "def install_dispatch(ctx, manifest, adapter): return None\n"
    )
    _stage_plugin_bundle(bundle_dir, pkg_name="hot_swap_plugin", module_code=v1_code)
    p1 = load_engine_plugin(bundle_dir)
    assert p1 is not None
    assert p1.discover_and_probe({}, {}) == {"version": 1}

    # Replace bundle content in-place at the exact same directory with updated checksums.
    _stage_plugin_bundle(bundle_dir, pkg_name="hot_swap_plugin", module_code=v2_code)
    p2 = load_engine_plugin(bundle_dir)
    assert p2 is not None
    assert p2.discover_and_probe({}, {}) == {"version": 2}


_SAMPLE_PLUGIN_WITH_LAUNCH_CONTRACT = (
    _SAMPLE_PLUGIN_CODE
    + """
def resolve_launch_contract(
    capture_unit,
    *,
    op_family,
    abi_inputs,
    abi_outputs,
    const_axes=None,
):
    return {
        "schemaVersion": "gpustack-launch-contract/v1",
        "prezeroOutputIndices": [0] if op_family == "moe_grouped_gemm" else [],
    }
"""
)


@pytest.mark.parametrize("manifest_format", ["yaml", "json"])
def test_load_optional_resolve_launch_contract_variants(
    tmp_path: Path, manifest_format: str
) -> None:
    # 1. Legacy bundle without resolve_launch_contract loads cleanly with None.
    legacy_root = _stage_plugin_bundle(
        tmp_path / f"legacy_{manifest_format}",
        pkg_name=f"legacy_opt_{manifest_format}",
        manifest_format=manifest_format,
    )
    legacy = load_engine_plugin(legacy_root)
    assert legacy is not None
    assert legacy.resolve_launch_contract is None

    # 2. Bundle defining callable resolve_launch_contract without declaring it in manifest binds it.
    implicit_root = _stage_plugin_bundle(
        tmp_path / f"implicit_{manifest_format}",
        pkg_name=f"implicit_opt_{manifest_format}",
        module_code=_SAMPLE_PLUGIN_WITH_LAUNCH_CONTRACT,
        manifest_format=manifest_format,
    )
    implicit = load_engine_plugin(implicit_root)
    assert implicit is not None
    assert callable(implicit.resolve_launch_contract)
    assert implicit.resolve_launch_contract(
        {}, op_family="moe_grouped_gemm", abi_inputs=[], abi_outputs=[]
    ) == {
        "schemaVersion": "gpustack-launch-contract/v1",
        "prezeroOutputIndices": [0],
    }

    # 3. Declared in spec.methods and present -> binds callable.
    in_methods_root = _stage_plugin_bundle(
        tmp_path / f"in_methods_{manifest_format}",
        pkg_name=f"in_methods_opt_{manifest_format}",
        module_code=_SAMPLE_PLUGIN_WITH_LAUNCH_CONTRACT,
        manifest_format=manifest_format,
        methods=[
            "discover_and_probe",
            "build_stock_callable",
            "generate_inputs",
            "install_dispatch",
            "resolve_launch_contract",
        ],
    )
    in_methods = load_engine_plugin(in_methods_root)
    assert in_methods is not None
    assert callable(in_methods.resolve_launch_contract)

    # 4. Declared in spec.optionalMethods and present -> binds callable.
    in_opt_root = _stage_plugin_bundle(
        tmp_path / f"in_opt_{manifest_format}",
        pkg_name=f"in_opt_{manifest_format}",
        module_code=_SAMPLE_PLUGIN_WITH_LAUNCH_CONTRACT,
        manifest_format=manifest_format,
        optional_methods=["resolve_launch_contract"],
    )
    in_opt = load_engine_plugin(in_opt_root)
    assert in_opt is not None
    assert callable(in_opt.resolve_launch_contract)


def test_load_optional_resolve_launch_contract_fails_closed(tmp_path: Path) -> None:
    # Declared in spec.methods but missing in module -> EnginePluginLoadError.
    missing_declared = _stage_plugin_bundle(
        tmp_path / "missing_declared_methods",
        pkg_name="missing_declared_methods_plugin",
        methods=[
            "discover_and_probe",
            "build_stock_callable",
            "generate_inputs",
            "install_dispatch",
            "resolve_launch_contract",
        ],
    )
    with pytest.raises(EnginePluginLoadError) as exc_decl:
        load_engine_plugin(missing_declared)
    assert exc_decl.value.code == "missing_methods"

    # Declared in spec.optionalMethods but missing in module -> EnginePluginLoadError.
    missing_opt = _stage_plugin_bundle(
        tmp_path / "missing_declared_opt",
        pkg_name="missing_declared_opt_plugin",
        optional_methods=["resolve_launch_contract"],
    )
    with pytest.raises(EnginePluginLoadError) as exc_opt:
        load_engine_plugin(missing_opt)
    assert exc_opt.value.code == "missing_methods"

    # Defined on module as non-callable (even when undeclared) -> EnginePluginLoadError.
    non_callable = _stage_plugin_bundle(
        tmp_path / "non_callable_opt",
        pkg_name="non_callable_opt_plugin",
        module_code=_SAMPLE_PLUGIN_CODE + "\nresolve_launch_contract = 'not_a_fn'\n",
    )
    with pytest.raises(EnginePluginLoadError) as exc_nc:
        load_engine_plugin(non_callable)
    assert exc_nc.value.code == "missing_methods"

    # Malformed spec.optionalMethods (non-list) -> EnginePluginLoadError.
    bad_opt_schema = _stage_plugin_bundle(
        tmp_path / "bad_opt_schema",
        pkg_name="bad_opt_schema_plugin",
        manifest_format="json",
        optional_methods="resolve_launch_contract",
    )
    with pytest.raises(EnginePluginLoadError) as exc_schema:
        load_engine_plugin(bad_opt_schema)
    assert exc_schema.value.code == "manifest_invalid"


def test_load_optional_topology_and_dispatch_policy_hooks(tmp_path: Path) -> None:
    from gpustack_engine_sentinel.protocol import OPTIONAL_ENGINE_PLUGIN_METHODS

    assert "introspect_execution_topology" in OPTIONAL_ENGINE_PLUGIN_METHODS
    assert "resolve_dispatch_policy" in OPTIONAL_ENGINE_PLUGIN_METHODS

    # Legacy plugin omitting new optional hooks loads cleanly with None attributes.
    legacy_root = _stage_plugin_bundle(
        tmp_path / "legacy_no_topo", pkg_name="legacy_no_topo_plugin"
    )
    legacy = load_engine_plugin(legacy_root)
    assert legacy is not None
    assert legacy.introspect_execution_topology is None
    assert legacy.resolve_dispatch_policy is None

    # Plugin providing both optional hooks binds them cleanly.
    full_code = (
        _SAMPLE_PLUGIN_CODE
        + "\ndef introspect_execution_topology(engine_ctx):\n"
        + "    return {'schemaVersion': 'gpustack-forge-structural-profile/v1'}\n"
        + "\ndef resolve_dispatch_policy(engine_ctx, dispatch_manifest):\n"
        + "    return {'compileRangeSplitEndpoints': [24, 256]}\n"
    )
    full_root = _stage_plugin_bundle(
        tmp_path / "with_topo_policy",
        pkg_name="with_topo_policy_plugin",
        module_code=full_code,
        optional_methods=[
            "introspect_execution_topology",
            "resolve_dispatch_policy",
        ],
    )
    loaded = load_engine_plugin(full_root)
    assert loaded is not None
    assert callable(loaded.introspect_execution_topology)
    assert callable(loaded.resolve_dispatch_policy)
    assert loaded.introspect_execution_topology({})["schemaVersion"] == (
        "gpustack-forge-structural-profile/v1"
    )
    assert loaded.resolve_dispatch_policy({}, {})["compileRangeSplitEndpoints"] == [
        24,
        256,
    ]

    # Declaring either hook in optionalMethods when missing fails closed.
    missing_root = _stage_plugin_bundle(
        tmp_path / "missing_topo_hook",
        pkg_name="missing_topo_hook_plugin",
        optional_methods=["introspect_execution_topology"],
    )
    with pytest.raises(EnginePluginLoadError) as exc_miss:
        load_engine_plugin(missing_root)
    assert exc_miss.value.code == "missing_methods"


def test_load_optional_verify_dispatch_admissibility_hook(tmp_path: Path) -> None:
    from gpustack_engine_sentinel.protocol import OPTIONAL_ENGINE_PLUGIN_METHODS

    assert "verify_dispatch_admissibility" in OPTIONAL_ENGINE_PLUGIN_METHODS

    # Legacy plugin omitting verify_dispatch_admissibility loads cleanly with None attribute.
    legacy_root = _stage_plugin_bundle(
        tmp_path / "legacy_no_admiss", pkg_name="legacy_no_admiss_plugin"
    )
    legacy = load_engine_plugin(legacy_root)
    assert legacy is not None
    assert legacy.verify_dispatch_admissibility is None

    # Plugin exporting verify_dispatch_admissibility binds cleanly.
    full_code = (
        _SAMPLE_PLUGIN_CODE
        + "\ndef verify_dispatch_admissibility(manifest, **kwargs):\n"
        + "    return {'admissible': True, 'applicable_invocations': 2, 'traffic_mass_ok': True}\n"
    )
    full_root = _stage_plugin_bundle(
        tmp_path / "with_admiss",
        pkg_name="with_admiss_plugin",
        module_code=full_code,
        optional_methods=["verify_dispatch_admissibility"],
    )
    loaded = load_engine_plugin(full_root)
    assert loaded is not None
    assert callable(loaded.verify_dispatch_admissibility)
    res = loaded.verify_dispatch_admissibility({})
    assert res["admissible"] is True
    assert res["applicable_invocations"] == 2

    # Declaring verify_dispatch_admissibility in optionalMethods when missing fails closed.
    missing_root = _stage_plugin_bundle(
        tmp_path / "missing_admiss_hook",
        pkg_name="missing_admiss_hook_plugin",
        optional_methods=["verify_dispatch_admissibility"],
    )
    with pytest.raises(EnginePluginLoadError) as exc_miss:
        load_engine_plugin(missing_root)
    assert exc_miss.value.code == "missing_methods"


def test_control_plane_delegates_forger_endpoints_to_plugin_and_noop_without_plugin(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    from asgi_harness import FakeFastAPIApp, run_sync, send_asgi_request

    from gpustack_engine_sentinel.latch import BootLatch
    from gpustack_engine_sentinel.plugin_host import reset_process_plugin_state
    from gpustack_engine_sentinel.probe import ProbeManager
    from gpustack_engine_sentinel.server import (
        SentinelControlPlane,
        ensure_outermost_sentinel_middleware,
    )

    class _DummyBackend:
        engine = "vllm"

        async def check_live(self) -> tuple[bool, bool, str | None]:
            return True, False, None

        async def check_ready(self) -> tuple[bool, str | None]:
            return True, None

        async def get_runtime_config(self) -> dict[str, object]:
            return {
                "membership_epoch": 1,
                "supported_fields": [],
                "unsupported_fields": [],
                "boot_defaults": {},
                "ranks": [],
                "values": {},
            }

        async def apply_runtime_config(
            self, request_data: dict[str, object]
        ) -> dict[str, object]:
            del request_data
            return await self.get_runtime_config()

    def _build_app() -> FakeFastAPIApp:
        backend = _DummyBackend()
        latch = BootLatch(require_ack=False)
        app = FakeFastAPIApp()
        plane = SentinelControlPlane(
            backend=backend,
            latch=latch,
            probe_manager=ProbeManager(
                backend=backend,
                latch=latch,
                staging_root=tmp_path / "probe_shm",
                cooldown_seconds=0.0,
                sweep_on_init=False,
            ),
        )
        plane.install_routes(app)
        ensure_outermost_sentinel_middleware(app, control_plane=plane)
        return app

    reset_process_plugin_state()
    monkeypatch.delenv(ENV_FORGE_ENGINE_PLUGIN_DIR, raising=False)
    try:
        # 1. Without a mounted plugin: non-Forger controls stay healthy and Forger endpoints return clean unsupported/no-op.
        app_no_plugin = _build_app()
        r_live_none = run_sync(
            send_asgi_request(app_no_plugin, "GET", "/gpustack/v1/live")
        )
        assert r_live_none.status_code == 200
        boot_id_none = r_live_none.json()["boot_id"]
        assert (
            run_sync(
                send_asgi_request(app_no_plugin, "GET", "/gpustack/v1/ready")
            ).status_code
            == 200
        )
        r_probe_none = run_sync(
            send_asgi_request(
                app_no_plugin,
                "POST",
                "/gpustack/v1/probe",
                json_body={"expected_boot_id": boot_id_none, "steps": 3},
            )
        )
        assert r_probe_none.status_code == 503
        assert r_probe_none.json()["error"] == "engine_plugin_required"

        r_apply_none = run_sync(
            send_asgi_request(
                app_no_plugin,
                "POST",
                "/gpustack/v1/apply-artifact",
                json_body={"manifest": {}},
            )
        )
        assert r_apply_none.status_code == 501
        assert r_apply_none.json()["supported"] is False
        assert r_apply_none.json()["plugin_active"] is False

        r_revert_none = run_sync(
            send_asgi_request(
                app_no_plugin, "POST", "/gpustack/v1/revert-artifact", json_body={}
            )
        )
        assert r_revert_none.status_code == 501
        assert r_revert_none.json()["supported"] is False

        r_diag_none = run_sync(
            send_asgi_request(app_no_plugin, "GET", "/gpustack/v1/diagnostics")
        )
        assert r_diag_none.status_code == 200
        assert r_diag_none.json() == {
            "supported": False,
            "plugin_active": False,
            "diagnostics": {},
        }

        # 2. With a mounted plugin: all 4 endpoints delegate cleanly.
        delegated_code = (
            _SAMPLE_PLUGIN_CODE
            + "\ndef apply_artifact(engine_ctx, payload):\n"
            + "    return {'loaded_kernel_keys': ['vllm/0.11/nvidia/sm_90/rmsnorm/0123456789abcdef'], 'dispatch_manifest_digest': 'sha256:abc'}\n"
            + "\ndef revert_artifact(engine_ctx, payload):\n"
            + "    return {'reverted_keys': ['vllm/0.11/nvidia/sm_90/rmsnorm/0123456789abcdef']}\n"
            + "\ndef collect_post_deploy_diagnostics(*args):\n"
            + "    return {'dispatched_calls': 42, 'fallback_calls': 0}\n"
        )
        plugin_root = _stage_plugin_bundle(
            tmp_path / "delegated_plugin_bundle",
            pkg_name="delegated_plugin_pkg",
            module_code=delegated_code,
            optional_methods=[
                "apply_artifact",
                "revert_artifact",
                "collect_post_deploy_diagnostics",
            ],
        )
        monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(plugin_root))
        app_with_plugin = _build_app()
        boot_id_plugin = run_sync(
            send_asgi_request(app_with_plugin, "GET", "/gpustack/v1/live")
        ).json()["boot_id"]

        r_probe = run_sync(
            send_asgi_request(
                app_with_plugin,
                "POST",
                "/gpustack/v1/probe",
                json_body={"expected_boot_id": boot_id_plugin, "steps": 3},
            )
        )
        assert r_probe.status_code == 200
        assert r_probe.json()["state"] == "completed"
        assert r_probe.json()["payload"]["diagnostics"]["source"] == "sample"

        r_apply = run_sync(
            send_asgi_request(
                app_with_plugin,
                "POST",
                "/gpustack/v1/apply-artifact",
                json_body={"manifest": {"schemaVersion": "gpustack-forge-dispatch/v2"}},
            )
        )
        assert r_apply.status_code == 200
        apply_body = r_apply.json()
        assert apply_body["applied"] is True
        assert apply_body["plugin_active"] is True
        assert apply_body["dispatch_manifest_digest"] == "sha256:abc"

        r_diag = run_sync(
            send_asgi_request(app_with_plugin, "GET", "/gpustack/v1/diagnostics")
        )
        assert r_diag.status_code == 200
        assert r_diag.json() == {
            "supported": True,
            "plugin_active": True,
            "diagnostics": {"dispatched_calls": 42, "fallback_calls": 0},
        }

        r_revert = run_sync(
            send_asgi_request(
                app_with_plugin, "POST", "/gpustack/v1/revert-artifact", json_body={}
            )
        )
        assert r_revert.status_code == 200
        assert r_revert.json()["reverted"] is True
        assert r_revert.json()["reverted_keys"] == [
            "vllm/0.11/nvidia/sm_90/rmsnorm/0123456789abcdef"
        ]
    finally:
        reset_process_plugin_state()


def test_plugin_delegation_handles_exceptions_partial_revert_and_timeouts(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    import asyncio

    from gpustack_engine_sentinel.plugin_host import (
        delegate_apply_artifact,
        delegate_diagnostics,
        delegate_revert_artifact,
        get_process_kernel_report,
        record_process_kernel_report,
        reset_process_plugin_state,
    )

    failing_code = (
        _SAMPLE_PLUGIN_CODE
        + "\nimport time\n"
        + "\ndef apply_artifact(engine_ctx, payload):\n"
        + "    if payload.get('slow'):\n"
        + "        time.sleep(0.2)\n"
        + "        return {'applied': True}\n"
        + "    raise RuntimeError('checksum mismatch mid-apply')\n"
        + "\ndef revert_artifact(engine_ctx, payload):\n"
        + "    if payload.get('partial'):\n"
        + "        return {'reverted': False, 'error': 'partial_revert_failed'}\n"
        + "    raise RuntimeError('revert boom')\n"
        + "\ndef collect_post_deploy_diagnostics(*args):\n"
        + "    raise RuntimeError('diag boom')\n"
    )
    plugin_root = _stage_plugin_bundle(
        tmp_path / "failing_plugin_bundle",
        pkg_name="failing_plugin_pkg",
        module_code=failing_code,
        optional_methods=[
            "apply_artifact",
            "revert_artifact",
            "collect_post_deploy_diagnostics",
        ],
    )
    reset_process_plugin_state()
    monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(plugin_root))
    try:
        # 1. Plugin exception on apply_artifact returns structured 500 and records kernel_load_error.
        code, body = asyncio.run(
            delegate_apply_artifact({}, engine="vllm", backend=None)
        )
        assert code == 500
        assert body["applied"] is False
        assert body["error"] == "plugin_apply_failed"
        assert get_process_kernel_report().get("kernel_load_error") == (
            "plugin_apply_failed"
        )

        # 2. Timeout on apply_artifact returns structured 504, clears stale active plugin,
        #    and rejects a concurrent retry on the same event loop with 409 while the
        #    timed-out thread is still in flight.
        async def _timeout_then_retry() -> tuple[
            tuple[int, dict[str, object]], tuple[int, dict[str, object]]
        ]:
            first = await delegate_apply_artifact(
                {"slow": True}, engine="vllm", backend=None, timeout_seconds=0.05
            )
            second = await delegate_apply_artifact({}, engine="vllm", backend=None)
            return first, second

        (code_t, body_t), (code_busy, body_busy) = asyncio.run(_timeout_then_retry())
        assert code_t == 504
        assert body_t["error"] == "plugin_apply_timeout"
        report_after_timeout = get_process_kernel_report()
        assert report_after_timeout.get("kernel_load_error") == "plugin_apply_timeout"
        assert "plugin_post_deploy_diagnostics" not in report_after_timeout
        assert code_busy == 409
        assert body_busy["error"] == "plugin_mutation_in_progress"

        # 3. Partial revert (reverted: False) returns 500 and does NOT clear kernel report to healthy.
        record_process_kernel_report(
            {"loaded_kernel_keys": ["vllm/0.11/nvidia/sm_90/rmsnorm/0123456789abcdef"]}
        )
        code_r, body_r = asyncio.run(
            delegate_revert_artifact({"partial": True}, engine="vllm", backend=None)
        )
        assert code_r == 500
        assert body_r["reverted"] is False
        assert get_process_kernel_report().get("kernel_load_error") == (
            "partial_revert_failed"
        )

        # 4. Plugin exception on diagnostics returns structured 500.
        code_d, body_d = asyncio.run(delegate_diagnostics(engine="vllm", backend=None))
        assert code_d == 500
        assert body_d["error"] == "plugin_diagnostics_failed"

        # 5. Sync callable returning a coroutine holds the single-flight lock across the await.
        async_wrapper_code = (
            _SAMPLE_PLUGIN_CODE
            + "\nimport asyncio\n"
            + "\ndef apply_artifact(engine_ctx, payload):\n"
            + "    async def _coro():\n"
            + "        await asyncio.sleep(0.1)\n"
            + "        return {'applied': True}\n"
            + "    return _coro()\n"
        )
        async_root = _stage_plugin_bundle(
            tmp_path / "sync_returning_coro_bundle",
            pkg_name="sync_returning_coro_pkg",
            module_code=async_wrapper_code,
            optional_methods=["apply_artifact"],
        )

        async def _concurrent_sync_coro() -> tuple[
            tuple[int, dict[str, object]], tuple[int, dict[str, object]]
        ]:
            t1 = asyncio.create_task(
                delegate_apply_artifact(
                    {}, engine="vllm", backend=None, plugin_dir=async_root
                )
            )
            await asyncio.sleep(0.02)
            second = await delegate_apply_artifact(
                {}, engine="vllm", backend=None, plugin_dir=async_root
            )
            first = await t1
            return first, second

        (c1, b1), (c2, b2) = asyncio.run(_concurrent_sync_coro())
        assert c1 == 200 and b1["applied"] is True
        assert c2 == 409 and b2["error"] == "plugin_mutation_in_progress"
    finally:
        reset_process_plugin_state()


def test_load_optional_worker_probe_rpc_and_on_model_loaded_hooks(
    tmp_path: Path,
) -> None:
    from gpustack_engine_sentinel.protocol import OPTIONAL_ENGINE_PLUGIN_METHODS

    assert "worker_probe_rpc" in OPTIONAL_ENGINE_PLUGIN_METHODS
    assert "on_model_loaded" in OPTIONAL_ENGINE_PLUGIN_METHODS

    # Legacy plugin omitting worker_probe_rpc and on_model_loaded loads cleanly with None.
    legacy_root = _stage_plugin_bundle(
        tmp_path / "legacy_no_worker_hooks", pkg_name="legacy_no_worker_hooks_plugin"
    )
    legacy = load_engine_plugin(legacy_root)
    assert legacy is not None
    assert legacy.worker_probe_rpc is None
    assert legacy.on_model_loaded is None

    # Plugin providing both optional hooks binds them cleanly.
    full_code = (
        _SAMPLE_PLUGIN_CODE
        + "\ndef worker_probe_rpc(worker, engine, op, payload):\n"
        + "    return {'ok': True, 'engine': engine, 'op': op, 'payload': payload}\n"
        + "\ndef on_model_loaded(engine_ctx):\n"
        + "    return {'hooked': True, 'engine': engine_ctx['engine']}\n"
    )
    full_root = _stage_plugin_bundle(
        tmp_path / "with_worker_hooks",
        pkg_name="with_worker_hooks_plugin",
        module_code=full_code,
        optional_methods=["worker_probe_rpc", "on_model_loaded"],
    )
    loaded = load_engine_plugin(full_root)
    assert loaded is not None
    assert callable(loaded.worker_probe_rpc)
    assert callable(loaded.on_model_loaded)
    assert loaded.worker_probe_rpc(object(), "vllm", "probe_start", {"steps": 4}) == {
        "ok": True,
        "engine": "vllm",
        "op": "probe_start",
        "payload": {"steps": 4},
    }

    # Declaring either hook in optionalMethods when missing fails closed.
    for missing_name in ("worker_probe_rpc", "on_model_loaded"):
        missing_root = _stage_plugin_bundle(
            tmp_path / f"missing_{missing_name}",
            pkg_name=f"missing_{missing_name}_plugin",
            optional_methods=[missing_name],
        )
        with pytest.raises(EnginePluginLoadError) as exc_miss:
            load_engine_plugin(missing_root)
        assert exc_miss.value.code == "missing_methods"


@pytest.mark.parametrize("engine", ["vllm", "sglang"])
@pytest.mark.parametrize("op", ["probe_start", "probe_collect", "probe_abort"])
def test_delegate_worker_probe_rpc_invokes_plugin_and_handles_errors(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    engine: str,
    op: str,
) -> None:
    from types import SimpleNamespace

    from gpustack_engine_sentinel.plugin_host import (
        delegate_worker_probe_rpc,
        reset_process_plugin_state,
    )

    reset_process_plugin_state()
    worker = SimpleNamespace(rank=0, tag=f"{engine}-worker")

    # 1. Explicit worker._gpustack_plugin_probe_rpc override takes precedence even without a staged plugin.
    monkeypatch.delenv(ENV_FORGE_ENGINE_PLUGIN_DIR, raising=False)
    override_calls: list[tuple[str, dict[str, object]]] = []
    worker._gpustack_plugin_probe_rpc = lambda rpc_op, rpc_payload: (
        override_calls.append((rpc_op, rpc_payload))
        or {"ok": True, "source": "override", "op": rpc_op}
    )
    res_override = delegate_worker_probe_rpc(
        worker, engine=engine, op=op, payload={"probe_id": "p-1"}
    )
    assert res_override == {"ok": True, "source": "override", "op": op}
    assert override_calls == [(op, {"probe_id": "p-1"})]
    delattr(worker, "_gpustack_plugin_probe_rpc")

    # 2. Missing plugin returns engine_plugin_required.
    res_missing = delegate_worker_probe_rpc(
        worker, engine=engine, op=op, payload={"probe_id": "p-2"}
    )
    assert res_missing["ok"] is False
    assert res_missing["error_code"] == "engine_plugin_required"

    # 3. Staged plugin without worker_probe_rpc returns unsupported_engine_version.
    no_rpc_root = _stage_plugin_bundle(
        tmp_path / f"no_rpc_{engine}_{op}",
        pkg_name=f"no_rpc_{engine}_{op}_plugin",
    )
    monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(no_rpc_root))
    res_unsupported = delegate_worker_probe_rpc(
        worker, engine=engine, op=op, payload={"probe_id": "p-3"}
    )
    assert res_unsupported["ok"] is False
    assert res_unsupported["error_code"] == "unsupported_engine_version"
    assert engine in res_unsupported["message"]

    # 4. Tampered plugin returns engine_plugin_load_error.
    tampered_root = _stage_plugin_bundle(
        tmp_path / f"tampered_rpc_{engine}_{op}",
        pkg_name=f"tampered_rpc_{engine}_{op}_plugin",
    )
    (
        tampered_root / "python" / f"tampered_rpc_{engine}_{op}_plugin" / "entry.py"
    ).write_text(_SAMPLE_PLUGIN_CODE + "\n# tampered\n", encoding="utf-8")
    monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(tampered_root))
    res_load_err = delegate_worker_probe_rpc(
        worker, engine=engine, op=op, payload={"probe_id": "p-4"}
    )
    assert res_load_err["ok"] is False
    assert res_load_err["error_code"] == "engine_plugin_load_error"

    # 5. Staged plugin exposing worker_probe_rpc receives (worker, engine, op, payload).
    rpc_code = (
        _SAMPLE_PLUGIN_CODE
        + "\ndef worker_probe_rpc(w, eng, rpc_op, rpc_payload):\n"
        + "    if rpc_payload.get('boom'):\n"
        + "        raise RuntimeError('worker rpc exploded')\n"
        + "    if rpc_payload.get('scalar'):\n"
        + "        return 42\n"
        + "    return {'ok': True, 'worker_tag': w.tag, 'engine': eng, 'op': rpc_op, 'probe_id': rpc_payload.get('probe_id')}\n"
    )
    rpc_root = _stage_plugin_bundle(
        tmp_path / f"with_rpc_{engine}_{op}",
        pkg_name=f"with_rpc_{engine}_{op}_plugin",
        module_code=rpc_code,
        optional_methods=["worker_probe_rpc"],
    )
    monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(rpc_root))
    res_ok = delegate_worker_probe_rpc(
        worker, engine=engine, op=op, payload={"probe_id": "p-5"}
    )
    assert res_ok == {
        "ok": True,
        "worker_tag": f"{engine}-worker",
        "engine": engine,
        "op": op,
        "probe_id": "p-5",
    }

    res_scalar = delegate_worker_probe_rpc(
        worker, engine=engine, op=op, payload={"scalar": True}
    )
    assert res_scalar == {"ok": True, "result": 42}

    res_boom = delegate_worker_probe_rpc(
        worker, engine=engine, op=op, payload={"boom": True}
    )
    assert res_boom["ok"] is False
    assert res_boom["error_code"] == "probe_worker_error"
    assert "worker rpc exploded" in res_boom["message"]

    # 6. Repeated probe RPCs reuse cached _PROCESS_ACTIVE_PLUGIN without re-running load_engine_plugin.
    load_calls = 0
    orig_load = plugin_host.load_engine_plugin

    def _counting_load(*args: object, **kwargs: object) -> object:
        nonlocal load_calls
        load_calls += 1
        return orig_load(*args, **kwargs)  # type: ignore[arg-type]

    monkeypatch.setattr(plugin_host, "load_engine_plugin", _counting_load)
    res_cached = delegate_worker_probe_rpc(
        worker, engine=engine, op=op, payload={"probe_id": "p-cached"}
    )
    assert res_cached["ok"] is True
    assert res_cached["probe_id"] == "p-cached"
    assert load_calls == 0
    reset_process_plugin_state()


def test_attach_plugin_model_runner_hook_guards_empty_manifest_and_calls_on_model_loaded(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    import logging
    from types import SimpleNamespace

    from gpustack_engine_sentinel.plugin_host import (
        attach_plugin_model_runner_hook,
        get_process_kernel_report,
        reset_process_plugin_state,
    )
    from gpustack_engine_sentinel.protocol import ENV_KERNEL_ARTIFACT_DIR

    hook_code = _SAMPLE_PLUGIN_CODE.replace(
        'def install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter):\n    return {"installed": True}',
        """
install_calls = []
model_loaded_calls = []
fail_on_model_loaded = False

def install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter):
    if not dispatch_manifest or not dispatch_manifest.get("schemaVersion"):
        raise RuntimeError("DISPATCH_UNSUPPORTED_SCHEMA: unsupported schemaVersion None")
    install_calls.append((engine_ctx["phase"], dict(dispatch_manifest), engine_ctx.get("model")))
    if engine_ctx["phase"] == "post_load":
        return {
            "loaded_kernel_keys": ["vllm/0.11/amd/gfx942/rmsnorm/0123456789abcdef"],
            "dispatch_manifest_digest": "sha256:valid",
        }
    return {"installed": True}

def on_model_loaded(engine_ctx):
    model_loaded_calls.append(dict(engine_ctx))
    if fail_on_model_loaded:
        raise RuntimeError("non-fatal on_model_loaded failure")
""",
    )
    plugin_root = _stage_plugin_bundle(
        tmp_path / "runner_hook_plugin",
        pkg_name="runner_hook_plugin_pkg",
        module_code=hook_code,
        optional_methods=["on_model_loaded"],
    )

    reset_process_plugin_state()
    monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(plugin_root))
    monkeypatch.delenv(ENV_KERNEL_ARTIFACT_DIR, raising=False)
    try:

        class _FakeRunner:
            def __init__(self) -> None:
                self.model: object | None = None

            def load_model(self) -> str:
                self.model = "loaded-model"
                return "model-ready"

        fake_mod = SimpleNamespace(GPUModelRunner=_FakeRunner)
        attach_plugin_model_runner_hook(
            fake_mod,
            target_name="vllm.v1.worker.gpu_model_runner",
            engine="vLLM",
            class_names=("GPUModelRunner",),
        )
        plugin_mod = sys.modules["runner_hook_plugin_pkg.entry"]

        # 1. No artifact manifest mounted: install_dispatch NOT called, zero warnings, on_model_loaded called once.
        caplog.clear()
        with caplog.at_level(
            logging.WARNING, logger="gpustack_engine_sentinel.plugin_host"
        ):
            runner1 = _FakeRunner()
            assert runner1.load_model() == "model-ready"
        assert plugin_mod.install_calls == []
        assert len(plugin_mod.model_loaded_calls) == 1
        assert plugin_mod.model_loaded_calls[0] == {
            "engine": "vLLM",
            "target": "vllm.v1.worker.gpu_model_runner",
            "model_runner": runner1,
            "model": "loaded-model",
            "phase": "post_load",
        }
        assert not caplog.records

        # 2. Error inside on_model_loaded is logged at WARNING and never breaks load_model.
        plugin_mod.fail_on_model_loaded = True
        caplog.clear()
        with caplog.at_level(
            logging.WARNING, logger="gpustack_engine_sentinel.plugin_host"
        ):
            runner2 = _FakeRunner()
            assert runner2.load_model() == "model-ready"
        assert len(plugin_mod.model_loaded_calls) == 2
        assert plugin_mod.install_calls == []
        assert any("on_model_loaded failed" in rec.message for rec in caplog.records)
        plugin_mod.fail_on_model_loaded = False

        # 3. Empty {} dispatch-manifest.json skips install_dispatch and still invokes on_model_loaded.
        empty_art_dir = tmp_path / "empty_manifest_dir"
        empty_art_dir.mkdir()
        (empty_art_dir / "dispatch-manifest.json").write_text("{}", encoding="utf-8")
        monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(empty_art_dir))
        caplog.clear()
        with caplog.at_level(
            logging.WARNING, logger="gpustack_engine_sentinel.plugin_host"
        ):
            runner3 = _FakeRunner()
            assert runner3.load_model() == "model-ready"
        assert plugin_mod.install_calls == []
        assert len(plugin_mod.model_loaded_calls) == 3
        assert not caplog.records

        # 4. Valid dispatch-manifest.json mounted: install_dispatch called for pre_load and post_load,
        #    kernel report recorded, and on_model_loaded NOT invoked.
        valid_art_dir = tmp_path / "valid_manifest_dir"
        valid_art_dir.mkdir()
        manifest_obj = {
            "schemaVersion": "gpustack-forge-dispatch/v2",
            "kernels": [],
        }
        (valid_art_dir / "dispatch-manifest.json").write_text(
            json.dumps(manifest_obj), encoding="utf-8"
        )
        monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(valid_art_dir))
        runner4 = _FakeRunner()
        assert runner4.load_model() == "model-ready"
        assert plugin_mod.install_calls == [
            ("pre_load", manifest_obj, None),
            ("post_load", manifest_obj, "loaded-model"),
        ]
        assert len(plugin_mod.model_loaded_calls) == 3
        report = get_process_kernel_report()
        assert report["loaded_kernel_keys"] == [
            "vllm/0.11/amd/gfx942/rmsnorm/0123456789abcdef"
        ]
        assert report["dispatch_manifest_digest"] == "sha256:valid"
    finally:
        reset_process_plugin_state()
