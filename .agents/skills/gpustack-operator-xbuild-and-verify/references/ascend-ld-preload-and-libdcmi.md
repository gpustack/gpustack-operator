# ld.so.preload + the libdcmi requirement

## How the injection activates
Logical-slicing activates by mounting an `ld.so.preload` file to the container's
`/etc/ld.so.preload` (never the host `/etc` — that would preload on the host and hit host
workloads). Every dynamically-linked process in the container then loads the listed libraries.

The shipped asset is `pack/gpustack-operator/rootfs/etc/gpustack/lib/ascend/ld.so.preload`.
It lists, **in order**:

```
/usr/local/dcmi/libdcmi.so
/usr/local/Ascend/driver/lib64/driver/libdcmi.so
/opt/enpu/vcann-rt/lib/libvruntime.so
```

`ld.so.preload` has no comment syntax — every non-empty token is a library path; a missing
path is silently skipped (so listing both libdcmi candidates is safe).

## How vcann-rt loads libdcmi (and why ld.so.preload keeps it)
Since ubs-virt `3df4f28` (`!323`), vcann-rt dropped `-ldcmi` and all `__attribute__((weak))`
`dcmi_*` declarations. Both `libvruntime.so` and `enpu-monitor` now resolve DCMI at runtime via
`dlopen("libdcmi.so", RTLD_NOW | RTLD_LOCAL)` in `../common/src/enpu_dcmi.c`, and our vendored
`dsmi_hook.c` queries that same `enpu_dcmi_get_api(NULL)` table.

libdcmi is injected by the Ascend container runtime at two paths:
- `/usr/local/dcmi/libdcmi.so`
- `/usr/local/Ascend/driver/lib64/driver/libdcmi.so` (normally on `LD_LIBRARY_PATH`)

Keeping both `libdcmi.so` paths before `libvruntime.so` in `ld.so.preload` remains safe and
useful as a fallback: if a workload or tool process runs without `/usr/local/dcmi` or
`/usr/local/Ascend/driver/lib64/driver` on `LD_LIBRARY_PATH`, preloading loads `libdcmi.so` first
and `dlopen("libdcmi.so", ...)` finds the already-loaded SONAME immediately. Same SONAME
(`libdcmi.so`) means the loader deduplicates the two entries.

## Also required in the workload container
`libvruntime.so` and `enpu-monitor` carry `NEEDED libc_sec.so` (and **neither** `libascendcl.so`
nor `libdcmi.so`). `libc_sec.so` ships with CANN in the toolkit `lib64` directory (on
`LD_LIBRARY_PATH`), so any CANN-based workload image satisfies it. Upstream `securec.cmake`
switched to searching for openEuler's `libboundscheck.so`, which Ubuntu CANN images do not ship,
so `build-libvnpu.sh` passes CANN's `securec.h` and `libc_sec.so` to CMake explicitly. A non-CANN
image (plain ubuntu/alpine) lacks `libc_sec.so` and fails preload (`cannot open shared object file`).
