#!/usr/bin/env bash
# hack/check/chart-tags.sh -- the mirrored image tags in the chart values match the versions of
# the subcharts bundled under chart/charts/.
#
# What is asserted here: the chart pins each bundled subchart's mirrored image tag in values.yaml
# instead of letting the subchart fall back to its own default, so a subchart bump cannot move an
# image without the diff showing it -- every pinned tag in values.yaml carries that comment. The
# promise holds only while the pinned tag tracks the subchart it mirrors, and nothing else in the
# repository reads both sides: `make deps` bumps Chart.yaml under chart/charts/, and a values.yaml
# left behind renders the old image under a chart claiming the new version. This check derives the
# subchart version from charts/<name>/Chart.yaml -- never from a value written here -- and compares
# it with the tag values.yaml pins. It also keeps the map honest: every directory under
# chart/charts/ must appear in the map below, asserted or declared inherited, so a newly bundled
# subchart cannot pass silently.
#
# The map and its rules, each classified from the values.yaml comments rather than assumed:
#
#   kueue                  kueue.controllerManager.manager.image.tag   exact: v<version>
#   node-feature-discovery node-feature-discovery.image.tag            v<version> or
#                                                                      v<version>-gpustack<N>;
#                                                                      the suffix marks an
#                                                                      image this repository
#                                                                      rebuilt from that exact
#                                                                      upstream version
#   csi-driver-nfs         csi-driver-nfs.image.nfs.tag                exact: v<version>
#   csi-driver-s3          csi-driver-s3.images.s3                     exact: v<version>; the
#                                                                      key holds a whole
#                                                                      registry/name:tag
#                                                                      reference, so the tag
#                                                                      is read after the last
#                                                                      colon. Its sidecar keys
#                                                                      are shared with the NFS
#                                                                      chart by the values
#                                                                      file's own comment, and
#                                                                      are asserted nowhere.
#   topograph              topograph.image.tag                         inherited: values.yaml
#                                                                      leaves the tag empty and
#                                                                      the subchart falls back
#                                                                      to its own appVersion,
#                                                                      so nothing is asserted
#                                                                      beyond the key existing.
#
# EXIT: 0 nothing found, 1 findings reported, 2 the check could not run (its own diagnostic).

set -euo pipefail

SELFTEST=0
ROOT_DIR=""
for arg in "$@"; do
  case "${arg}" in
  --selftest) SELFTEST=1 ;;
  -*)
    printf 'check/chart-tags: unknown flag: %s\n' "${arg}" >&2
    exit 2
    ;;
  *) ROOT_DIR="${arg}" ;;
  esac
done
if [ -z "${ROOT_DIR}" ]; then
  ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
fi

VALUES_REL="deploy/gpustack-operator/chart/values.yaml"
CHARTS_REL="deploy/gpustack-operator/chart/charts"
VALUES="${ROOT_DIR}/${VALUES_REL}"
CHARTS_DIR="${ROOT_DIR}/${CHARTS_REL}"

# --- the structural map ----------------------------------------------------------------------

# Parallel arrays: one entry per bundled subchart. MAP_KEYS is the block path walked in
# values.yaml, never a line number. MAP_RULES: exact (tag = v<version>), gpustack
# (tag = v<version> or v<version>-gpustack<N>), reference (the key holds a whole
# registry/name:tag reference; the tag after the last colon must equal v<version>),
# inherited (no assertion; the tag is left empty in values.yaml and the subchart uses its
# own appVersion).
MAP_SUBCHARTS=(kueue node-feature-discovery csi-driver-nfs csi-driver-s3 topograph)
MAP_KEYS=(
  kueue.controllerManager.manager.image.tag
  node-feature-discovery.image.tag
  csi-driver-nfs.image.nfs.tag
  csi-driver-s3.images.s3
  topograph.image.tag
)
MAP_RULES=(exact gpustack exact reference inherited)

# --- reporting -------------------------------------------------------------------------------

findings=0
report() {
  printf 'check/chart-tags: %s\n' "$1" >&2
  findings=$((findings + 1))
}
pass() {
  printf 'check/chart-tags: OK: %s\n' "$1"
}
cannot_run() {
  printf 'check/chart-tags: cannot run: %s\n' "$1" >&2
  exit 2
}

# --- helpers ---------------------------------------------------------------------------------

# yaml_value <file> <dotted.block.path>: print "<line><TAB><scalar>" for the value at the path,
# where <line> is the source line the key sits on and <scalar> is the value with quotes and an
# inline comment stripped (empty when the key has no value). Exit 3 when the path does not
# resolve. The walk is indentation-based: a stack of matched ancestors, popped on every line to
# the current indent, so a path moves with the block it names and not with its line number.
yaml_value() {
  awk -v path="$2" '
    function trim(s) { gsub(/^[ \t]+|[ \t]+$/, "", s); return s }
    BEGIN { n = split(path, seg, ".") }
    {
      ind = 0
      while (substr($0, ind + 1, 1) == " ") ind++
      text = substr($0, ind + 1)
      if (text == "" || text ~ /^#/ || text ~ /^-/) next
      c = index(text, ":")
      if (c == 0) next
      key = trim(substr(text, 1, c - 1))
      val = trim(substr(text, c + 1))
      while (d > 0 && s_ind[d] >= ind) d--
      if (d + 1 <= n && seg[d + 1] == key) {
        d++
        s_ind[d] = ind
        if (d == n) {
          sub(/[ \t]+#.*$/, "", val)
          gsub(/^"/, "", val)
          gsub(/"$/, "", val)
          print FNR "\t" val
          found = 1
          exit 0
        }
      }
    }
    END { if (!found) exit 3 }
  ' "$1"
}

# chart_version <name>: print the version from charts/<name>/Chart.yaml, or report a finding and
# return 1 when the file is missing or carries no usable version.
chart_version() {
  local name="$1" file version
  file="${CHARTS_DIR}/${name}/Chart.yaml"
  if [ ! -f "${file}" ]; then
    report "${name}: charts/${name}/Chart.yaml is missing; cannot derive the version to compare against"
    return 1
  fi
  version="$(sed -n 's/^version:[[:space:]]*//p' "${file}" | head -n 1 | tr -d '"')"
  if [ -z "${version}" ]; then
    report "${name}: charts/${name}/Chart.yaml has no version key; cannot derive the version to compare against"
    return 1
  fi
  if ! [[ "${version}" =~ ^[0-9]+(\.[0-9]+)*$ ]]; then
    report "${name}: charts/${name}/Chart.yaml version '${version}' is not numeric; cannot derive the version to compare against"
    return 1
  fi
  printf '%s' "${version}"
}

# --- the check -------------------------------------------------------------------------------

check_tree() {
  [ -f "${VALUES}" ] || cannot_run "no chart values at ${VALUES} (root ${ROOT_DIR})"
  [ -d "${CHARTS_DIR}" ] || cannot_run "no subchart directory at ${CHARTS_DIR} (root ${ROOT_DIR})"

  # Every bundled subchart must be wired into the map, whatever its rule: a subchart that is
  # inherited still has to be declared, or it could silently carry a stated tag nobody checks.
  local dir name wired i
  for dir in "${CHARTS_DIR}"/*/; do
    [ -d "${dir}" ] || continue
    name="$(basename "${dir}")"
    wired=0
    for i in "${!MAP_SUBCHARTS[@]}"; do
      if [ "${MAP_SUBCHARTS[${i}]}" = "${name}" ]; then
        wired=1
        break
      fi
    done
    if [ "${wired}" -eq 0 ]; then
      report "${name}: subchart not wired into the tag check -- add it to the map in hack/check/chart-tags.sh with its values.yaml path and rule"
    fi
  done

  local key rule version rc out line value expected re checked=0 inherited=0
  for i in "${!MAP_SUBCHARTS[@]}"; do
    name="${MAP_SUBCHARTS[${i}]}"
    key="${MAP_KEYS[${i}]}"
    rule="${MAP_RULES[${i}]}"
    if ! version="$(chart_version "${name}")"; then
      # chart_version reported from inside the substitution, and a subshell cannot move this
      # counter, so the failure is accounted here.
      findings=$((findings + 1))
      continue
    fi
    rc=0
    out="$(yaml_value "${VALUES}" "${key}")" || rc=$?
    if [ "${rc}" -ne 0 ]; then
      report "${key}: key not found in ${VALUES_REL}; fix the map or restore the key"
      continue
    fi
    line="${out%%$'\t'*}"
    value="${out#*$'\t'}"
    if [ "${rule}" = "inherited" ]; then
      inherited=$((inherited + 1))
      pass "${name}: ${key} is inherited from the subchart (values.yaml leaves it empty); nothing asserted"
      continue
    fi
    if [ "${rule}" = "reference" ]; then
      # The key holds a whole registry/name:tag reference; only the tag after the last
      # colon is derivable from the subchart, so only the tag is asserted.
      value="${value##*:}"
    fi
    checked=$((checked + 1))
    if [ "${rule}" = "gpustack" ]; then
      re="^v${version//./\\.}(-gpustack[0-9]+)?$"
      if ! [[ "${value}" =~ ${re} ]]; then
        report "${VALUES_REL}:${line}: ${key} is '${value}' but subchart ${name} version is ${version} (expected 'v${version}' or 'v${version}-gpustack<N>')"
        continue
      fi
    else
      expected="v${version}"
      if [ "${value}" != "${expected}" ]; then
        report "${VALUES_REL}:${line}: ${key} is '${value}' but subchart ${name} version is ${version} (expected '${expected}')"
        continue
      fi
    fi
    pass "${name}: ${key} '${value}' matches subchart version ${version}"
  done

  if [ "${findings}" -gt 0 ]; then
    printf 'check/chart-tags: FAIL: %d finding(s) in %s\n' "${findings}" "${VALUES_REL}" >&2
    return 1
  fi
  printf 'check/chart-tags: OK: %d subchart(s) wired, %d tag(s) match their bundled versions, %d inherited.\n' \
    "$(printf '%s\n' "${MAP_SUBCHARTS[@]}" | wc -l | tr -d ' ')" "${checked}" "${inherited}"
}

# --- selftest --------------------------------------------------------------------------------

# Runs this script against throwaway copies of the chart tree only; the real tree is only ever
# read. Four cases: an unmodified copy passes, a mismatched kueue tag fails with file, line and
# the expected version, a bundled subchart missing from the map fails loudly, and a bundled
# subchart whose Chart.yaml is missing fails rather than passing vacuously.
WORK_DIR=""
run_selftest() {
  local self_dir self work_dir clean mismatch unwired tmpf failed=0
  self_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
  self="${self_dir}/$(basename "${BASH_SOURCE[0]}")"
  work_dir="$(mktemp -d "${TMPDIR:-/tmp}/chart-tags-selftest.XXXXXX")"
  WORK_DIR="${work_dir}"
  trap 'rm -rf "${WORK_DIR}"' EXIT

  copy_chart() {
    mkdir -p "$1/deploy/gpustack-operator/chart"
    cp "${ROOT_DIR}/${VALUES_REL}" "$1/${VALUES_REL}"
    cp -R "${ROOT_DIR}/${CHARTS_REL}" "$1/${CHARTS_REL}"
  }
  # expect_exit <description> <expected rc> <copy root>: run the checker on the copy. rc is
  # local here: the main block reuses a global of the same name for its own exit status.
  expect_exit() {
    local desc="$1" want="$2" root="$3" rc=0
    rc=0
    out="$(bash "${self}" "${root}" 2>&1)" || rc=$?
    if [ "${rc}" -ne "${want}" ]; then
      printf 'selftest: FAIL: %s: expected exit %s, got %s\n' "${desc}" "${want}" "${rc}" >&2
      printf '%s\n' "${out}" | sed 's/^/    /' >&2
      failed=$((failed + 1))
    else
      printf 'selftest: OK: %s\n' "${desc}"
    fi
  }
  # expect_output <description> <ERE>: the last expect_exit output must contain a matching line.
  expect_output() {
    if ! printf '%s\n' "${out}" | grep -qE "$2"; then
      printf 'selftest: FAIL: %s: no output line matches %s\n' "$1" "$2" >&2
      printf '%s\n' "${out}" | sed 's/^/    /' >&2
      failed=$((failed + 1))
    fi
  }

  # Case 1: an unmodified copy passes, which proves the copy is a faithful input and the check
  # is green on the tree it was copied from.
  clean="${work_dir}/clean"
  copy_chart "${clean}"
  expect_exit "clean copy passes" 0 "${clean}"
  expect_output "clean copy reports the summary" "^check/chart-tags: OK: 5 subchart"

  # Case 2: a mismatched kueue tag is named with file, line and the expected version. The seed
  # is verified first: a sed that matches nothing would otherwise prove nothing.
  mismatch="${work_dir}/mismatch"
  copy_chart "${mismatch}"
  tmpf="${work_dir}/values.tmp"
  sed 's/^        tag: v0\.18\.11$/        tag: v0.0.0-selftest-mismatch/' \
    "${mismatch}/${VALUES_REL}" >"${tmpf}"
  mv "${tmpf}" "${mismatch}/${VALUES_REL}"
  if ! grep -q 'v0.0.0-selftest-mismatch' "${mismatch}/${VALUES_REL}"; then
    printf 'selftest: FAIL: seed: the mismatched kueue tag was not written into the copy\n' >&2
    failed=$((failed + 1))
  fi
  expect_exit "mismatched kueue tag fails" 1 "${mismatch}"
  expect_output "mismatch names the key with file and line" \
    "values\.yaml:[0-9]+: kueue\.controllerManager\.manager\.image\.tag"
  expect_output "mismatch names the wrong tag and the expected version" \
    "is 'v0\.0\.0-selftest-mismatch'.*expected 'v0\.18\.11'"

  # Case 3: a bundled subchart directory that is not in the map fails loudly, so a newly added
  # subchart cannot pass silently. Renaming one directory produces exactly that tree.
  unwired="${work_dir}/unwired"
  copy_chart "${unwired}"
  mv "${unwired}/${CHARTS_REL}/csi-driver-s3" "${unwired}/${CHARTS_REL}/csi-driver-s3-unlisted"
  expect_exit "subchart missing from the map fails" 1 "${unwired}"
  expect_output "unwired subchart is named loudly" \
    "csi-driver-s3-unlisted: subchart not wired into the tag check"

  # Case 4: a bundled subchart whose Chart.yaml is missing is a finding, not a vacuous pass.
  # chart_version reports from inside a command substitution, whose subshell cannot move the
  # parent's findings counter, so this case guards exactly that accounting.
  noyaml="${work_dir}/no-chart-yaml"
  copy_chart "${noyaml}"
  rm "${noyaml}/${CHARTS_REL}/kueue/Chart.yaml"
  expect_exit "missing Chart.yaml fails" 1 "${noyaml}"
  expect_output "missing Chart.yaml is named" \
    "kueue: charts/kueue/Chart\.yaml is missing"

  if [ "${failed}" -gt 0 ]; then
    printf 'selftest: FAIL: %d case(s) failed\n' "${failed}" >&2
    return 1
  fi
  printf 'selftest: OK: 4 cases passed\n'
}

# --- main ------------------------------------------------------------------------------------

rc=0
if [ "${SELFTEST}" -eq 1 ]; then
  run_selftest || rc=$?
else
  check_tree || rc=$?
fi
exit "${rc}"
