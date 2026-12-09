# hack/check — the repository's gates

Each script here is one single-purpose gate. Its header states what it guards and why, usually
with the measured incident that created it. Nothing here is a framework: the Makefile turns
every top-level `hack/*.sh` into a target, `hack/lint.sh` dispatches the modes, and each checker
owns its own contract.

The docs corpus has a sibling set under `.agents/skills/gpustack-operator-docs/scripts/`
(`check-docs.sh`, `check-specs.sh`, `check-crossrefs.sh`); they ride the same
`make lint docs` mode.

## When the gates run

Three planes trigger them.

**The agent-session hook** (`.agents/hooks/gpustack-operator-lint.sh`, report-only) routes by
what the turn dirtied:

| Dirty shape | Target |
| --- | --- |
| anything non-markdown, or `.auto-sync/` | `make lint` |
| only markdown or `.agents/skills/*.sh` | `make lint agents-shell` |
| markdown, skills, `.opencodereview/rule.json`, site tooling | `make lint docs` |
| Python under `model-transfer/python/` or `engine-sentinel/python/` | `make lint python` |
| the chart or its helm tooling | `make lint chart`; chart generated-file sources also re-run `make generate chart` |

**CI** runs the domain modes on path-filtered pull requests and pushes: `docs.yml` runs
`make lint docs` and `hack/check/autosync-selftest.sh`; `agents-shell.yml` runs
`make lint agents-shell`; `chart.yml` runs `make generate chart` and `make lint chart`, daily
on main as well; `auto-sync.yml` runs the six-domain harness on schedule and dispatch, and its
k8s-deps check invokes `upgrade-compat.sh modules`. No workflow runs the full `make lint`: the
Go lint, review-config, api-descriptions and commit-lint checks run from the hook and by hand.

**By hand**: any script takes the repository root as its only argument. `upgrade-compat.sh`
also runs from the auto-sync harness (`.auto-sync/checks/validate_k8s_deps.sh` invokes its
`modules` mode), and by hand when re-vendoring with `make deps`.

## The checkers

| Script | Guards | Runs from |
| --- | --- | --- |
| `agent-index.py` | the skill and module index behind the site | the site build (`make site`) |
| `agents-shell.sh` | changed `.agents/` shell: syntax and shellcheck | `make lint agents-shell`, full `make lint`, `agents-shell.yml` |
| `api-descriptions.sh` | rendered API descriptions describe fields, not Go | full `make lint` |
| `autosync-selftest.sh` | the auto-sync suite's own validity | `docs.yml` only |
| `chart-tags.sh` | mirrored chart image tags match bundled subchart versions | `make lint chart` |
| `review-config.sh` | the three review-exclusion lists agree | full `make lint` |
| `skills.sh` | the skill contract: frontmatter, invocation policy, exclusion sync, e2e case tables, path citations | `make lint docs` |
| `site-links.py` | internal links on the rendered site | the site build (`make site`) |
| `symbols.sh` | decorative symbols in tracked sources | `make lint agents-shell`, full `make lint` |
| `upgrade-compat.sh` | k8s module versions, staging stamps, patch applicability | auto-sync k8s-deps check; by hand during vendoring |

## Exit codes

0 is clean, 1 is findings, 2 is could-not-run. `agents-shell.sh` and `check-specs.sh` also use
3: the gate stepped aside, with its reason printed (no git base to diff against).
`hack/lint.sh` distinguishes 1 from everything above 1; `docs_lint` counts any non-zero exit
as failed.

## Selftests

`check-docs.sh`, `check-specs.sh`, `skills.sh` and `chart-tags.sh` carry an inlined
`--selftest`: a throwaway tree, a seeded violation, an assertion that the checker names it.
Nothing runs them automatically. Run one by hand after editing its checker — a checker that
has only ever passed is indistinguishable from one that cannot fail.

## Adding a checker

Copy the shape, not the wiring: one contract per script, a header that says what and why, the
exit-code convention above, an inlined selftest, then one line in `hack/lint.sh` -- the only
wiring a checker needs; the Makefile's auto-targets cover top-level `hack/*.sh` alone, so a
checker under `hack/check/` is never a target by itself. Keep the boundary: a check that needs only grep belongs here; a
check that needs a parser belongs in the Go test suite, where the types and the test runner
already exist.
