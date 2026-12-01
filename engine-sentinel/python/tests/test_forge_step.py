"""Unit tests for gpustack_engine_sentinel.forge_step."""

from __future__ import annotations

import io
import os
import subprocess
import sys
from pathlib import Path

import pytest

from gpustack_engine_sentinel.forge_step import (
    MAX_TERMINATION_LOG_BYTES,
    STEP_RUNNER_EXIT_CODE_FILE,
    format_step_termination,
    last_non_empty_line,
    main,
    run_step,
)

REPO_PYTHON_ROOT = Path(__file__).resolve().parents[1]


def _invoke_cli(args: list[str]) -> subprocess.CompletedProcess[str]:
    env = dict(os.environ)
    env["PYTHONPATH"] = str(REPO_PYTHON_ROOT)
    return subprocess.run(
        [sys.executable, "-m", "gpustack_engine_sentinel.forge_step", *args],
        env=env,
        capture_output=True,
        text=True,
        check=False,
    )


def test_forge_step_runner_exit_zero_records_exit_code_and_header(tmp_path: Path):
    step_dir = tmp_path / "step"
    term_log = tmp_path / "termination-log"

    res = _invoke_cli(
        [
            "--role",
            "runner",
            "--step-dir",
            str(step_dir),
            "--termination-log",
            str(term_log),
            "--",
            sys.executable,
            "-c",
            "import sys; sys.stdout.write('forged 1 kernel\\n')",
        ]
    )
    assert res.returncode == 0
    assert res.stdout == "forged 1 kernel\n"
    assert (step_dir / STEP_RUNNER_EXIT_CODE_FILE).read_text(encoding="utf-8") == "0\n"
    assert term_log.read_text(encoding="utf-8") == "gpustack-step-v1:0\n"


def test_forge_step_nonzero_exit_falls_back_to_last_traceback_line(tmp_path: Path):
    step_dir = tmp_path / "step"
    term_log = tmp_path / "termination-log"

    res = _invoke_cli(
        [
            "--role",
            "verifier",
            "--step-dir",
            str(step_dir),
            "--termination-log",
            str(term_log),
            "--",
            sys.executable,
            "-c",
            (
                "import sys\n"
                "sys.stdout.write('verifying candidate 1...\\n')\n"
                "sys.stdout.flush()\n"
                "raise RuntimeError('speedup_factor 1.01 < required 1.05')\n"
            ),
        ]
    )
    assert res.returncode == 0
    assert "verifying candidate 1..." in res.stdout
    assert "RuntimeError: speedup_factor 1.01 < required 1.05" in res.stderr
    assert not (step_dir / STEP_RUNNER_EXIT_CODE_FILE).exists()
    assert term_log.read_text(encoding="utf-8") == (
        "gpustack-step-v1:1\nRuntimeError: speedup_factor 1.01 < required 1.05\n"
    )


def test_forge_step_preserves_explicit_child_termination_log(tmp_path: Path):
    step_dir = tmp_path / "step"
    term_log = tmp_path / "termination-log"
    term_log.write_text("stale previous content\n", encoding="utf-8")

    res = _invoke_cli(
        [
            "--role",
            "runner",
            "--step-dir",
            str(step_dir),
            "--termination-log",
            str(term_log),
            "--",
            sys.executable,
            "-c",
            (
                "import pathlib, sys\n"
                f"pathlib.Path({str(term_log)!r}).write_text('no candidate beat baseline\\n', encoding='utf-8')\n"
                "sys.stderr.write('noisy trailing stderr line\\n')\n"
                "sys.exit(1)\n"
            ),
        ]
    )
    assert res.returncode == 0
    assert (step_dir / STEP_RUNNER_EXIT_CODE_FILE).read_text(encoding="utf-8") == "1\n"
    assert term_log.read_text(encoding="utf-8") == (
        "gpustack-step-v1:1\nno candidate beat baseline\n"
    )


@pytest.mark.parametrize(
    "runner_code_content", [None, "", "not-an-int\n", "1\n", "2\n"]
)
def test_forge_step_skip_if_runner_failed_skips_child(
    tmp_path: Path, runner_code_content: str | None
):
    step_dir = tmp_path / "step"
    step_dir.mkdir(parents=True, exist_ok=True)
    if runner_code_content is not None:
        (step_dir / STEP_RUNNER_EXIT_CODE_FILE).write_text(
            runner_code_content, encoding="utf-8"
        )
    term_log = tmp_path / "termination-log"
    marker = tmp_path / "verifier-ran"

    res = _invoke_cli(
        [
            "--role",
            "verifier",
            "--step-dir",
            str(step_dir),
            "--termination-log",
            str(term_log),
            "--skip-if-runner-failed",
            "--",
            sys.executable,
            "-c",
            f"import pathlib; pathlib.Path({str(marker)!r}).write_text('ran')",
        ]
    )
    assert res.returncode == 0
    assert not marker.exists(), "child must not execute when runner did not exit 0"
    assert term_log.read_text(encoding="utf-8") == "gpustack-step-v1:skipped\n"


def test_forge_step_verifier_runs_when_runner_exited_zero(tmp_path: Path):
    step_dir = tmp_path / "step"
    step_dir.mkdir(parents=True, exist_ok=True)
    (step_dir / STEP_RUNNER_EXIT_CODE_FILE).write_text("0\n", encoding="utf-8")
    term_log = tmp_path / "termination-log"
    marker = tmp_path / "verifier-ran"

    rc = main(
        [
            "--role",
            "verifier",
            "--step-dir",
            str(step_dir),
            "--termination-log",
            str(term_log),
            "--skip-if-runner-failed",
            "--",
            sys.executable,
            "-c",
            f"import pathlib; pathlib.Path({str(marker)!r}).write_text('ok')",
        ]
    )
    assert rc == 0
    assert marker.read_text(encoding="utf-8") == "ok"
    assert term_log.read_text(encoding="utf-8") == "gpustack-step-v1:0\n"


def test_forge_step_exec_missing_binary_and_4096_byte_cap(tmp_path: Path):
    step_dir = tmp_path / "step"
    term_log = tmp_path / "termination-log"
    out_buf = io.BytesIO()
    err_buf = io.BytesIO()

    rc = run_step(
        role="runner",
        command=[str(tmp_path / "definitely-missing-binary")],
        step_dir=step_dir,
        termination_log=term_log,
        stdout_stream=out_buf,
        stderr_stream=err_buf,
    )
    assert rc == 0
    assert (step_dir / STEP_RUNNER_EXIT_CODE_FILE).read_text(
        encoding="utf-8"
    ) == "127\n"
    content = term_log.read_text(encoding="utf-8")
    assert content.startswith("gpustack-step-v1:127\n")
    assert len(content.splitlines()) >= 2

    # Multi-line payload > 4096 bytes keeps the final failure line within 4096 UTF-8 bytes.
    multi_line = ("frame line " + ("x" * 120) + "\n") * 60 + "ValueError: final cause\n"
    capped_multi = format_step_termination(2, multi_line)
    assert len(capped_multi) <= MAX_TERMINATION_LOG_BYTES
    decoded_multi = capped_multi.decode("utf-8")
    assert decoded_multi.startswith("gpustack-step-v1:2\n")
    assert (
        last_non_empty_line(decoded_multi.split("\n", 1)[1])
        == "ValueError: final cause"
    )

    # Single huge UTF-8 line > 4096 bytes keeps the prefix without splitting multi-byte chars.
    huge_single = "RuntimeError: " + ("é" * 3000)
    capped_single = format_step_termination(1, huge_single)
    assert len(capped_single) <= MAX_TERMINATION_LOG_BYTES
    decoded_single = capped_single.decode("utf-8")
    assert decoded_single.startswith("gpustack-step-v1:1\nRuntimeError: é")


def test_last_non_empty_line_crlf_and_blank_lines():
    assert last_non_empty_line("") == ""
    assert last_non_empty_line("  \r\n \n\t ") == ""
    assert last_non_empty_line("single line\r\n") == "single line"
    assert last_non_empty_line("first\r\nsecond\r\n\r\n   \r\n") == "second"
    assert (
        last_non_empty_line("progress 50%\rRuntimeError: CUDA OOM\n")
        == "RuntimeError: CUDA OOM"
    )


def test_forge_step_main_missing_command_writes_envelope(tmp_path: Path):
    step_dir = tmp_path / "step"
    term_log = tmp_path / "termination-log"
    rc = main(
        [
            "--role",
            "runner",
            "--step-dir",
            str(step_dir),
            "--termination-log",
            str(term_log),
            "--",
        ]
    )
    assert rc == 0
    assert (step_dir / STEP_RUNNER_EXIT_CODE_FILE).read_text(encoding="utf-8") == "2\n"
    content = term_log.read_text(encoding="utf-8")
    assert content.startswith("gpustack-step-v1:2\n")
    assert "missing child command" in content
