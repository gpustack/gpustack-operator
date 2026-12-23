"""Tests for GoodputObserver and /gpustack/v1/goodput_window edge cases."""

from __future__ import annotations

import asyncio
import json
from typing import Any

import pytest

from gpustack_engine_sentinel.goodput_observer import (
    GoodputObserver,
    SanitizedRequestRecord,
    observe_inference_asgi_call,
)
from gpustack_engine_sentinel.latch import BootLatch
from gpustack_engine_sentinel.probe import ProbeManager
from gpustack_engine_sentinel.server import (
    SentinelASGIMiddleware,
    SentinelControlPlane,
)


class _StubBackend:
    engine = "vllm"

    async def check_live(self) -> tuple[bool, bool, str | None]:
        return True, False, None

    async def get_runtime_config(self) -> dict[str, Any]:
        return {
            "membership_epoch": 1,
            "supported_fields": [],
            "unsupported_fields": [],
            "boot_defaults": {},
            "ranks": [],
            "values": {},
        }

    async def apply_runtime_config(self, _req: dict[str, Any]) -> dict[str, Any]:
        return await self.get_runtime_config()


def test_goodput_single_token_vacuous_itl_zero_token_and_window_cutoff() -> None:
    now = [100.0]
    obs = GoodputObserver(clock=lambda: now[0])

    # 1. Pre-window arrival (t=35) finishing inside (40, 100] at t=45 -> INCLUDED in window!
    obs.record_completion(
        SanitizedRequestRecord(
            arrival_ts=35.0,
            finish_ts=45.0,
            prompt_tokens=128,
            generation_tokens=20,
            ttft_milliseconds=80.0,
            prefill_compute_milliseconds=40.0,
            itl_milliseconds=15.0,
            status_code=200,
        )
    )
    # 2. L_out == 1 single-token output: ITL is vacuously satisfied even with strict itl_target_milliseconds=10ms!
    obs.record_completion(
        SanitizedRequestRecord(
            arrival_ts=50.0,
            finish_ts=50.09,
            prompt_tokens=64,
            generation_tokens=1,
            ttft_milliseconds=90.0,
            prefill_compute_milliseconds=90.0,
            itl_milliseconds=None,
            status_code=200,
        )
    )
    # 3. L_out == 0 stop-only output: meets TTFT, contributes 0 generation tokens to sum_good_generation_tokens.
    obs.record_completion(
        SanitizedRequestRecord(
            arrival_ts=60.0,
            finish_ts=60.05,
            prompt_tokens=32,
            generation_tokens=0,
            ttft_milliseconds=50.0,
            status_code=200,
        )
    )
    # 4. Multi-token request breaching ITL ceiling (35ms > 20ms) -> excluded from n_good, included in total_completed.
    obs.record_completion(
        SanitizedRequestRecord(
            arrival_ts=70.0,
            finish_ts=71.0,
            prompt_tokens=256,
            generation_tokens=30,
            ttft_milliseconds=100.0,
            itl_milliseconds=35.0,
            status_code=200,
        )
    )
    # 5. Server timeout (504) -> counted in error_or_timeout_count and total_completed.
    obs.record_completion(
        SanitizedRequestRecord(
            arrival_ts=75.0,
            finish_ts=80.0,
            prompt_tokens=512,
            generation_tokens=0,
            status_code=504,
            timed_out=True,
        )
    )
    # 6. Older request finishing at t=39.0 <= 40.0 -> EXCLUDED from window (40, 100].
    obs.record_completion(
        SanitizedRequestRecord(
            arrival_ts=30.0,
            finish_ts=39.0,
            prompt_tokens=100,
            generation_tokens=50,
            ttft_milliseconds=60.0,
            itl_milliseconds=10.0,
            status_code=200,
        )
    )
    # 7. Still in-flight request that arrived at t=95.0 -> reported in in_flight_at_window_end, NOT failed!
    req_token, _ = obs.begin_request(arrival_ts=95.0)
    assert req_token > 0

    win = obs.compute_window(
        window_seconds=60.0,
        ttft_target_milliseconds=200.0,
        itl_target_milliseconds=20.0,
        latency_quantile=0.95,
        start_ts=40.0,
        end_ts=100.0,
    )
    # Records in (40, 100]: #1 (good, 20 toks), #2 (good, 1 tok), #3 (good, 0 toks), #4 (bad ITL), #5 (504 timeout).
    assert win["total_completed"] == 5
    assert win["n_good"] == 3
    assert win["sum_good_generation_tokens"] == 21
    assert win["error_or_timeout_count"] == 1
    assert win["client_cancelled_count"] == 0
    assert win["in_flight_at_window_end"] == 1
    assert win["inconclusive_reason"] is None
    assert win["goodput_requests_per_second"] == pytest.approx(3.0 / 60.0)
    assert win["goodput_generation_tokens_per_second"] == pytest.approx(21.0 / 60.0)
    assert (
        0.0
        < win["goodput_requests_per_second_ci_low"]
        < win["goodput_requests_per_second"]
    )
    assert (
        0.0
        < win["goodput_generation_tokens_per_second_ci_low"]
        < win["goodput_generation_tokens_per_second"]
    )


def test_client_cancellation_rate_above_20_percent_marks_window_inconclusive() -> None:
    obs = GoodputObserver(clock=lambda: 200.0)
    for idx in range(7):
        obs.record_completion(
            SanitizedRequestRecord(
                arrival_ts=150.0 + idx,
                finish_ts=151.0 + idx,
                prompt_tokens=64,
                generation_tokens=16,
                ttft_milliseconds=50.0,
                itl_milliseconds=12.0,
                status_code=200,
            )
        )
    # 3 HTTP 499 client cancellations -> 3 / (7 + 3) = 0.30 > 0.20 -> inconclusive!
    for idx in range(3):
        obs.record_completion(
            SanitizedRequestRecord(
                arrival_ts=170.0 + idx,
                finish_ts=170.5 + idx,
                prompt_tokens=64,
                generation_tokens=2,
                status_code=499,
                client_cancelled=True,
            )
        )

    win = obs.compute_window(window_seconds=60.0, start_ts=140.0, end_ts=200.0)
    assert win["total_completed"] == 7
    assert win["client_cancelled_count"] == 3
    assert win["error_or_timeout_count"] == 0
    assert win["client_cancel_rate"] == pytest.approx(0.30)
    assert win["inconclusive_reason"] == "high_client_cancellation_rate"


def test_asgi_inference_middleware_and_goodput_window_http_endpoint(
    tmp_path: Any,
) -> None:
    clock_val = [10.0]

    async def _fake_inference_app(
        scope: dict[str, Any], receive: Any, send: Any
    ) -> None:
        del scope
        await receive()
        clock_val[0] += 0.040
        await send(
            {
                "type": "http.response.start",
                "status": 200,
                "headers": [(b"content-type", b"text/event-stream")],
            }
        )
        await send(
            {
                "type": "http.response.body",
                "body": b'data: {"choices":[{"delta":{"content":"secret"}}]}\n\n',
                "more_body": True,
            }
        )
        clock_val[0] += 0.015
        await send(
            {
                "type": "http.response.body",
                "body": (
                    b'data: {"choices":[{"delta":{"content":"world"}}],'
                    b'"usage":{"prompt_tokens":48,"completion_tokens":2}}\n\n'
                    b"data: [DONE]\n\n"
                ),
                "more_body": False,
            }
        )

    latch = BootLatch(require_ack=False)
    backend = _StubBackend()
    observer = GoodputObserver(clock=lambda: clock_val[0])
    plane = SentinelControlPlane(
        backend=backend,
        latch=latch,
        probe_manager=ProbeManager(
            backend=backend,
            latch=latch,
            staging_root=tmp_path / "p",
            sweep_on_init=False,
        ),
        goodput_observer=observer,
    )
    mw = SentinelASGIMiddleware(_fake_inference_app, control_plane=plane)

    async def _drive() -> dict[str, Any]:
        req_msgs = [
            {
                "type": "http.request",
                "body": b'{"prompt":"SENSITIVE_USER_PROMPT_NEVER_LOG"}',
                "more_body": False,
            }
        ]

        async def _recv() -> dict[str, Any]:
            return req_msgs.pop(0) if req_msgs else {"type": "http.disconnect"}

        sent_chunks: list[dict[str, Any]] = []

        async def _send(msg: dict[str, Any]) -> None:
            sent_chunks.append(msg)

        await mw(
            {"type": "http", "method": "POST", "path": "/v1/chat/completions"},
            _recv,
            _send,
        )

        gw_sent: list[dict[str, Any]] = []

        async def _gw_send(msg: dict[str, Any]) -> None:
            gw_sent.append(msg)

        await mw(
            {
                "type": "http",
                "method": "GET",
                "path": "/gpustack/v1/goodput_window",
                "query_string": (
                    b"window_seconds=60&ttft_target_milliseconds=100&itl_target_milliseconds=30"
                ),
            },
            _recv,
            _gw_send,
        )
        assert gw_sent[0]["status"] == 200
        raw_text = gw_sent[1]["body"].decode("utf-8")
        assert "SENSITIVE_USER_PROMPT_NEVER_LOG" not in raw_text
        assert "secret" not in raw_text
        return json.loads(raw_text)

    body = asyncio.run(_drive())
    assert body["boot_id"] == latch.boot_id
    assert body["total_completed"] == 1
    assert body["n_good"] == 1
    assert body["sum_good_generation_tokens"] == 2
    assert body["ttft_milliseconds"] == pytest.approx(40.0, abs=1.0)
    assert body["itl_milliseconds"] == pytest.approx(15.0, abs=1.0)


def test_default_clock_aligns_with_unix_epoch_window_queries(tmp_path: Any) -> None:
    import time

    async def _ok_app(scope: dict[str, Any], receive: Any, send: Any) -> None:
        del scope
        await receive()
        await send(
            {
                "type": "http.response.start",
                "status": 200,
                "headers": [(b"content-type", b"application/json")],
            }
        )
        await send(
            {
                "type": "http.response.body",
                "body": b'{"usage":{"prompt_tokens":10,"completion_tokens":5}}',
                "more_body": False,
            }
        )

    latch = BootLatch(require_ack=False)
    backend = _StubBackend()
    # Default GoodputObserver() must record Unix epoch timestamps matching gpustack-operator queries.
    plane = SentinelControlPlane(
        backend=backend,
        latch=latch,
        probe_manager=ProbeManager(
            backend=backend,
            latch=latch,
            staging_root=tmp_path / "p",
            sweep_on_init=False,
        ),
    )
    mw = SentinelASGIMiddleware(_ok_app, control_plane=plane)

    async def _drive() -> dict[str, Any]:
        start_epoch = time.time() - 1.0

        async def _recv() -> dict[str, Any]:
            return {"type": "http.request", "body": b"{}", "more_body": False}

        async def _noop_send(_msg: dict[str, Any]) -> None:
            return None

        await mw(
            {"type": "http", "method": "POST", "path": "/v1/chat/completions"},
            _recv,
            _noop_send,
        )
        end_epoch = time.time() + 1.0

        gw_sent: list[dict[str, Any]] = []

        async def _gw_send(msg: dict[str, Any]) -> None:
            gw_sent.append(msg)

        await mw(
            {
                "type": "http",
                "method": "GET",
                "path": "/gpustack/v1/goodput_window",
                "query_string": (
                    f"window_seconds=60&start_ts={start_epoch:.6f}&end_ts={end_epoch:.6f}".encode()
                ),
            },
            _recv,
            _gw_send,
        )
        assert gw_sent[0]["status"] == 200
        return json.loads(gw_sent[1]["body"].decode("utf-8"))

    body = asyncio.run(_drive())
    assert body["total_completed"] == 1
    assert body["n_good"] == 1
    assert body["sum_good_generation_tokens"] == 5
    assert body["window_start_ts"] > 1_700_000_000.0
    assert body["window_end_ts"] > body["window_start_ts"]


async def _run_sse_stream(
    observer: GoodputObserver,
    clock_val: list[float],
    chunks: list[tuple[float, bytes]],
) -> None:
    """Drive observe_inference_asgi_call with timed SSE chunks [(delay_s, body), ...]."""

    async def _sse_app(scope: dict[str, Any], receive: Any, send: Any) -> None:
        del scope
        await receive()
        await send(
            {
                "type": "http.response.start",
                "status": 200,
                "headers": [(b"content-type", b"text/event-stream; charset=utf-8")],
            }
        )
        for idx, (delay_s, body) in enumerate(chunks):
            clock_val[0] += delay_s
            await send(
                {
                    "type": "http.response.body",
                    "body": body,
                    "more_body": idx < len(chunks) - 1,
                }
            )

    async def _recv() -> dict[str, Any]:
        return {"type": "http.request", "body": b"{}", "more_body": False}

    async def _noop_send(_msg: dict[str, Any]) -> None:
        return None

    await observe_inference_asgi_call(
        observer,
        _sse_app,
        {"type": "http", "method": "POST", "path": "/v1/chat/completions"},
        _recv,
        _noop_send,
        clock=lambda: clock_val[0],
    )


@pytest.mark.parametrize(
    (
        "name",
        "chunks",
        "expected_itl_ms",
        "expected_good",
        "expected_good_tokens",
    ),
    [
        (
            "buffered_sse_parser_burst_reports_tpot",
            [
                (0.040, b'data: {"choices":[{"delta":{"content":"a"}}]}\n\n'),
                (0.007, b'data: {"choices":[{"delta":{"content":"b"}}]}\n\n'),
                (0.007, b'data: {"choices":[{"delta":{"content":"c"}}]}\n\n'),
                # 140ms parser-buffered tool-call chunk emitting ~20 tokens in one SSE frame.
                (0.140, b'data: {"choices":[{"delta":{"tool_calls":[{}]}}]}\n\n'),
                (
                    0.014,
                    b'data: {"choices":[{"delta":{}}],"usage":{"prompt_tokens":64,"completion_tokens":25}}\n\n',
                ),
                # Trailing [DONE] teardown jitter must not stretch decode span.
                (0.012, b"data: [DONE]\n\n"),
            ],
            168.0 / 24.0,
            1,
            25,
        ),
        (
            "slow_gpu_decode_breaches_itl_slo",
            [
                (0.050, b'data: {"choices":[{"delta":{"content":"a"}}]}\n\n'),
                (0.390, b'data: {"choices":[{"delta":{"content":"b"}}]}\n\n'),
                (0.390, b'data: {"choices":[{"delta":{"content":"c"}}]}\n\n'),
                (0.390, b'data: {"choices":[{"delta":{"content":"d"}}]}\n\n'),
                (
                    0.390,
                    (
                        b'data: {"choices":[{"delta":{"content":"e"}}],"usage":{"prompt_tokens":64,"completion_tokens":25}}\n\n'
                        b"data: [DONE]\n\n"
                    ),
                ),
            ],
            1560.0 / 24.0,
            0,
            0,
        ),
        (
            "streaming_without_usage_falls_back_to_sse_data_events",
            [
                (0.030, b'data: {"choices":[{"delta":{"content":"t1"}}]}\n\n'),
                (0.010, b'data: {"choices":[{"delta":{"content":"t2"}}]}\n\n'),
                (0.010, b'data: {"choices":[{"delta":{"content":"t3"}}]}\n\n'),
                (0.010, b'data: {"choices":[{"delta":{"content":"t4"}}]}\n\n'),
                (
                    0.010,
                    (
                        b'data: {"choices":[{"delta":{"content":"t5"}}]}\n\n'
                        b"data: [DONE]\n\n"
                    ),
                ),
            ],
            40.0 / 4.0,
            1,
            5,
        ),
    ],
)
def test_observe_inference_asgi_call_computes_per_request_tpot(
    name: str,
    chunks: list[tuple[float, bytes]],
    expected_itl_ms: float,
    expected_good: int,
    expected_good_tokens: int,
) -> None:
    del name
    clock_val = [100.0]
    obs = GoodputObserver(clock=lambda: clock_val[0])
    asyncio.run(_run_sse_stream(obs, clock_val, chunks))

    win = obs.compute_window(
        window_seconds=60.0,
        itl_target_milliseconds=50.0,
        latency_quantile=0.95,
    )
    assert win["total_completed"] == 1
    assert win["n_good"] == expected_good
    assert win["sum_good_generation_tokens"] == expected_good_tokens
    assert win["itl_milliseconds"] == pytest.approx(expected_itl_ms, abs=0.05)


@pytest.mark.parametrize(
    ("name", "chunks"),
    [
        (
            "single_frame_coalesced_sse",
            [
                (
                    0.180,
                    b'data: {"choices":[{"delta":{"content":"all tokens"}}],"usage":{"prompt_tokens":32,"completion_tokens":25}}\n\n',
                ),
                (0.005, b"data: [DONE]\n\n"),
            ],
        ),
        (
            "single_chunk_multi_event_coalesced_sse",
            [
                (
                    0.180,
                    (
                        b'data: {"choices":[{"delta":{"content":"all tokens"}}]}\n\n'
                        b'data: {"choices":[],"usage":{"prompt_tokens":32,"completion_tokens":25}}\n\n'
                        b"data: [DONE]\n\n"
                    ),
                ),
            ],
        ),
    ],
)
def test_coalesced_single_chunk_sse_omits_bogus_zero_itl(
    name: str,
    chunks: list[tuple[float, bytes]],
) -> None:
    del name
    clock_val = [200.0]
    obs = GoodputObserver(clock=lambda: clock_val[0])
    asyncio.run(_run_sse_stream(obs, clock_val, chunks))

    assert len(obs._records) == 1
    assert obs._records[0].generation_tokens == 25
    assert obs._records[0].itl_milliseconds is None

    # Adding a real 20ms-TPOT request must keep window p50 at 20.0ms (no 0.0ms pollution).
    obs.record_completion(
        SanitizedRequestRecord(
            arrival_ts=201.0,
            finish_ts=202.0,
            prompt_tokens=32,
            generation_tokens=10,
            ttft_milliseconds=40.0,
            itl_milliseconds=20.0,
            status_code=200,
        )
    )
    clock_val[0] = 205.0
    win = obs.compute_window(
        window_seconds=60.0,
        itl_target_milliseconds=50.0,
        latency_quantile=0.50,
    )
    assert win["total_completed"] == 2
    assert win["n_good"] == 2
    assert win["itl_milliseconds"] == pytest.approx(20.0, abs=0.05)
