#!/usr/bin/env bash
# check-specs.sh — the spec contract for this repository.
#
# check-docs.sh covers the pages under docs/. Nothing read specs/ at all, which is how a spec
# reached main carrying a draft-only Status word and how four Verify commands came to name tests
# that no longer exist. Both are the same shape: a convention that was written down, and nothing
# in the room when it was broken.
#
# Fails on:
#   1. line 3 of a spec is not "Status: <word>", or the word is not one this repository uses;
#      `Specified` is rejected by name, since it is legal on a branch and wrong on main;
#   2. a spec whose Status is not `Shipped` and which states no release condition under it. A spec
#      reaches main through a pull request, and a pull request may not be opened until the spec
#      reads `Shipped` — so anything else on main is a promise, and a promise needs its condition
#      written where a reader will meet it;
#   3. a `go test ... -run` command in the markdown corpus whose pattern selects no test in the
#      packages that command names. `go test` exits 0 when -run matches nothing, so such a line is
#      a permanently green re-validation path and is indistinguishable from one that works.
#      A command carrying two `-run` flags is reported separately, because only the last one is in
#      force and the packages after the first flag are never tested -- a different fix.
#
#   4. a specification naming another specification by file name -- the repository's own
#      `<date>-<slug>.md` shape -- where no such file is under specs/. A specification that leaves
#      the tree takes every pointer to it with it, and nothing else reads specs/ closely enough to
#      notice: the docs gate resolves links but does not cover specs/, and rule 3 reads only
#      commands. Measured when a bug fix's specification was moved out: eight markers in two
#      shipped specifications went on naming it, and all three gates stayed green.
#
#   5. a task left unticked in a Shipped spec whose block says nothing about why. The box and the
#      history then disagree, and completed work reads as outstanding -- measured when two shipped
#      specifications reached main with every one of their tasks unticked although every task had
#      landed, and a reader was the only thing that caught it. The legal shapes are a written
#      deferral in the task's own block ('tracked as', 'routed to', 'left unticked', 'deferred',
#      'moved to', 'parked', 'NOT DONE'), or a 'Blocked by:' naming an external blocker -- a list
#      of the plan's own tasks is its ordering, not a deferral, and 'None' or a dash says nothing.
#
#   6. a specification added since the base that docs/README.md does not index and
#      SPEC_INDEX_EXEMPTS does not excuse. The module map is where a reader meets a specification,
#      and a specification can reach the tree without it: measured when
#      specs/2026-12-08-forger-measurement-fidelity-and-fusion-hooks.md merged with no page in
#      docs/ referencing it, while its three sibling forger specifications were indexed, and every
#      gate stayed green. The base is AGENTS_SHELL_BASE when that names a commit and HEAD
#      otherwise, so the window is the pull request in CI and the uncommitted work of a local
#      turn; arrivals still untracked are checkable without any base. Only arrivals are held to
#      this: the module map is a routing table, not an exhaustive registry, and at the time this
#      rule was written 33 of 95 specs on record were unindexed by curation -- every spec the base
#      already carries is grandfathered and never flagged.
#
# Rule 3 reads the whole markdown corpus, not just specs/: the construct is a command someone
# re-runs, and it goes stale wherever it is written.
#
# Rule 4 is deliberately NOT "every path a specification names must resolve". Measured on this
# corpus, 51 of the paths named do not exist, and only a handful are defects: 22 belong to other
# projects (Kueue, Helm, Kubernetes, Mooncake) and 29 are historical records naming a file that
# existed when the specification was written, which is what a historical record is for. The
# `<date>-<slug>.md` shape is narrow because its value domain is enumerable from this repository's
# own naming convention, while "any path" would have to be the file system.
#
# Rule 3 has ONE escape: the upper-case phrase "NOT RE-RUNNABLE" within twelve lines below the
# command. Issue 179 asks for exactly that where the test is gone and nothing replaced it, since
# deleting the line would delete the coverage claim with it. Every exemption is printed and counted
# in the summary -- an escape nobody can see is how a gate stops being one.
#
# Usage: bash .claude/skills/gpustack-operator-docs/scripts/check-specs.sh [--selftest] [repo-root]
#
# --selftest builds throwaway git trees, seeds each shape of the added-spec index rule, and
# asserts the verdict and the report. It reads none of the repository's own content.
#
# Exit codes, the agents-shell convention: 0 nothing to report; 1 findings; 2 could not run --
# AGENTS_SHELL_BASE is set and this tree resolves it to no commit, so the added-spec window is
# unknown; 3 skipped -- no base is resolvable and no untracked spec exists to check, so rule 6
# judged nothing. Findings outrank both: a run with problems exits 1 and prints the rule 6 state
# beside them. 2 and 3 print their reason, and neither is a pass.
set -euo pipefail

SELFTEST=0
ROOT=""
for arg in "$@"; do
  case "$arg" in
    --selftest) SELFTEST=1 ;;
    -*) echo "unknown flag: $arg" >&2; exit 2 ;;
    *) ROOT="$arg" ;;
  esac
done
[ -n "$ROOT" ] || ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd)"
cd "$ROOT"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

errors=0
err() { printf '  %s\n' "$*"; errors=$((errors + 1)); }

SPECS=""
if [ -d specs ]; then
  SPECS=$(find specs -name '*.md' | sort)
fi
# Rule 3's corpus. Everything a reader might copy a command out of.
CORPUS="README.md
AGENTS.md
$SPECS"
for d in docs .claude/skills; do
  if [ -d "$d" ]; then
    CORPUS="$CORPUS
$(find "$d" -name '*.md' | sort)"
  fi
done

# The words this repository uses on a spec's Status line. `Specified` is deliberately absent and
# deliberately named in the message below: it is the word a draft carries on a branch, and its
# failure mode is that it is legal there and says nothing on main.
STATUS_WORDS='Shipped Building Planned Built'

# --- 6. the added-spec index rule's exemption list ----------------------------
# One line per entry, "<file>|<reason>". A spec that arrives new is held to the module map, and an
# entry here is the written reason one particular arrival does not have to be. The list starts
# empty; rule 6 below reads it, and every applied entry is printed -- an exemption nobody can see
# is how a gate stops being one.
SPEC_INDEX_EXEMPTS=''

# exempt_reason <name>: the reason the list carries for <name>, or nothing. The match is on the
# whole name before the pipe, so a file whose name merely contains another entry's name cannot
# borrow its reason.
exempt_reason() {
  local found=""
  while IFS='|' read -r ename ereason; do
    if [ "$ename" = "$1" ]; then
      found="$ereason"
      break
    fi
  done <<EXEMPTS
$SPEC_INDEX_EXEMPTS
EXEMPTS
  printf '%s\n' "$found"
}

# --- selftest: the added-spec index rule on throwaway trees --------------------
# Exercises rule 6 independently of the repository's own content. Each case builds a throwaway
# git tree, seeds it, and runs this script against the tree, asserting the exit code and the
# report: a spec added in the window that nobody indexes, the same shape indexed, a spec the base
# already carried (grandfathered, never flagged), an untracked arrival with and without any base,
# the no-base skip, a base that resolves to no commit, and the exemption lookup itself.
selftest_seed_tree() {
  mkdir -p "$1/docs" "$1/specs"
  printf '# Tree\n' > "$1/README.md"
  printf '# Agents\n' > "$1/AGENTS.md"
  printf '# Docs\n' > "$1/docs/README.md"
}

# A minimal spec rules 1-5 accept, so a case's only report is rule 6's: Shipped on line 3, no
# promise, no task box, and no other specification named by file name.
selftest_seed_spec() {
  printf '# %s\n\nStatus: Shipped\n\nThe body ticks no boxes and names no other specification by file name.\n' "$(basename "$1" .md)" > "$1"
}

selftest_init() {
  git init -q -b main "$1"
  git -C "$1" config user.email selftest@example.invalid
  git -C "$1" config user.name selftest
}

selftest_commit() {
  git -C "$1" add -A
  git -C "$1" commit -q -m "$2"
}

# selftest_run <checker> <tree> <out-file> [base]: one checker run against a throwaway tree, its
# combined output plus an "exit:" line written to the file. An empty base removes AGENTS_SHELL_BASE
# from the environment, the shape of a local turn that set nothing.
selftest_run() {
  local checker="$1" tree="$2" outf="$3" base="${4-}" out rc args=()
  if [ -n "$base" ]; then
    args=("AGENTS_SHELL_BASE=$base")
  else
    args=("-u" "AGENTS_SHELL_BASE")
  fi
  set +e
  out="$(env "${args[@]}" bash "$checker" "$tree" 2>&1)"
  rc=$?
  set -e
  { printf '%s\n' "$out"; printf 'exit: %s\n' "$rc"; } > "$outf"
}

# selftest_expect <label> <want-rc> <want-grep> <refuse-grep> <out-file>: one verdict, one
# report. The greps are fixed strings; empty means unasserted. On failure the label, the
# expectation and the observed report go to stderr, and the case fails the self-test.
selftest_expect() {
  local label="$1" want_rc="$2" want="$3" refuse="$4" outf="$5" rc
  rc="$(sed -n 's/^exit: //p' "$outf")"
  if [ "$rc" != "$want_rc" ]; then
    printf '%s: expected exit %s, got %s\n' "$label" "$want_rc" "$rc" >&2
    sed 's/^/    /' "$outf" >&2
    return 1
  fi
  if [ -n "$want" ] && ! grep -qF -- "$want" "$outf"; then
    printf '%s: the report does not carry %s:\n' "$label" "$want" >&2
    sed 's/^/    /' "$outf" >&2
    return 1
  fi
  if [ -n "$refuse" ] && grep -qF -- "$refuse" "$outf"; then
    printf '%s: the report carries %s and must not:\n' "$label" "$refuse" >&2
    sed 's/^/    /' "$outf" >&2
    return 1
  fi
}

run_selftest() {
  local checker tree base
  checker="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/$(basename "${BASH_SOURCE[0]}")"

  # (a) a spec added in the window with no docs/README.md reference is flagged by name, and the
  # unindexed spec the base already carried is never mentioned -- the grandfathering boundary.
  tree="$WORK/case-flagged"
  selftest_init "$tree"
  selftest_seed_tree "$tree"
  selftest_seed_spec "$tree/specs/2026-08-05-iluvatar-gpu-sliced-injection.md"
  selftest_commit "$tree" base
  base="$(git -C "$tree" rev-parse HEAD)"
  selftest_seed_spec "$tree/specs/2099-01-01-selftest-unindexed.md"
  selftest_commit "$tree" "adds an unindexed spec"
  selftest_run "$checker" "$tree" "$WORK/case-a.out" "$base"
  selftest_expect "case (a) added and unindexed" 1 "2099-01-01-selftest-unindexed.md" "2026-08-05-iluvatar-gpu-sliced-injection.md" "$WORK/case-a.out" || return 1

  # (b) the same arrival, indexed from docs/README.md, passes the whole gate.
  tree="$WORK/case-indexed"
  selftest_init "$tree"
  selftest_seed_tree "$tree"
  printf -- '- Specs: [The selftest arrival](../specs/2099-01-02-selftest-indexed.md)\n' >> "$tree/docs/README.md"
  selftest_commit "$tree" base
  base="$(git -C "$tree" rev-parse HEAD)"
  selftest_seed_spec "$tree/specs/2099-01-02-selftest-indexed.md"
  selftest_commit "$tree" "adds an indexed spec"
  selftest_run "$checker" "$tree" "$WORK/case-b.out" "$base"
  selftest_expect "case (b) added and indexed" 0 "OK:" "" "$WORK/case-b.out" || return 1
  grep -qF "added since" "$WORK/case-b.out" || {
    printf 'case (b): the OK summary does not count the window:\n' >&2
    sed 's/^/    /' "$WORK/case-b.out" >&2
    return 1
  }

  # (d1) an untracked arrival under a base, with AGENTS_SHELL_BASE unset: the local-hook shape.
  # HEAD falls back as the base and the untracked file is still caught.
  tree="$WORK/case-untracked"
  selftest_init "$tree"
  selftest_seed_tree "$tree"
  selftest_commit "$tree" base
  selftest_seed_spec "$tree/specs/2099-01-03-selftest-untracked.md"
  selftest_run "$checker" "$tree" "$WORK/case-d1.out" ""
  selftest_expect "case (d1) untracked without an explicit base" 1 "2099-01-03-selftest-untracked.md" "" "$WORK/case-d1.out" || return 1

  # (d2) an untracked arrival with no base at all: an untracked spec is checkable without one.
  tree="$WORK/case-untracked-nobase"
  selftest_init "$tree"
  selftest_seed_tree "$tree"
  selftest_seed_spec "$tree/specs/2099-01-04-selftest-untracked.md"
  selftest_run "$checker" "$tree" "$WORK/case-d2.out" ""
  selftest_expect "case (d2) untracked with no base at all" 1 "2099-01-04-selftest-untracked.md" "" "$WORK/case-d2.out" || return 1

  # (e) no base is resolvable and no untracked spec exists to check: the skip, its own code.
  tree="$WORK/case-nobase"
  selftest_init "$tree"
  selftest_seed_tree "$tree"
  selftest_run "$checker" "$tree" "$WORK/case-e.out" ""
  selftest_expect "case (e) no base and nothing to check" 3 "SKIPPED" "" "$WORK/case-e.out" || return 1

  # (f) a base that is named but resolves to no commit is a loud stop, never an empty window.
  tree="$WORK/case-badbase"
  selftest_init "$tree"
  selftest_seed_tree "$tree"
  selftest_commit "$tree" base
  selftest_run "$checker" "$tree" "$WORK/case-f.out" "0000000000000000000000000000000000000000"
  selftest_expect "case (f) a base that resolves to no commit" 2 "COULD-NOT-RUN" "" "$WORK/case-f.out" || return 1

  # (g) the exemption lookup, in process: the reason, a second entry, a name that only contains
  # another entry's name, and a name the list does not carry.
  SPEC_INDEX_EXEMPTS='2099-01-05-selftest-exempt.md|merged before the module map carried this module
2099-01-06-selftest-exempt.md|second entry'
  [ "$(exempt_reason 2099-01-05-selftest-exempt.md)" = "merged before the module map carried this module" ] || {
    printf 'case (g): the exemption lookup returned the wrong reason for the first entry\n' >&2
    return 1
  }
  [ "$(exempt_reason 2099-01-06-selftest-exempt.md)" = "second entry" ] || {
    printf 'case (g): the exemption lookup returned the wrong reason for the second entry\n' >&2
    return 1
  }
  [ -z "$(exempt_reason 2099-01-05-selftest-exempt.md.bak)" ] || {
    printf 'case (g): a name that only contains another entry name borrowed its reason\n' >&2
    return 1
  }
  [ -z "$(exempt_reason 2099-01-07-selftest-other.md)" ] || {
    printf 'case (g): a name the list does not carry got a reason\n' >&2
    return 1
  }
  SPEC_INDEX_EXEMPTS=''
}

if [ "$SELFTEST" -eq 1 ]; then
  if run_selftest; then echo "OK: spec checker self-test passed."; exit 0; fi
  echo "FAIL: spec checker self-test failed." >&2
  exit 1
fi

# --- 1, 2. the Status line ---------------------------------------------------
echo "==> spec Status"
for f in $SPECS; do
  # Same guard as the rule 3 loop below, and here it matters more: this loop feeds `$f` straight to
  # `sed`, so a fragment from a split path aborts the whole run under `set -e` with a raw sed error
  # instead of the counted report the other loop produces.
  if [ ! -f "$f" ]; then
    err "specs lists '$f', which is not a file — a path with a space in it splits into fragments and would otherwise abort the run"
    continue
  fi
  line3=$(sed -n '3p' "$f")
  case "$line3" in
    "Status: "*) ;;
    *)
      err "$f:3: line 3 is not a 'Status:' line, it is: ${line3:-<empty>}"
      continue
      ;;
  esac

  # The value is the first word; a Shipped line may carry " — <url>" after it.
  word=$(printf '%s\n' "$line3" | sed -e 's/^Status: *//' -e 's/[ 	].*$//')

  legal=0
  for w in $STATUS_WORDS; do
    [ "$word" = "$w" ] && legal=1
  done
  if [ "$legal" -eq 0 ]; then
    if [ "$word" = "Specified" ]; then
      err "$f:3: Status is 'Specified', the draft-only word. It is legal on a branch and says nothing on main — a reader of main needs to know whether the work is planned, underway or done. Use one of: $STATUS_WORDS"
    else
      err "$f:3: Status is '$word', which is not one of: $STATUS_WORDS"
    fi
    continue
  fi

  # Rule 2. Anything other than Shipped is a promise, and a promise carries its condition.
  #
  # The condition has to have content: a bare "Blocked on:" satisfies a prefix test while saying
  # nothing, which is the thing this rule exists to prevent, so the remainder is checked too.
  if [ "$word" != "Shipped" ]; then
    line4=$(sed -n '4p' "$f")
    condition=$(printf '%s\n' "${line4#Blocked on:}" | tr -d ' \t')
    if [ "$(printf '%s' "$line4" | cut -c1-11)" != "Blocked on:" ] || [ -z "$condition" ]; then
      err "$f:3: Status is '$word', so line 4 must be a 'Blocked on:' block saying what lifts it. A spec only reaches main through a pull request, and the rule is that it reads 'Shipped' before that pull request is opened — so a spec on main that reads anything else is waiting on something, and what it waits on has to be legible without reading the whole document."
    fi
  fi
done

# --- 3. every `go test -run` selects something -------------------------------
echo "==> go test -run patterns"

# dir<TAB>test-name for every top-level test function in this module. Top-level only: -run splits
# its pattern on "/" and matches the first element against these names.
#
# staging/ is excluded because it is not this module: each subtree there is its own go.mod, wired
# in by a replace directive, so `go test ./...` never reaches it. Counting its test names would let
# a pattern that only matches something in staging report as selecting something -- a check that
# passes where the command it stands for runs nothing, which is the defect this rule exists for.
find . -name '*_test.go' -not -path './.git/*' -not -path './staging/*' -exec awk '
  FNR == 1 {
    d = FILENAME
    sub(/\/[^\/]*$/, "", d)
    sub(/^\.\//, "", d)
  }
  /^func (Test|Benchmark|Fuzz|Example)[A-Za-z0-9_]*\(/ {
    n = $2
    sub(/\(.*$/, "", n)
    print d "\t" n
  }
' {} + > "$WORK/index"

read -r -d '' EXTRACT <<'AWKX' || true
function fence_line(l,   n, c) {
  if (l !~ /^ {0,3}(`{3,}|~{3,})/) return ""
  sub(/^ +/, "", l)
  c = substr(l, 1, 1)
  n = 0
  while (substr(l, n + 1, 1) == c) n++
  return c n
}
function fence_closes(marker, open) {
  return substr(marker, 1, 1) == substr(open, 1, 1) && \
         (length(marker) - 1) + 0 >= (length(open) - 1) + 0
}
# How many real `-run` flags a command carries. Only " -run" with a space before it counts, so the
# "-run" inside "re-run e2e case-5" is not one.
function count_run(cmd,   n, s) {
  n = 0
  s = cmd
  while (match(s, / -run[= ]/)) { n++; s = substr(s, RSTART + RLENGTH) }
  return n
}
# Report one command, at the line its text starts on.
function emit(cmd, at,   j, pat, m, pkgs, n, t, k, nrun) {
  if (index(cmd, "go test") == 0) return
  cmd = substr(cmd, index(cmd, "go test"))
  j = index(cmd, " #")
  if (j > 0) cmd = substr(cmd, 1, j - 1)

  nrun = count_run(cmd)
  pat = ""
  if (match(cmd, / -run[= ]*'[^']*'/)) {
    m = substr(cmd, RSTART, RLENGTH)
    sub(/^ -run[= ]*'/, "", m)
    sub(/'$/, "", m)
    pat = m
  } else if (match(cmd, / -run[= ]+[^ ]+/)) {
    m = substr(cmd, RSTART, RLENGTH)
    sub(/^ -run[= ]+/, "", m)
    pat = m
  } else {
    return
  }
  cmd = substr(cmd, 1, RSTART - 1) " " substr(cmd, RSTART + RLENGTH)
  if (pat == "") return

  # Package arguments. Only "./"-relative paths can be resolved against the index built above, so
  # anything else -- a dotted import path like github.com/org/repo/pkg/..., or no package at all --
  # is reported as UNEVALUABLE rather than quietly falling back to "the whole tree". That fallback
  # was a false-green path for exactly the defect this rule exists to catch: a stale test name that
  # happens to exist somewhere else in the repository would have passed.
  pkgs = ""
  unresolvable = 0
  n = split(cmd, t, /[ \t]+/)
  for (k = 1; k <= n; k++) {
    if (substr(t[k], 1, 2) == "./") {
      pkgs = pkgs (pkgs == "" ? "" : " ") t[k]
    } else if (index(t[k], "/") > 0 && substr(t[k], 1, 1) != "-") {
      unresolvable = 1
    }
  }
  if (pkgs == "") unresolvable = 1
  # A sentinel, never an empty field. `read` with a tab IFS treats the tab as IFS WHITESPACE, so it
  # collapses runs and drops empty fields -- an empty pkgs would shift nrun into pkgs and exempt
  # into nrun, silently losing an exemption and hiding a duplicate -run. Emitting a placeholder is
  # what keeps the field count fixed.
  if (pkgs == "") pkgs = "-"

  # The escape, and the only one. A command may name a test that no longer exists when the spec
  # SAYS SO -- issue 179 asks for exactly that where no replacement exists, because deleting the
  # line would delete the coverage claim with it. The marker is the literal upper-case phrase
  # "NOT RE-RUNNABLE" within twelve lines below the command.
  #
  # Upper case on purpose: it cannot be reached by writing ordinary prose, so exempting a command
  # stays a deliberate act. And an exemption is PRINTED and counted, never silent -- an escape
  # nobody can see is how a gate stops being one.
  exempt = 0
  for (k = at; k <= at + 12 && k <= FNR; k++) {
    if (index(lines[k], "NOT RE-RUNNABLE") > 0) exempt = 1
  }
  printf "%d\t%s\t%s\t%d\t%d\t%d\n", at, pat, pkgs, nrun, exempt, unresolvable
}
{ lines[FNR] = $0 }
END {
  for (i = 1; i <= FNR; i++) {
    l = lines[i]
    fl = fence_line(l)
    if (fl != "") {
      if (!fence) { fence = 1; fopen = fl } else if (fence_closes(fl, fopen)) fence = 0
      continue
    }
    # Inside a fenced block the line is the command. Outside it, only what is inside backticks is --
    # prose that merely names the flag, as in "`go test -run` exits 0", is not a command anyone runs.
    if (fence) { emit(l, i); continue }

    rest = l
    # RSTART/RLENGTH are global and emit() runs match() of its own, so this loop's position has to
    # be taken before the call. Reading them after it advances by whatever emit() last matched --
    # which, on a failed match, is RSTART 0 and RLENGTH -1, leaving rest unchanged forever.
    while (match(rest, /`[^`]*`/)) {
      span_at = RSTART
      span_len = RLENGTH
      emit(substr(rest, span_at + 1, span_len - 2), i)
      rest = substr(rest, span_at + span_len)
    }

    # An inline-code span may WRAP, and a Verify line long enough to hold two package arguments is
    # exactly the one that wraps -- so reading one line at a time skips the commands most likely to
    # be wrong. This joins the NEXT line only, and only when what follows the dangling backtick is
    # a command.
    #
    # Deliberately no carried-over "span is open" state. This prose wraps inline code constantly
    # (one spec here has 39 lines with an odd backtick count), so tracking parity across the file
    # mispairs one span and then every span after it -- measured: it silently emptied a whole file.
    # Bounding the join to one line means a stray backtick costs at most one wrong reading.
    k = index(rest, "`")
    if (k > 0 && i < FNR) {
      tail = substr(rest, k + 1)
      if (index(tail, "go test") > 0) {
        nxt = lines[i + 1]
        m = index(nxt, "`")
        emit(tail " " (m > 0 ? substr(nxt, 1, m - 1) : nxt), i)
      }
    }
  }
}
AWKX

# The test names reachable from one `go test` package argument list, one per line. The caller has
# already rejected a list this cannot resolve, so every path here is "./"-relative.
candidates() {
  for p in $1; do
    base="${p#./}"
    case "$base" in
      *"/...")
        base="${base%/...}"
        awk -F'\t' -v b="$base" '$1 == b || index($1, b "/") == 1 { print $2 }' "$WORK/index"
        ;;
      "...")
        cut -f2 "$WORK/index"
        ;;
      *)
        base="${base%/}"
        awk -F'\t' -v b="$base" '$1 == b { print $2 }' "$WORK/index"
        ;;
    esac
  done
}

checked=0
exempted=0
for f in $CORPUS; do
  # A path that matches no file is REPORTED, not skipped. These lists are word-split, so a corpus
  # path containing a space would arrive here as fragments -- and silently skipping them is a way
  # for a file to escape rule 3 with the gate still green.
  if [ ! -f "$f" ]; then
    err "the corpus lists '$f', which is not a file — a path with a space in it splits into fragments and would otherwise be skipped silently"
    continue
  fi
  awk "$EXTRACT" "$f" > "$WORK/cmds"
  while IFS="$(printf '\t')" read -r at pat pkgs nrun exempt unresolvable; do
    [ -n "$pat" ] || continue
    checked=$((checked + 1))
    [ "$pkgs" = "-" ] && pkgs=""

    if [ "${exempt:-0}" -eq 1 ]; then
      printf '  exempt: %s:%s: -run %s is marked NOT RE-RUNNABLE, so it is not required to select anything\n' \
        "$f" "$at" "'$pat'"
      exempted=$((exempted + 1))
      continue
    fi

    # A second -run is a different defect from a -run that selects nothing, and it needs a
    # different fix, so it is reported as itself rather than folded into the message below.
    # Measured on `go test ./pkg/worker/kvcache/ -run LeaderWorkload
    # ./pkg/worker/controllers/worker/ -run KVCacheBackend`: ONE package runs, the second is
    # consumed as an argument to the test binary, and the last -run is the one in force.
    if [ "${nrun:-1}" -gt 1 ]; then
      err "$f:$at: this command carries ${nrun} -run flags. Only the last one is in force, and every package after the first flag is passed to the test binary instead of being tested, so most of what the line names never runs -- and it still exits 0."
      continue
    fi

    if [ "${unresolvable:-0}" -eq 1 ]; then
      err "$f:$at: this command's package arguments cannot be resolved (only ./-relative paths are), so whether -run '$pat' selects anything is unknown. Name the packages as ./-relative paths."
      continue
    fi

    # -run splits on "/" and matches each element against one nesting level; only the first
    # element decides whether any top-level test is selected at all.
    top="${pat%%/*}"
    candidates "$pkgs" | sort -u > "$WORK/names"
    if [ ! -s "$WORK/names" ]; then
      err "$f:$at: 'go test $pkgs' matches no package that has tests, so -run '$pat' can select nothing"
      continue
    fi
    set +e
    grep -cE -- "$top" "$WORK/names" > "$WORK/hits"
    rc=$?
    set -e
    # grep exits 1 for "no match" and 2 or more for a bad pattern. Folding the second into the
    # first would report a pattern this checker cannot parse as a pattern that selects nothing.
    # This check reads the pattern as a POSIX ERE while `go test` reads it as RE2. The two agree on
    # the constructs this corpus uses -- literals and alternation, measured -- but diverge on \b,
    # (?i) and some escapes, so the message says which engine judged it.
    if [ "$rc" -ge 2 ]; then
      err "$f:$at: -run '$pat' is not a pattern this check can evaluate (grep -E, a POSIX ERE, rejected it; go test reads -run as RE2, so hand-check this one)"
      continue
    fi
    if [ "$rc" -eq 1 ]; then
      err "$f:$at: -run '$pat' selects no test in ${pkgs:-the tree}. go test exits 0 having run nothing, so this line reports success either way."
    fi
  done < "$WORK/cmds"
done

# --- 4. a specification named as a file is a file ----------------------------
echo "==> spec-to-spec references"

named=0
for f in $SPECS; do
  if [ ! -f "$f" ]; then
    continue
  fi
  # grep exits 1 on no match, which is the ordinary case here rather than a failure.
  set +e
  grep -noE '[0-9]{4}-[0-9]{2}-[0-9]{2}-[a-z0-9][a-z0-9-]*\.md' "$f" | sort -u -t: -k1,1n > "$WORK/refs"
  set -e
  while IFS=: read -r at ref; do
    if [ -z "$ref" ]; then
      continue
    fi
    named=$((named + 1))
    if [ -f "specs/$ref" ]; then
      continue
    fi
    err "$f:$at: names '$ref', and no such file is under specs/. A reader cannot follow it, and a specification that left the repository leaves every pointer to it behind without anything failing. Name the document without the extension if it is deliberately outside the tree -- the extension is what makes it a path."
  done < "$WORK/refs"
done

# --- 5. an unticked task in a Shipped spec says why ---------------------------
echo "==> unticked tasks in shipped specs"

for f in $SPECS; do
  if [ ! -f "$f" ]; then
    continue
  fi
  word=$(sed -n '3p' "$f" | sed -e 's/^Status: *//' -e 's/[ 	].*$//')
  if [ "$word" != "Shipped" ]; then
    continue
  fi
  # A task's block runs from its "- [ ]" line to the next task line or the next heading. The block
  # must carry its deferral: one of the written phrases, or a "Blocked by:" that names something
  # other than the plan's own task ordering (T-numbers, dashes and "and" are stripped; what
  # remains has to be words). "None", a bare dash, or silence all say nothing.
  awk '
    function flush(   v, t) {
      if (!open) return
      open = 0
      if (block ~ /[Tt]racked as/ || block ~ /[Ll]eft unticked/ || block ~ /[Dd]eferred/ || \
          block ~ /[Rr]outed to/ || block ~ /[Mm]oved to/ || block ~ /[Pp]arked/ || \
          index(block, "NOT DONE") > 0) return
      if (match(block, /[Bb]locked by:[^\n]*/)) {
        v = substr(block, RSTART + 11, RLENGTH - 11)
        gsub(/\*\*/, "", v)
        t = v
        gsub(/[Tt][0-9]+/, "", t)
        gsub(/[Aa]nd/, "", t)
        # ASCII punctuation first, dashes as single-char patterns: a bracket holding them next to
        # \t reads \t-<dashbyte> as a range that swallows the alphabet, measured on BSD awk.
        gsub(/[\t ,.;-]/, "", t)
        gsub(/–/, "", t)
        gsub(/—/, "", t)
        if (t != "" && v !~ /^[ \t]*[Nn]one\.?[ \t]*$/) return
      }
      print start
    }
    /^- \[/ {
      flush()
      open = ($0 ~ /^- \[ \] \*\*/)
      start = FNR
      block = $0 "\n"
      next
    }
    /^#/ { flush(); next }
    { if (open) block = block $0 "\n" }
    END { flush() }
  ' "$f" > "$WORK/unticked"
  while IFS= read -r at; do
    if [ -n "$at" ]; then
      err "$f:$at: this task is unticked in a Shipped spec and its block does not say why. If the work landed, tick the box; if it did not, the block must carry the deferral in words ('tracked as', 'routed to', 'left unticked', 'deferred', 'moved to', 'parked', 'NOT DONE') or a 'Blocked by:' naming an external blocker — a list of the plan's own tasks is its ordering, not a deferral. Unticked and silent is how completed work reads as outstanding."
    fi
  done < "$WORK/unticked"
done

# --- 6. a spec added since the base is indexed from docs/README.md -------------
echo "==> specs added since the base are indexed"

# The window resolves the way agents-shell.sh resolves its base: AGENTS_SHELL_BASE names the base
# commit in CI -- the pull request's base -- and a local turn falls back to HEAD, so the window
# there is the uncommitted work. A base that is named but resolves to no commit is a loud stop,
# never an empty window: a silently empty window is the vacuous green this file exists to prevent.
base_state=resolved
SPECS_BASE=""
if [ -n "${AGENTS_SHELL_BASE:-}" ]; then
  if git cat-file -e "${AGENTS_SHELL_BASE}^{commit}" 2>/dev/null; then
    SPECS_BASE="$AGENTS_SHELL_BASE"
  else
    base_state=bad
  fi
elif ! git rev-parse -q --verify HEAD >/dev/null 2>&1; then
  base_state=none
else
  SPECS_BASE=HEAD
fi

added="$WORK/added"
: > "$added"
if [ "$base_state" = resolved ]; then
  # Added in the window. git diff against one commit reads the working tree, so this covers
  # commits and staged arrivals; a file added and then deleted before this run is not listed, and
  # there is nothing left to index.
  git diff --name-only --diff-filter=A "$SPECS_BASE" -- specs 2>/dev/null | grep -E '\.md$' >> "$added" || true
fi
# Untracked arrivals, read as NUL-terminated records the way agents-shell.sh reads its local mode,
# so a path with a space in it stays one record. These are checkable without any base, which is
# the shape of a local turn that just created a spec and has committed nothing.
while IFS= read -r -d '' record; do
  case "$record" in '??'*) ;; *) continue ;; esac
  f="${record:3}"
  case "$f" in specs/*.md) printf '%s\n' "$f" >> "$added" ;; esac
done < <(git status --porcelain -z --untracked-files=all 2>/dev/null)
sort -u -o "$added" "$added"

window="$SPECS_BASE"
[ -n "$window" ] || window="the working tree"
arrival="added since $window"
[ "$base_state" = resolved ] || arrival="untracked, with no resolvable base"

added_n=0
exempt_n=0
while IFS= read -r f; do
  [ -n "$f" ] || continue
  [ -f "$f" ] || continue
  added_n=$((added_n + 1))
  name="${f#specs/}"
  reason="$(exempt_reason "$name")"
  if [ -n "$reason" ]; then
    printf '  exempt: %s is on the rule 6 exemption list: %s\n' "$name" "$reason"
    exempt_n=$((exempt_n + 1))
    continue
  fi
  # The module map indexes a spec through its file name, in ../specs/<name>.md links, so a bare
  # name match is the same match a reader follows.
  if [ -f docs/README.md ] && grep -qF -- "$name" docs/README.md; then
    continue
  fi
  err "$f: $arrival, and docs/README.md does not index it. The module map is where a reader meets a specification, and a spec that arrives without an index line is discoverable by nobody but grep -- measured when specs/2026-12-08-forger-measurement-fidelity-and-fusion-hooks.md merged with no page in docs/ referencing it, while its three sibling forger specifications were indexed, and every gate stayed green. Index it from docs/README.md, or list it in SPEC_INDEX_EXEMPTS with the reason it stays unindexed."
done < "$added"

echo
if [ "$base_state" = bad ]; then
  echo "COULD-NOT-RUN: AGENTS_SHELL_BASE is '${AGENTS_SHELL_BASE}', which this tree resolves to no commit, so the added-spec window is unknown."
fi
if [ "$errors" -gt 0 ]; then
  echo "FAIL: $errors problem(s)."
  exit 1
fi
if [ "$base_state" = bad ]; then
  exit 2
fi
if [ "$base_state" = none ] && [ "$added_n" -eq 0 ]; then
  echo "SKIPPED: no base to diff against (AGENTS_SHELL_BASE is unset and HEAD does not resolve) and no untracked spec under specs/, so the added-spec index rule judged nothing."
  exit 3
fi
window_note="$added_n spec(s) added since $window, of which $exempt_n exempt and the rest referenced from docs/README.md"
[ "$base_state" = resolved ] || window_note="$added_n untracked spec(s) with no resolvable base, of which $exempt_n exempt and the rest referenced from docs/README.md"
printf 'OK: %s specs checked; %s "go test -run" command(s) matched against %s top-level test names,\n    of which %s are exempt as NOT RE-RUNNABLE and were not required to select anything;\n    %s spec-to-spec file reference(s) resolved;\n    %s.\n' \
  "$(printf '%s\n' "$SPECS" | awk 'NF { n++ } END { print n + 0 }')" \
  "$checked" \
  "$(cut -f2 "$WORK/index" | sort -u | wc -l | tr -d ' ')" \
  "$exempted" \
  "$named" \
  "$window_note"
