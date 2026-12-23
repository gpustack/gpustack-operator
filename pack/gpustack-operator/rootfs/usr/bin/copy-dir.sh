#!/usr/bin/env bash
#
# copy-dir.sh <src> <dst>
#
# Recursively stage the contents of <src> into <dst>:
#   - create <dst> (and any missing parents) when absent;
#   - for every regular file, copy only when the destination is missing or its
#     sha256 checksum differs from the source;
#   - stage into a sibling temporary file and atomically rename over <dst> so
#     running containers reading or mmap-ing mounted files never see a partial write;
#   - prune stale regular files and __pycache__/*.pyc under <dst>/engine-sentinel
#     that no longer exist under <src>/engine-sentinel, leaving sibling trees
#     such as <dst>/model-transfer untouched.
#
set -euo pipefail

src="${1:?usage: copy-dir.sh <src> <dst>}"
dst="${2:?usage: copy-dir.sh <src> <dst>}"

if [[ ! -d "${src}" ]]; then
    echo "copy-dir.sh: source directory not found: ${src}" >&2
    exit 1
fi

sha256_file() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{ print $1 }'
    else
        shasum -a 256 "$1" | awk '{ print $1 }'
    fi
}

copy_file() {
    local err_out
    if err_out="$(cp --preserve=mode,timestamps "$1" "$2" 2>&1)"; then
        return 0
    fi
    if ! cp -p "$1" "$2"; then
        [[ -n "${err_out}" ]] && printf '%s\n' "${err_out}" >&2
        return 1
    fi
}

mkdir -p "${dst}"

if command -v flock >/dev/null 2>&1; then
    exec 9>"${dst}/.copy-dir.lock"
    flock 9
fi

# Sweep any orphaned staging temp files left behind by an interrupted copy.
find "${dst}" -type f -name '.*.stage-*' -delete 2>/dev/null || true

# Walk regular files under <src>, relative to <src>, NUL-separated for safety.
while IFS= read -r -d '' rel; do
    rel="${rel#./}"
    s="${src}/${rel}"
    d="${dst}/${rel}"
    if [[ -f "${d}" ]]; then
        s_sum="$(sha256_file "${s}")"
        d_sum="$(sha256_file "${d}")"
        if [[ "${s_sum}" == "${d_sum}" ]]; then
            continue
        fi
    fi
    d_dir="$(dirname "${d}")"
    mkdir -p "${d_dir}"
    tmp="$(mktemp "${d_dir}/.$(basename "${d}").stage-XXXXXX")"
    if copy_file "${s}" "${tmp}" && mv -f "${tmp}" "${d}"; then
        continue
    else
        rm -f "${tmp}"
        exit 1
    fi
done < <(cd "${src}" && find . -type f -print0)

# Prune stale regular files and bytecode caches under <dst>/engine-sentinel that
# no longer exist in <src>/engine-sentinel (for example prior .dist-info metadata,
# removed modules, or runtime-generated __pycache__/*.pyc). Gated on <src>/engine-sentinel
# being present so staging a different tree into <dst> never removes sibling trees
# (such as <dst>/model-transfer or an independently staged engine-sentinel).
if [[ -d "${src}/engine-sentinel" && -d "${dst}/engine-sentinel" ]]; then
    while IFS= read -r -d '' rel; do
        rel="${rel#./}"
        d_file="${dst}/engine-sentinel/${rel}"
        s_file="${src}/engine-sentinel/${rel}"
        if [[ ! -e "${s_file}" && ! -L "${s_file}" ]]; then
            rm -f "${d_file}"
        fi
    done < <(cd "${dst}/engine-sentinel" && find . -type f -print0)

    while IFS= read -r -d '' rel_dir; do
        rel_dir="${rel_dir#./}"
        [[ -z "${rel_dir}" || "${rel_dir}" == "." ]] && continue
        if [[ ! -d "${src}/engine-sentinel/${rel_dir}" ]]; then
            rmdir "${dst}/engine-sentinel/${rel_dir}" 2>/dev/null || true
        fi
    done < <(cd "${dst}/engine-sentinel" && find . -depth -type d -print0)
fi
