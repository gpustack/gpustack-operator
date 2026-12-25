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


def test_window_boundary_stationarity_case2_ramp_idle_onset_and_heavy_tail() -> None:
    # 1. Exact Case 2 cold-start ramp: Pod Ready at t=0, dead-air routing cutover until t=45,
    # ramp during H1=(0, 90] and full steady-state during H2=(90, 180] and beyond.
    obs = GoodputObserver(clock=lambda: 180.0)
    # H1=(0, 90]: sparse warmup completions starting at t=48s (10 requests x 500 tok = 5,000 tok)
    for i in range(10):
        t = 48.0 + i * 4.0
        obs.record_completion(
            SanitizedRequestRecord(
                arrival_ts=t - 3.0,
                finish_ts=t,
                prompt_tokens=256,
                generation_tokens=500,
                ttft_milliseconds=120.0,
                itl_milliseconds=15.0,
                status_code=200,
            )
        )
    # H2=(90, 180]: full steady-state completions (54 requests x 500 tok = 27,000 tok -> ~300 tok/s)
    # Total over [0, 180] = 32,000 / 180 = 177.8 tok/s (~Case 2's 179.2 tok/s cold-start distortion!)
    for i in range(54):
        t = 92.0 + i * 1.6
        obs.record_completion(
            SanitizedRequestRecord(
                arrival_ts=t - 1.5,
                finish_ts=t,
                prompt_tokens=256,
                generation_tokens=500,
                ttft_milliseconds=100.0,
                itl_milliseconds=14.0,
                status_code=200,
            )
        )
    # Also add a cancelled/504 record before window to prove only valid 2xx count for completed_before_window.
    obs.record_completion(
        SanitizedRequestRecord(
            arrival_ts=-10.0,
            finish_ts=-5.0,
            prompt_tokens=64,
            generation_tokens=0,
            status_code=504,
            timed_out=True,
        )
    )
    obs.record_completion(
        SanitizedRequestRecord(
            arrival_ts=-8.0,
            finish_ts=-2.0,
            prompt_tokens=64,
            generation_tokens=0,
            status_code=499,
            client_cancelled=True,
        )
    )

    cold_win = obs.compute_window(window_seconds=180.0, start_ts=0.0, end_ts=180.0)
    assert cold_win["in_flight_at_window_start"] == 0
    assert cold_win["completed_before_window"] == 0
    assert cold_win["prior_window_completed"] == 0
    assert cold_win["first_window_completion_ts"] == pytest.approx(48.0)
    # Studentized z_tok = (27000 - 5000) / sqrt(64 * 500^2) = 22000 / 4000 = 5.5 > 2.5758!
    assert cold_win["half_window_token_ramp_z"] == pytest.approx(5.5, abs=1e-4)
    assert cold_win["half_window_request_ramp_z"] == pytest.approx(5.5, abs=1e-4)

    # Continue steady-state through t=270 (100 reqs across (180, 270] at ~278 tok/s).
    for i in range(50):
        t = 181.0 + i * 1.78
        obs.record_completion(
            SanitizedRequestRecord(
                arrival_ts=t - 2.0,
                finish_ts=t,
                prompt_tokens=256,
                generation_tokens=500,
                ttft_milliseconds=100.0,
                itl_milliseconds=14.0,
                status_code=200,
            )
        )
    # Steady window (90, 270]: carry-in request crossed t=90, completed_before_window == 10,
    # prior_window_completed == 10, H1=(90, 180] has 54 reqs, H2=(180, 270] has 50 reqs -> |z| <= 2.5758!
    steady_win = obs.compute_window(window_seconds=180.0, start_ts=90.0, end_ts=270.0)
    assert steady_win["completed_before_window"] == 10
    assert steady_win["prior_window_completed"] == 10
    assert steady_win["first_window_completion_ts"] == pytest.approx(92.0)
    assert steady_win["half_window_token_ramp_z"] is not None
    assert abs(steady_win["half_window_token_ramp_z"]) <= 2.5758
    assert steady_win["goodput_generation_tokens_per_second"] == pytest.approx(
        (54 + 50) * 500.0 / 180.0, rel=1e-3
    )

    # 2. Mid-life idle -> active onset: completions existed long ago (t=100..200),
    # then idle for 600s, then traffic starts mid-window at t=860 for window (800, 980].
    idle_obs = GoodputObserver(clock=lambda: 980.0)
    idle_obs.record_completion(
        SanitizedRequestRecord(
            arrival_ts=100.0,
            finish_ts=102.0,
            prompt_tokens=64,
            generation_tokens=200,
            status_code=200,
        )
    )
    idle_obs.record_completion(
        SanitizedRequestRecord(
            arrival_ts=858.0,
            finish_ts=860.0,
            prompt_tokens=64,
            generation_tokens=200,
            status_code=200,
        )
    )
    idle_win = idle_obs.compute_window(
        window_seconds=180.0, start_ts=800.0, end_ts=980.0
    )
    assert idle_win["completed_before_window"] == 1
    assert idle_win["in_flight_at_window_start"] == 0
    assert idle_win["prior_window_completed"] == 0
    assert idle_win["first_window_completion_ts"] == pytest.approx(860.0)

    # Active in-flight request crossing eff_start is counted in in_flight_at_window_start.
    active_tok, _ = idle_obs.begin_request(arrival_ts=795.0)
    assert active_tok > 0
    in_flight_win = idle_obs.compute_window(
        window_seconds=180.0, start_ts=800.0, end_ts=980.0
    )
    assert in_flight_win["in_flight_at_window_start"] == 1

    # 3. c=1 heavy-tailed 8K-token non-deadlock:
    # Even if 1 request of 8192 tokens finishes in H1 and 3 finish in H2 (or 1 in H2, 0 in H1),
    # self-normalizing compound-Poisson z_tok stays <= 2.5758.
    heavy_obs = GoodputObserver(clock=lambda: 360.0)
    heavy_obs.record_completion(
        SanitizedRequestRecord(
            arrival_ts=100.0,
            finish_ts=175.0,
            prompt_tokens=512,
            generation_tokens=8192,
            status_code=200,
        )
    )
    heavy_obs.record_completion(
        SanitizedRequestRecord(
            arrival_ts=176.0,
            finish_ts=250.0,
            prompt_tokens=512,
            generation_tokens=8192,
            status_code=200,
        )
    )
    heavy_obs.record_completion(
        SanitizedRequestRecord(
            arrival_ts=251.0,
            finish_ts=300.0,
            prompt_tokens=512,
            generation_tokens=8192,
            status_code=200,
        )
    )
    heavy_obs.record_completion(
        SanitizedRequestRecord(
            arrival_ts=301.0,
            finish_ts=355.0,
            prompt_tokens=512,
            generation_tokens=8192,
            status_code=200,
        )
    )
    heavy_win = heavy_obs.compute_window(
        window_seconds=180.0, start_ts=180.0, end_ts=360.0
    )
    assert heavy_win["completed_before_window"] == 1
    assert heavy_win["in_flight_at_window_start"] == 1
    assert heavy_win["prior_window_completed"] == 1
    # H1=(180,270] has 1 x 8192, H2=(270,360] has 2 x 8192 -> z = (2-1)/sqrt(3) = 0.57735 <= 2.5758
    assert heavy_win["half_window_token_ramp_z"] == pytest.approx(
        1.0 / (3.0**0.5), abs=1e-4
    )
    assert abs(heavy_win["half_window_token_ramp_z"]) <= 2.5758

    # 4. Empty window returns None for first_window_completion_ts and ramp z-scores.
    empty_obs = GoodputObserver(clock=lambda: 100.0)
    empty_win = empty_obs.compute_window(
        window_seconds=60.0, start_ts=40.0, end_ts=100.0
    )
    assert empty_win["first_window_completion_ts"] is None
    assert empty_win["half_window_token_ramp_z"] is None
    assert empty_win["half_window_request_ramp_z"] is None

    # 5. Ring-buffer eviction preserves exact completed_before_window and prior_window_completed,
    # including when evicted records straddle eff_start under high-RPS bursts.
    ring_obs = GoodputObserver(max_records=64, clock=lambda: 500.0)
    for i in range(80):
        ring_obs.record_completion(
            SanitizedRequestRecord(
                arrival_ts=float(i),
                finish_ts=float(i) + 0.5,
                prompt_tokens=16,
                generation_tokens=16,
                status_code=200,
            )
        )
    ring_win = ring_obs.compute_window(
        window_seconds=60.0, start_ts=440.0, end_ts=500.0
    )
    assert ring_win["completed_before_window"] == 80

    # Straddling eviction: records i=0..15 were evicted (finish_ts=0.5..15.5); query start_ts=10.0,
    # window_seconds=5.0 -> evicted records finish_ts <= 10.0 are i=0..9 (10 total), of which
    # prior window (5.0, 10.0] contains i=5..9 (5 total), while i=10..15 finished after eff_start!
    straddle_win = ring_obs.compute_window(
        window_seconds=5.0, start_ts=10.0, end_ts=15.0
    )
    assert straddle_win["completed_before_window"] == 10
    assert straddle_win["prior_window_completed"] == 5

    # Overflow beyond 2 * max_records (64 retained + 64 evicted deque + 72 overflowed = 200):
    # verify both wholly-prior overflow and straddling overflow keep proportional counts without collapsing to 0/1.
    overflow_obs = GoodputObserver(max_records=64, clock=lambda: 300.0)
    for i in range(200):
        overflow_obs.record_completion(
            SanitizedRequestRecord(
                arrival_ts=float(i),
                finish_ts=float(i) + 0.5,
                prompt_tokens=16,
                generation_tokens=16,
                status_code=200,
            )
        )
    # Overflow range covers i=0..71 (finish_ts=0.5..71.5). Querying start_ts=72.0, window=40.0
    # puts all 72 overflowed records <= eff_start with prior window (32.0, 72.0] intersecting [0.5, 71.5].
    ov_full = overflow_obs.compute_window(
        window_seconds=40.0, start_ts=72.0, end_ts=112.0
    )
    assert ov_full["completed_before_window"] == 72
    assert 35 <= ov_full["prior_window_completed"] <= 45

    # Straddling overflow: start_ts=36.0 splits [0.5, 71.5] roughly in half (~36 before, ~20 in prior (16, 36]).
    ov_straddle = overflow_obs.compute_window(
        window_seconds=20.0, start_ts=36.0, end_ts=56.0
    )
    assert 30 <= ov_straddle["completed_before_window"] <= 42
    assert 15 <= ov_straddle["prior_window_completed"] <= 25


def test_concurrency_regime_integral_stratifies_bursts_and_excludes_warmup() -> None:
    now = [0.0]
    obs = GoodputObserver(clock=lambda: now[0])

    # Phase 0 (cold-start warmup window [0, 30]): 4 sequential low-concurrency requests.
    for i in range(4):
        t0 = 2.0 + i * 5.0
        t1 = t0 + 3.0
        req_id, _ = obs.begin_request(arrival_ts=t0)
        obs.end_request(
            req_id,
            SanitizedRequestRecord(
                arrival_ts=t0,
                finish_ts=t1,
                prompt_tokens=128,
                generation_tokens=100,
                ttft_milliseconds=200.0,
                itl_milliseconds=25.0,
                status_code=200,
            ),
        )

    # Phase 1 (steady window [30, 120]):
    # 1a. Low regime (c=1): 6 sequential requests over [35, 47] (active_seconds == 12.0s).
    for i in range(6):
        t0 = 35.0 + i * 2.0
        t1 = t0 + 2.0
        req_id, _ = obs.begin_request(arrival_ts=t0)
        obs.end_request(
            req_id,
            SanitizedRequestRecord(
                arrival_ts=t0,
                finish_ts=t1,
                prompt_tokens=256,
                generation_tokens=200 + (i % 2) * 20,  # introduces non-zero CV
                ttft_milliseconds=40.0 + i * 2.0,
                itl_milliseconds=9.0 + i * 0.5,
                status_code=200,
            ),
        )

    # 1b. High regime burst (c=32): 32 concurrent requests over [50, 60] (active_seconds == 10.0s).
    high_ids: list[int] = []
    for _ in range(32):
        req_id, _ = obs.begin_request(arrival_ts=50.0)
        high_ids.append(req_id)
    for idx, req_id in enumerate(high_ids):
        obs.end_request(
            req_id,
            SanitizedRequestRecord(
                arrival_ts=50.0,
                finish_ts=60.0,
                prompt_tokens=512,
                generation_tokens=300 if idx < 31 else 0,
                ttft_milliseconds=120.0 + idx,
                itl_milliseconds=18.0 + (idx % 4),
                status_code=200 if idx < 31 else 504,
                timed_out=(idx == 31),
            ),
        )

    # 1c. Saturated regime burst (c=36): 36 concurrent requests over [70, 80] (active_seconds == 10.0s).
    sat_ids: list[int] = []
    for _ in range(36):
        req_id, _ = obs.begin_request(arrival_ts=70.0)
        sat_ids.append(req_id)
    for req_id in sat_ids:
        obs.end_request(
            req_id,
            SanitizedRequestRecord(
                arrival_ts=70.0,
                finish_ts=80.0,
                prompt_tokens=1024,
                generation_tokens=400,
                ttft_milliseconds=250.0,
                itl_milliseconds=24.0,
                status_code=200,
            ),
        )

    # Query steady-state window (30, 120] — warmup [0, 30] MUST be completely excluded!
    now[0] = 120.0
    win = obs.compute_window(
        window_seconds=90.0,
        latency_quantile=0.95,
        start_ts=30.0,
        end_ts=120.0,
    )
    assert win["completed_before_window"] == 4
    regimes = win["concurrency_regimes"]
    assert set(regimes.keys()) == {"low", "high", "saturated"}
    assert "medium" not in regimes

    low = regimes["low"]
    assert low["regime"] == "low"
    assert low["concurrency_range"] == [1, 2]
    assert low["sample_count"] == 6
    assert low["n_good"] == 6
    # Warmup's 12s in [0, 30] must NOT leak into steady-state window [30, 120]!
    assert low["active_seconds"] == pytest.approx(12.0, abs=1e-6)
    assert low["goodput_requests_per_second"] == pytest.approx(6.0 / 12.0, rel=1e-5)
    assert low["goodput_generation_tokens_per_second"] == pytest.approx(
        (3 * 200 + 3 * 220) / 12.0, rel=1e-5
    )
    assert low["request_tok_per_sec_cv"] > 0.0
    assert low["ttft_p50_milliseconds"] == pytest.approx(45.0, abs=0.1)
    assert low["ttft_milliseconds"] >= low["ttft_p50_milliseconds"]
    assert low["itl_p50_milliseconds"] == pytest.approx(10.25, abs=0.1)
    assert low["itl_milliseconds"] >= low["itl_p50_milliseconds"]
    assert low["error_rate"] == pytest.approx(0.0)
    assert low["isl_p50"] == pytest.approx(256.0)
    assert low["osl_p50"] == pytest.approx(210.0)

    high = regimes["high"]
    assert high["regime"] == "high"
    assert high["concurrency_range"] == [9, 32]
    assert high["sample_count"] == 32
    assert high["n_good"] == 31
    assert high["active_seconds"] == pytest.approx(10.0, abs=1e-6)
    assert high["goodput_generation_tokens_per_second"] == pytest.approx(
        31 * 300 / 10.0, rel=1e-5
    )
    assert high["error_rate"] == pytest.approx(1.0 / 32.0, rel=1e-5)
    assert high["isl_p50"] == pytest.approx(512.0)
    assert high["osl_p50"] == pytest.approx(300.0)

    sat = regimes["saturated"]
    assert sat["regime"] == "saturated"
    assert sat["concurrency_range"] == [33, 0]
    assert sat["sample_count"] == 36
    assert sat["n_good"] == 36
    assert sat["active_seconds"] == pytest.approx(10.0, abs=1e-6)
    assert sat["goodput_generation_tokens_per_second"] == pytest.approx(
        36 * 400 / 10.0, rel=1e-5
    )
    assert sat["request_tok_per_sec_cv"] == pytest.approx(0.0)

    # Reset clears integral, timeline, and records cleanly.
    obs.reset()
    empty = obs.compute_window(window_seconds=60.0, start_ts=60.0, end_ts=120.0)
    assert empty["concurrency_regimes"] == {}


def test_concurrency_regime_timeline_eviction_does_not_leak_pre_eviction_occupancy() -> (
    None
):
    obs = GoodputObserver(max_records=64, clock=lambda: 500.0)
    # Drive > 192 transitions to evict early entries from _concurrency_timeline (maxlen=192).
    for i in range(150):
        t0 = float(i * 2)
        t1 = t0 + 1.0
        req_id, _ = obs.begin_request(arrival_ts=t0)
        obs.end_request(
            req_id,
            SanitizedRequestRecord(
                arrival_ts=t0,
                finish_ts=t1,
                prompt_tokens=64,
                generation_tokens=100,
                status_code=200,
            ),
        )
    # Query a wide window whose start_ts precedes the earliest retained timeline entry;
    # active_seconds must never exceed retained occupancy or eff_window_s.
    win = obs.compute_window(window_seconds=400.0, start_ts=0.0, end_ts=400.0)
    low = win["concurrency_regimes"]["low"]
    assert 0.0 < low["active_seconds"] <= 150.0
    # Query strictly within the retained tail (260, 300] -> exact 20 requests x 1.0s = 20.0s.
    tail = obs.compute_window(window_seconds=40.0, start_ts=260.0, end_ts=300.0)
    assert tail["concurrency_regimes"]["low"]["sample_count"] == 20
    assert tail["concurrency_regimes"]["low"]["active_seconds"] == pytest.approx(
        20.0, abs=1e-6
    )


def test_concurrency_regime_zero_occupancy_and_mixed_completion_safety() -> None:
    # 1. Request spans c=1 for 7s then c=11 for 3s -> experienced concurrency = (1*7 + 11*3)/10 = 4.0 ("medium"),
    # even though instantaneous concurrency jumped directly from 1 to 11 so medium active_seconds == 0.0!
    obs = GoodputObserver(clock=lambda: 20.0)
    r0, _ = obs.begin_request(arrival_ts=0.0)
    burst_ids: list[int] = []
    for _ in range(10):
        rid, _ = obs.begin_request(arrival_ts=7.0)
        burst_ids.append(rid)
    obs.end_request(
        r0,
        SanitizedRequestRecord(
            arrival_ts=0.0,
            finish_ts=10.0,
            prompt_tokens=64,
            generation_tokens=200,
            ttft_milliseconds=50.0,
            itl_milliseconds=10.0,
            status_code=200,
        ),
    )
    for rid in burst_ids:
        obs.end_request(
            rid,
            SanitizedRequestRecord(
                arrival_ts=7.0,
                finish_ts=10.0,
                prompt_tokens=64,
                generation_tokens=100,
                ttft_milliseconds=50.0,
                itl_milliseconds=10.0,
                status_code=200,
            ),
        )
    win = obs.compute_window(window_seconds=20.0, start_ts=0.0, end_ts=20.0)
    med = win["concurrency_regimes"]["medium"]
    assert med["sample_count"] == 1
    assert med["active_seconds"] == pytest.approx(0.0)
    # Zero occupancy must report 0.0 goodput rather than dividing by 1e-6 (~1e8 tok/s).
    assert med["goodput_requests_per_second"] == pytest.approx(0.0)
    assert med["goodput_generation_tokens_per_second"] == pytest.approx(0.0)

    # 2. Mixed begin_request() (short 1s) + record_completion() (long 10s) uses max(timeline, reconstructed).
    mixed = GoodputObserver(clock=lambda: 30.0)
    rid, _ = mixed.begin_request(arrival_ts=1.0)
    mixed.end_request(
        rid,
        SanitizedRequestRecord(
            arrival_ts=1.0,
            finish_ts=2.0,
            prompt_tokens=64,
            generation_tokens=50,
            status_code=200,
        ),
    )
    mixed.record_completion(
        SanitizedRequestRecord(
            arrival_ts=5.0,
            finish_ts=15.0,
            prompt_tokens=64,
            generation_tokens=100,
            status_code=200,
        )
    )
    mwin = mixed.compute_window(window_seconds=30.0, start_ts=0.0, end_ts=30.0)
    assert mwin["concurrency_regimes"]["low"]["sample_count"] == 2
    assert mwin["concurrency_regimes"]["low"]["active_seconds"] == pytest.approx(
        11.0, abs=1e-6
    )


def test_concurrency_regime_populates_mean_concurrency_and_mean_request_tok_per_sec() -> (
    None
):
    now = [120.0]
    obs = GoodputObserver(clock=lambda: now[0])

    # Low regime (c=1): 2 sequential requests, 200 tokens over 2s -> 100 tok/s/req, mean_c=1.0.
    for i in range(2):
        t0 = 10.0 + i * 3.0
        t1 = t0 + 2.0
        rid, _ = obs.begin_request(arrival_ts=t0)
        obs.end_request(
            rid,
            SanitizedRequestRecord(
                arrival_ts=t0,
                finish_ts=t1,
                prompt_tokens=64,
                generation_tokens=200,
                ttft_milliseconds=40.0,
                itl_milliseconds=10.0,
                status_code=200,
            ),
        )

    # High regime: 16 concurrent requests over [30, 40] (10s), 400 tokens each -> 40 tok/s/req, mean_c=16.0.
    high_ids = [obs.begin_request(arrival_ts=30.0)[0] for _ in range(16)]
    for rid in high_ids:
        obs.end_request(
            rid,
            SanitizedRequestRecord(
                arrival_ts=30.0,
                finish_ts=40.0,
                prompt_tokens=128,
                generation_tokens=400,
                ttft_milliseconds=100.0,
                itl_milliseconds=20.0,
                status_code=200,
            ),
        )

    # High regime second wave: 20 concurrent requests over [50, 60] (10s), 300 tokens each -> 30 tok/s/req, mean_c=20.0.
    # Combined high regime: (16*16 + 20*20) / 36 = 656/36 = 18.222222, mean_req_tps = (16*40 + 20*30) / 36 = 1240/36 = 34.444444.
    high_ids_2 = [obs.begin_request(arrival_ts=50.0)[0] for _ in range(20)]
    for rid in high_ids_2:
        obs.end_request(
            rid,
            SanitizedRequestRecord(
                arrival_ts=50.0,
                finish_ts=60.0,
                prompt_tokens=128,
                generation_tokens=300,
                ttft_milliseconds=110.0,
                itl_milliseconds=22.0,
                status_code=200,
            ),
        )

    # Medium regime: 4 concurrent requests that ALL fail with 504 -> zero req_tok_per_sec samples, no div-by-zero.
    err_ids = [obs.begin_request(arrival_ts=70.0)[0] for _ in range(4)]
    for rid in err_ids:
        obs.end_request(
            rid,
            SanitizedRequestRecord(
                arrival_ts=70.0,
                finish_ts=75.0,
                prompt_tokens=128,
                generation_tokens=0,
                status_code=504,
                timed_out=True,
            ),
        )

    win = obs.compute_window(window_seconds=120.0, start_ts=0.0, end_ts=120.0)
    regimes = win["concurrency_regimes"]
    assert set(regimes.keys()) == {"low", "medium", "high"}

    assert regimes["low"]["mean_concurrency"] == pytest.approx(1.0, rel=1e-5)
    assert regimes["low"]["mean_request_tok_per_sec"] == pytest.approx(100.0, rel=1e-5)

    assert regimes["high"]["mean_concurrency"] == pytest.approx(656.0 / 36.0, rel=1e-5)
    assert regimes["high"]["mean_request_tok_per_sec"] == pytest.approx(
        1240.0 / 36.0, rel=1e-5
    )

    assert regimes["medium"]["mean_concurrency"] == pytest.approx(4.0, rel=1e-5)
    assert regimes["medium"]["mean_request_tok_per_sec"] == pytest.approx(0.0)
