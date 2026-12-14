# `vendor-libs-sync` Domain Instructions

## Scope and Ownership

You are synchronizing the bundled `amd64` Intel Level Zero user-space runtime library pins for `gpustack-operator`:

1. `intel/compute-runtime` (ships both `libze-intel-gpu1` and the coupled `libigdgmm12` package):
   - `ARG INTEL_COMPUTE_RUNTIME_VERSION`
   - `ARG INTEL_COMPUTE_RUNTIME_DEB`
   - `ARG INTEL_COMPUTE_RUNTIME_SHA256`
   - `ARG INTEL_GMMLIB_VERSION`
   - `ARG INTEL_GMMLIB_DEB`
   - `ARG INTEL_GMMLIB_SHA256`
2. `oneapi-src/level-zero` (ships Ubuntu 24.04 `libze1` loader package):
   - `ARG INTEL_LEVEL_ZERO_VERSION`
   - `ARG INTEL_LEVEL_ZERO_DEB`
   - `ARG INTEL_LEVEL_ZERO_SHA256`

Writable paths:

- `pack/gpustack-operator/Dockerfile` — ONLY the nine top-level single-line `ARG INTEL_(COMPUTE_RUNTIME|GMMLIB|LEVEL_ZERO)_(VERSION|DEB|SHA256)="..."` lines may change. Modifying any other `ARG` (such as `GO_VERSION`, `UBUNTU_IMAGE`, `LIB_HAMI_CORE_COMMIT`, `LIB_UBS_VIRT_ENPU_COMMIT`, or CLI tool pins) or any build stage body fails `validate_vendor_libs.sh`.
- `.auto-sync/proposals/vendor-libs.json` — Must remain valid JSON with `schema_version: 1`, `summary`, `versions`, `packages`, and `subscriptions` matching all nine `INTEL_*` `ARG` pins in `pack/gpustack-operator/Dockerfile`.

Strictly off-limits (protected):

- `pack/gpustack-operator/external`
- `csrc`
- `binding`
- `gen/binding`
- `pkg/devicemanager`

## Taskpack 2.0 Preflight Resources

The candidate sandbox runs offline (`networkMode: none`) inside `linux-bwrap`. Host toolchains (`docker`, `dpkg-deb`, `curl`) are not mounted; preflight resources are mounted natively via Taskpack 2.0:

1. **Prompt summary (`mount: 'prompt'`)**: Read `.loopwright-preflight/vendor-libs-preflight-summary.json` first.
2. **Read-only workspace resources (`mount: 'workspace'`)**: Inspect the `readOnlyPath` entries under `## Preflight Staged Workspace Resources` in your prompt:
   - `vendor-libs-preflight-report.json` — records `current` and `target` versions, dynamically resolved `amd64` `.deb` asset filenames, computed SHA256 checksums, upstream `.sum` verification results, and extracted `.so` ELF/soname check results for `intel-compute-runtime`, `intel-gmmlib`, and `intel-level-zero`.

## Update Rules

- Copy exact `version`, `deb`, and `sha256` values verbatim from `vendor-libs-preflight-report.json`. Never guess `.deb` filenames (such as Debian revision suffixes `-0` or Ubuntu distro suffixes `+u24.04`) or SHA256 checksums.
- Always update `INTEL_GMMLIB_VERSION`, `INTEL_GMMLIB_DEB`, and `INTEL_GMMLIB_SHA256` together with `INTEL_COMPUTE_RUNTIME_*` from the same `intel/compute-runtime` release when `intel-compute-runtime` advances.
- Do not bump an upstream whose status in `upstream-records` is `up_to_date` or `held_back`.
- Keep all nine `INTEL_*` `ARG` declarations in `pack/gpustack-operator/Dockerfile` as single-line double-quoted assignments (`ARG NAME="value"`).

## Settlement and No-Change Behavior

- Update `pack/gpustack-operator/Dockerfile` and `.auto-sync/proposals/vendor-libs.json` (`versions`, `packages`, `subscriptions`, and `summary`) so every version, `.deb` filename, and SHA256 matches `target` in `vendor-libs-preflight-report.json`, then settle as `completed`.
- If all upstreams in `upstream-records` are `up_to_date` (or `held_back`) and all nine `INTEL_*` pins in `pack/gpustack-operator/Dockerfile` and `.auto-sync/proposals/vendor-libs.json` already match, settle cleanly as `no_change` without modifying files.

## Verification Gate (`validate_vendor_libs.sh`)

`validate_vendor_libs.sh` enforces:

1. Baseline `diff -U0` guard on `pack/gpustack-operator/Dockerfile` allowing changes ONLY to the nine top-level `ARG INTEL_(COMPUTE_RUNTIME|GMMLIB|LEVEL_ZERO)_(VERSION|DEB|SHA256)` lines.
2. Strict format checks (numeric versions, `amd64` `.deb` filenames, 64-hex lowercase SHA256 digests) and full parity between `pack/gpustack-operator/Dockerfile` and `.auto-sync/proposals/vendor-libs.json`.
3. When staged `.deb` files are present under `$AUTOSYNC_STAGE_DIR/debs`, SHA256 verification, `.deb` extraction, soname symlink checks (`libze_loader.so.1`, `libze_intel_gpu.so.1`, `libigdgmm.so.12`), `x86-64` ELF64 shared-object header checks, and `ldd` unresolved-dependency checks on Linux `amd64`.
4. Isolated `intel-libs` Docker stage build verification on `linux/amd64` (downloading, checksumming, extracting, and running `ldd` closure inside Ubuntu 24.04) when pins changed and Docker is available.
