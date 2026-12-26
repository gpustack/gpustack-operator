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
#   - under the same flock, prune stale regular files and empty subdirectories
#     under <dst>/engine-sentinel and <dst>/model-transfer whenever the matching
#     <src>/<subpath> directory exists, leaving sibling trees (such as vendor
#     slicing libraries or an omitted subtree) untouched.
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

file_mode() {
    if stat -c '%a' "$1" 2>/dev/null; then
        return 0
    fi
    stat -f '%Lp' "$1"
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
    exec 9>>"${dst}/.copy-dir.lock"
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
        s_mode="$(file_mode "${s}")"
        d_mode="$(file_mode "${d}")"
        if [[ "${s_sum}" == "${d_sum}" && "${s_mode}" == "${d_mode}" ]]; then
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

# Prune stale regular files and empty subdirectories under <dst>/<subpath>
# that no longer exist in <src>/<subpath> (for example prior .dist-info
# metadata, removed modules, runtime-generated __pycache__/*.pyc, or prior
# wheel versions). Gated on <src>/<subpath> being present so staging a
# partial tree into <dst> never removes sibling trees.
prune_tree() {
    local subpath="$1"
    local src_sub="${src}/${subpath}"
    local dst_sub="${dst}/${subpath}"
    local rel d_file s_file rel_dir

    if [[ ! -d "${src_sub}" || ! -d "${dst_sub}" ]]; then
        return 0
    fi

    while IFS= read -r -d '' rel; do
        rel="${rel#./}"
        # Never unlink the active flock file when pruning <dst> directly.
        if [[ "${rel}" == ".copy-dir.lock" ]]; then
            continue
        fi
        d_file="${dst_sub}/${rel}"
        s_file="${src_sub}/${rel}"
        if [[ ! -e "${s_file}" && ! -L "${s_file}" ]]; then
            rm -f "${d_file}"
        fi
    done < <(cd "${dst_sub}" && find . -type f -print0)

    while IFS= read -r -d '' rel_dir; do
        rel_dir="${rel_dir#./}"
        [[ -z "${rel_dir}" || "${rel_dir}" == "." ]] && continue
        if [[ ! -d "${src_sub}/${rel_dir}" ]]; then
            rmdir "${dst_sub}/${rel_dir}" 2>/dev/null || true
        fi
    done < <(cd "${dst_sub}" && find . -depth -type d -print0)
}

src_base="$(basename "${src%/}")"
case "${src_base}" in
    engine-sentinel | model-transfer)
        prune_tree "."
        ;;
    *)
        if [[ -d "${src}/engine-sentinel" && ! -d "${src}/model-transfer" ]]; then
            echo "copy-dir.sh: warning: ${src}/model-transfer is absent; ModelExpress and remote weight delivery require the gpustack_model_transfer wheel from an up-to-date stageLibs image" >&2
        fi
        prune_tree "engine-sentinel"
        prune_tree "model-transfer"
        ;;
esac
