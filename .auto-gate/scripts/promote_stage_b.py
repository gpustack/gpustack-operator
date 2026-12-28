#!/usr/bin/env python3
"""Fail-closed Stage B auto-sync dispatcher for chained Base Image builds.

Invoked by `.github/workflows/auto-gate.yml` (`promote-stage-b` job) after a
`loopwright_chain`-tagged `Base Image` workflow run on `main` completes with
`success`. Verifies that every `(repository, target)` slice in the chain has a
newest run with `status == "completed"` and `conclusion == "success"`, skips
redundant dispatches when an equivalent `auto-sync.yml` run is already active
or completed after the latest sibling update, and otherwise dispatches
`.github/workflows/auto-sync.yml` for the owning domain (`router` or
`kv-transfer`).
"""

from __future__ import annotations

import argparse
from dataclasses import dataclass
from datetime import datetime, timezone
import json
import os
import re
import sys
from typing import Any, Mapping, Sequence
import urllib.error
import urllib.parse
import urllib.request

sys.dont_write_bytecode = True

SLICE_ID_PATTERN = r"[a-z0-9][a-z0-9._-]{0,63}"
CHAIN_ID_PATTERN = r"[A-Za-z0-9._-]{1,128}"
DISPLAY_TITLE_RE = re.compile(
    rf"^Base Image (?P<repository>{SLICE_ID_PATTERN})"
    rf"(?:/(?P<target>{SLICE_ID_PATTERN}))?"
    rf":(?P<tag>{SLICE_ID_PATTERN})"
    rf" \(loopwright_chain:(?P<chain_id>{CHAIN_ID_PATTERN})\)$"
)
REPO_FULL_NAME_RE = re.compile(r"^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$")

REPOSITORY_DOMAIN_MAP: dict[str, str] = {
    "llm-router": "router",
    "model-transfer": "kv-transfer",
    "mirrored-mooncake": "kv-transfer",
    "mirrored-modelexpress-server": "kv-transfer",
}

KNOWN_AUTOSYNC_DOMAINS: tuple[str, ...] = (
    "slicing",
    "kv-transfer",
    "router",
    "priors",
    "charts",
    "k8s-deps",
    "vendor-libs",
)

ACTIVE_STATUSES: frozenset[str] = frozenset(
    {"queued", "in_progress", "waiting", "pending", "requested"}
)

BASE_IMAGE_WORKFLOW = "base-image.yml"
AUTO_SYNC_WORKFLOW = "auto-sync.yml"
DEFAULT_API_URL = "https://api.github.com"
USER_AGENT = "gpustack-operator-auto-gate"
API_VERSION = "2022-11-28"


@dataclass(frozen=True)
class ParsedDisplayTitle:
    """Structured fields extracted from a chained Base Image display title."""

    repository: str
    target: str
    tag: str
    chain_id: str

    @property
    def slice_key(self) -> tuple[str, str]:
        return (self.repository, self.target)

    @property
    def slice_label(self) -> str:
        return f"{self.repository}/{self.target}" if self.target else self.repository


class GitHubAPIError(RuntimeError):
    """Raised when a GitHub REST API request fails."""


def parse_display_title(title: str) -> ParsedDisplayTitle | None:
    """Parse a chained Base Image display title or return None if invalid."""
    if not isinstance(title, str):
        return None
    match = DISPLAY_TITLE_RE.fullmatch(title.strip())
    if not match:
        return None
    return ParsedDisplayTitle(
        repository=match.group("repository"),
        target=match.group("target") or "",
        tag=match.group("tag"),
        chain_id=match.group("chain_id"),
    )


def repository_to_domain(repository: str) -> str | None:
    """Map a Base Image repository name to its owning auto-sync domain."""
    if not isinstance(repository, str):
        return None
    return REPOSITORY_DOMAIN_MAP.get(repository.strip())


def parse_iso8601(value: Any) -> datetime | None:
    """Parse an ISO-8601 timestamp string into a timezone-aware UTC datetime."""
    if not isinstance(value, str):
        return None
    raw = value.strip()
    if not raw:
        return None
    if raw.endswith("Z") or raw.endswith("z"):
        raw = raw[:-1] + "+00:00"
    try:
        dt = datetime.fromisoformat(raw)
    except ValueError:
        return None
    if dt.tzinfo is None:
        return dt.replace(tzinfo=timezone.utc)
    return dt.astimezone(timezone.utc)


def _safe_int(value: Any) -> int:
    if isinstance(value, bool):
        return 0
    if isinstance(value, int):
        return value
    if isinstance(value, str) and value.strip().isdigit():
        return int(value.strip())
    return 0


def _run_sort_key(run: Mapping[str, Any]) -> tuple[float, int, int, int]:
    created_dt = parse_iso8601(run.get("created_at"))
    created_ts = created_dt.timestamp() if created_dt is not None else 0.0
    return (
        created_ts,
        _safe_int(run.get("run_number")),
        _safe_int(run.get("run_attempt")),
        _safe_int(run.get("id")),
    )


def evaluate_chain_runs(
    chain_id: str,
    domain: str,
    runs: Sequence[Mapping[str, Any]],
    *,
    expected_slice: tuple[str, str] | None = None,
    triggering_run_id: int | None = None,
    default_branch: str = "main",
) -> tuple[bool, str, str, dict[str, dict[str, Any]]]:
    """Evaluate all sibling Base Image runs on a chain, failing closed per slice.

    Groups matching runs by `(repository, target)`, picks the newest run for each
    slice, and returns `(ready, reason, latest_updated_at, slice_summary)`.
    Ready is True only when at least one slice matches and every slice's newest
    run has `status == "completed"` and `conclusion == "success"`, or a failed /
    timed-out slice is superseded by a newer passing run on the same branch for
    the exact same `(repository, target, tag)`.
    """
    grouped: dict[tuple[str, str], list[tuple[ParsedDisplayTitle, Mapping[str, Any]]]] = {}
    passing_by_slice_tag: dict[
        tuple[str, str, str], list[tuple[ParsedDisplayTitle, Mapping[str, Any]]]
    ] = {}

    for run in runs:
        if not isinstance(run, Mapping):
            continue
        event = str(run.get("event") or "").strip()
        if event and event != "workflow_dispatch":
            continue
        head_branch = str(run.get("head_branch") or "").strip()
        if head_branch and head_branch != default_branch:
            continue

        parsed = parse_display_title(str(run.get("display_title") or ""))
        if parsed is None:
            continue
        if repository_to_domain(parsed.repository) != domain:
            continue

        status = str(run.get("status") or "").strip().lower()
        conclusion = str(run.get("conclusion") or "").strip().lower()
        if status == "completed" and conclusion == "success":
            passing_by_slice_tag.setdefault(
                (parsed.repository, parsed.target, parsed.tag), []
            ).append((parsed, run))

        if parsed.chain_id != chain_id:
            continue

        grouped.setdefault(parsed.slice_key, []).append((parsed, run))

    if not grouped:
        return (
            False,
            f"no matching Base Image runs found for chain '{chain_id}' in domain '{domain}'",
            "",
            {},
        )

    if expected_slice is not None and expected_slice not in grouped:
        exp_label = (
            f"{expected_slice[0]}/{expected_slice[1]}"
            if expected_slice[1]
            else expected_slice[0]
        )
        return (
            False,
            f"triggering slice '{exp_label}' is missing from queried runs for chain '{chain_id}'",
            "",
            {},
        )

    slice_summary: dict[str, dict[str, Any]] = {}
    not_ready: list[str] = []
    latest_dt: datetime | None = None
    latest_updated_at = ""

    for slice_key in sorted(grouped):
        entries = grouped[slice_key]
        newest_parsed, newest_run = max(entries, key=lambda item: _run_sort_key(item[1]))
        newest_sort_key = _run_sort_key(newest_run)

        run_id = _safe_int(newest_run.get("id"))
        status = str(newest_run.get("status") or "").strip().lower()
        conclusion = str(newest_run.get("conclusion") or "").strip().lower()
        created_at = str(newest_run.get("created_at") or "").strip()
        updated_at = str(newest_run.get("updated_at") or "").strip() or created_at

        slice_label = newest_parsed.slice_label
        summary_entry: dict[str, Any] = {
            "id": run_id,
            "repository": newest_parsed.repository,
            "target": newest_parsed.target,
            "tag": newest_parsed.tag,
            "status": status,
            "conclusion": conclusion,
            "created_at": created_at,
            "updated_at": updated_at,
        }
        slice_summary[slice_label] = summary_entry

        ts_dt = parse_iso8601(updated_at)
        if ts_dt is not None and (latest_dt is None or ts_dt > latest_dt):
            latest_dt = ts_dt
            latest_updated_at = updated_at

        if (
            triggering_run_id is not None
            and expected_slice is not None
            and slice_key == expected_slice
            and run_id > 0
            and run_id < triggering_run_id
        ):
            not_ready.append(
                f"{slice_label} (triggering run {triggering_run_id} newer than listed run {run_id})"
            )
            continue

        if status == "completed" and conclusion in ("failure", "timed_out"):
            newer_passing = [
                item
                for item in passing_by_slice_tag.get(
                    (newest_parsed.repository, newest_parsed.target, newest_parsed.tag),
                    (),
                )
                if _run_sort_key(item[1]) > newest_sort_key
            ]
            if newer_passing:
                rec_parsed, rec_run = max(
                    newer_passing, key=lambda item: _run_sort_key(item[1])
                )
                rec_id = _safe_int(rec_run.get("id"))
                rec_created_at = str(rec_run.get("created_at") or "").strip()
                rec_updated_at = (
                    str(rec_run.get("updated_at") or "").strip() or rec_created_at
                )
                status = "completed"
                conclusion = "success"
                summary_entry["status"] = status
                summary_entry["conclusion"] = conclusion
                summary_entry["recovered_by_run_id"] = rec_id
                summary_entry["recovered_chain_id"] = rec_parsed.chain_id
                rec_dt = parse_iso8601(rec_updated_at)
                if rec_dt is not None and (latest_dt is None or rec_dt > latest_dt):
                    latest_dt = rec_dt
                    latest_updated_at = rec_updated_at

        if status != "completed" or conclusion != "success":
            not_ready.append(
                f"{slice_label} (status={status or 'unknown'}, conclusion={conclusion or 'none'})"
            )

    if not_ready:
        return (
            False,
            f"chain '{chain_id}' not ready for Stage B: " + "; ".join(not_ready),
            latest_updated_at,
            slice_summary,
        )

    return (
        True,
        f"all {len(slice_summary)} slice(s) in chain '{chain_id}' completed with success",
        latest_updated_at,
        slice_summary,
    )


def _extract_mentioned_autosync_domains(
    title: str,
    target_domain: str,
) -> tuple[bool, set[str]]:
    """Return `(mentions_all, mentioned_domains)` parsed from an auto-sync title."""
    if not title:
        return False, set()
    mentions_all = bool(re.search(r"(?<![a-z0-9-])all(?![a-z0-9-])", title))
    candidates = set(KNOWN_AUTOSYNC_DOMAINS)
    if target_domain:
        candidates.add(target_domain)

    mentioned: set[str] = set()
    for candidate in candidates:
        if re.search(rf"(?<![a-z0-9-]){re.escape(candidate)}(?![a-z0-9-])", title):
            mentioned.add(candidate)
    return mentions_all, mentioned


def _autosync_run_matches_domain(
    run: Mapping[str, Any],
    domain: str,
    *,
    allow_generic_title: bool = False,
) -> bool:
    """Return True if an auto-sync run explicitly targets `domain` or `all`."""
    title = str(run.get("display_title") or run.get("name") or "").strip().lower()
    target_domain = domain.strip().lower()
    mentions_all, mentioned = _extract_mentioned_autosync_domains(title, target_domain)
    if mentions_all:
        return True
    if mentioned:
        return target_domain in mentioned
    return bool(allow_generic_title)


def _autosync_run_has_generic_title(run: Mapping[str, Any], domain: str) -> bool:
    """Return True when an auto-sync run title omits both `all` and known domains."""
    title = str(run.get("display_title") or run.get("name") or "").strip().lower()
    target_domain = domain.strip().lower()
    mentions_all, mentioned = _extract_mentioned_autosync_domains(title, target_domain)
    return not mentions_all and not mentioned


def _autosync_jobs_match_domain(jobs: Sequence[Mapping[str, Any]], domain: str) -> bool:
    """Return True when at least one workflow job name contains `({domain})`."""
    needle = f"({domain.strip().lower()})"
    if needle == "()":
        return False
    for job in jobs:
        if not isinstance(job, Mapping):
            continue
        name = str(job.get("name") or "").strip().lower()
        if needle in name:
            return True
    return False


def should_skip_autosync_dispatch(
    autosync_runs: Sequence[Mapping[str, Any]],
    domain: str,
    latest_sibling_updated_at: str,
    *,
    default_branch: str = "main",
    client: Any = None,
    repository: str | None = None,
    allow_generic_title: bool = False,
) -> tuple[bool, str]:
    """Decide whether to skip dispatching auto-sync.yml to avoid duplicate runs.

    Skips when a matching `workflow_dispatch` `auto-sync.yml` run on `main` is
    currently active, or already completed with `success` with a start time at
    or after `latest_sibling_updated_at`. Generic titles without an explicit
    domain or `all` token do not suppress another domain unless job inspection
    confirms a job targeting `domain` (or `allow_generic_title=True`).
    """
    latest_sibling_dt = parse_iso8601(latest_sibling_updated_at)

    for run in autosync_runs:
        if not isinstance(run, Mapping):
            continue
        head_branch = str(run.get("head_branch") or "").strip()
        if head_branch and head_branch != default_branch:
            continue
        event = str(run.get("event") or "").strip()
        if event and event != "workflow_dispatch":
            continue

        run_id = _safe_int(run.get("id"))
        status = str(run.get("status") or "").strip().lower()
        conclusion = str(run.get("conclusion") or "").strip().lower()

        skip_reason = ""
        if status in ACTIVE_STATUSES:
            skip_reason = (
                f"skipping dispatch: auto-sync.yml run {run_id} is already {status} on {default_branch}"
            )
        elif (
            status == "completed"
            and conclusion == "success"
            and latest_sibling_dt is not None
        ):
            created_raw = str(run.get("created_at") or "").strip()
            ts_raw = created_raw or str(run.get("updated_at") or "").strip()
            run_dt = parse_iso8601(ts_raw)
            if run_dt is not None and run_dt >= latest_sibling_dt:
                skip_reason = (
                    f"skipping dispatch: auto-sync.yml run {run_id} already succeeded after latest sibling ({ts_raw} >= {latest_sibling_updated_at})"
                )

        if not skip_reason:
            continue

        if _autosync_run_matches_domain(
            run, domain, allow_generic_title=allow_generic_title
        ):
            return (True, skip_reason)

        if (
            _autosync_run_has_generic_title(run, domain)
            and client is not None
            and repository
            and run_id > 0
            and hasattr(client, "list_run_jobs")
        ):
            try:
                jobs = client.list_run_jobs(repository, run_id)
            except (GitHubAPIError, ValueError):
                jobs = []
            if _autosync_jobs_match_domain(jobs, domain):
                return (True, skip_reason)

    return (
        False,
        f"no active or post-chain auto-sync.yml run found for domain '{domain}'",
    )


class GitHubClient:
    """Minimal stdlib-only GitHub REST API client for workflow inspection and dispatch."""

    def __init__(
        self,
        *,
        token: str,
        api_url: str = DEFAULT_API_URL,
        timeout: float = 30.0,
    ) -> None:
        cleaned_url = api_url.strip().rstrip("/")
        parsed = urllib.parse.urlparse(cleaned_url)
        if parsed.scheme not in ("https", "http") or not parsed.netloc:
            raise ValueError(f"invalid GitHub API URL: {api_url!r}")
        self._api_url = cleaned_url
        self._token = token.strip()
        self._timeout = timeout

    def _request_json(
        self,
        method: str,
        path: str,
        *,
        payload: dict[str, Any] | None = None,
    ) -> Any:
        url = f"{self._api_url}{path}"
        headers = {
            "Accept": "application/vnd.github+json",
            "X-GitHub-Api-Version": API_VERSION,
            "User-Agent": USER_AGENT,
        }
        if self._token:
            headers["Authorization"] = f"Bearer {self._token}"

        data: bytes | None = None
        if payload is not None:
            data = json.dumps(payload, separators=(",", ":")).encode("utf-8")
            headers["Content-Type"] = "application/json"

        req = urllib.request.Request(url, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=self._timeout) as resp:
                body = resp.read()
                if not body:
                    return None
                return json.loads(body.decode("utf-8"))
        except urllib.error.HTTPError as exc:
            detail = ""
            try:
                detail = exc.read().decode("utf-8", errors="replace").strip()[:500]
            except OSError:
                detail = ""
            raise GitHubAPIError(
                f"GitHub API {method} {path} failed with HTTP {exc.code}: {detail}"
            ) from None
        except urllib.error.URLError as exc:
            raise GitHubAPIError(
                f"GitHub API {method} {path} failed: {exc.reason}"
            ) from None
        except json.JSONDecodeError as exc:
            raise GitHubAPIError(
                f"GitHub API {method} {path} returned invalid JSON: {exc}"
            ) from None

    def list_workflow_runs(
        self,
        repository: str,
        workflow_file: str,
        *,
        branch: str = "main",
        event: str | None = None,
        per_page: int = 100,
    ) -> list[dict[str, Any]]:
        if not REPO_FULL_NAME_RE.fullmatch(repository):
            raise ValueError(f"invalid repository name: {repository!r}")
        params: dict[str, str] = {
            "branch": branch,
            "per_page": str(per_page),
        }
        if event:
            params["event"] = event
        query = urllib.parse.urlencode(params)
        wf_quoted = urllib.parse.quote(workflow_file, safe="")
        path = f"/repos/{repository}/actions/workflows/{wf_quoted}/runs?{query}"
        obj = self._request_json("GET", path)
        if not isinstance(obj, dict) or not isinstance(obj.get("workflow_runs"), list):
            raise GitHubAPIError(
                f"unexpected workflow_runs payload from {path}"
            )
        return [item for item in obj["workflow_runs"] if isinstance(item, dict)]

    def list_run_jobs(
        self,
        repository: str,
        run_id: int,
        *,
        per_page: int = 100,
    ) -> list[dict[str, Any]]:
        if not REPO_FULL_NAME_RE.fullmatch(repository):
            raise ValueError(f"invalid repository name: {repository!r}")
        query = urllib.parse.urlencode({"per_page": str(per_page)})
        path = f"/repos/{repository}/actions/runs/{run_id}/jobs?{query}"
        obj = self._request_json("GET", path)
        if not isinstance(obj, dict) or not isinstance(obj.get("jobs"), list):
            raise GitHubAPIError(f"unexpected jobs payload from {path}")
        return [item for item in obj["jobs"] if isinstance(item, dict)]

    def dispatch_workflow(
        self,
        repository: str,
        workflow_file: str,
        *,
        ref: str = "main",
        inputs: dict[str, str] | None = None,
    ) -> None:
        if not REPO_FULL_NAME_RE.fullmatch(repository):
            raise ValueError(f"invalid repository name: {repository!r}")
        wf_quoted = urllib.parse.quote(workflow_file, safe="")
        path = f"/repos/{repository}/actions/workflows/{wf_quoted}/dispatches"
        body: dict[str, Any] = {"ref": ref}
        if inputs:
            body["inputs"] = inputs
        self._request_json("POST", path, payload=body)


def check_chain_ready(
    *,
    repository: str,
    display_title: str,
    client: Any,
    workflow_run_id: int | None = None,
    branch: str = "main",
) -> dict[str, Any]:
    """Evaluate chain readiness on base-image.yml without querying auto-sync.yml."""
    parsed = parse_display_title(display_title)
    if parsed is None:
        return {
            "ready": False,
            "action": "skipped",
            "domain": None,
            "chain_id": None,
            "reason": f"display_title does not match chained Base Image format: {display_title!r}",
            "slices": {},
        }

    domain = repository_to_domain(parsed.repository)
    if domain is None:
        return {
            "ready": False,
            "action": "skipped",
            "domain": None,
            "chain_id": parsed.chain_id,
            "reason": f"repository '{parsed.repository}' is not mapped to an auto-sync Stage B domain",
            "slices": {},
        }

    base_runs = client.list_workflow_runs(
        repository,
        BASE_IMAGE_WORKFLOW,
        branch=branch,
        event="workflow_dispatch",
        per_page=100,
    )
    ready, eval_reason, latest_updated_at, slice_summary = evaluate_chain_runs(
        parsed.chain_id,
        domain,
        base_runs,
        expected_slice=parsed.slice_key,
        triggering_run_id=workflow_run_id,
        default_branch=branch,
    )
    return {
        "ready": ready,
        "action": "ready" if ready else "deferred",
        "domain": domain,
        "chain_id": parsed.chain_id,
        "latest_updated_at": latest_updated_at,
        "reason": eval_reason,
        "slices": slice_summary,
    }


def promote_stage_b(
    *,
    repository: str,
    display_title: str,
    client: Any,
    workflow_run_id: int | None = None,
    branch: str = "main",
    dry_run: bool = False,
) -> dict[str, Any]:
    """Run the full fail-closed Stage B promotion decision and optional dispatch."""
    parsed = parse_display_title(display_title)
    if parsed is None:
        return {
            "action": "skipped",
            "domain": None,
            "chain_id": None,
            "reason": f"display_title does not match chained Base Image format: {display_title!r}",
            "slices": {},
        }

    domain = repository_to_domain(parsed.repository)
    if domain is None:
        return {
            "action": "skipped",
            "domain": None,
            "chain_id": parsed.chain_id,
            "reason": f"repository '{parsed.repository}' is not mapped to an auto-sync Stage B domain",
            "slices": {},
        }

    base_runs = client.list_workflow_runs(
        repository,
        BASE_IMAGE_WORKFLOW,
        branch=branch,
        event="workflow_dispatch",
        per_page=100,
    )
    ready, eval_reason, latest_updated_at, slice_summary = evaluate_chain_runs(
        parsed.chain_id,
        domain,
        base_runs,
        expected_slice=parsed.slice_key,
        triggering_run_id=workflow_run_id,
        default_branch=branch,
    )
    if not ready:
        return {
            "action": "deferred",
            "domain": domain,
            "chain_id": parsed.chain_id,
            "reason": eval_reason,
            "slices": slice_summary,
        }

    autosync_runs = client.list_workflow_runs(
        repository,
        AUTO_SYNC_WORKFLOW,
        branch=branch,
        per_page=50,
    )
    skip, dedup_reason = should_skip_autosync_dispatch(
        autosync_runs,
        domain,
        latest_updated_at,
        default_branch=branch,
        client=client,
        repository=repository,
    )
    if skip:
        return {
            "action": "skipped",
            "domain": domain,
            "chain_id": parsed.chain_id,
            "reason": dedup_reason,
            "slices": slice_summary,
        }

    if dry_run:
        return {
            "action": "dry_run",
            "domain": domain,
            "chain_id": parsed.chain_id,
            "reason": f"dry-run: would dispatch {AUTO_SYNC_WORKFLOW} on '{branch}' for domain '{domain}' ({eval_reason})",
            "slices": slice_summary,
        }

    client.dispatch_workflow(
        repository,
        AUTO_SYNC_WORKFLOW,
        ref=branch,
        inputs={"domain": domain},
    )
    return {
        "action": "dispatched",
        "domain": domain,
        "chain_id": parsed.chain_id,
        "reason": f"dispatched {AUTO_SYNC_WORKFLOW} on '{branch}' for domain '{domain}' ({eval_reason})",
        "slices": slice_summary,
    }


def _write_step_summary(result: Mapping[str, Any]) -> None:
    summary_path = os.environ.get("GITHUB_STEP_SUMMARY", "").strip()
    if not summary_path:
        return
    lines = [
        "### Auto Gate Stage B Promotion",
        "",
        f"- **Action:** `{result.get('action')}`",
        f"- **Domain:** `{result.get('domain') or 'none'}`",
        f"- **Chain:** `{result.get('chain_id') or 'none'}`",
        f"- **Reason:** {result.get('reason')}",
    ]
    slices = result.get("slices")
    if isinstance(slices, Mapping) and slices:
        lines.extend(
            [
                "",
                "| Slice | Tag | Run ID | Status | Conclusion |",
                "| --- | --- | --- | --- | --- |",
            ]
        )
        for label, info in slices.items():
            if not isinstance(info, Mapping):
                continue
            lines.append(
                f"| `{label}` | `{info.get('tag', '')}` | `{info.get('id', '')}` | `{info.get('status', '')}` | `{info.get('conclusion', '')}` |"
            )
    lines.append("")
    with open(summary_path, "a", encoding="utf-8") as fh:
        fh.write("\n".join(lines))


def _write_github_output_ready(ready: bool) -> None:
    output_path = os.environ.get("GITHUB_OUTPUT", "").strip()
    if not output_path:
        return
    with open(output_path, "a", encoding="utf-8") as fh:
        fh.write(f"ready={'true' if ready else 'false'}\n")


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--repository",
        default=os.environ.get("REPOSITORY") or os.environ.get("GITHUB_REPOSITORY") or "",
        help="GitHub repository in owner/repo form.",
    )
    parser.add_argument(
        "--display-title",
        default=os.environ.get("DISPLAY_TITLE") or "",
        help="display_title of the triggering Base Image workflow run.",
    )
    parser.add_argument(
        "--workflow-run-id",
        default=os.environ.get("WORKFLOW_RUN_ID") or "",
        help="Optional numeric workflow run ID of the triggering run.",
    )
    parser.add_argument(
        "--api-url",
        default=os.environ.get("GITHUB_API_URL") or DEFAULT_API_URL,
        help="GitHub REST API base URL.",
    )
    parser.add_argument(
        "--branch",
        default="main",
        help="Target branch for workflow run queries and Stage B dispatch.",
    )
    parser.add_argument(
        "--dry-run",
        action="store_true",
        help="Evaluate readiness and deduplication without dispatching auto-sync.yml.",
    )
    parser.add_argument(
        "--check-ready-only",
        action="store_true",
        help="Evaluate base-image.yml chain readiness only, emit ready output, and exit 0.",
    )
    args = parser.parse_args(argv)

    repository = args.repository.strip()
    if not REPO_FULL_NAME_RE.fullmatch(repository):
        print(f"ERROR: invalid or missing repository: {repository!r}", file=sys.stderr)
        return 2

    workflow_run_id: int | None = None
    raw_run_id = str(args.workflow_run_id or "").strip()
    if raw_run_id:
        if not raw_run_id.isdigit():
            print(f"ERROR: invalid workflow_run_id: {raw_run_id!r}", file=sys.stderr)
            return 2
        workflow_run_id = int(raw_run_id)

    parsed = parse_display_title(args.display_title)
    if parsed is None or repository_to_domain(parsed.repository) is None:
        if args.check_ready_only:
            result = check_chain_ready(
                repository=repository,
                display_title=args.display_title,
                client=None,
                workflow_run_id=workflow_run_id,
                branch=args.branch,
            )
            print(json.dumps(result, sort_keys=True))
            _write_github_output_ready(bool(result.get("ready")))
            return 0
        result = promote_stage_b(
            repository=repository,
            display_title=args.display_title,
            client=None,
            workflow_run_id=workflow_run_id,
            branch=args.branch,
            dry_run=args.dry_run,
        )
        print(json.dumps(result, sort_keys=True))
        _write_step_summary(result)
        return 0

    token = (os.environ.get("GH_TOKEN") or os.environ.get("GITHUB_TOKEN") or "").strip()
    if not token:
        print("ERROR: missing GH_TOKEN or GITHUB_TOKEN for GitHub API access.", file=sys.stderr)
        return 1

    try:
        client = GitHubClient(token=token, api_url=args.api_url)
        if args.check_ready_only:
            result = check_chain_ready(
                repository=repository,
                display_title=args.display_title,
                client=client,
                workflow_run_id=workflow_run_id,
                branch=args.branch,
            )
        else:
            result = promote_stage_b(
                repository=repository,
                display_title=args.display_title,
                client=client,
                workflow_run_id=workflow_run_id,
                branch=args.branch,
                dry_run=args.dry_run,
            )
    except (GitHubAPIError, ValueError) as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        return 1

    print(json.dumps(result, sort_keys=True))
    if args.check_ready_only:
        _write_github_output_ready(bool(result.get("ready")))
    else:
        _write_step_summary(result)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
