"""Privacy-preserving per-request Goodput and tail-latency window observer."""

from __future__ import annotations

import bisect
import json
import math
import re
import threading
import time
from collections import deque
from collections.abc import Callable, Sequence
from dataclasses import dataclass, replace
from typing import Any

MAX_RETAINED_RECORDS = 16_384
CLIENT_CANCEL_INCONCLUSIVE_THRESHOLD = 0.20
_Z_95 = 1.959963984540054

# Universal dyadic concurrency regimes: [min, max] where max=0 denotes unbounded.
CONCURRENCY_REGIMES: tuple[tuple[str, int, int], ...] = (
    ("low", 1, 2),
    ("medium", 3, 8),
    ("high", 9, 32),
    ("saturated", 33, 0),
)
_REGIME_INDEX: dict[str, int] = {
    name: idx for idx, (name, _, _) in enumerate(CONCURRENCY_REGIMES)
}
_REGIME_RANGES: dict[str, list[int]] = {
    name: [lo, hi] for name, lo, hi in CONCURRENCY_REGIMES
}


def _classify_concurrency_regime(concurrency: float) -> str:
    """Assign experienced or instantaneous concurrency (>= 1.0) to a dyadic regime."""
    if not math.isfinite(concurrency) or concurrency <= 2.5:
        return "low"
    if concurrency <= 8.5:
        return "medium"
    if concurrency <= 32.5:
        return "high"
    return "saturated"


def _cum_regime_seconds_at(
    timeline_ts: Sequence[float],
    timeline: Sequence[tuple[float, int, tuple[float, float, float, float]]],
    q_ts: float,
) -> list[float]:
    if not timeline_ts:
        return [0.0, 0.0, 0.0, 0.0]
    idx = bisect.bisect_right(timeline_ts, q_ts) - 1
    if idx < 0:
        base = timeline[0][2]
        return [base[0], base[1], base[2], base[3]]
    t_k, n_k, snap = timeline[idx]
    out = [snap[0], snap[1], snap[2], snap[3]]
    if n_k > 0 and q_ts > t_k:
        r_idx = _REGIME_INDEX[_classify_concurrency_regime(float(n_k))]
        out[r_idx] += q_ts - t_k
    return out


def _reconstruct_record_concurrency(
    all_records: Sequence[SanitizedRequestRecord],
    eff_start: float,
    eff_end: float,
) -> tuple[dict[int, float], list[float]]:
    """Reconstruct per-record experienced concurrency and window regime occupancy for
    records inserted directly via record_completion() without begin/end_request transitions."""
    events: list[tuple[float, int]] = []
    for rec in all_records:
        if rec.finish_ts >= rec.arrival_ts:
            events.append((rec.arrival_ts, 1))
            events.append((rec.finish_ts, -1))
    if not events:
        return {}, [0.0, 0.0, 0.0, 0.0]
    # Process arrivals before departures at identical timestamps so concurrent bursts
    # are counted together.
    events.sort(key=lambda item: (item[0], -item[1]))

    ts_points: list[float] = []
    cum_integral: list[float] = []
    n_after_list: list[int] = []
    cum_regimes: list[tuple[float, float, float, float]] = []

    n_cur = 0
    integral = 0.0
    reg_s = [0.0, 0.0, 0.0, 0.0]
    last_t = events[0][0]

    idx = 0
    total_events = len(events)
    while idx < total_events:
        t = events[idx][0]
        dt = t - last_t
        if dt > 0.0 and n_cur > 0:
            integral += n_cur * dt
            r_idx = _REGIME_INDEX[_classify_concurrency_regime(float(n_cur))]
            reg_s[r_idx] += dt
        while idx < total_events and events[idx][0] == t:
            n_cur = max(0, n_cur + events[idx][1])
            idx += 1
        ts_points.append(t)
        cum_integral.append(integral)
        n_after_list.append(n_cur)
        cum_regimes.append((reg_s[0], reg_s[1], reg_s[2], reg_s[3]))
        last_t = t

    def _integral_at(q_t: float) -> float:
        pos = bisect.bisect_right(ts_points, q_t) - 1
        if pos < 0:
            return 0.0
        val = cum_integral[pos]
        if n_after_list[pos] > 0 and q_t > ts_points[pos]:
            val += n_after_list[pos] * (q_t - ts_points[pos])
        return val

    def _reg_at(q_t: float) -> list[float]:
        pos = bisect.bisect_right(ts_points, q_t) - 1
        if pos < 0:
            return [0.0, 0.0, 0.0, 0.0]
        snap = cum_regimes[pos]
        out = [snap[0], snap[1], snap[2], snap[3]]
        if n_after_list[pos] > 0 and q_t > ts_points[pos]:
            r_idx = _REGIME_INDEX[
                _classify_concurrency_regime(float(n_after_list[pos]))
            ]
            out[r_idx] += q_t - ts_points[pos]
        return out

    start_reg = _reg_at(eff_start)
    end_reg = _reg_at(eff_end)
    win_active = [max(0.0, end_reg[i] - start_reg[i]) for i in range(4)]

    rec_conc: dict[int, float] = {}
    for rec in all_records:
        if rec.experienced_concurrency is not None:
            continue
        dur = max(rec.finish_ts - rec.arrival_ts, 1e-6)
        delta_i = max(0.0, _integral_at(rec.finish_ts) - _integral_at(rec.arrival_ts))
        rec_conc[id(rec)] = max(1.0, delta_i / dur)
    return rec_conc, win_active


def _sample_cv(values: Sequence[float]) -> float:
    n = len(values)
    if n < 2:
        return 0.0
    mean = sum(values) / n
    if mean <= 0.0 or not math.isfinite(mean):
        return 0.0
    var = sum((v - mean) ** 2 for v in values) / (n - 1)
    if var <= 0.0 or not math.isfinite(var):
        return 0.0
    return math.sqrt(var) / mean


INFERENCE_PATHS: frozenset[str] = frozenset(
    {
        "/v1/completions",
        "/v1/chat/completions",
        "/v1/responses",
        "/generate",
    }
)

_USAGE_PROMPT_RE = re.compile(rb'"prompt_tokens"\s*:\s*(\d+)')
_USAGE_COMPLETION_RE = re.compile(rb'"(?:completion_tokens|output_tokens)"\s*:\s*(\d+)')


@dataclass(frozen=True)
class SanitizedRequestRecord:
    """Zero-PII per-request completion summary (never stores prompts or token text)."""

    arrival_ts: float
    finish_ts: float
    prompt_tokens: int
    generation_tokens: int
    ttft_milliseconds: float | None = None
    prefill_compute_milliseconds: float | None = None
    itl_milliseconds: float | None = None
    status_code: int = 200
    timed_out: bool = False
    client_cancelled: bool = False
    experienced_concurrency: float | None = None


def _empirical_quantile(sorted_vals: Sequence[float], q: float) -> float:
    if not sorted_vals:
        return 0.0
    clamped = min(1.0, max(0.0, float(q)))
    pos = clamped * (len(sorted_vals) - 1)
    lo = math.floor(pos)
    hi = math.ceil(pos)
    if lo == hi:
        return float(sorted_vals[lo])
    frac = pos - lo
    return float(sorted_vals[lo] * (1.0 - frac) + sorted_vals[hi] * frac)


def _order_stat_ci_high(sorted_vals: Sequence[float], q: float) -> float:
    n = len(sorted_vals)
    if n == 0:
        return 0.0
    clamped = min(1.0, max(0.0, float(q)))
    mean_rank = n * clamped
    sd_rank = math.sqrt(max(0.0, n * clamped * (1.0 - clamped)))
    upper_idx = min(n - 1, max(0, math.ceil(mean_rank + _Z_95 * sd_rank) - 1))
    return float(sorted_vals[upper_idx])


def _wilson_upper_95(k: int, n: int) -> float:
    if n <= 0:
        return 0.0
    p = min(1.0, max(0.0, k / n))
    z2 = _Z_95 * _Z_95
    denom = 1.0 + z2 / n
    center = p + z2 / (2.0 * n)
    half = _Z_95 * math.sqrt((p * (1.0 - p) + z2 / (4.0 * n)) / n)
    return min(1.0, (center + half) / denom)


def _poisson_count_lower_95(count: int) -> float:
    if count <= 0:
        return 0.0
    z2 = _Z_95 * _Z_95
    return max(0.0, count + 0.5 * z2 - _Z_95 * math.sqrt(count + 0.25 * z2))


def _quantiles_summary(values: Sequence[int | float]) -> dict[str, float]:
    if not values:
        return {"p50": 0.0, "p90": 0.0, "p95": 0.0, "p99": 0.0}
    s = sorted(float(v) for v in values)
    return {
        "p50": round(_empirical_quantile(s, 0.50), 3),
        "p90": round(_empirical_quantile(s, 0.90), 3),
        "p95": round(_empirical_quantile(s, 0.95), 3),
        "p99": round(_empirical_quantile(s, 0.99), 3),
    }


def _is_valid_completion(rec: SanitizedRequestRecord) -> bool:
    return (
        not rec.client_cancelled
        and rec.status_code != 499
        and not rec.timed_out
        and 200 <= rec.status_code < 300
    )


def _estimate_overflow_counts(
    count: int,
    lo: float | None,
    hi: float | None,
    prior_start: float,
    eff_start: float,
) -> tuple[int, int]:
    """Return (completed_before_window, prior_window_completed) for overflowed evictions.

    Exact whenever the overflow range [lo, hi] lies wholly on one side of eff_start and
    prior_start; uses bounded linear-density interpolation when [lo, hi] straddles either
    boundary so sustained high-RPS churn never collapses counts to 0 or 1.
    """
    if count <= 0 or lo is None or hi is None or eff_start < lo:
        return 0, 0
    if hi <= eff_start:
        if lo > prior_start:
            return count, count
        if hi <= prior_start:
            return count, 0
        span = hi - lo
        if span <= 0.0:
            return count, count
        prior = max(1, min(count, round(count * (hi - prior_start) / span)))
        return count, prior
    span = hi - lo
    before = max(1, min(count, round(count * (eff_start - lo) / span)))
    overlap_lo = max(lo, prior_start)
    if eff_start <= overlap_lo:
        return before, 0
    prior = max(1, min(before, round(count * (eff_start - overlap_lo) / span)))
    return before, prior


class GoodputObserver:
    """Thread-safe ring buffer computing sanitized per-request Goodput windows."""

    def __init__(
        self,
        *,
        max_records: int = MAX_RETAINED_RECORDS,
        clock: Callable[[], float] | None = None,
    ) -> None:
        self._lock = threading.Lock()
        self._max_records = max(64, int(max_records))
        # Use wall-clock Unix epoch seconds by default so external window queries
        # (start_ts / end_ts from gpustack-operator) align across Pods and nodes,
        # while using a monotonic clock for internal TTFT/ITL latency deltas.
        self._clock = clock or time.time
        self._duration_clock = clock or time.monotonic
        self._records: deque[SanitizedRequestRecord] = deque(maxlen=self._max_records)
        self._in_flight_arrivals: dict[int, float] = {}
        self._in_flight_start_integral: dict[int, float] = {}
        self._next_req_id = 0
        self._last_integral_ts: float | None = None
        self._concurrency_integral: float = 0.0
        self._cum_regime_seconds: list[float] = [0.0, 0.0, 0.0, 0.0]
        timeline_cap = self._max_records * 2 + 64
        self._timeline_ts: deque[float] = deque(maxlen=timeline_cap)
        self._concurrency_timeline: deque[
            tuple[float, int, tuple[float, float, float, float]]
        ] = deque(maxlen=timeline_cap)
        self._evicted_valid_finish_ts: deque[float] = deque(maxlen=self._max_records)
        self._evicted_overflow_count = 0
        self._evicted_overflow_min_ts: float | None = None
        self._evicted_overflow_max_ts: float | None = None

    def _advance_integral_locked(self, ts: float) -> float:
        """Advance cumulative concurrency integral I(t) and per-regime occupancy T_r in O(1)."""
        if self._last_integral_ts is None:
            self._last_integral_ts = ts
            return ts
        eff_ts = max(ts, self._last_integral_ts)
        dt = eff_ts - self._last_integral_ts
        n_cur = len(self._in_flight_arrivals)
        if dt > 0.0 and n_cur > 0:
            self._concurrency_integral += n_cur * dt
            r_idx = _REGIME_INDEX[_classify_concurrency_regime(float(n_cur))]
            self._cum_regime_seconds[r_idx] += dt
        self._last_integral_ts = eff_ts
        return eff_ts

    def _record_timeline_locked(self, eff_ts: float) -> None:
        n_after = len(self._in_flight_arrivals)
        snap = (
            self._cum_regime_seconds[0],
            self._cum_regime_seconds[1],
            self._cum_regime_seconds[2],
            self._cum_regime_seconds[3],
        )
        if self._timeline_ts and self._timeline_ts[-1] == eff_ts:
            self._concurrency_timeline[-1] = (eff_ts, n_after, snap)
        else:
            self._timeline_ts.append(eff_ts)
            self._concurrency_timeline.append((eff_ts, n_after, snap))

    def _append_record_locked(self, record: SanitizedRequestRecord) -> None:
        if len(self._records) == self._records.maxlen:
            evicted = self._records[0]
            if _is_valid_completion(evicted):
                if (
                    len(self._evicted_valid_finish_ts)
                    == self._evicted_valid_finish_ts.maxlen
                ):
                    overflow_ts = self._evicted_valid_finish_ts[0]
                    self._evicted_overflow_count += 1
                    if (
                        self._evicted_overflow_min_ts is None
                        or overflow_ts < self._evicted_overflow_min_ts
                    ):
                        self._evicted_overflow_min_ts = overflow_ts
                    if (
                        self._evicted_overflow_max_ts is None
                        or overflow_ts > self._evicted_overflow_max_ts
                    ):
                        self._evicted_overflow_max_ts = overflow_ts
                self._evicted_valid_finish_ts.append(evicted.finish_ts)
        self._records.append(record)

    def begin_request(self, arrival_ts: float | None = None) -> tuple[int, int]:
        """Register an in-flight request; returns (req_token, concurrent_in_flight_before)."""
        ts = float(self._clock() if arrival_ts is None else arrival_ts)
        with self._lock:
            eff_ts = self._advance_integral_locked(ts)
            before = len(self._in_flight_arrivals)
            self._next_req_id += 1
            req_id = self._next_req_id
            self._in_flight_arrivals[req_id] = ts
            self._in_flight_start_integral[req_id] = self._concurrency_integral
            self._record_timeline_locked(eff_ts)
            return req_id, before

    def end_request(
        self,
        req_id: int | None,
        record: SanitizedRequestRecord,
    ) -> None:
        """Complete an in-flight request and append its sanitized summary."""
        with self._lock:
            eff_ts = self._advance_integral_locked(float(record.finish_ts))
            start_ts: float | None = None
            start_integral: float | None = None
            if req_id is not None:
                start_ts = self._in_flight_arrivals.pop(req_id, None)
                start_integral = self._in_flight_start_integral.pop(req_id, None)
            self._record_timeline_locked(eff_ts)
            if (
                record.experienced_concurrency is None
                and start_ts is not None
                and start_integral is not None
            ):
                dur = max(float(record.finish_ts) - start_ts, 1e-6)
                delta_i = max(0.0, self._concurrency_integral - start_integral)
                exp_c = max(1.0, delta_i / dur)
                record = replace(record, experienced_concurrency=exp_c)
            self._append_record_locked(record)

    def record_completion(self, record: SanitizedRequestRecord) -> None:
        """Directly append a sanitized request completion record."""
        with self._lock:
            self._append_record_locked(record)

    def reset(self) -> None:
        with self._lock:
            self._records.clear()
            self._in_flight_arrivals.clear()
            self._in_flight_start_integral.clear()
            self._last_integral_ts = None
            self._concurrency_integral = 0.0
            self._cum_regime_seconds = [0.0, 0.0, 0.0, 0.0]
            self._timeline_ts.clear()
            self._concurrency_timeline.clear()
            self._evicted_valid_finish_ts.clear()
            self._evicted_overflow_count = 0
            self._evicted_overflow_min_ts = None
            self._evicted_overflow_max_ts = None

    def compute_window(
        self,
        *,
        window_seconds: float = 60.0,
        ttft_target_milliseconds: float | None = None,
        itl_target_milliseconds: float | None = None,
        latency_quantile: float = 0.95,
        max_error_rate: float = 0.01,
        start_ts: float | None = None,
        end_ts: float | None = None,
    ) -> dict[str, Any]:
        """Compute joint per-request Goodput, tail latency CIs, and cohort distributions."""
        eff_end = float(self._clock() if end_ts is None else end_ts)
        eff_start = (
            float(start_ts)
            if start_ts is not None
            else (eff_end - max(1e-3, float(window_seconds)))
        )
        eff_window_s = max(1e-6, eff_end - eff_start)
        eff_q = min(1.0, max(1e-6, float(latency_quantile)))

        with self._lock:
            all_records = list(self._records)
            active_arrivals = list(self._in_flight_arrivals.values())
            timeline_ts = list(self._timeline_ts)
            timeline = list(self._concurrency_timeline)
            evicted_finish_ts = list(self._evicted_valid_finish_ts)
            evicted_overflow_count = self._evicted_overflow_count
            evicted_overflow_min_ts = self._evicted_overflow_min_ts
            evicted_overflow_max_ts = self._evicted_overflow_max_ts

        in_flight_at_start = sum(1 for ts in active_arrivals if ts <= eff_start)
        in_flight_at_end = sum(1 for ts in active_arrivals if ts <= eff_end)
        prior_start = eff_start - eff_window_s
        completed_before_window, prior_window_completed = _estimate_overflow_counts(
            evicted_overflow_count,
            evicted_overflow_min_ts,
            evicted_overflow_max_ts,
            prior_start,
            eff_start,
        )
        for ts in evicted_finish_ts:
            if ts <= eff_start:
                completed_before_window += 1
                if prior_start < ts:
                    prior_window_completed += 1
        window_records: list[SanitizedRequestRecord] = []
        arrived_in_window = sum(
            1 for ts in active_arrivals if eff_start < ts <= eff_end
        )

        for rec in all_records:
            if eff_start < rec.arrival_ts <= eff_end:
                arrived_in_window += 1
            if rec.arrival_ts <= eff_start < rec.finish_ts:
                in_flight_at_start += 1
            if rec.arrival_ts <= eff_end < rec.finish_ts:
                in_flight_at_end += 1
            if _is_valid_completion(rec) and rec.finish_ts <= eff_start:
                completed_before_window += 1
                if prior_start < rec.finish_ts:
                    prior_window_completed += 1
            if eff_start < rec.finish_ts <= eff_end:
                window_records.append(rec)

        mid_ts = (eff_start + eff_end) / 2.0
        first_window_completion_ts: float | None = None
        h1_n = 0
        h2_n = 0
        h1_toks = 0
        h2_toks = 0
        h1_toks_sq = 0.0
        h2_toks_sq = 0.0

        n_good = 0
        sum_good_generation_tokens = 0
        sum_good_tokens_sq = 0.0
        total_completed = 0
        error_or_timeout_count = 0
        client_cancelled_count = 0

        ttft_samples: list[float] = []
        prefill_compute_samples: list[float] = []
        itl_samples: list[float] = []
        isl_samples: list[int] = []
        osl_samples: list[int] = []

        # Compute exact per-regime active occupancy over (eff_start, eff_end] from the O(1)
        # transition timeline, with sweep-line fallback only for records inserted via
        # record_completion() without begin_request/end_request.
        start_cum = _cum_regime_seconds_at(timeline_ts, timeline, eff_start)
        end_cum = _cum_regime_seconds_at(timeline_ts, timeline, eff_end)
        regime_active_seconds = [max(0.0, end_cum[i] - start_cum[i]) for i in range(4)]

        needs_reconstruct = any(
            rec.experienced_concurrency is None for rec in window_records
        )
        reconstructed_conc: dict[int, float] = {}
        reconstructed_active = [0.0, 0.0, 0.0, 0.0]
        if needs_reconstruct:
            reconstructed_conc, reconstructed_active = _reconstruct_record_concurrency(
                all_records, eff_start, eff_end
            )
            for idx in range(4):
                regime_active_seconds[idx] = max(
                    regime_active_seconds[idx], reconstructed_active[idx]
                )

        regime_buckets: dict[str, dict[str, Any]] = {
            name: {
                "sample_count": 0,
                "n_good": 0,
                "sum_good_gen_tokens": 0,
                "error_or_timeout_count": 0,
                "req_tok_per_sec": [],
                "exp_concurrencies": [],
                "ttft": [],
                "itl": [],
                "isl": [],
                "osl": [],
            }
            for name, _, _ in CONCURRENCY_REGIMES
        }

        for rec in window_records:
            if rec.client_cancelled or rec.status_code == 499:
                client_cancelled_count += 1
                continue

            exp_c = (
                rec.experienced_concurrency
                if rec.experienced_concurrency is not None
                else reconstructed_conc.get(id(rec), 1.0)
            )
            regime_name = _classify_concurrency_regime(exp_c)
            rb = regime_buckets[regime_name]

            total_completed += 1
            rb["sample_count"] += 1
            if math.isfinite(exp_c) and exp_c > 0.0:
                rb["exp_concurrencies"].append(float(exp_c))
            prompt_toks = max(0, int(rec.prompt_tokens))
            gen_toks = max(0, int(rec.generation_tokens))
            isl_samples.append(prompt_toks)
            osl_samples.append(gen_toks)
            rb["isl"].append(prompt_toks)
            rb["osl"].append(gen_toks)

            is_server_err = (
                rec.timed_out or rec.status_code >= 500 or rec.status_code in (408, 504)
            )
            if is_server_err:
                error_or_timeout_count += 1
                rb["error_or_timeout_count"] += 1
                continue

            if not (200 <= rec.status_code < 300):
                continue

            req_dur_s = max(rec.finish_ts - rec.arrival_ts, 1e-6)
            rb["req_tok_per_sec"].append(float(gen_toks) / req_dur_s)

            if (
                first_window_completion_ts is None
                or rec.finish_ts < first_window_completion_ts
            ):
                first_window_completion_ts = rec.finish_ts
            if rec.finish_ts <= mid_ts:
                h1_n += 1
                h1_toks += gen_toks
                h1_toks_sq += float(gen_toks * gen_toks)
            else:
                h2_n += 1
                h2_toks += gen_toks
                h2_toks_sq += float(gen_toks * gen_toks)

            eff_ttft = (
                float(rec.ttft_milliseconds)
                if rec.ttft_milliseconds is not None
                and math.isfinite(rec.ttft_milliseconds)
                else max(0.0, (rec.finish_ts - rec.arrival_ts) * 1000.0)
            )
            ttft_samples.append(eff_ttft)
            rb["ttft"].append(eff_ttft)

            if rec.prefill_compute_milliseconds is not None and math.isfinite(
                rec.prefill_compute_milliseconds
            ):
                prefill_compute_samples.append(
                    max(0.0, float(rec.prefill_compute_milliseconds))
                )

            # L_out <= 1 satisfies ITL vacuously and does not pollute the ITL distribution.
            if (
                gen_toks >= 2
                and rec.itl_milliseconds is not None
                and math.isfinite(rec.itl_milliseconds)
            ):
                eff_itl = max(0.0, float(rec.itl_milliseconds))
                itl_samples.append(eff_itl)
                rb["itl"].append(eff_itl)

            ttft_ok = (
                True
                if ttft_target_milliseconds is None
                else (eff_ttft <= float(ttft_target_milliseconds))
            )
            if (
                gen_toks <= 1
                or itl_target_milliseconds is None
                or rec.itl_milliseconds is None
            ):
                itl_ok = True
            else:
                itl_ok = float(rec.itl_milliseconds) <= float(itl_target_milliseconds)

            if ttft_ok and itl_ok:
                n_good += 1
                sum_good_generation_tokens += gen_toks
                sum_good_tokens_sq += float(gen_toks * gen_toks)
                rb["n_good"] += 1
                rb["sum_good_gen_tokens"] += gen_toks

        ttft_samples.sort()
        prefill_compute_samples.sort()
        itl_samples.sort()

        goodput_requests_per_second = n_good / eff_window_s
        goodput_requests_per_second_ci_low = (
            _poisson_count_lower_95(n_good) / eff_window_s
        )
        goodput_generation_tokens_per_second = sum_good_generation_tokens / eff_window_s
        goodput_generation_tokens_per_second_ci_low = (
            (
                sum_good_generation_tokens
                * math.exp(
                    -_Z_95 * math.sqrt(sum_good_tokens_sq) / sum_good_generation_tokens
                )
            )
            / eff_window_s
            if sum_good_generation_tokens > 0
            else 0.0
        )

        error_rate = (
            error_or_timeout_count / total_completed if total_completed > 0 else 0.0
        )
        error_ci_high = _wilson_upper_95(error_or_timeout_count, total_completed)

        cancel_denom = total_completed + client_cancelled_count
        cancel_rate = client_cancelled_count / cancel_denom if cancel_denom > 0 else 0.0
        inconclusive_reason: str | None = None
        if cancel_rate > CLIENT_CANCEL_INCONCLUSIVE_THRESHOLD:
            inconclusive_reason = "high_client_cancellation_rate"

        ttft_q = _empirical_quantile(ttft_samples, eff_q)
        ttft_ci_high = _order_stat_ci_high(ttft_samples, eff_q)
        prefill_q = _empirical_quantile(prefill_compute_samples, eff_q)
        itl_q = _empirical_quantile(itl_samples, eff_q)
        itl_ci_high = _order_stat_ci_high(itl_samples, eff_q)

        tok_var = h1_toks_sq + h2_toks_sq
        half_window_token_ramp_z = (
            round((h2_toks - h1_toks) / math.sqrt(tok_var), 6)
            if tok_var > 0.0
            else None
        )
        req_total = h1_n + h2_n
        half_window_request_ramp_z = (
            round((h2_n - h1_n) / math.sqrt(req_total), 6) if req_total > 0 else None
        )

        concurrency_regimes: dict[str, dict[str, Any]] = {}
        for idx, (regime_name, _, _) in enumerate(CONCURRENCY_REGIMES):
            rb = regime_buckets[regime_name]
            r_samples = int(rb["sample_count"])
            if r_samples <= 0:
                continue
            r_active_s = regime_active_seconds[idx]
            r_ttft = sorted(rb["ttft"])
            r_itl = sorted(rb["itl"])
            r_isl = sorted(float(v) for v in rb["isl"])
            r_osl = sorted(float(v) for v in rb["osl"])
            r_good = int(rb["n_good"])
            r_good_toks = int(rb["sum_good_gen_tokens"])
            r_err = int(rb["error_or_timeout_count"])
            if r_active_s > 0.0:
                r_goodput_rps = r_good / r_active_s
                r_goodput_tps = r_good_toks / r_active_s
            else:
                r_goodput_rps = 0.0
                r_goodput_tps = 0.0
            # Request-count-weighted arithmetic mean of per-request time-averaged
            # experienced concurrency (exp_c), kept well-defined even when active_seconds == 0
            # and paired directly with per-request mean_request_tok_per_sec.
            exp_concs = rb["exp_concurrencies"]
            r_mean_conc = (sum(exp_concs) / len(exp_concs)) if exp_concs else 0.0
            req_tps = rb["req_tok_per_sec"]
            r_mean_req_tps = (sum(req_tps) / len(req_tps)) if req_tps else 0.0
            concurrency_regimes[regime_name] = {
                "regime": regime_name,
                "concurrency_range": list(_REGIME_RANGES[regime_name]),
                "sample_count": r_samples,
                "n_good": r_good,
                "active_seconds": round(r_active_s, 6),
                "goodput_requests_per_second": round(r_goodput_rps, 6),
                "goodput_generation_tokens_per_second": round(r_goodput_tps, 6),
                "request_tok_per_sec_cv": round(_sample_cv(req_tps), 6),
                "mean_concurrency": round(r_mean_conc, 6),
                "mean_request_tok_per_sec": round(r_mean_req_tps, 6),
                "ttft_p50_milliseconds": round(_empirical_quantile(r_ttft, 0.50), 3),
                "ttft_milliseconds": round(_empirical_quantile(r_ttft, eff_q), 3),
                "itl_p50_milliseconds": round(_empirical_quantile(r_itl, 0.50), 3),
                "itl_milliseconds": round(_empirical_quantile(r_itl, eff_q), 3),
                "error_rate": round(r_err / r_samples, 6),
                "isl_p50": round(_empirical_quantile(r_isl, 0.50), 3),
                "osl_p50": round(_empirical_quantile(r_osl, 0.50), 3),
            }

        return {
            "window_seconds": round(eff_window_s, 3),
            "window_start_ts": round(eff_start, 6),
            "window_end_ts": round(eff_end, 6),
            "latency_quantile": round(eff_q, 4),
            "max_error_rate": round(float(max_error_rate), 6),
            "n_good": n_good,
            "sum_good_generation_tokens": sum_good_generation_tokens,
            "total_completed": total_completed,
            "error_or_timeout_count": error_or_timeout_count,
            "client_cancelled_count": client_cancelled_count,
            "client_cancel_rate": round(cancel_rate, 6),
            "in_flight_at_window_start": in_flight_at_start,
            "in_flight_at_window_end": in_flight_at_end,
            "completed_before_window": completed_before_window,
            "prior_window_completed": prior_window_completed,
            "first_window_completion_ts": (
                round(first_window_completion_ts, 6)
                if first_window_completion_ts is not None
                else None
            ),
            "half_window_token_ramp_z": half_window_token_ramp_z,
            "half_window_request_ramp_z": half_window_request_ramp_z,
            "arrival_requests_per_second": round(arrived_in_window / eff_window_s, 6),
            "goodput_requests_per_second": round(goodput_requests_per_second, 6),
            "goodput_requests_per_second_ci_low": round(
                goodput_requests_per_second_ci_low, 6
            ),
            "goodput_generation_tokens_per_second": round(
                goodput_generation_tokens_per_second, 6
            ),
            "goodput_generation_tokens_per_second_ci_low": round(
                goodput_generation_tokens_per_second_ci_low, 6
            ),
            "ttft_milliseconds": round(ttft_q, 3),
            "ttft_milliseconds_ci_high": round(ttft_ci_high, 3),
            "prefill_compute_milliseconds": round(prefill_q, 3),
            "itl_milliseconds": round(itl_q, 3),
            "itl_milliseconds_ci_high": round(itl_ci_high, 3),
            "error_rate": round(error_rate, 6),
            "error_ci_high": round(error_ci_high, 6),
            "isl_quantiles": _quantiles_summary(isl_samples),
            "osl_quantiles": _quantiles_summary(osl_samples),
            "concurrency_regimes": concurrency_regimes,
            "inconclusive_reason": inconclusive_reason,
        }


def _extract_usage_counts_from_tail(buf: bytes) -> tuple[int | None, int | None]:
    prompt_toks: int | None = None
    comp_toks: int | None = None
    pm = _USAGE_PROMPT_RE.findall(buf)
    if pm:
        prompt_toks = int(pm[-1])
    cm = _USAGE_COMPLETION_RE.findall(buf)
    if cm:
        comp_toks = int(cm[-1])
    return prompt_toks, comp_toks


async def observe_inference_asgi_call(
    observer: GoodputObserver,
    app: Any,
    scope: dict[str, Any],
    receive: Any,
    send: Any,
    *,
    clock: Callable[[], float] | None = None,
) -> None:
    """Wrap an ASGI inference call to record sanitized timing and token counts."""
    now_fn = clock or observer._clock
    dur_now_fn = clock or observer._duration_clock
    arrival_ts = now_fn()
    arrival_mono = dur_now_fn()
    req_id, concurrent_before = observer.begin_request(arrival_ts)

    status_code = 200
    response_completed = False
    client_disconnected = False
    first_chunk_mono: float | None = None
    last_chunk_mono: float | None = None
    sse_data_events = 0
    sse_timed_chunks = 0
    is_event_stream = False
    tail_bytes = bytearray()

    async def _wrapped_receive() -> dict[str, Any]:
        nonlocal client_disconnected
        msg = await receive()
        if msg.get("type") == "http.disconnect" and not response_completed:
            client_disconnected = True
        return msg

    async def _wrapped_send(message: dict[str, Any]) -> None:
        nonlocal status_code, response_completed, first_chunk_mono, last_chunk_mono
        nonlocal sse_data_events, sse_timed_chunks, is_event_stream
        msg_type = message.get("type")
        if msg_type == "http.response.start":
            status_code = int(message.get("status") or 200)
            for hk, hv in message.get("headers") or ():
                if (
                    isinstance(hk, (bytes, bytearray))
                    and hk.lower() == b"content-type"
                    and isinstance(hv, (bytes, bytearray))
                    and b"text/event-stream" in hv.lower()
                ):
                    is_event_stream = True
                    break
        elif msg_type == "http.response.body":
            body = message.get("body") or b""
            if body:
                ts_mono = dur_now_fn()
                if is_event_stream:
                    # Count non-[DONE] SSE data frames for token timing without reading text.
                    chunk_has_data = False
                    for line in body.splitlines():
                        stripped = line.strip()
                        if stripped.startswith(b"data:") and not stripped.endswith(
                            b"[DONE]"
                        ):
                            sse_data_events += 1
                            chunk_has_data = True
                    if chunk_has_data:
                        sse_timed_chunks += 1
                        if first_chunk_mono is None:
                            first_chunk_mono = ts_mono
                        last_chunk_mono = ts_mono
                else:
                    if first_chunk_mono is None:
                        first_chunk_mono = ts_mono
                if len(tail_bytes) + len(body) > 8192:
                    keep = max(0, 8192 - len(body))
                    if keep > 0:
                        del tail_bytes[:-keep]
                    else:
                        tail_bytes.clear()
                tail_bytes.extend(body[-8192:])
            if not message.get("more_body", False):
                response_completed = True
        await send(message)

    timed_out = False
    try:
        await app(scope, _wrapped_receive, _wrapped_send)
    except TimeoutError:
        timed_out = True
        status_code = 504
        raise
    except Exception:
        if not response_completed and status_code < 400:
            status_code = 500
        raise
    finally:
        finish_ts = now_fn()
        finish_mono = dur_now_fn()
        prompt_toks, comp_toks = _extract_usage_counts_from_tail(bytes(tail_bytes))
        if comp_toks is None:
            if is_event_stream:
                comp_toks = sse_data_events
            elif 200 <= status_code < 300 and tail_bytes:
                try:
                    parsed = json.loads(tail_bytes.decode("utf-8"))
                    if isinstance(parsed, dict) and isinstance(
                        parsed.get("usage"), dict
                    ):
                        u = parsed["usage"]
                        prompt_toks = int(u.get("prompt_tokens") or 0)
                        comp_toks = int(
                            u.get("completion_tokens") or u.get("output_tokens") or 0
                        )
                except Exception:
                    comp_toks = 0
            else:
                comp_toks = 0

        eff_ttft = (
            max(0.0, (first_chunk_mono - arrival_mono) * 1000.0)
            if first_chunk_mono is not None
            else max(0.0, (finish_mono - arrival_mono) * 1000.0)
        )
        prefill_ms = eff_ttft if concurrent_before == 0 else None
        eff_comp_toks = comp_toks or 0
        # Compute per-request TPOT across the streaming decode span so multi-token
        # SSE parser buffering does not inflate per-token ITL.
        itl_q_ms: float | None = None
        if (
            is_event_stream
            and eff_comp_toks >= 2
            and sse_timed_chunks >= 2
            and first_chunk_mono is not None
            and last_chunk_mono is not None
            and last_chunk_mono >= first_chunk_mono
        ):
            decode_span_ms = (last_chunk_mono - first_chunk_mono) * 1000.0
            itl_q_ms = decode_span_ms / float(eff_comp_toks - 1)

        cancelled = bool(
            (client_disconnected and not response_completed) or status_code == 499
        )
        observer.end_request(
            req_id,
            SanitizedRequestRecord(
                arrival_ts=arrival_ts,
                finish_ts=finish_ts,
                prompt_tokens=max(0, int(prompt_toks or 0)),
                generation_tokens=max(0, int(comp_toks or 0)),
                ttft_milliseconds=eff_ttft,
                prefill_compute_milliseconds=prefill_ms,
                itl_milliseconds=itl_q_ms,
                status_code=499 if cancelled else status_code,
                timed_out=timed_out or status_code in (408, 504),
                client_cancelled=cancelled,
            ),
        )


__all__ = [
    "CLIENT_CANCEL_INCONCLUSIVE_THRESHOLD",
    "CONCURRENCY_REGIMES",
    "INFERENCE_PATHS",
    "MAX_RETAINED_RECORDS",
    "GoodputObserver",
    "SanitizedRequestRecord",
    "observe_inference_asgi_call",
]
