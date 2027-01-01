"""Frozen /gpustack/v1/* HTTP wire protocol types, field constants, and validators."""

from __future__ import annotations

import hashlib
import json
import math
import re
from collections.abc import Sequence
from dataclasses import dataclass, field
from typing import Any

READY_PATH = "/gpustack/v1/ready"
LIVE_PATH = "/gpustack/v1/live"
ACK_PATH = "/gpustack/v1/ack"
PAUSE_PATH = "/gpustack/v1/pause"
RUNTIME_CONFIG_PATH = "/gpustack/v1/runtime_config"
PROBE_PATH = "/gpustack/v1/probe"
GOODPUT_WINDOW_PATH = "/gpustack/v1/goodput_window"

ENV_ENABLE = "GPUSTACK_ENGINE_SENTINEL_ENABLE"
ENV_REQUIRE_ACK = "GPUSTACK_ENGINE_SENTINEL_REQUIRE_ACK"
ENV_PROBE_MIN_COOLDOWN_SECONDS = "GPUSTACK_PROBE_MIN_COOLDOWN_SECONDS"
ENV_PROBE_AUTH_TOKEN = "GPUSTACK_PROBE_AUTH_TOKEN"
ENV_PROBE_SHM_DIR = "GPUSTACK_PROBE_SHM_DIR"
ENV_PROBE_SHM_SIZE_BYTES = "GPUSTACK_PROBE_SHM_SIZE_BYTES"
ENV_KERNEL_ARTIFACT_DIR = "GPUSTACK_KERNEL_ARTIFACT_DIR"
ENV_KERNEL_ENABLE_DEVICE_AOT = "GPUSTACK_KERNEL_ENABLE_DEVICE_AOT"
ENV_KERNEL_MAX_WORKSPACE_BYTES = "GPUSTACK_KERNEL_MAX_WORKSPACE_BYTES"
ENV_FORGE_ENGINE_PLUGIN_DIR = "GPUSTACK_FORGE_ENGINE_PLUGIN_DIR"
ENV_FORGE_BASELINE_FILE = "GPUSTACK_FORGE_BASELINE_FILE"
ENV_FORGE_BASELINE_TIMEOUT_SECONDS = "GPUSTACK_FORGE_BASELINE_TIMEOUT_SECONDS"
ENV_FORGE_REQUIRE_ENGINE_NATIVE_BASELINE = (
    "GPUSTACK_FORGE_REQUIRE_ENGINE_NATIVE_BASELINE"
)

DEFAULT_KERNEL_ARTIFACT_DIR = "/var/lib/gpustack/kernels"
DEFAULT_FORGE_ENGINE_PLUGIN_DIR = "/var/run/gpustack/forge/plugin"
DEFAULT_FORGE_BASELINE_FILE = "/var/run/gpustack/forge/baseline/engine-baselines.json"
DEFAULT_FORGE_BASELINE_TIMEOUT_SECONDS = 45.0
DEFAULT_MAX_KERNEL_WORKSPACE_BYTES = 64 * 1024 * 1024
DEFAULT_MAX_DISPATCH_FILE_BYTES = 64 * 1024 * 1024
MAX_RUNTIME_ENV_VALUE_LENGTH = 64
MAX_KERNELS_PER_GENERATION_LIMIT = 16
DEFAULT_PROBE_SHM_DIR = "/dev/shm/gpustack-probe"
DEFAULT_SHM_SIZE_BYTES = 16 * 1024 * 1024 * 1024
DEFAULT_PROBE_MIN_COOLDOWN_SECONDS = 60.0
DEFAULT_PROBE_STEPS = 4
MIN_PROBE_STEPS = 3
MAX_PROBE_STEPS = 5
PROBE_WALL_CLOCK_CAP_SECONDS = 15.0
PROBE_MAX_PAYLOAD_BYTES = 512 * 1024
PROBE_MAX_SHM_BYTES = 64 * 1024 * 1024
PROBE_SHM_FRACTION = 0.05
PROBE_STALE_AGE_SECONDS = 60.0
DISPATCH_MANIFEST_SCHEMA_VERSION = "gpustack-forge-dispatch/v1"
DISPATCH_MANIFEST_V2_SCHEMA_VERSION = "gpustack-forge-dispatch/v2"
ARTIFACT_FORMAT_PYTHON_SOURCE = "python_source"
ARTIFACT_FORMAT_DEVICE_AOT = "device_aot"
FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION = "gpustack-forge-engine-plugin/v1"
DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION = "gpustack-launch-contract/v1"
CAPTURE_UNIT_SCHEMA_VERSION = "gpustack-forge-capture/v1"
FORGE_BASELINE_SCHEMA_VERSION = "gpustack-forge-baseline/v1"
FORGE_PREFLIGHT_SCHEMA_VERSION = "gpustack-forge-preflight/v1"
MEASUREMENT_CONTRACT_VERSION = "gpustack-measurement-contract/v1"

ARCH_LLC_FLOOR_BYTES: dict[str, int] = {
    "gfx90a": 16 * 1024 * 1024,
    "gfx940": 256 * 1024 * 1024,
    "gfx941": 256 * 1024 * 1024,
    "gfx942": 256 * 1024 * 1024,
    "gfx950": 256 * 1024 * 1024,
    "gfx1100": 96 * 1024 * 1024,
    "gfx1101": 64 * 1024 * 1024,
    "gfx1201": 64 * 1024 * 1024,
}
DEFAULT_LLC_FALLBACK_BYTES = 64 * 1024 * 1024
LLC_FLUSH_MULTIPLIER = 2
LLC_FLUSH_MIN_BYTES = 256 * 1024 * 1024
LLC_FLUSH_MAX_BYTES = 512 * 1024 * 1024
HOT_L2_WORKING_SET_FRACTION = 0.25
HOT_L2_STATIC_WEIGHT_FRACTION = 0.10
COLD_GRAPH_REPS = 1
AMORTIZED_HOT_GRAPH_REPS = 20
PER_BUCKET_MIN_SPEEDUP_RATIO = 0.98
DEFAULT_CONTRACT_MIN_SPEEDUP_RATIO = 1.05
ANCHOR_LAUNCH_SHAPE: tuple[int, int] = (4, 2048)
ANCHOR_LAUNCH_BYTES = 34816
ANCHOR_BANDWIDTH_SHAPE: tuple[int, int] = (8192, 4096)
ANCHOR_BANDWIDTH_BYTES = 201326592
ANCHOR_BANDWIDTH_DEADBAND = 0.015
ANCHOR_BANDWIDTH_MAX_RATIO = 1.25
ANCHOR_COLD_DEADBAND_US = 0.25
ANCHOR_HOT_DEADBAND_US = 0.15

MEASUREMENT_CONTRACT_V1_MANIFEST: dict[str, Any] = {
    "contractVersion": MEASUREMENT_CONTRACT_VERSION,
    "archLlcFloorBytes": dict(ARCH_LLC_FLOOR_BYTES),
    "defaultLlcFallbackBytes": DEFAULT_LLC_FALLBACK_BYTES,
    "llcFlushMultiplier": LLC_FLUSH_MULTIPLIER,
    "llcFlushMinBytes": LLC_FLUSH_MIN_BYTES,
    "llcFlushMaxBytes": LLC_FLUSH_MAX_BYTES,
    "hotL2WorkingSetFraction": HOT_L2_WORKING_SET_FRACTION,
    "hotL2StaticWeightFraction": HOT_L2_STATIC_WEIGHT_FRACTION,
    "coldGraphReps": COLD_GRAPH_REPS,
    "amortizedHotGraphReps": AMORTIZED_HOT_GRAPH_REPS,
    "perBucketMinSpeedupRatio": PER_BUCKET_MIN_SPEEDUP_RATIO,
    "defaultMinSpeedupRatio": DEFAULT_CONTRACT_MIN_SPEEDUP_RATIO,
    "anchorLaunchShape": list(ANCHOR_LAUNCH_SHAPE),
    "anchorBandwidthShape": list(ANCHOR_BANDWIDTH_SHAPE),
    "anchorBandwidthDeadband": ANCHOR_BANDWIDTH_DEADBAND,
    "anchorBandwidthMaxRatio": ANCHOR_BANDWIDTH_MAX_RATIO,
    "anchorColdDeadbandUs": ANCHOR_COLD_DEADBAND_US,
    "anchorHotDeadbandUs": ANCHOR_HOT_DEADBAND_US,
    "partialWeightPolicy": "uniform_when_incomplete",
    "primarySpeedupFormula": "min_of_step_time_ratio_and_unweighted_grid_ratio",
}

MEASUREMENT_CONTRACT_V1_SHA256 = hashlib.sha256(
    json.dumps(
        MEASUREMENT_CONTRACT_V1_MANIFEST,
        sort_keys=True,
        separators=(",", ":"),
    ).encode("utf-8")
).hexdigest()
BASELINE_SOURCE_ENGINE_NATIVE = "engine_native"
BASELINE_SOURCE_PYTORCH_FALLBACK = "pytorch_fallback"
BASELINE_SOURCE_PLUGIN_STOCK_REPLAY = "plugin_stock_replay"
VALID_ENGINE_BASELINE_SOURCES: frozenset[str] = frozenset(
    {
        BASELINE_SOURCE_ENGINE_NATIVE,
        BASELINE_SOURCE_PYTORCH_FALLBACK,
        BASELINE_SOURCE_PLUGIN_STOCK_REPLAY,
    }
)
REQUIRED_ENGINE_PLUGIN_METHODS: tuple[str, ...] = (
    "discover_and_probe",
    "build_stock_callable",
    "generate_inputs",
    "install_dispatch",
)
OPTIONAL_ENGINE_PLUGIN_METHODS: tuple[str, ...] = (
    "resolve_launch_contract",
    "collect_post_deploy_diagnostics",
    "introspect_execution_topology",
    "resolve_dispatch_policy",
    "verify_dispatch_admissibility",
)

ENGINE_VLLM = "vllm"
ENGINE_SGLANG = "sglang"

FIELD_MAX_ACTIVE_REQUESTS = "scheduling.maxActiveRequests"
FIELD_MAX_BATCHED_TOKENS = "scheduling.maxBatchedTokens"
FIELD_LONG_PREFILL_TOKEN_THRESHOLD = "scheduling.longPrefillTokenThreshold"
FIELD_PREFILL_MAX_REQUESTS = "scheduling.prefillMaxRequests"
FIELD_SCHEDULE_CONSERVATIVENESS = "scheduling.scheduleConservativeness"
FIELD_PREFILL_DECODE_INTERVAL = "scheduling.prefillDecodeInterval"
FIELD_CACHE_AWARE_WINDOW = "scheduling.cacheAwareWindow"
FIELD_CACHE_AWARE_THRESHOLD = "scheduling.cacheAwareThreshold"
FIELD_PP_MAX_MICRO_BATCH_SIZE = "scheduling.ppMaxMicroBatchSize"
FIELD_MAX_INFLIGHT_KV_LOADS = "scheduling.maxInflightKVLoads"
FIELD_MAX_ASYNC_KV_LOADS_PER_STEP = "scheduling.maxAsyncKVLoadsPerStep"

FIELD_ACCEPT_THRESHOLD_SINGLE = "speculative.acceptThresholdSingle"
FIELD_ACCEPT_THRESHOLD_ACC = "speculative.acceptThresholdAcc"
FIELD_DRAFT_BUDGET_FRACTION = "speculative.draftBudgetFraction"

VLLM_ALL_FIELDS: tuple[str, ...] = (
    FIELD_MAX_ACTIVE_REQUESTS,
    FIELD_MAX_BATCHED_TOKENS,
    FIELD_LONG_PREFILL_TOKEN_THRESHOLD,
    FIELD_CACHE_AWARE_WINDOW,
    FIELD_CACHE_AWARE_THRESHOLD,
    FIELD_MAX_INFLIGHT_KV_LOADS,
    FIELD_MAX_ASYNC_KV_LOADS_PER_STEP,
)

SGLANG_ALL_FIELDS: tuple[str, ...] = (
    FIELD_MAX_ACTIVE_REQUESTS,
    FIELD_MAX_BATCHED_TOKENS,
    FIELD_PREFILL_MAX_REQUESTS,
    FIELD_SCHEDULE_CONSERVATIVENESS,
    FIELD_PREFILL_DECODE_INTERVAL,
    FIELD_PP_MAX_MICRO_BATCH_SIZE,
    FIELD_ACCEPT_THRESHOLD_SINGLE,
    FIELD_ACCEPT_THRESHOLD_ACC,
    FIELD_DRAFT_BUDGET_FRACTION,
)

ALL_CANONICAL_FIELDS: frozenset[str] = frozenset(VLLM_ALL_FIELDS) | frozenset(
    SGLANG_ALL_FIELDS
)

_LEAF_TO_CANONICAL: dict[str, str] = {
    canonical.split(".", 1)[1]: canonical for canonical in ALL_CANONICAL_FIELDS
}
_LEAF_TO_CANONICAL["dspark_force_budget_frac"] = FIELD_DRAFT_BUDGET_FRACTION

_INT_STR_RE = re.compile(r"^[+-]?\d+$")


class SentinelError(Exception):
    """Structured HTTP error raised by engine sentinel handlers."""

    def __init__(
        self,
        status_code: int,
        error_code: str,
        message: str,
        *,
        extra: dict[str, Any] | None = None,
    ) -> None:
        super().__init__(message)
        self.status_code = status_code
        self.error_code = error_code
        self.message = message
        self.extra = extra or {}

    def to_dict(self) -> dict[str, Any]:
        payload: dict[str, Any] = {
            "error": self.error_code,
            "message": self.message,
        }
        payload.update(self.extra)
        return payload


class InvalidRequestError(SentinelError):
    """Malformed JSON payload or out-of-bounds parameter value (HTTP 400)."""

    def __init__(self, message: str, *, extra: dict[str, Any] | None = None) -> None:
        super().__init__(400, "invalid_argument", message, extra=extra)


class BootIDMismatchError(SentinelError):
    """Fenced operation whose boot_id does not match this process (HTTP 409)."""

    def __init__(self, *, current_boot_id: str, expected_boot_id: str) -> None:
        super().__init__(
            409,
            "boot_id_mismatch",
            f"boot_id mismatch: current={current_boot_id}, expected={expected_boot_id}",
            extra={
                "boot_id": current_boot_id,
                "expected_boot_id": expected_boot_id,
            },
        )


class UnsupportedFieldsError(SentinelError):
    """Requested fields are unsupported on the running engine/config (HTTP 422)."""

    def __init__(
        self,
        unsupported_fields: list[str],
        *,
        supported_fields: list[str] | None = None,
        extra: dict[str, Any] | None = None,
    ) -> None:
        merged_extra: dict[str, Any] = {
            "unsupported_fields": sorted(set(unsupported_fields)),
        }
        if supported_fields is not None:
            merged_extra["supported_fields"] = sorted(set(supported_fields))
        if extra:
            merged_extra.update(extra)
        super().__init__(
            422,
            "unsupported_fields",
            f"Unsupported runtime control fields: {', '.join(sorted(set(unsupported_fields)))}",
            extra=merged_extra,
        )


class UnauthorizedError(SentinelError):
    """Missing or invalid probe authentication token (HTTP 401)."""

    def __init__(
        self, message: str = "Missing or invalid probe authorization token"
    ) -> None:
        super().__init__(401, "unauthorized", message)


class RolePausedError(SentinelError):
    """Probe refused because the role is paused (HTTP 409)."""

    def __init__(self, *, boot_id: str) -> None:
        super().__init__(
            409,
            "role_paused",
            "Cannot start probe while role is paused",
            extra={"boot_id": boot_id},
        )


class ProbeInProgressError(SentinelError):
    """A probe is already running on this engine boot (HTTP 409)."""

    def __init__(self, *, boot_id: str, probe_id: str) -> None:
        super().__init__(
            409,
            "probe_in_progress",
            f"Probe {probe_id} is already in progress",
            extra={"boot_id": boot_id, "probe_id": probe_id},
        )


class ProbeCooldownError(SentinelError):
    """Per-boot probe cooldown floor has not elapsed (HTTP 429)."""

    def __init__(
        self,
        *,
        boot_id: str,
        retry_after_seconds: float,
        cooldown_seconds: float,
    ) -> None:
        retry_after = max(0.0, round(retry_after_seconds, 3))
        super().__init__(
            429,
            "probe_cooldown",
            f"Probe cooldown active; retry after {retry_after}s",
            extra={
                "boot_id": boot_id,
                "retry_after_seconds": retry_after,
                "cooldown_seconds": cooldown_seconds,
            },
        )
        self.retry_after_seconds = retry_after


class UnsupportedEngineVersionError(SentinelError):
    """Running engine lacks the required probe worker/scheduler capability (HTTP 422)."""

    def __init__(self, message: str, *, extra: dict[str, Any] | None = None) -> None:
        super().__init__(422, "unsupported_engine_version", message, extra=extra)


class EnginePluginLoadError(Exception):
    """Fail-closed error raised when a staged ForgeEnginePlugin/v1 bundle is invalid."""

    def __init__(
        self,
        code: str,
        message: str,
        *,
        plugin_dir: str | None = None,
    ) -> None:
        self.code = code
        self.message = message
        self.plugin_dir = plugin_dir
        super().__init__(f"{code}: {message}")


def normalize_field_name(raw_name: str) -> str:
    """Resolve a canonical dotted field name or known leaf name."""
    if not isinstance(raw_name, str) or not raw_name.strip():
        raise InvalidRequestError("Field name must be a non-empty string")
    name = raw_name.strip()
    if name in ALL_CANONICAL_FIELDS:
        return name
    resolved = _LEAF_TO_CANONICAL.get(name)
    if resolved is not None:
        return resolved
    raise InvalidRequestError(f"Unknown runtime control field: {name!r}")


def parse_strict_int(
    value: Any,
    field_name: str,
    *,
    minimum: int | None = None,
    maximum: int | None = None,
) -> int:
    """Validate an integer or canonical integer string, rejecting booleans and floats."""
    if isinstance(value, bool):
        raise InvalidRequestError(f"{field_name} must be an integer, got {value!r}")
    if isinstance(value, int):
        parsed = value
    elif isinstance(value, str) and _INT_STR_RE.match(value.strip()):
        parsed = int(value.strip())
    else:
        raise InvalidRequestError(f"{field_name} must be an integer, got {value!r}")

    if minimum is not None and parsed < minimum:
        raise InvalidRequestError(f"{field_name} must be >= {minimum}, got {parsed}")
    if maximum is not None and parsed > maximum:
        raise InvalidRequestError(f"{field_name} must be <= {maximum}, got {parsed}")
    return parsed


def parse_decimal_float(
    value: Any,
    field_name: str,
    *,
    minimum: float | None = None,
    maximum: float | None = None,
    exclusive_min: bool = False,
) -> float:
    """Validate a float or decimal string, rejecting booleans and non-finite values."""
    if isinstance(value, bool):
        raise InvalidRequestError(f"{field_name} must be numeric, got {value!r}")
    if isinstance(value, int | float):
        parsed = float(value)
    elif isinstance(value, str) and value.strip():
        try:
            parsed = float(value.strip())
        except ValueError as exc:
            raise InvalidRequestError(
                f"{field_name} must be a decimal number, got {value!r}"
            ) from exc
    else:
        raise InvalidRequestError(
            f"{field_name} must be a number or decimal string, got {value!r}"
        )

    if not math.isfinite(parsed):
        raise InvalidRequestError(f"{field_name} must be finite, got {value!r}")
    if minimum is not None:
        if exclusive_min and parsed <= minimum:
            raise InvalidRequestError(f"{field_name} must be > {minimum}, got {parsed}")
        if not exclusive_min and parsed < minimum:
            raise InvalidRequestError(
                f"{field_name} must be >= {minimum}, got {parsed}"
            )
    if maximum is not None and parsed > maximum:
        raise InvalidRequestError(f"{field_name} must be <= {maximum}, got {parsed}")
    return parsed


@dataclass(frozen=True)
class ReadyResponse:
    ready: bool
    boot_id: str
    observed_generation: int | None
    applied_config_digest: str
    reason: str | None = None
    loaded_kernel_keys: list[str] | None = None
    dispatch_manifest_digest: str | None = None
    kernel_load_error: str | None = None

    def to_dict(self) -> dict[str, Any]:
        out: dict[str, Any] = {
            "ready": self.ready,
            "boot_id": self.boot_id,
            "observed_generation": self.observed_generation,
            "applied_config_digest": self.applied_config_digest,
        }
        if self.reason is not None:
            out["reason"] = self.reason
        if self.loaded_kernel_keys is not None:
            out["loaded_kernel_keys"] = list(self.loaded_kernel_keys)
        if self.dispatch_manifest_digest:
            out["dispatch_manifest_digest"] = self.dispatch_manifest_digest
        if self.kernel_load_error:
            out["kernel_load_error"] = self.kernel_load_error
        return out


@dataclass(frozen=True)
class LiveResponse:
    alive: bool
    boot_id: str
    paused: bool
    error: str | None = None

    def to_dict(self) -> dict[str, Any]:
        out: dict[str, Any] = {
            "alive": self.alive,
            "boot_id": self.boot_id,
            "paused": self.paused,
        }
        if self.error is not None:
            out["error"] = self.error
        return out


@dataclass(frozen=True)
class AckRequest:
    boot_id: str
    observed_generation: int
    applied_config_digest: str

    @classmethod
    def from_dict(cls, data: Any) -> AckRequest:
        if not isinstance(data, dict):
            raise InvalidRequestError("Request body must be a JSON object")
        boot_id = data.get("boot_id")
        if not isinstance(boot_id, str) or not boot_id.strip():
            raise InvalidRequestError("boot_id must be a non-empty string")
        observed_generation = parse_strict_int(
            data.get("observed_generation"), "observed_generation", minimum=0
        )
        digest = data.get("applied_config_digest", "")
        if not isinstance(digest, str):
            raise InvalidRequestError("applied_config_digest must be a string")
        return cls(
            boot_id=boot_id.strip(),
            observed_generation=observed_generation,
            applied_config_digest=digest,
        )


@dataclass(frozen=True)
class PauseRequest:
    paused: bool
    expected_boot_id: str | None = None

    @classmethod
    def from_dict(cls, data: Any) -> PauseRequest:
        if not isinstance(data, dict):
            raise InvalidRequestError("Request body must be a JSON object")
        paused = data.get("paused")
        if not isinstance(paused, bool):
            raise InvalidRequestError("paused must be a boolean")
        raw_boot = data.get("expected_boot_id")
        if raw_boot is None:
            expected_boot_id = None
        elif isinstance(raw_boot, str) and raw_boot.strip():
            expected_boot_id = raw_boot.strip()
        else:
            raise InvalidRequestError(
                "expected_boot_id must be a non-empty string when provided"
            )
        return cls(paused=paused, expected_boot_id=expected_boot_id)


@dataclass(frozen=True)
class PauseResponse:
    paused: bool
    boot_id: str

    def to_dict(self) -> dict[str, Any]:
        return {
            "paused": self.paused,
            "boot_id": self.boot_id,
        }


@dataclass(frozen=True)
class RankReceipt:
    rank_id: int
    boot_id: str
    membership_epoch: int
    applied_digest: str
    values: dict[str, Any] = field(default_factory=dict)
    loaded_kernel_keys: list[str] | None = None
    dispatch_manifest_digest: str | None = None
    kernel_load_error: str | None = None
    worker_boot_id: str | None = None
    kernel_dispatch_stats: dict[str, dict[str, int]] | None = None
    kernel_dispatch_by_format: dict[str, dict[str, int]] | None = None
    worker_ranks: list[dict[str, Any]] | None = None
    plugin_post_deploy_diagnostics: dict[str, Any] | None = None

    def to_dict(self) -> dict[str, Any]:
        out: dict[str, Any] = {
            "rank_id": self.rank_id,
            "boot_id": self.boot_id,
            "membership_epoch": self.membership_epoch,
            "applied_digest": self.applied_digest,
            "values": self.values,
        }
        if self.loaded_kernel_keys is not None:
            out["loaded_kernel_keys"] = list(self.loaded_kernel_keys)
        if self.dispatch_manifest_digest:
            out["dispatch_manifest_digest"] = self.dispatch_manifest_digest
        if self.kernel_load_error:
            out["kernel_load_error"] = self.kernel_load_error
        if self.worker_boot_id:
            out["worker_boot_id"] = self.worker_boot_id
        if self.kernel_dispatch_stats is not None:
            out["kernel_dispatch_stats"] = dict(self.kernel_dispatch_stats)
        if self.kernel_dispatch_by_format:
            out["kernel_dispatch_by_format"] = dict(self.kernel_dispatch_by_format)
        if self.worker_ranks is not None:
            out["worker_ranks"] = list(self.worker_ranks)
        if self.plugin_post_deploy_diagnostics:
            out["plugin_post_deploy_diagnostics"] = dict(
                self.plugin_post_deploy_diagnostics
            )
        return out


def _collect_section_parameters(
    raw_section: Any, prefix: str, target: dict[str, Any]
) -> None:
    if raw_section is None:
        return
    if not isinstance(raw_section, dict):
        raise InvalidRequestError(f"{prefix} must be an object when provided")
    for k, v in raw_section.items():
        canonical = normalize_field_name(k if "." in str(k) else f"{prefix}.{k}")
        if not canonical.startswith(f"{prefix}."):
            raise InvalidRequestError(f"Field {k!r} does not belong to {prefix}")
        target[canonical] = v


@dataclass(frozen=True)
class RuntimeConfigRequest:
    operation_id: str
    expected_boot_id: str
    generation: int
    applied_config_digest: str
    parameters: dict[str, Any] = field(default_factory=dict)
    reset_fields: list[str] = field(default_factory=list)

    @classmethod
    def from_dict(cls, data: Any) -> RuntimeConfigRequest:
        if not isinstance(data, dict):
            raise InvalidRequestError("Request body must be a JSON object")
        operation_id = data.get("operation_id", "")
        if not isinstance(operation_id, str) or not operation_id.strip():
            raise InvalidRequestError("operation_id must be a non-empty string")
        expected_boot_id = data.get("expected_boot_id", "")
        if not isinstance(expected_boot_id, str) or not expected_boot_id.strip():
            raise InvalidRequestError("expected_boot_id must be a non-empty string")
        generation = parse_strict_int(
            data.get("generation", 0), "generation", minimum=0
        )
        digest = data.get("applied_config_digest", "")
        if not isinstance(digest, str):
            raise InvalidRequestError("applied_config_digest must be a string")

        parameters: dict[str, Any] = {}
        _collect_section_parameters(data.get("scheduling"), "scheduling", parameters)
        _collect_section_parameters(data.get("speculative"), "speculative", parameters)

        raw_params = data.get("parameters")
        if raw_params is not None:
            if not isinstance(raw_params, dict):
                raise InvalidRequestError("parameters must be an object when provided")
            for k, v in raw_params.items():
                canonical = normalize_field_name(k)
                parameters[canonical] = v

        raw_resets = data.get("reset_fields")
        if raw_resets is None:
            reset_fields: list[str] = []
        elif isinstance(raw_resets, list):
            reset_fields = []
            seen: set[str] = set()
            for item in raw_resets:
                canonical = normalize_field_name(item)
                if canonical not in seen:
                    seen.add(canonical)
                    reset_fields.append(canonical)
        else:
            raise InvalidRequestError("reset_fields must be a list of field names")

        return cls(
            operation_id=operation_id.strip(),
            expected_boot_id=expected_boot_id.strip(),
            generation=generation,
            applied_config_digest=digest,
            parameters=parameters,
            reset_fields=reset_fields,
        )


@dataclass(frozen=True)
class RuntimeConfigResponse:
    engine: str
    boot_id: str
    membership_epoch: int
    observed_generation: int | None
    applied_config_digest: str
    last_operation_id: str
    ready: bool
    paused: bool
    supported_fields: list[str]
    unsupported_fields: list[str]
    boot_defaults: dict[str, Any]
    ranks: list[dict[str, Any]]
    values: dict[str, Any]
    loaded_kernel_keys: list[str] | None = None
    dispatch_manifest_digest: str | None = None
    kernel_load_error: str | None = None
    kernel_dispatch_stats: dict[str, dict[str, int]] | None = None
    kernel_dispatch_by_format: dict[str, dict[str, int]] | None = None
    worker_ranks: list[dict[str, Any]] | None = None
    runtime_environment: dict[str, str] | None = None
    plugin_post_deploy_diagnostics: dict[str, Any] | None = None

    def to_dict(self) -> dict[str, Any]:
        out: dict[str, Any] = {
            "engine": self.engine,
            "boot_id": self.boot_id,
            "membership_epoch": self.membership_epoch,
            "observed_generation": self.observed_generation,
            "applied_config_digest": self.applied_config_digest,
            "last_operation_id": self.last_operation_id,
            "ready": self.ready,
            "paused": self.paused,
            "supported_fields": sorted(set(self.supported_fields)),
            "unsupported_fields": sorted(set(self.unsupported_fields)),
            "boot_defaults": dict(self.boot_defaults),
            "ranks": self.ranks,
            "values": dict(self.values),
        }
        if self.loaded_kernel_keys is not None:
            out["loaded_kernel_keys"] = list(self.loaded_kernel_keys)
        if self.dispatch_manifest_digest:
            out["dispatch_manifest_digest"] = self.dispatch_manifest_digest
        if self.kernel_load_error:
            out["kernel_load_error"] = self.kernel_load_error
        if self.kernel_dispatch_stats is not None:
            out["kernel_dispatch_stats"] = dict(self.kernel_dispatch_stats)
        if self.kernel_dispatch_by_format:
            out["kernel_dispatch_by_format"] = dict(self.kernel_dispatch_by_format)
        if self.worker_ranks is not None:
            out["worker_ranks"] = list(self.worker_ranks)
        if self.runtime_environment:
            out["runtime_environment"] = dict(self.runtime_environment)
        if self.plugin_post_deploy_diagnostics:
            out["plugin_post_deploy_diagnostics"] = dict(
                self.plugin_post_deploy_diagnostics
            )
        return out


@dataclass(frozen=True)
class ProbeRequest:
    expected_boot_id: str
    steps: int = DEFAULT_PROBE_STEPS
    engine_version: str | None = None
    manufacturer: str | None = None
    architecture: str | None = None
    metadata: dict[str, Any] = field(default_factory=dict)

    @classmethod
    def from_dict(cls, data: Any) -> ProbeRequest:
        if not isinstance(data, dict):
            raise InvalidRequestError("Request body must be a JSON object")
        expected_boot_id = data.get("expected_boot_id", "")
        if not isinstance(expected_boot_id, str) or not expected_boot_id.strip():
            raise InvalidRequestError("expected_boot_id must be a non-empty string")

        raw_steps = data.get("steps", DEFAULT_PROBE_STEPS)
        if raw_steps is None:
            steps = DEFAULT_PROBE_STEPS
        else:
            steps = parse_strict_int(
                raw_steps,
                "steps",
                minimum=MIN_PROBE_STEPS,
                maximum=MAX_PROBE_STEPS,
            )

        def _opt_str(key: str) -> str | None:
            raw = data.get(key)
            if raw is None:
                return None
            if not isinstance(raw, str):
                raise InvalidRequestError(f"{key} must be a string when provided")
            trimmed = raw.strip()
            return trimmed or None

        raw_meta = data.get("metadata")
        if raw_meta is None:
            metadata: dict[str, Any] = {}
        elif isinstance(raw_meta, dict):
            # Preserve only non-sensitive scalar hardware/engine descriptors.
            allowed_meta_keys = {
                "engine_version",
                "manufacturer",
                "architecture",
                "arch",
                "tp_size",
                "ep_size",
                "dp_size",
                "role",
                "dtype",
            }
            metadata = {
                str(k): v
                for k, v in raw_meta.items()
                if str(k) in allowed_meta_keys
                and isinstance(v, (str, int, float, bool))
            }
        else:
            raise InvalidRequestError("metadata must be an object when provided")

        engine_version = _opt_str("engine_version") or (
            str(metadata["engine_version"]).strip()
            if isinstance(metadata.get("engine_version"), str)
            and str(metadata["engine_version"]).strip()
            else None
        )
        manufacturer = _opt_str("manufacturer") or (
            str(metadata["manufacturer"]).strip()
            if isinstance(metadata.get("manufacturer"), str)
            and str(metadata["manufacturer"]).strip()
            else None
        )
        architecture = (
            _opt_str("architecture")
            or _opt_str("arch")
            or (
                str(metadata["architecture"]).strip()
                if isinstance(metadata.get("architecture"), str)
                and str(metadata["architecture"]).strip()
                else None
            )
            or (
                str(metadata["arch"]).strip()
                if isinstance(metadata.get("arch"), str)
                and str(metadata["arch"]).strip()
                else None
            )
        )

        if engine_version is not None:
            from .probe import normalize_engine_version

            try:
                normalize_engine_version(engine_version)
            except ValueError as exc:
                raise InvalidRequestError(f"Invalid engine_version: {exc}") from exc

        if manufacturer is not None and any(
            c.isspace() or c == "/" for c in manufacturer
        ):
            raise InvalidRequestError(f"Invalid manufacturer: {manufacturer!r}")

        if architecture is not None:
            from .probe import _SAFE_ARCH_RE, normalize_arch

            norm_arch = normalize_arch(manufacturer, architecture)
            if (
                not norm_arch
                or any(c.isspace() or c == "/" for c in norm_arch)
                or _SAFE_ARCH_RE.match(norm_arch) is None
            ):
                raise InvalidRequestError(f"Invalid architecture: {architecture!r}")

        return cls(
            expected_boot_id=expected_boot_id.strip(),
            steps=steps,
            engine_version=engine_version,
            manufacturer=manufacturer,
            architecture=architecture,
            metadata=metadata,
        )


def normalize_arch_prefix(arch: str) -> str:
    """Normalize an accelerator arch string (e.g. 'gfx942:sramecc+:xnack-') to its prefix."""
    token = (arch or "").strip().lower().split(":", 1)[0]
    for prefix in sorted(ARCH_LLC_FLOOR_BYTES, key=len, reverse=True):
        if token.startswith(prefix):
            return prefix
    return token


def resolve_llc_capacity_bytes(arch: str, reported_l2_bytes: int) -> int:
    """Return effective last-level device cache capacity in bytes under contract v1."""
    floor_bytes = ARCH_LLC_FLOOR_BYTES.get(normalize_arch_prefix(arch), 0)
    probed = (
        int(reported_l2_bytes)
        if not isinstance(reported_l2_bytes, bool)
        and isinstance(reported_l2_bytes, (int, float))
        and math.isfinite(float(reported_l2_bytes))
        and int(reported_l2_bytes) > 0
        else 0
    )
    eff = max(probed, floor_bytes)
    return eff if eff > 0 else DEFAULT_LLC_FALLBACK_BYTES


def compute_contract_l2_flush_bytes(arch: str, reported_l2_bytes: int) -> int:
    """Return LLC eviction buffer size bounded to [256 MiB, 512 MiB] under contract v1."""
    c_llc = resolve_llc_capacity_bytes(arch, reported_l2_bytes)
    return min(
        LLC_FLUSH_MAX_BYTES,
        max(LLC_FLUSH_MIN_BYTES, LLC_FLUSH_MULTIPLIER * c_llc),
    )


def is_hot_l2_eligible(
    *,
    working_set_bytes: int,
    static_weight_bytes: int,
    llc_capacity_bytes: int,
    has_mutable_inputs: bool = False,
) -> bool:
    """Return True when a workload bucket qualifies for dual Hot-L2 residency evaluation."""
    if has_mutable_inputs:
        return False
    if llc_capacity_bytes <= 0 or working_set_bytes < 0 or static_weight_bytes < 0:
        return False
    return (
        working_set_bytes <= HOT_L2_WORKING_SET_FRACTION * llc_capacity_bytes
        and static_weight_bytes <= HOT_L2_STATIC_WEIGHT_FRACTION * llc_capacity_bytes
    )


def resolve_contract_bucket_weights(
    raw_weights: Sequence[float | int | None],
) -> tuple[list[float], str]:
    """Resolve multi-bucket weights, falling back to uniform [1.0, ...] whenever incomplete."""
    n = len(raw_weights)
    if n == 0:
        return [], "uniform_fallback"
    parsed: list[float] = []
    for raw in raw_weights:
        if raw is None or isinstance(raw, bool):
            return [1.0] * n, "uniform_fallback"
        try:
            val = float(raw)
        except (TypeError, ValueError):
            return [1.0] * n, "uniform_fallback"
        if not math.isfinite(val) or val <= 0.0:
            return [1.0] * n, "uniform_fallback"
        parsed.append(val)
    return parsed, "all_buckets_weighted"


def compute_contract_aggregate_speedup(
    ref_latencies: Sequence[float],
    cand_latencies: Sequence[float],
    *,
    raw_weights: Sequence[float | int | None] | None = None,
    ref_hot_latencies: Sequence[float | None] | None = None,
    cand_hot_latencies: Sequence[float | None] | None = None,
    per_bucket_min_speedup_ratio: float = PER_BUCKET_MIN_SPEEDUP_RATIO,
    min_speedup_ratio: float = DEFAULT_CONTRACT_MIN_SPEEDUP_RATIO,
) -> dict[str, Any]:
    """Compute canonical min(S_step, S_grid) speedup and per-bucket gate under contract v1."""
    n = len(ref_latencies)
    if n == 0 or len(cand_latencies) != n:
        raise ValueError(
            "ref_latencies and cand_latencies must be non-empty sequences of equal length"
        )
    if raw_weights is not None and len(raw_weights) != n:
        raise ValueError("raw_weights length must match ref_latencies length")
    if ref_hot_latencies is not None and len(ref_hot_latencies) != n:
        raise ValueError("ref_hot_latencies length must match ref_latencies length")
    if cand_hot_latencies is not None and len(cand_hot_latencies) != n:
        raise ValueError("cand_hot_latencies length must match cand_latencies length")

    eff_ref: list[float] = []
    eff_cand: list[float] = []
    bucket_speedups: list[float] = []
    cold_speedups: list[float] = []
    hot_speedups: list[float | None] = []

    for idx in range(n):
        t_ref = float(ref_latencies[idx])
        t_cand = float(cand_latencies[idx])
        if not (math.isfinite(t_ref) and math.isfinite(t_cand)):
            raise ValueError(f"non-finite latency at bucket {idx}")
        s_cold = 0.0 if t_ref < 0.0 or t_cand <= 0.0 else t_ref / t_cand

        s_hot: float | None = None
        if ref_hot_latencies is not None and cand_hot_latencies is not None:
            rh = ref_hot_latencies[idx]
            ch = cand_hot_latencies[idx]
            if (
                rh is not None
                and ch is not None
                and not isinstance(rh, bool)
                and not isinstance(ch, bool)
            ):
                rh_f = float(rh)
                ch_f = float(ch)
                if (
                    math.isfinite(rh_f)
                    and math.isfinite(ch_f)
                    and rh_f > 0.0
                    and ch_f > 0.0
                ):
                    s_hot = rh_f / ch_f

        s_eff = min(s_cold, s_hot) if s_hot is not None else s_cold
        t_ref_eff = t_ref
        t_cand_eff = (t_ref / s_eff) if (s_eff > 0.0 and t_ref > 0.0) else t_cand

        eff_ref.append(t_ref_eff)
        eff_cand.append(t_cand_eff)
        cold_speedups.append(s_cold)
        hot_speedups.append(s_hot)
        bucket_speedups.append(s_eff)

    weights, weight_policy = resolve_contract_bucket_weights(
        raw_weights if raw_weights is not None else [None] * n
    )
    total_weight = sum(weights)
    weighted_ref = sum(w * r for w, r in zip(weights, eff_ref, strict=True))
    weighted_cand = sum(w * c for w, c in zip(weights, eff_cand, strict=True))
    step_time_speedup = (weighted_ref / weighted_cand) if weighted_cand > 0.0 else 0.0

    sum_ref = sum(eff_ref)
    sum_cand = sum(eff_cand)
    unweighted_grid_speedup = (sum_ref / sum_cand) if sum_cand > 0.0 else 0.0

    primary_speedup = min(step_time_speedup, unweighted_grid_speedup)
    per_bucket_ok = all(s >= per_bucket_min_speedup_ratio for s in bucket_speedups)
    passed = primary_speedup >= min_speedup_ratio and per_bucket_ok

    return {
        "speedup_factor": primary_speedup,
        "step_time_speedup": step_time_speedup,
        "unweighted_grid_speedup": unweighted_grid_speedup,
        "avg_ref": weighted_ref / total_weight if total_weight > 0.0 else 0.0,
        "avg_cand": weighted_cand / total_weight if total_weight > 0.0 else 0.0,
        "weights": weights,
        "weight_policy": weight_policy,
        "bucket_speedups": bucket_speedups,
        "cold_speedups": cold_speedups,
        "hot_speedups": hot_speedups,
        "per_bucket_ok": per_bucket_ok,
        "passed": passed,
    }


def compute_conservative_anchor_adjustment(
    *,
    base_launch_cold_us: float,
    eval_launch_cold_us: float,
    base_bw_us: float | None = None,
    eval_bw_us: float | None = None,
    base_launch_hot_us: float | None = None,
    eval_launch_hot_us: float | None = None,
) -> dict[str, float]:
    """Compute one-sided conservative cross-container drift adjustment (rho_bw >= 1, delta >= 0)."""
    rho_bw = 1.0
    if (
        base_bw_us is not None
        and eval_bw_us is not None
        and not isinstance(base_bw_us, bool)
        and not isinstance(eval_bw_us, bool)
    ):
        bw_base = float(base_bw_us)
        bw_eval = float(eval_bw_us)
        if (
            math.isfinite(bw_base)
            and math.isfinite(bw_eval)
            and bw_base > 0.0
            and bw_eval > 0.0
        ):
            raw_ratio = bw_base / bw_eval
            if abs(raw_ratio - 1.0) <= ANCHOR_BANDWIDTH_DEADBAND:
                rho_bw = 1.0
            else:
                rho_bw = min(ANCHOR_BANDWIDTH_MAX_RATIO, max(1.0, raw_ratio))

    delta_tau_cold_us = 0.0
    if not isinstance(base_launch_cold_us, bool) and not isinstance(
        eval_launch_cold_us, bool
    ):
        lc_base = float(base_launch_cold_us)
        lc_eval = float(eval_launch_cold_us)
        if (
            math.isfinite(lc_base)
            and math.isfinite(lc_eval)
            and lc_base > 0.0
            and lc_eval > 0.0
        ):
            delta_tau_cold_us = max(
                0.0, lc_base - rho_bw * lc_eval - ANCHOR_COLD_DEADBAND_US
            )

    delta_tau_hot_us = 0.0
    if (
        base_launch_hot_us is not None
        and eval_launch_hot_us is not None
        and not isinstance(base_launch_hot_us, bool)
        and not isinstance(eval_launch_hot_us, bool)
    ):
        lh_base = float(base_launch_hot_us)
        lh_eval = float(eval_launch_hot_us)
        if (
            math.isfinite(lh_base)
            and math.isfinite(lh_eval)
            and lh_base > 0.0
            and lh_eval > 0.0
        ):
            delta_tau_hot_us = max(
                0.0, lh_base - rho_bw * lh_eval - ANCHOR_HOT_DEADBAND_US
            )

    return {
        "rho_bw": rho_bw,
        "delta_tau_cold_us": delta_tau_cold_us,
        "delta_tau_hot_us": delta_tau_hot_us,
    }
