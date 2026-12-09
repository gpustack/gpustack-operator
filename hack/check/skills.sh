#!/usr/bin/env bash
# hack/check/skills.sh -- the contract every in-project skill under .agents/skills/ must satisfy.
#
# The assertions below are here because nothing else asserts them and they all fail silently.
#
# FRONTMATTER. A skill's name and description are the only part a host loads before the skill is
# invoked, so they are what a session pays for on every turn. A description that grows past the
# host's listing budget is truncated with no error and the tail simply never reaches the model --
# that already happened here and cost half of one skill's discovery text. An unknown key is
# rejected rather than ignored: the hosts disagree about which keys they read, and a key only one
# of them honours is a rule that fires on one machine and not another.
#
# INVOCATION POLICY. `disable-model-invocation: true` makes a skill explicit-only in Claude and
# Kimi. Codex ignores that key: a skill carrying only it still appears in the catalog, with no
# diagnostic on stderr, so nothing signals that the freeze did not take. Codex takes the policy
# from agents/openai.yaml instead -- a skill carrying only that file is absent from the catalog and
# still runs under `$name`. Both files are therefore required, and both are asserted here, or the
# skill is frozen on two hosts and auto-invoked on the third. Freezing also removes the skill's
# description from what a host loads, so AGENTS.md carries the trigger instead: a frozen skill with
# no trigger row is one the model can no longer learn exists, and nothing about that looks broken.
#
# EXCLUSION LISTS. Three reviewers read three different files, and only .opencodereview/rule.json
# is machine-parsed; the other two are prose a human wrote. Every path rule.json excludes must be
# named in both, so a path added to one does not quietly stay reviewable in the others. The check
# is single-directional -- rule.json owns the list, the prose must mention it -- because the prose
# legitimately says more than the list does.
#
# That list is also required to stay sorted. Order carries no meaning in "exclude" -- a path is
# dropped if it matches any entry -- so sorting costs nothing and is what makes an addition, and a
# duplicate, visible in a diff. This applies to "exclude" alone: entries in "rules" are evaluated
# in declaration order and the first matching path wins, so sorting that array would silently
# repoint files at a different prompt.
#
# E2E CASE CONTIGUITY AND INDEX SYNC. The E2E suites keep numbered scripts under cases/ and a
# matching `## Cases` table in SKILL.md. Numbering gaps, non-1 starts, non-executable scripts,
# stale table rows, unindexed scripts, or out-of-order rows silently break discovery and audit
# tooling, so both disk contiguity (1..N) and 1-to-1 SKILL.md table alignment are enforced here.
#
# PATH CITATIONS. A skill cites repository paths as evidence for its own instructions, and a
# citation naming a path that does not exist fails silently -- the release skill cited
# `pack/utils.mk`, a file this repository never had, and nothing reported it. Every backtick span
# and markdown link target shaped like a repository path must resolve: relative paths against the
# skill's own directory first, then the repository root; `../` paths against the skill directory
# alone. Globs and {a,b} braces expand, so a citation matching nothing is dangling too. Shapes
# that only look like paths are never flagged -- URLs, absolute and <placeholder> paths, a/ and
# b/ diff prefixes, k8s namespace/name pairs, .claude/ state, domain-prefixed module-cache paths
# such as sigs.k8s.io/kueue@<version>/pkg/..., and first segments that name nothing in the repo
# or the skill -- because a gate that cries wolf on model ids and image refs is a gate that gets
# silenced. A trailing-slash citation must resolve to an existing directory, exactly as a file
# citation must. The only quiet tails are the workflow-output list the script carries and paths
# the repo keeps out of git, which are never expected in a checkout. `bash hack/check/skills.sh
# --selftest` exercises this assertion on a throwaway tree.
#
# EXIT: 0 nothing found, 1 findings reported, 2 the check could not run (its own diagnostic).

set -o pipefail

SELFTEST=0
ROOT_DIR=""
for arg in "$@"; do
  case "${arg}" in
  --selftest) SELFTEST=1 ;;
  -*) printf 'check/skills: cannot run: unknown flag %s\n' "${arg}" >&2; exit 2 ;;
  *) ROOT_DIR="${arg}" ;;
  esac
done
if [[ -z "${ROOT_DIR}" ]]; then
  ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
fi
SKILLS_DIR="${ROOT_DIR}/.agents/skills"
RULE_JSON="${ROOT_DIR}/.opencodereview/rule.json"
COPILOT_MD="${ROOT_DIR}/.github/copilot-instructions.md"
REVIEW_MD="${SKILLS_DIR}/gpustack-operator-code-review/SKILL.md"
AGENTS_MD="${ROOT_DIR}/AGENTS.md"

# Every host truncates the catalog listing, and each picks its own limit: measured at 1536 characters
# on Claude Code 2.1.261, 1024 on codex-cli 0.154.0, and 247 on Kimi Code 0.42.0. The cap is the
# tightest of the three, because a description that fits only the widest host is silently cut on the
# other two -- that already happened here and cost one skill half its discovery text. The longest
# description in the tree sits at 240 under this cap.
DESC_MAX=247

ALLOWED_KEYS="name description allowed-tools disable-model-invocation license compatibility metadata"

# Directory tails a workflow writes at run time, cited before the first run creates them:
# generate_priors writes gen/priors/snapshots/ and the priors skill cites it. The directory
# stays out of git without a .gitignore entry, so the ignore rule cannot carry it. Entries are
# repository-relative, as cited.
WORKFLOW_OUTPUT_DIRS=(gen/priors/snapshots/)

findings=0
report() {
  printf 'check/skills: %s\n' "$1" >&2
  findings=$((findings + 1))
}
cannot_run() {
  printf 'check/skills: cannot run: %s\n' "$1" >&2
  exit 2
}

[[ -d "${SKILLS_DIR}" ]] || cannot_run "no skills directory at ${SKILLS_DIR}"

# --- path citations: helpers ------------------------------------------------------------------

# Citations are backtick spans and markdown link targets shaped like repository paths. Every kept
# candidate must resolve: relative paths against the skill directory first, then the repository
# root; `../` paths against the skill directory alone. The helpers below pre-vet every pattern
# (no whitespace, no shell metacharacters), so the unquoted expansions are intentional and safe.
CIT_KEYS=()
CIT_VALS=()
CIT_LISTING=""
CIT_ISSUES=""

# shellcheck disable=SC2317 # reached through the EXIT trap
cleanup_citations() {
  if [[ -n "${CIT_LISTING}" ]]; then
    rm -f "${CIT_LISTING}"
  fi
  if [[ -n "${CIT_ISSUES}" ]]; then
    rm -f "${CIT_ISSUES}"
  fi
}
trap cleanup_citations EXIT

# glob_to_ere <pattern>: an ERE body matching what the glob matches, with ** crossing any number
# of segments. Bash without globstar reads ** as one level, so ** patterns are matched against a
# find listing instead of being globbed.
glob_to_ere() {
  local e="${1%/}"
  e="${e//\*\*/$'\001'}"
  e="${e//\*/$'\002'}"
  e="$(printf '%s' "${e}" | sed -e 's/[][\\.^$+?{}()|]/\\&/g')"
  e="${e//$'\001'/.*}"
  e="${e//$'\002'/$'[^/]*'}"
  printf '%s\n' "${e}"
}

# count_hits <base> <pattern>: sets CIT_N to how many paths under base match the pattern. The
# result is returned in a global, never printed: command substitution would run this helper in a
# subshell and neither the memo nor the listing below would survive a call. Only ** patterns are
# memoized, because they are the only resolutions that cost a listing scan.
CIT_N=0
count_hits() {
  local base="$1" pat="$2" key i f n=""
  if [[ "${pat}" == *'**'* ]]; then
    key="${base}::${pat}"
    for i in "${!CIT_KEYS[@]}"; do
      if [[ "${CIT_KEYS[i]}" == "${key}" ]]; then
        n="${CIT_VALS[i]}"
        break
      fi
    done
  fi
  if [[ -z "${n}" ]]; then
    shopt -s nullglob
    n=0
    if [[ "${pat}" != *'**'* ]]; then
      # shellcheck disable=SC2086 # the unquoted pattern is the point
      for f in "${base}"/${pat}; do
        if [[ ! -e "${f}" && ! -L "${f}" ]]; then
          continue # a word with no glob characters is its own literal path, which may not exist
        fi
        n=$((n + 1))
      done
    elif [[ "${base}" == "${ROOT_DIR}" ]]; then
      if [[ -z "${CIT_LISTING}" ]]; then
        CIT_LISTING="$(mktemp "${TMPDIR:-/tmp}/skills-find.XXXXXX")"
        (cd "${ROOT_DIR}" && find . -name .git -prune -o -print 2>/dev/null) >"${CIT_LISTING}"
      fi
      n="$(grep -cE "^\./$(glob_to_ere "${pat}")$" "${CIT_LISTING}")"
    else
      n="$(cd "${base}" 2>/dev/null && find . -name .git -prune -o -print 2>/dev/null |
        grep -cE "^\./$(glob_to_ere "${pat}")$")"
    fi
    shopt -u nullglob
    if [[ "${pat}" == *'**'* ]]; then
      CIT_KEYS+=("${key}")
      CIT_VALS+=("${n}")
    fi
  fi
  CIT_N="${n}"
}

# expand_braces <pattern>: one level of {a,b} brace expansion, empty variants included.
expand_braces() {
  local s="$1"
  if [[ "${s}" != *\{* || "${s}" != *\}* ]]; then
    printf '%s\n' "${s}"
    return 0
  fi
  local pre rest group post
  pre="${s%%\{*}"
  rest="${s#*\{}"
  group="${rest%%\}*}"
  post="${rest#*\}}"
  if [[ "${group}" == *'{'* ]]; then
    printf '%s\n' "${s}" # nested braces are not a citation shape
    return 0
  fi
  local -a variants=()
  local v
  IFS=',' read -r -a variants <<<"${group}"
  for v in "${variants[@]}"; do
    expand_braces "${pre}${v}${post}"
  done
}

# extract_citation_candidates <skill-md>: prints "<line-number><TAB><candidate>" for every
# backtick span and markdown link target on the page. Anchors are stripped here, and anything
# holding whitespace is dropped here: a span with spaces is a command line or a prose range,
# never a path citation.
extract_citation_candidates() {
  awk '
    function emit(cand) {
      sub(/#.*/, "", cand)
      if (cand == "" || cand ~ /[[:space:]]/) return
      printf "%d\t%s\n", FNR, cand
    }
    {
      s = $0
      while (match(s, /`[^`]+`/)) {
        emit(substr(s, RSTART + 1, RLENGTH - 2))
        s = substr(s, RSTART + RLENGTH)
      }
      s = $0
      while (match(s, /\]\([^)]*\)/)) {
        emit(substr(s, RSTART + 2, RLENGTH - 3))
        s = substr(s, RSTART + RLENGTH)
      }
    }
  ' "$1"
}

# caps_to_glob <path>: a run of 1-3 uppercase letters is a placeholder (case-N.sh) and becomes a
# single-level wildcard; a longer run is a real name (AGENTS.md, README.md) and stays literal.
caps_to_glob() {
  local s="$1" out="" run="" i c
  for ((i = 0; i < ${#s}; i++)); do
    c="${s:i:1}"
    if [[ "${c}" == [A-Z] ]]; then
      run+="${c}"
    else
      if [[ -n "${run}" ]]; then
        if [[ ${#run} -le 3 ]]; then out+='*'; else out+="${run}"; fi
        run=""
      fi
      out+="${c}"
    fi
  done
  if [[ -n "${run}" ]]; then
    if [[ ${#run} -le 3 ]]; then out+='*'; else out+="${run}"; fi
  fi
  printf '%s\n' "${out}"
}

# process_citation_candidate <line> <candidate> <skill-dir>
# Prints "<line><TAB><candidate>" when the candidate is a repository-path citation that resolves
# to nothing; prints nothing for every shape that is not a citation.
process_citation_candidate() {
  local line="$1" cand="$2" skill_dir="$3"
  local ch pat p n hits first rest last ext exts probe

  # Characters a repository path never carries: placeholders, shell syntax, image refs, prose.
  for ch in '<' '>' '$' '%' '(' ')' '|' ':' ';' '!' '=' '&' '"' '?' "\\" '[' ']'; do
    if [[ "${cand}" == *"${ch}"* ]]; then
      return 0
    fi
  done
  case "${cand}" in
  '/'*) return 0 ;;           # absolute path
  '~'*) return 0 ;;           # home-relative path
  '.claude/'*) return 0 ;;    # session state, not this repository
  'a/'* | 'b/'*) return 0 ;;  # diff hunk prefixes
  esac
  cand="${cand#./}"
  if [[ -z "${cand}" ]]; then
    return 0
  fi
  case "${cand}" in
  *'/'*) ;;
  *) return 0 ;; # a citation is a multi-segment path; single words are prose
  esac

  # A short all-caps run is a placeholder (case-N.sh); it matches any spelling in its place.
  pat="$(caps_to_glob "${cand}")"

  # Resolve: the skill directory first, then the repository root. `../` paths resolve against
  # the skill directory alone.
  hits=0
  while IFS= read -r p; do
    if [[ -z "${p}" ]]; then
      continue
    fi
    count_hits "${skill_dir}" "${p}"
    n="${CIT_N}"
    hits=$((hits + n))
  done < <(expand_braces "${pat}")
  if [[ "${hits}" -eq 0 && "${cand}" != '..'* ]]; then
    while IFS= read -r p; do
      if [[ -z "${p}" ]]; then
        continue
      fi
      count_hits "${ROOT_DIR}" "${p}"
      n="${CIT_N}"
      hits=$((hits + n))
    done < <(expand_braces "${pat}")
  fi
  if [[ "${hits}" -gt 0 ]]; then
    return 0
  fi
  if [[ "${cand}" == '..'* ]]; then
    printf '%s\t%s\n' "${line}" "${cand}"
    return 0
  fi

  # Unresolved. The shapes below only look like paths; none of them is a citation.
  first="${pat%%/*}"
  if [[ "${first}" == *.* && ! -e "${ROOT_DIR}/${first}" ]]; then
    return 0 # domain-prefixed: module cache, image registry, k8s resource
  fi
  if [[ ! -e "${ROOT_DIR}/${first}" && ! -e "${skill_dir}/${first}" ]]; then
    return 0 # the first segment names nothing in the repo or the skill
  fi
  rest="${pat#*/}"
  if [[ "${rest}" != */* && "${pat}" != *'*'* && "${pat}" != *'{'* ]]; then
    if [[ "${first}" =~ ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ &&
      "${rest}" =~ ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ ]]; then
      return 0 # k8s namespace/name, model id, owner/repo
    fi
  fi
  if [[ "${pat}" != */ && "${pat}" != *'*'* ]]; then
    last="${pat##*/}"
    ext="${last##*.}"
    exts=" go md sh mk yaml yml json txt patch py toml mod sum proto conf lock tpl "
    if [[ "${exts}" != *" ${ext} "* ]]; then
      return 0 # no extension a repository file would carry
    fi
  fi
  # A directory a workflow writes at run time is cited before the first run creates it: a tail
  # the list above names, or a tail git keeps out of the checkout. Every other trailing-slash
  # citation must resolve to an existing directory, exactly as a file citation must.
  if [[ "${pat}" == */ && "${pat}" != *'*'* ]]; then
    for probe in "${WORKFLOW_OUTPUT_DIRS[@]}"; do
      if [[ "${pat}" == "${probe}" ]]; then
        return 0
      fi
    done
  fi
  # A path the repository keeps out of git on purpose is not expected to exist in a checkout.
  probe="${pat}"
  probe="${probe//\*/QQ}"
  probe="${probe%/}"
  if git -C "${ROOT_DIR}" check-ignore -q -- "${probe}" 2>/dev/null; then
    return 0
  fi
  printf '%s\t%s\n' "${line}" "${cand}"
}

# citation_issues <skill-md> <skill-dir>
# Prints one "<line-number><TAB><cited-path>" line per dangling citation. Candidates are fed
# through a temp file rather than a pipe so the resolution memo below survives across skills.
citation_issues() {
  local skill_md="$1" skill_dir="$2" rec line cand key skip i tmp
  local -a seen_keys=()
  tmp="$(mktemp "${TMPDIR:-/tmp}/skills-cand.XXXXXX")"
  extract_citation_candidates "${skill_md}" >"${tmp}"
  while IFS= read -r rec; do
    if [[ -z "${rec}" ]]; then
      continue
    fi
    line="${rec%%$'\t'*}"
    cand="${rec#*$'\t'}"
    key="${line}"$'\t'"${cand}"
    skip=0
    for i in "${!seen_keys[@]}"; do
      if [[ "${seen_keys[i]}" == "${key}" ]]; then
        skip=1
        break
      fi
    done
    if [[ ${skip} -eq 1 ]]; then
      continue
    fi
    seen_keys+=("${key}")
    process_citation_candidate "${line}" "${cand}" "${skill_dir}"
  done <"${tmp}"
  rm -f "${tmp}"
}

# Exercise the citation assertion on a throwaway tree, independent of this repository's content.
run_selftest() {
  local work out rc=0 quiet
  work="$(mktemp -d "${TMPDIR:-/tmp}/skills-selftest.XXXXXX")"
  ROOT_DIR="${work}/repo"
  local skill_dir="${ROOT_DIR}/.agents/skills/selftest-skill"
  mkdir -p "${skill_dir}/scripts" "${skill_dir}/cases" \
    "${ROOT_DIR}/.agents" "${ROOT_DIR}/pack" "${ROOT_DIR}/docs" "${ROOT_DIR}/pkg" \
    "${ROOT_DIR}/gen/priors"
  git -C "${ROOT_DIR}" init -q
  : > "${ROOT_DIR}/pack/real.mk"
  : > "${ROOT_DIR}/docs/guide.md"
  : > "${ROOT_DIR}/pkg/a.go"
  : > "${ROOT_DIR}/pkg/b.go"
  : > "${ROOT_DIR}/.agents/AGENTS.md"
  : > "${skill_dir}/scripts/helper.sh"
  : > "${skill_dir}/cases/case-1.sh"
  printf 'docs/reports\n' > "${ROOT_DIR}/.gitignore"
  cat > "${skill_dir}/SKILL.md" <<'FIXTURE'
---
name: selftest-skill
description: throwaway fixture for the citation assertion.
disable-model-invocation: true
---

Dangling citations: `pack/utils.mk`, `docs/gone.md`, and `docs/gone-dir/` must all be named.
Resolved: `pack/real.mk`, `docs/guide.md`, `scripts/helper.sh`, `../../AGENTS.md`,
`cases/case-N.sh`, `pkg/{a,b}.go`, `gen/priors/snapshots/` (workflow output), and
`docs/reports/` (gitignored) stay quiet.
Shapes that are not citations: `sigs.k8s.io/kueue@v0.18.11/pkg/features/kube_features.go`,
`pack/<name>/Dockerfile`, `/etc/gpustack/lib/engine-sentinel`, `.claude/reports/run.md`,
`default/bench-driver`, `Qwen/Qwen3-32B`, `gpustack/gpustack-operator:dev`, `req/s`.
[an anchor](docs/guide.md#section) and a command (`go run ./gen/priors`) also stay quiet.
FIXTURE
  out="$(citation_issues "${skill_dir}/SKILL.md" "${skill_dir}")"
  rm -rf "${work}"
  if [[ "$(grep -c . <<<"${out}")" -ne 3 ]]; then
    printf 'selftest: expected exactly 3 dangling citations, got %s:\n%s\n' \
      "$(grep -c . <<<"${out}")" "${out}" >&2
    return 1
  fi
  if ! awk -F'\t' '$2 == "pack/utils.mk"' <<<"${out}" | grep -q .; then
    printf 'selftest: pack/utils.mk was not reported\n' >&2
    rc=1
  fi
  if ! awk -F'\t' '$2 == "docs/gone.md"' <<<"${out}" | grep -q .; then
    printf 'selftest: docs/gone.md was not reported\n' >&2
    rc=1
  fi
  if ! awk -F'\t' '$2 == "docs/gone-dir/"' <<<"${out}" | grep -q .; then
    printf 'selftest: docs/gone-dir/ was not reported\n' >&2
    rc=1
  fi
  for quiet in 'pack/real.mk' 'docs/guide.md' 'scripts/helper.sh' '../../AGENTS.md' \
    'cases/case-N.sh' 'pkg/{a,b}.go' 'gen/priors/snapshots/' 'docs/reports/' \
    'kube_features.go' '<name>' 'engine-sentinel' '.claude/reports' 'bench-driver' \
    'Qwen' ':dev' 'req/s' 'go run'; do
    if grep -qF -- "${quiet}" <<<"${out}"; then
      printf 'selftest: %s is not a citation and must not be reported\n' "${quiet}" >&2
      rc=1
    fi
  done
  return "${rc}"
}

if [[ ${SELFTEST} -eq 1 ]]; then
  if run_selftest; then
    printf 'OK: skill contract selftest passed.\n'
    exit 0
  fi
  printf 'FAIL: skill contract selftest failed.\n' >&2
  exit 1
fi

# --- frontmatter and invocation policy -------------------------------------------------------

skill_count=0
for skill_md in "${SKILLS_DIR}"/*/SKILL.md; do
  [[ -f "${skill_md}" ]] || continue
  skill_count=$((skill_count + 1))
  dir="$(dirname "${skill_md}")"
  want_name="$(basename "${dir}")"
  rel=".agents/skills/${want_name}/SKILL.md"

  if [[ "$(head -n 1 "${skill_md}")" != "---" ]]; then
    report "${rel}: no frontmatter (line 1 is not '---')"
    continue
  fi

  # The frontmatter block, and only it: everything between the first '---' and the next one. A
  # value may wrap, so a key is a line whose first token ends in ':' at column 0 -- a wrapped
  # continuation is indented and is not mistaken for one.
  #
  # Reading to end-of-file and reading to the closing '---' produce the same lines, so the close is
  # asserted separately. Without it a file that never closes its frontmatter passes: every key is
  # found, and nothing reports that the body was parsed as metadata.
  if ! awk 'NR>1 && /^---$/{found=1; exit} END{exit !found}' "${skill_md}"; then
    report "${rel}: frontmatter never closes -- no second '---'"
    continue
  fi
  fm="$(awk 'NR==1{next} /^---$/{exit} {print}' "${skill_md}")"
  if [[ -z "${fm}" ]]; then
    report "${rel}: frontmatter is empty"
    continue
  fi

  keys="$(printf '%s\n' "${fm}" | awk -F: '/^[A-Za-z][A-Za-z0-9_-]*:/ {print $1}')"
  for key in ${keys}; do
    case " ${ALLOWED_KEYS} " in
    *" ${key} "*) ;;
    *) report "${rel}: unsupported frontmatter key '${key}' (allowed: ${ALLOWED_KEYS})" ;;
    esac
  done

  name="$(printf '%s\n' "${fm}" | awk -F': *' '/^name:/ {print $2; exit}' | tr -d '"'"'")"
  if [[ "${name}" != "${want_name}" ]]; then
    report "${rel}: name is '${name}' but its directory is '${want_name}'"
  fi
  if ! [[ "${name}" =~ ^[a-z0-9]+(-[a-z0-9]+)*$ ]]; then
    report "${rel}: name '${name}' is not lowercase kebab-case"
  fi

  # Strip the surrounding YAML quotes before measuring: the cap is on the value a host renders, and
  # counting the delimiters would reject a description two characters shorter than the real limit.
  desc="$(printf '%s\n' "${fm}" | awk '/^description:/{sub(/^description: */,""); print; exit}')"
  desc="${desc%\"}"
  desc="${desc#\"}"
  if [[ -z "${desc}" ]]; then
    report "${rel}: no description"
  elif [[ ${#desc} -gt ${DESC_MAX} ]]; then
    report "${rel}: description is ${#desc} characters, over the ${DESC_MAX} cap -- a host truncates the listing silently"
  fi

  frozen="$(printf '%s\n' "${fm}" | awk -F': *' '/^disable-model-invocation:/ {print $2; exit}')"
  openai_yaml="${dir}/agents/openai.yaml"

  # policy_ok <file>: the file is exactly the two-line Codex policy and nothing else. A substring
  # search would accept the same text commented out, or nested under an unrelated key, and either
  # of those leaves the skill auto-invoked on Codex while reading as frozen here.
  policy_ok() {
    [[ "$(awk 'NF' "$1")" == "policy:
  allow_implicit_invocation: false" ]]
  }

  case "${frozen}" in
  "" | false)
    if [[ -f "${openai_yaml}" ]] && policy_ok "${openai_yaml}"; then
      report "${rel}: Codex policy freezes this skill but the frontmatter does not -- it would be explicit-only on Codex and auto-invoked on Claude and Kimi"
    fi
    ;;
  true)
    if [[ ! -f "${openai_yaml}" ]]; then
      report "${rel}: disable-model-invocation is true but agents/openai.yaml is missing -- Codex does not read that key and would still auto-invoke"
    elif ! policy_ok "${openai_yaml}"; then
      report ".agents/skills/${want_name}/agents/openai.yaml: is not exactly 'policy:' / '  allow_implicit_invocation: false'"
    fi
    # The name has to sit in an actual trigger row. Searching the whole file accepts a sentence that
    # mentions the skill while saying nothing about when to offer it -- including one that denies it.
    if [[ -f "${AGENTS_MD}" ]] && ! grep -F -- "${want_name}" "${AGENTS_MD}" | grep -q '→'; then
      report "AGENTS.md: has no '<change> → ${want_name}' row; a frozen skill's description is never loaded, so nothing else would tell the model it exists"
    fi
    ;;
  *)
    report "${rel}: disable-model-invocation is '${frozen}', expected true or false"
    ;;
  esac
done

[[ ${skill_count} -gt 0 ]] || cannot_run "no SKILL.md found under ${SKILLS_DIR}"

# --- path citations ---------------------------------------------------------------------------

# Every skill's SKILL.md may cite repository paths; _e2e-lib is shared case material, not a
# skill, and is skipped whether or not it ever grows a SKILL.md of its own. Findings are read
# back through a file, not a pipe: citation_issues must run in this shell for the resolution
# memo and the path listing to survive across skills.
CIT_ISSUES="$(mktemp "${TMPDIR:-/tmp}/skills-issues.XXXXXX")"
for skill_md in "${SKILLS_DIR}"/*/SKILL.md; do
  if [[ ! -f "${skill_md}" ]]; then
    continue
  fi
  dir="$(dirname "${skill_md}")"
  want_name="$(basename "${dir}")"
  if [[ "${want_name}" == "_e2e-lib" ]]; then
    continue
  fi
  citation_issues "${skill_md}" "${dir}" >"${CIT_ISSUES}"
  while IFS= read -r rec; do
    if [[ -z "${rec}" ]]; then
      continue
    fi
    line="${rec%%$'\t'*}"
    cand="${rec#*$'\t'}"
    report ".agents/skills/${want_name}/SKILL.md:${line}: dangling citation '${cand}' -- the path does not exist"
  done <"${CIT_ISSUES}"
done
rm -f "${CIT_ISSUES}"
CIT_ISSUES=""

# --- exclusion lists --------------------------------------------------------------------------

for f in "${RULE_JSON}" "${COPILOT_MD}" "${REVIEW_MD}" "${AGENTS_MD}"; do
  [[ -f "${f}" ]] || cannot_run "missing ${f}"
done

# The "exclude" array of rule.json, one quoted path per line. An empty read means the extractor
# stopped matching the file's shape, which would make every assertion below vacuously true -- so
# it is an error, not a pass.
# One quoted path per line, and the array must close on a line of its own. The previous version
# stopped at the first line containing ']' without asking whether the bracket was inside a quoted
# glob: a single malformed entry such as "**/*_test.go]" truncated the list silently, and every
# assertion below then passed over the handful of entries that survived. So a line that is not a
# quoted entry is a refusal to run, not a short list.
excludes="$(awk '
  /"exclude"[[:space:]]*:[[:space:]]*\[/                      { inside = 1; next }
  inside && /^[[:space:]]*\][[:space:]]*,?[[:space:]]*$/      { print "__CLOSED__"; exit }
  inside && /^[[:space:]]*"[^"]*"[[:space:]]*,?[[:space:]]*$/ {
      gsub(/^[[:space:]]*"|"[[:space:]]*,?[[:space:]]*$/, ""); print; next
  }
  inside                                                      { print "__MALFORMED__"; exit }
' "${RULE_JSON}")"

case "${excludes}" in
*__MALFORMED__*) cannot_run "${RULE_JSON}: the exclude array holds a line that is not a single quoted path" ;;
*__CLOSED__*) excludes="${excludes%__CLOSED__}"; excludes="${excludes%$'\n'}" ;;
*) cannot_run "${RULE_JSON}: the exclude array never closes; the extractor no longer matches its shape" ;;
esac

if [[ -z "${excludes}" ]]; then
  cannot_run "read no exclude entries from ${RULE_JSON}"
fi

if [[ "${excludes}" != "$(LC_ALL=C sort <<<"${excludes}")" ]]; then
  report ".opencodereview/rule.json: the exclude list is not sorted (LC_ALL=C)"
fi

# Reduce a glob to the literal a human would write in prose, KEEPING the trailing slash of a
# directory. Dropping it is what made this assertion vacuous: "gen/**" reduced to "gen", which
# occurs inside "**/generated.*", so the rule passed with every literal mention of gen/ deleted
# from both files. "gen/" occurs in neither.
while IFS= read -r glob; do
  needle="${glob}"
  needle="${needle%\*\*/\*.go}"
  needle="${needle%\*\*}"
  needle="${needle#\*\*/}"
  needle="${needle#\*}"
  needle="${needle%\*}"
  [[ -n "${needle}" ]] || continue
  grep -qF -- "${needle}" "${REVIEW_MD}" ||
    report ".agents/skills/gpustack-operator-code-review/SKILL.md: does not name '${needle}', excluded by .opencodereview/rule.json"
done <<<"${excludes}"

# copilot-instructions.md states the list verbatim rather than in prose, so it gets the stronger
# assertion: the two lists must be equal, in order. "Is this path mentioned somewhere in the file"
# is not enough there -- four of these globs reduce to a literal (`_test.go`, `generated.`) that the
# document's other sections already contain, so their mention would be satisfied by a sentence that
# has nothing to do with the exclusion list.
mirrored="$(awk '
  /^## Out of scope/      { inside = 1; next }
  inside && /^## /        { exit }
  inside && /^- `.*`$/    { gsub(/^- `|`$/, ""); print }
' "${COPILOT_MD}")"

if [[ "${mirrored}" != "${excludes}" ]]; then
  report ".github/copilot-instructions.md: its Out-of-scope list is not the exclude list of .opencodereview/rule.json, verbatim and in the same order"
  diff <(printf '%s\n' "${excludes}") <(printf '%s\n' "${mirrored}") |
    sed 's/^/check\/skills:   /' >&2
fi

# --- E2E case contiguity and SKILL.md index sync ---------------------------------------------

# check_contiguous_cases <skill-name> <prefix> <required>
# Verifies that .agents/skills/<skill-name>/cases/<prefix>-*.sh are strictly contiguous 1..N,
# executable, and mirrored 1-to-1 in ascending order in SKILL.md's `## Cases` table.
check_contiguous_cases() {
  local skill_name="$1"
  local prefix="$2"
  local required="$3"
  local skill_dir="${SKILLS_DIR}/${skill_name}"
  local skill_md="${skill_dir}/SKILL.md"
  local cases_dir="${skill_dir}/cases"
  local rel_md=".agents/skills/${skill_name}/SKILL.md"
  local rel_cases=".agents/skills/${skill_name}/cases"

  if [[ "${required}" != "true" && ! -d "${cases_dir}" ]]; then
    return 0
  fi

  [[ -f "${skill_md}" ]] || cannot_run "missing ${skill_md}"
  if [[ ! -d "${cases_dir}" ]]; then
    report "${rel_cases}: cases directory is missing"
    return 0
  fi

  local valid_re="^${prefix}-([1-9][0-9]*)\.sh$"
  local f base
  local disk_nums=()
  local any_files=0

  for f in "${cases_dir}/${prefix}-"*.sh; do
    [[ -e "${f}" ]] || continue
    any_files=1
    base="$(basename "${f}")"
    if [[ "${base}" =~ ${valid_re} ]]; then
      disk_nums+=("${BASH_REMATCH[1]}")
    else
      report "${rel_cases}/${base}: invalid ${prefix} filename (expected ${prefix}-<N>.sh with positive integer N and no leading zero)"
    fi
    if [[ ! -x "${f}" ]]; then
      report "${rel_cases}/${base}: script is not executable (chmod +x)"
    fi
  done

  if [[ ${any_files} -eq 0 || ${#disk_nums[@]} -eq 0 ]]; then
    report "${rel_cases}: no valid ${prefix}-<N>.sh scripts found"
    return 0
  fi

  local sorted_nums=""
  sorted_nums="$(printf '%s\n' "${disk_nums[@]}" | sort -n)"

  local first_num="" prev_num="" cur_num="" g
  local disk_list=""
  while IFS= read -r cur_num; do
    [[ -n "${cur_num}" ]] || continue
    if [[ -z "${first_num}" ]]; then
      first_num="${cur_num}"
      if [[ "${first_num}" -ne 1 ]]; then
        report "${rel_cases}: ${prefix} numbering starts at ${prefix}-${first_num}.sh, expected ${prefix}-1.sh"
      fi
    elif [[ $((cur_num - prev_num)) -gt 1 ]]; then
      g=$((prev_num + 1))
      while [[ ${g} -lt ${cur_num} ]]; do
        report "${rel_cases}: numbering gap -- missing ${prefix}-${g}.sh"
        g=$((g + 1))
      done
    fi
    prev_num="${cur_num}"
    if [[ -n "${disk_list}" ]]; then
      disk_list="${disk_list}"$'\n'"${prefix}-${cur_num}.sh"
    else
      disk_list="${prefix}-${cur_num}.sh"
    fi
  done <<<"${sorted_nums}"

  local table_entries=""
  table_entries="$(awk -v pfx="${prefix}" '
    /^## Cases([[:space:]]|$)/ { inside = 1; next }
    inside && /^## /           { exit }
    inside && $0 ~ "^\\|[[:space:]]*`cases/" pfx "-[^`]+\\.sh`[[:space:]]*\\|" {
      line = $0
      sub("^\\|[[:space:]]*`cases/", "", line)
      sub("`[[:space:]]*\\|.*$", "", line)
      print line
    }
  ' "${skill_md}")"

  if [[ -z "${table_entries}" ]]; then
    report "${rel_md}: no 'cases/${prefix}-<N>.sh' rows found under '## Cases'"
    return 0
  fi

  local entry seen_entries="" prev_table_num=0 table_num
  while IFS= read -r entry; do
    [[ -n "${entry}" ]] || continue
    if ! [[ "${entry}" =~ ${valid_re} ]]; then
      report "${rel_md}: invalid table row 'cases/${entry}' (expected cases/${prefix}-<N>.sh)"
      continue
    fi
    table_num="${BASH_REMATCH[1]}"
    if [[ "${seen_entries}" == *"|${entry}|"* ]]; then
      report "${rel_md}: duplicate table row 'cases/${entry}'"
    else
      seen_entries="${seen_entries}|${entry}|"
    fi
    if [[ "${prev_table_num}" -gt 0 && "${table_num}" -lt "${prev_table_num}" ]]; then
      report "${rel_md}: out-of-order table row 'cases/${entry}' appears after 'cases/${prefix}-${prev_table_num}.sh'"
    fi
    prev_table_num="${table_num}"
    if ! grep -qxF -- "${entry}" <<<"${disk_list}"; then
      report "${rel_md}: stale table row 'cases/${entry}' (file does not exist under ${rel_cases})"
    fi
  done <<<"${table_entries}"

  local disk_entry
  while IFS= read -r disk_entry; do
    [[ -n "${disk_entry}" ]] || continue
    if ! grep -qxF -- "${disk_entry}" <<<"${table_entries}"; then
      report "${rel_md}: missing table row for '${rel_cases}/${disk_entry}'"
    fi
  done <<<"${disk_list}"
}

check_contiguous_cases "gpustack-operator-e2e" "case" "true"
check_contiguous_cases "gpustack-operator-e2e-chaos" "chaos" "false"

[[ ${findings} -eq 0 ]] || exit 1
exit 0
