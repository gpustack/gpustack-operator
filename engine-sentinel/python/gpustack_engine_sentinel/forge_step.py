"""State-preserving ForgeSandbox step wrapper for init containers.

Runs as `python3 -m gpustack_engine_sentinel.forge_step` using pure Python
stdlib modules. Wraps a sandbox step command, streams stdout/stderr live while
tracking the last non-empty line in O(1) memory, writes the `gpustack-step-v1:`
wire envelope (<= 4096 bytes) to `--termination-log`, and exits 0 so Kubelet
preserves emptyDir volumes until `forge-hold` finishes ingestion.
"""

from __future__ import annotations

import argparse
import codecs
import contextlib
import os
import selectors
import subprocess
import sys
import tempfile
from collections.abc import Sequence
from pathlib import Path
from typing import BinaryIO

STEP_TERMINATION_PREFIX = "gpustack-step-v1:"
STEP_TERMINATION_SKIPPED = "skipped"
STEP_RUNNER_EXIT_CODE_FILE = "runner-exit-code"
DEFAULT_STEP_DIR = "/var/run/gpustack/forge/step"
DEFAULT_TERMINATION_LOG = "/dev/termination-log"
MAX_TERMINATION_LOG_BYTES = 4096
_MAX_CAPTURED_LINE_CHARS = 4096
_MAX_RAW_TERM_LOG_READ_BYTES = 64 * 1024


def last_non_empty_line(message: str) -> str:
    """Return the trimmed last non-empty line of message, normalizing CRLF/CR."""
    if not message:
        return ""
    normalized = message.replace("\r\n", "\n").replace("\r", "\n")
    idx = len(normalized)
    while idx > 0:
        nl = normalized.rfind("\n", 0, idx)
        segment = normalized[nl + 1 : idx].strip()
        if segment:
            return segment
        if nl < 0:
            break
        idx = nl
    return ""


def format_step_skipped() -> bytes:
    """Format the termination-log payload for a skipped step."""
    return f"{STEP_TERMINATION_PREFIX}{STEP_TERMINATION_SKIPPED}\n".encode()


def _truncate_utf8_prefix(data: bytes, max_bytes: int) -> bytes:
    if len(data) <= max_bytes:
        return data
    return data[:max_bytes].decode("utf-8", errors="ignore").encode()


def _truncate_utf8_suffix(data: bytes, max_bytes: int) -> bytes:
    if len(data) <= max_bytes:
        return data
    start = len(data) - max_bytes
    for _ in range(3):
        if start >= len(data) or (data[start] & 0xC0) != 0x80:
            break
        start += 1
    return data[start:]


def format_step_termination(exit_code: int, message: str) -> bytes:
    """Format `gpustack-step-v1:<exitCode>\\n<message>` capped at 4096 bytes."""
    header = f"{STEP_TERMINATION_PREFIX}{exit_code}\n".encode()
    trimmed = message.rstrip("\r\n")
    if not trimmed.strip():
        return header
    budget = MAX_TERMINATION_LOG_BYTES - len(header)
    if budget <= 0:
        return header[:MAX_TERMINATION_LOG_BYTES]
    encoded = trimmed.encode()
    if len(encoded) <= budget:
        if len(encoded) + 1 <= budget:
            return header + encoded + b"\n"
        return header + encoded
    last_line = last_non_empty_line(trimmed).encode()
    if len(last_line) > budget:
        return header + _truncate_utf8_prefix(last_line, budget)
    return header + _truncate_utf8_suffix(encoded, budget)


class _LastLineSink:
    """Shared O(1)-memory holder for the most recent non-empty output line."""

    def __init__(self) -> None:
        self.last_line = ""

    def record(self, line: str) -> None:
        stripped = line.strip()
        if stripped:
            self.last_line = stripped


class _StreamLineTracker:
    """Incremental UTF-8 stream decoder retaining at most one bounded line."""

    def __init__(self, sink: _LastLineSink) -> None:
        self._sink = sink
        self._decoder = codecs.getincrementaldecoder("utf-8")(errors="replace")
        self._buf: list[str] = []
        self._buf_len = 0

    def feed(self, chunk: bytes, *, final: bool = False) -> None:
        text = self._decoder.decode(chunk, final=final)
        for ch in text:
            if ch in ("\n", "\r"):
                if self._buf:
                    self._sink.record("".join(self._buf))
                    self._buf.clear()
                    self._buf_len = 0
                continue
            if self._buf_len < _MAX_CAPTURED_LINE_CHARS:
                self._buf.append(ch)
                self._buf_len += 1
        if final and self._buf:
            self._sink.record("".join(self._buf))
            self._buf.clear()
            self._buf_len = 0


def _runner_exited_zero(step_dir: Path) -> bool:
    code_path = step_dir / STEP_RUNNER_EXIT_CODE_FILE
    try:
        raw = code_path.read_text(encoding="utf-8").strip()
        return int(raw) == 0
    except (OSError, ValueError):
        return False


def _write_atomic_text(dest: Path, content: str) -> None:
    dest.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix=f".{dest.name}.tmp-", dir=str(dest.parent))
    tmp_path = Path(tmp_name)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            handle.write(content)
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(tmp_path, dest)
    except BaseException:
        with contextlib.suppress(OSError):
            tmp_path.unlink()
        raise


def _read_child_termination_message(term_log: Path) -> str:
    try:
        with term_log.open("rb") as handle:
            raw = handle.read(_MAX_RAW_TERM_LOG_READ_BYTES)
    except OSError:
        return ""
    if not raw:
        return ""
    decoded = raw.decode("utf-8", errors="replace").rstrip("\r\n")
    return decoded if decoded.strip() else ""


def _write_termination_log(term_log: Path, payload: bytes) -> None:
    if term_log.parent and str(term_log.parent) != ".":
        term_log.parent.mkdir(parents=True, exist_ok=True)
    # Write in-place because /dev/termination-log is a Kubelet bind-mounted file.
    with term_log.open("wb") as handle:
        handle.write(payload[:MAX_TERMINATION_LOG_BYTES])
        handle.flush()


def run_step(
    *,
    role: str,
    command: Sequence[str],
    step_dir: str | Path = DEFAULT_STEP_DIR,
    termination_log: str | Path = DEFAULT_TERMINATION_LOG,
    skip_if_runner_failed: bool = False,
    stdout_stream: BinaryIO | None = None,
    stderr_stream: BinaryIO | None = None,
) -> int:
    norm_role = role.strip()
    if norm_role not in ("runner", "verifier"):
        raise ValueError(f"Invalid --role {role!r}: expected 'runner' or 'verifier'")
    step_path = Path(step_dir)
    term_path = Path(termination_log)
    cmd_list = list(command)
    if not cmd_list or not cmd_list[0].strip():
        raise ValueError("Step command must not be empty")

    if skip_if_runner_failed and not _runner_exited_zero(step_path):
        _write_termination_log(term_path, format_step_skipped())
        return 0

    out_dst = stdout_stream if stdout_stream is not None else sys.stdout.buffer
    err_dst = stderr_stream if stderr_stream is not None else sys.stderr.buffer

    if term_path.exists():
        with contextlib.suppress(OSError), term_path.open("wb"):
            pass

    sink = _LastLineSink()
    exec_start_diag = ""
    try:
        proc = subprocess.Popen(
            cmd_list,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        )
    except OSError as exc:
        exit_code = 127
        exec_start_diag = str(exc)
        err_dst.write(f"{exec_start_diag}\n".encode("utf-8", errors="replace"))
        err_dst.flush()
    else:
        assert proc.stdout is not None
        assert proc.stderr is not None
        out_tracker = _StreamLineTracker(sink)
        err_tracker = _StreamLineTracker(sink)
        with selectors.DefaultSelector() as sel:
            sel.register(proc.stdout, selectors.EVENT_READ, (out_dst, out_tracker))
            sel.register(proc.stderr, selectors.EVENT_READ, (err_dst, err_tracker))
            while sel.get_map():
                for key, _ in sel.select():
                    stream_obj = key.fileobj
                    dst_stream, tracker = key.data
                    fd = stream_obj.fileno()  # type: ignore[union-attr]
                    chunk = os.read(fd, 4096)
                    if not chunk:
                        tracker.feed(b"", final=True)
                        sel.unregister(stream_obj)
                        stream_obj.close()  # type: ignore[union-attr]
                        continue
                    dst_stream.write(chunk)
                    dst_stream.flush()
                    tracker.feed(chunk)
        rc = proc.wait()
        exit_code = (128 + (-rc)) if rc < 0 else rc

    if norm_role == "runner":
        _write_atomic_text(step_path / STEP_RUNNER_EXIT_CODE_FILE, f"{exit_code}\n")

    msg = _read_child_termination_message(term_path)
    if not msg and exit_code != 0:
        msg = sink.last_line or exec_start_diag

    _write_termination_log(term_path, format_step_termination(exit_code, msg))
    return 0


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="python3 -m gpustack_engine_sentinel.forge_step",
        description="Execute a ForgeSandbox step while preserving container emptyDir volumes.",
    )
    parser.add_argument(
        "--role",
        required=True,
        choices=("runner", "verifier"),
        help="Step role inside ForgeSandbox (runner or verifier).",
    )
    parser.add_argument(
        "--step-dir",
        default=DEFAULT_STEP_DIR,
        help="Directory holding shared step exit metadata.",
    )
    parser.add_argument(
        "--termination-log",
        default=DEFAULT_TERMINATION_LOG,
        help="Path to the container termination log file.",
    )
    parser.add_argument(
        "--skip-if-runner-failed",
        action="store_true",
        help="Skip execution and record gpustack-step-v1:skipped when runner-exit-code is non-zero or missing.",
    )
    return parser


def _split_argv(argv: Sequence[str]) -> tuple[list[str], list[str]]:
    items = list(argv)
    if "--" in items:
        dash_idx = items.index("--")
        return items[:dash_idx], items[dash_idx + 1 :]
    parser = build_parser()
    parser.add_argument("command", nargs=argparse.REMAINDER)
    parsed = parser.parse_args(items)
    cmd = list(parsed.command)
    if cmd and cmd[0] == "--":
        cmd = cmd[1:]
    flag_args = items[: len(items) - len(parsed.command)]
    return flag_args, cmd


def main(argv: Sequence[str] | None = None) -> int:
    raw_argv = list(sys.argv[1:] if argv is None else argv)
    flag_args, cmd_args = _split_argv(raw_argv)
    parser = build_parser()
    args = parser.parse_args(flag_args)
    if not cmd_args:
        msg = "missing child command after '--'"
        print(msg, file=sys.stderr)
        if args.role == "runner":
            _write_atomic_text(Path(args.step_dir) / STEP_RUNNER_EXIT_CODE_FILE, "2\n")
        _write_termination_log(
            Path(args.termination_log), format_step_termination(2, msg)
        )
        return 0
    return run_step(
        role=args.role,
        command=cmd_args,
        step_dir=args.step_dir,
        termination_log=args.termination_log,
        skip_if_runner_failed=args.skip_if_runner_failed,
    )


if __name__ == "__main__":
    sys.exit(main())
