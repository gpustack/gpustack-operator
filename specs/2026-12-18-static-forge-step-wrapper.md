# Spec: Static ForgeSandbox Step Wrapper

Status: Shipped
Type: Feature

## Summary

Replace the three divergent `ForgeSandbox` step wrappers (POSIX `/bin/sh` + `awk` for external `forge-runner`, Python `gpustack_engine_sentinel.forge_step` for external `forge-verifier`, and `gpustack-operator model-forger run-step` for Mock mode) with a single pure-Go implementation in `pkg/modelforger/step` and a small `CGO_ENABLED=0` static binary `cmd/gpustack-forge-step`. In `External` mode with `stateOutput.enabled=true`, `forge-stage-sentinel` stages `gpustack-forge-step` into a dedicated read-only `forge-tools` `emptyDir` volume mounted on `forge-runner` and `forge-verifier`; in `Mock` mode, containers invoke `/usr/bin/gpustack-forge-step` directly from the operator image without touching `gpustack-operator` or its subcommands. This gives user runner images reliable PID 1 signal forwarding, orphan reaping, live log streaming, and exact exit-code capture without depending on image shells, `awk`, `python3`, or glibc for step wrapping.

## Motivation

`ForgeSandbox` runs `forge-runner` and `forge-verifier` as Kubernetes `initContainers` ahead of the zero-GPU `forge-hold` main container ([2026-11-30-forger-forgevo-runner-contract.md](./2026-11-30-forger-forgevo-runner-contract.md)). When `sandbox.stateOutput.enabled=true`, both steps must exit `0` to kubelet while writing their real exit status into `/var/run/gpustack/forge/step/runner-exit-code` and `/dev/termination-log` (`gpustack-step-v1:<exitCode>`), so `forge-hold` starts and preserves the `forge-state` `emptyDir` until ingestion finishes.

Today, three separate implementations maintain this same contract:

1. `buildExternalRunnerStepScript` in [sandbox.go](../pkg/modelforger/sandbox.go) wraps external `forge-runner` commands with `/bin/sh`, `awk`, and `mkfifo`.
2. `engine-sentinel/python/gpustack_engine_sentinel/forge_step.py` (removed in this change) wrapped external `forge-verifier` commands with Python `subprocess.Popen` and `selectors`. It did not forward `SIGTERM`/`SIGINT` to the child or reap orphan grandchildren.
3. `RunForgeStep` in [cmd.go](../pkg/modelforger/cmd.go) wraps Mock-mode steps inside `gpustack-operator`. That binary links dynamically with `CGO_ENABLED=1` and glibc ([hack/lib/build.sh](../hack/lib/build.sh)), so external user images cannot execute it directly. In addition, `cmd/gpustack-operator/main.go` unconditionally invokes `signalx.Handler()`, whose PID 1 reaper and double-signal `os.Exit(1)` collide with step supervision in Mock mode.

Relying on `/bin/sh` + `awk` in arbitrary user runner images has caused three separate regressions in three weeks:
- `2038aac01`: Ubuntu `mawk` buffered output unless invoked with `-W interactive`.
- `bb7c578f3`: GNU `gawk` and BSD `awk` printed stderr warnings on `-W interactive`, and `/bin/sh` did not forward `SIGTERM`/`SIGINT` to the child.
- On `ubuntu-24.04` and `ubuntu-24.04-arm` (`dash` as `/bin/sh`), when `SIGTERM` interrupts `wait "$child_pid"` and the child exits before `kill -0 "$child_pid"` runs, `dash` reaps the child into its job table, `kill -0` returns `ESRCH`, and `wait_child` exits early with `143` instead of the child's exit code (for example `42` or `0`). In addition, a `SIGTERM` arriving between `fork` and `exec` can be swallowed by the inherited parent shell trap.

Furthermore, `/bin/sh` cannot run at all in distroless or scratch images, behaves differently across `dash`, BusyBox `ash`, and `bash`, and breaks when an image overrides `PATH` utilities.

### Goals

- Eliminate all runtime dependence on user-image `/bin/sh`, `awk`, `mkfifo`, `python3`, and glibc for `ForgeSandbox` step wrapping.
- Provide `tini`-grade PID 1 supervision inside `pkg/modelforger/step`: isolated child process group (`Setpgid: true`), `SIGTERM`/`SIGINT` forwarding to the child process group (`-pgid`), unified `wait4(-1)` orphan-reaping when running as PID 1 (and targeted `wait4(pid)` otherwise), bounded post-exit pipe drain, live stdout/stderr passthrough, and O(1)-memory UTF-8-safe last-line capture.
- Unify all three step wrappers onto one static binary (`cmd/gpustack-forge-step` + `pkg/modelforger/step`):
  - External `forge-runner` and external `forge-verifier` execute the staged static `gpustack-forge-step` binary from a read-only `forge-tools` volume.
  - Mock `forge-runner` and `forge-verifier` execute `/usr/bin/gpustack-forge-step` directly from `operatorImage`, keeping `cmd/gpustack-operator/main.go` untouched and removing the hidden `model-forger run-step` subcommand.
  - `pkg/modelstore/step_termination.go` delegates `StepTerminationPrefix`, `StepTerminationSkipped`, and `LastNonEmptyLine` to `pkg/modelforger/step`.
  - Remove `buildExternalRunnerStepScript`, `model-forger run-step`, and `engine-sentinel/python/gpustack_engine_sentinel/forge_step.py`.
- Keep the existing `gpustack-step-v1:` wire format, `runner-exit-code` file contract (with cross-UID-readable `0o644` permissions), `forge-stage-sentinel` container name, and `forge-runner` isolation boundary (never expose `forge-sentinel` to `forge-runner`).

### Non-Goals

- Changing the `gpustack-step-v1:` termination-log envelope format, the `4096`-byte cap, or `ParseStepTermination` semantics.
- Supporting empty `sandbox.runner.command` when `stateOutput.enabled=true` (Kubernetes `container.Command` override cannot automatically resolve an image's `ENTRYPOINT` without an explicit command).
- Replacing `stage-engine-plugin`'s `/bin/sh` staging script ([sandbox.go](../pkg/modelforger/sandbox.go)). When `forger-enable-engine-plugin=true` (default), `stage-engine-plugin` still runs `/bin/sh` inside `runner.Image`; distroless runner images require `forger-enable-engine-plugin=false`.
- Replacing `tini` as the entrypoint of the `gpustack-operator` image itself ([Dockerfile](../pack/gpustack-operator/Dockerfile)).
- Introducing third-party workflow binaries (`argoexec`, Tekton `entrypoint`) or external container images.
- Fixing unrelated test flakes outside `ForgeSandbox` step wrapping (such as `engine-sentinel` verifier timing tests).

## Proposal

Build a small, statically linked Go binary `cmd/gpustack-forge-step` (`CGO_ENABLED=0`, standard library + `golang.org/x/sys/unix` only) backed by a new zero-Kubernetes package `pkg/modelforger/step`. Package `gpustack-forge-step` at `/usr/bin/gpustack-forge-step` inside the `gpustack-operator` image for every target platform (`linux/amd64`, `linux/arm64`).

In `External` mode when `stateOutput.enabled=true`:
1. Order the existing `forge-stage-sentinel` initContainer first (before `stage-engine-plugin`, `forge-baseline`, `forge-runner`, and `forge-verifier`).
2. Add a dedicated `forge-tools` `emptyDir` volume (`16Mi` size limit) mounted writable on `forge-stage-sentinel` at `/var/run/gpustack/forge/tools` and mounted `ReadOnly: true` on `forge-runner` and `forge-verifier`.
3. Have `forge-stage-sentinel` copy both `engine-sentinel` into `/var/run/gpustack/forge/sentinel` and `install -m 0755 /usr/bin/gpustack-forge-step /var/run/gpustack/forge/tools/gpustack-forge-step`.
4. Wrap `forge-runner` and `forge-verifier` with `/var/run/gpustack/forge/tools/gpustack-forge-step` directly as `container.Command`.

In `Mock` mode when `stateOutput.enabled=true`, wrap `forge-runner` and `forge-verifier` directly with `/usr/bin/gpustack-forge-step` (already packaged inside `operatorImage`, requiring no `forge-tools` volume), remove the hidden `model-forger run-step` subcommand from [cmd.go](../pkg/modelforger/cmd.go), and leave [main.go](../cmd/gpustack-operator/main.go) untouched.

### User Stories

#### Story 1
As a user running a custom `forge-runner` image, I want `stateOutput` step wrapping to have zero dependence on `/bin/sh`, `awk`, `mkfifo`, `python3`, or glibc, so that Alpine, Ubuntu, custom-shell, and (when `forger-enable-engine-plugin=false`) distroless images run reliably with live streamed logs.

#### Story 2
As the `worker` controller managing `ForgeSandbox` lifecycles and timeouts, I want `SIGTERM` and `SIGINT` forwarded to the child process group and the child's exact exit code (`0`, non-zero, or `128+signo`) recorded while the container exits `0` to kubelet, so that `forge-hold` always starts and campaign state and failure diagnostics are never lost or misreported.

#### Story 3
As an operator maintainer, I want a single `pkg/modelforger/step` implementation shared across external runner, external verifier, and Mock mode, so that we stop fixing the same signal, buffering, and exit-code edge cases across shell, Python, and Go wrappers.

### Core Features & Acceptance Criteria

1. **Zero-heavy-dependency step package (`pkg/modelforger/step`)**
   - Imports only the Go standard library and `golang.org/x/sys/unix`. Does not import `k8s.io/*`, `github.com/spf13/cobra`, or `pkg/modelforger`.
   - Owns the `gpustack-step-v1:` formatting constants/helpers (`TerminationPrefix`, `TerminationSkipped`, `RunnerExitCodeFile`, `MaxTerminationBytes`, `FormatTermination`, `FormatSkipped`, `LastNonEmptyLine`), cross-UID-readable `0o755` `stepDir` and `0o644` atomic `runner-exit-code` persistence, `--skip-if-runner-failed` gating, `RecordOutcome` helper (for CLI missing-command exit `2`), live stdout/stderr streaming with O(1)-memory UTF-8-safe last non-empty line tracking, and `Run(ctx, Options)`.
   - `pkg/modelforger` and `pkg/modelstore/step_termination.go` import `pkg/modelforger/step` (one-way dependency) as the single source of truth.

2. **`tini`-grade PID 1 supervision in `pkg/modelforger/step`**
   - Validates `opts.Role`, `opts.StepDir`, `opts.TerminationLogPath`, and non-empty `opts.Command` (returning a validation error on empty `opts.Command` to preserve `RunForgeStep` callers).
   - Starts the child command in a new process group (`Setpgid: true`) using explicit `os.Pipe()` pairs (`stdoutR/W`, `stderrR/W`) so reader deadlines work via Go's netpoller on both Linux and Darwin.
   - Registers POSIX signal forwarding (`SIGHUP`, `SIGINT`, `SIGQUIT`, `SIGTERM`, `SIGUSR1`, `SIGUSR2`, `SIGALRM`, `SIGWINCH`, `SIGCONT` — modeled after `tini`/`dumb-init`, never intercepting `SIGURG`/`SIGPIPE`/`SIGCHLD` or synchronous faults) on a buffered channel before starting the child, preserving environment, working directory, `umask`, and `argv[0]` transparently, and keeps `defer signal.Stop(sigCh)` until after `runner-exit-code` and `/dev/termination-log` are written so late or repeated signals never terminate the wrapper prematurely.
   - Uses a mutex-guarded lifecycle state (`notStarted -> starting -> running(pgid) -> exited`):
     - If `SIGTERM`/`SIGINT` or `ctx.Done()` arrives before the child starts, skips launching the child, records `143` (`SIGTERM` / `ctx.Done()`) or `130` (`SIGINT`), writes `runner-exit-code` (for `role=runner`) and `/dev/termination-log`, and returns `nil`.
     - If a signal arrives while `Start` is in flight, queues it as `pendingSig` and delivers it immediately upon entering `running`.
     - While `running`, forwards `SIGTERM`/`SIGINT` (and `ctx.Done()` as `SIGTERM`, avoiding duplicate forwarding if an OS signal was already forwarded) to `-pgid`, falling back once to `+childPid` if `-pgid` returns `ESRCH`.
     - Once reaped (`exited`), ignores late signals so recycled PGIDs are never signaled.
   - Reaps via kernel wait status (`Exited` -> `ExitStatus()`; `Signaled` -> `128 + Signal()`), retrying `unix.EINTR` and calling `proc.Release()` immediately after reaping `childPid`. Uses a single unified `unix.Wait4(-1, ...)` loop **only** when `os.Getpid() == 1` (or an unexported test-only `reapAll` flag); otherwise calls `unix.Wait4(childPid, ...)` so parallel non-PID-1 tests never steal sibling children. Never uses `kill -0` to infer exit status.
   - Bounds post-exit stdout/stderr pipe draining to `opts.PipeDrainGrace` (default `1s` when `<= 0`) using `SetReadDeadline(time.Now())` + `Close()`, and waits for both reader goroutines (`wg.Wait()`) before flushing (`stdout` before `stderr`) and returning, ensuring zero data races.
   - Continues draining child pipes and updating the line tracker even if writing to `opts.Stdout`/`opts.Stderr` returns an error (such as `EPIPE`).
   - Records exit code `127` and writes the exec error to stderr and `/dev/termination-log` if the child binary cannot be resolved or started.
   - Preserves any non-empty message explicitly written by the child into `/dev/termination-log`; otherwise falls back to the last non-empty output line on non-zero exit, capped at `4096` valid UTF-8 bytes.
   - Returns `nil` after writing step outputs so the CLI exits `0` to kubelet.

3. **Static standalone CLI binary (`cmd/gpustack-forge-step`)**
   - Uses standard-library `flag` (no `cobra`, no `k8s.io/*`, no `pkg/utils/version`) with flags: `--role` (`runner|verifier`), `--step-dir`, `--termination-log`, `--skip-if-runner-failed`, `--version`, followed by `-- <command> [args...]`.
   - Prints `main.version` and `main.gitCommit` (stamped via `-ldflags`) on `--version` and exits `0` without requiring `--role` or `--`.
   - Passes all arguments after `--` verbatim to the child command.
   - Missing `<command>` after `--` writes a clear diagnostic to stderr, calls `step.RecordOutcome` with exit code `2` (writing `runner-exit-code` for `role=runner` and `/dev/termination-log`), and exits `0`.
   - Invalid `--role` or unknown wrapper flags exit non-zero.
   - Built with `CGO_ENABLED=0` via [hack/build.sh](../hack/build.sh) and verified on Linux via `readelf -h` + `readelf -lW` to be a valid ELF binary with neither `INTERP` nor `DYNAMIC` segments.
   - Packaged into the `gpustack-operator` container image at `/usr/bin/gpustack-forge-step` (`0755`) for both `linux/amd64` and `linux/arm64`.

4. **Sandbox Pod staging, Mock decoupling, and cleanup**
   - Leaves [cmd/gpustack-operator/main.go](../cmd/gpustack-operator/main.go) untouched and removes the hidden `model-forger run-step` subcommand (`NewForgeRunStepCommand`, `ForgeRunStepOptions`, `RunForgeStep`) and duplicate stream/termination helpers from [pkg/modelforger/cmd.go](../pkg/modelforger/cmd.go).
   - In `Mock` mode when `stateOutput.enabled=true`, wraps `forge-runner` and `forge-verifier` directly with `/usr/bin/gpustack-forge-step` (`OperatorForgeStepSourcePath`) without adding a `forge-tools` volume.
   - [pkg/modelforger/sandbox.go](../pkg/modelforger/sandbox.go) adds `ToolsVolumeName = "forge-tools"`, `ToolsMountPath = "/var/run/gpustack/forge/tools"`, `ForgeStepBinaryName = "gpustack-forge-step"`, and `OperatorForgeStepSourcePath = "/usr/bin/gpustack-forge-step"`.
   - In `External` mode when `stateOutput.enabled=true`:
     - Adds `forge-tools` `emptyDir` (`SizeLimit: 16Mi`).
     - Orders `forge-stage-sentinel` first in `initContainers` (preserving `StageSentinelContainerName = "forge-stage-sentinel"`, empty `Args`, and unset `TerminationMessagePolicy`), mounts `forge-tools` writable on `forge-stage-sentinel`, and stages both `engine-sentinel` and `install -m 0755 /usr/bin/gpustack-forge-step /var/run/gpustack/forge/tools/gpustack-forge-step`.
     - Mounts `forge-tools` `ReadOnly: true` on `forge-runner` and `forge-verifier`. Never mounts `forge-sentinel` on `forge-runner` and never mounts `forge-tools` on `forge-baseline`, `stage-engine-plugin`, or `forge-hold`.
     - Sets `forge-runner.Command` to `["/var/run/gpustack/forge/tools/gpustack-forge-step", "--role", "runner", "--step-dir", "/var/run/gpustack/forge/step", "--"]` with `runner.Command + runner.Args` as `Args`.
     - Sets `forge-verifier.Command` to `["/var/run/gpustack/forge/tools/gpustack-forge-step", "--role", "verifier", "--step-dir", "/var/run/gpustack/forge/step", "--skip-if-runner-failed", "--"]` with `["python3", "-m", "gpustack_engine_sentinel.forge_verifier", ...]` as `Args`.
   - In `External` mode when `stateOutput.enabled=false`:
     - Omits `forge-tools` and `forge-step` volumes and runs `forge-runner` and `forge-verifier` unwrapped as before.
   - Removes `buildExternalRunnerStepScript`, `externalRunnerStepScript`, `engine-sentinel/python/gpustack_engine_sentinel/forge_step.py`, and `engine-sentinel/python/tests/test_forge_step.py`.
   - Updates [docs/reference/model-deployment-forger-internals.md](../docs/reference/model-deployment-forger-internals.md), [docs/README.md](../docs/README.md), [docs/contribute/development.md](../docs/contribute/development.md), and `AGENTS.md`.

### Notes / Constraints / Caveats

- **Build split**: `gpustack-operator` requires `CGO_ENABLED=1`, GNU C17, cross-gcc, and `-Wl,-z,lazy` for vendor GPU bindings ([hack/lib/build.sh](../hack/lib/build.sh)). `gpustack-forge-step` requires `CGO_ENABLED=0`, no cross-gcc, no `-extldflags=-Wl,-z,lazy`, and static ELF verification via `readelf -h` + `readelf -lW` (do not check empty `readelf -d` stdout, because GNU `readelf -d` prints `"There is no dynamic section in this file."`).
- **Cross-UID file readability**: Sandbox containers run with `Capabilities.Drop: ["ALL"]` (no `CAP_DAC_OVERRIDE`) and image-defined UIDs. `stepDir` must be `0o755` and `runner-exit-code` must be `0o644` so a verifier running as UID 0 or another non-root UID can always read `runner-exit-code` written by a non-root runner.
- **Security context compatibility**: All sandbox containers run with `ReadOnlyRootFilesystem: true`, `AllowPrivilegeEscalation: false`, `Capabilities: Drop ALL`, and `SeccompProfile: RuntimeDefault`. `emptyDir` volumes are executable by default in Kubernetes, and `install -m 0755` ensures arbitrary non-root runner UIDs can execute `/var/run/gpustack/forge/tools/gpustack-forge-step` regardless of `umask`.
- **Engine plugin caveat for distroless runners**: When `forger-enable-engine-plugin=true` (the default), `stage-engine-plugin` still executes `/bin/sh` inside `runner.Image`. Distroless runner images require `forger-enable-engine-plugin=false` until `stage-engine-plugin` is separately replaced.
- **Same-architecture guarantee**: `gpustack-operator` images are multi-arch (`linux/amd64`, `linux/arm64`), so the staged `gpustack-forge-step` binary automatically matches the node's CPU architecture.
- **Non-Linux local development**: `go test` runs on macOS (`darwin/arm64`) as well as Linux (`linux/amd64`, `linux/arm64`). `pkg/modelforger/step` must compile and pass unit tests on both Darwin and Linux using `golang.org/x/sys/unix`.
- **Upgrade / skew compatibility**: `gpustack-operator` and its bundled `/usr/bin/gpustack-forge-step` live in the same container image, so a running operator always stages a binary matching its own rendered Pod spec.

### Boundaries

- **Always:**
  - Keep `pkg/modelforger/step` and `cmd/gpustack-forge-step` free of `k8s.io/*`, `cobra`, `pkg/utils/version`, and CGO imports.
  - Keep `forge-tools` mounted `ReadOnly: true` on `forge-runner` and `forge-verifier`, and keep `forge-sentinel` unmounted on `forge-runner`.
  - Write `stepDir` with `0o755` and `runner-exit-code` with `0o644` (world-readable across UIDs under `Capabilities.Drop: ["ALL"]`).
  - Verify static linkage (`CGO_ENABLED=0`, no `INTERP` or `DYNAMIC` segments via `readelf -lW`) in `hack/build.sh` / `hack/lib/build.sh` for Linux builds of `gpustack-forge-step`.
  - Preserve `gpustack-step-v1:` wire format and `StageSentinelContainerName = "forge-stage-sentinel"`.
  - Run `make lint`, `make lint python`, `make lint docs`, and cross-build verification (`gpustack-operator-xbuild-and-verify`) when touching `pack/gpustack-operator/Dockerfile`.
- **Ask first:**
  - Changing the `gpustack-step-v1:` wire protocol or `ModelDeploymentForger` CRD fields.
  - Changing `forge-stage-sentinel`'s container name or exposing `forge-sentinel` to `forge-runner`.
  - Dropping `gpustack-operator model-forger run-step` CLI compatibility.
- **Never:**
  - Stage `gpustack-forge-step` inside the runner-writable `forge-step` volume (allows runner tampering before `forge-verifier` runs).
  - Mount `forge-sentinel` on `forge-runner`.
  - Call `/bin/sh`, `awk`, or `python3` from `gpustack-forge-step` or `forge-runner`'s wrapper command.
  - Call `unix.Wait4(-1, ...)` outside PID 1 / explicit test `reapAll` mode.
  - Use `kill -0` to detect whether the child has exited.

### Risks and Mitigations

- **Risk**: `cmd/gpustack-operator/main.go` invokes `signalx.Handler()`, whose PID 1 reaper immediately calls `syscall.Wait4` on signaled children and calls `os.Exit(1)` on a second `SIGTERM`/`SIGINT`, colliding with step supervision if Mock mode ran through `gpustack-operator`.
  **Mitigation**: Invoke `/usr/bin/gpustack-forge-step` directly in Mock mode and remove `model-forger run-step` from `gpustack-operator`, keeping `cmd/gpustack-operator/main.go` completely untouched and decoupled.
- **Risk**: `runner-exit-code` written with `0o600` causes `EACCES` when a UID 0 or different-UID `forge-verifier` (with `Capabilities.Drop: ["ALL"]`) reads it after a non-root `forge-runner`, silently skipping verification (`gpustack-step-v1:skipped`).
  **Mitigation**: Create `stepDir` with `0o755` and write `runner-exit-code` atomically with `0o644`, and assert exact file permissions in unit tests.
- **Risk**: A child process spawns a background grandchild that inherits stdout/stderr pipe descriptors and does not exit on `-pgid` `SIGTERM` (for example after `setsid`), hanging pipe reads forever or causing a data race if reader goroutines outlive `Run()`.
  **Mitigation**: Use explicit `os.Pipe()` pairs (`SetReadDeadline(time.Now())` + `Close()` after the `1s` default `PipeDrainGrace`), wait on `wg.Wait()` before `Flush()` and return, and verify with `-race`.
- **Risk**: Mixing `exec.Cmd.Wait()` with `unix.Wait4(-1, ...)` leaks `os.Process`/`pidfd` or causes `ECHILD`; calling `Wait4(-1)` in non-PID-1 `t.Parallel()` unit tests steals sibling subtests' children.
  **Mitigation**: Manage child waiting solely through `unix.Wait4` (`Wait4(-1)` only when `os.Getpid() == 1 || reapAll`; `Wait4(childPid)` otherwise), retry `unix.EINTR`, and call `proc.Release()` immediately after reaping `childPid`.
- **Risk**: `forge-stage-sentinel` copies `gpustack-forge-step` with restrictive `umask`, preventing non-root runner UIDs from executing `/var/run/gpustack/forge/tools/gpustack-forge-step`.
  **Mitigation**: Use `install -m 0755 /usr/bin/gpustack-forge-step /var/run/gpustack/forge/tools/gpustack-forge-step` inside `operatorImage` and verify the command in `sandbox_test.go`.
- **Risk**: `gpustack-forge-step` accidentally gains heavy transitive imports over time, bloating the `16Mi` `forge-tools` volume and per-Pod copy latency.
  **Mitigation**: Enforce automated import-boundary tests in both `pkg/modelforger/step` and `cmd/gpustack-forge-step` forbidding `k8s.io/*`, `cobra`, and `pkg/utils/version`, keeping the binary ~2-3 MiB.
- **Risk**: `make build` / `Dockerfile` changes break `gpustack-operator` lazy-binding verification or misclassify GNU `readelf -d` output on static binaries.
  **Mitigation**: Keep `gpustack-operator`'s `CGO_ENABLED=1` + `readelf -d` lazy-binding check untouched, verify `gpustack-forge-step` via `readelf -h` + `readelf -lW` (no `INTERP` or `DYNAMIC`), and run `gpustack-operator-xbuild-and-verify` on `linux/amd64` and `linux/arm64`.

## Design Details

### Commands

Pinned build and test environment:
- **Local (macOS, `darwin/arm64`)**: Go unit tests (`go test -race -shuffle=on`), local and `GOOS=linux` static cross-builds (`make build gpustack-forge-step`, `readelf -lW` verified locally via Homebrew `readelf`/`llvm-readelf`), Python `uv run pytest`, `make lint`, `make lint python`, and `make lint docs`.
- **Docker / CI (Linux)**: Multi-arch image build (`pack/gpustack-operator/Dockerfile`) and container PID 1 execution checks (`gpustack-operator-xbuild-and-verify`), run once local Docker is started or in GitHub Actions CI.

```bash
# Build both operator (CGO, lazy-bound) and static forge-step (CGO_ENABLED=0)
make build

# Build and verify static gpustack-forge-step locally and for linux/amd64 + linux/arm64
make build gpustack-forge-step
BUILD_OS=linux BUILD_ARCH=amd64 make build gpustack-forge-step
BUILD_OS=linux BUILD_ARCH=arm64 make build gpustack-forge-step

# Run Go unit tests with race detector and shuffle
go test -race -shuffle=on -count=1 ./pkg/modelforger/... ./pkg/modelstore/... ./cmd/gpustack-forge-step/... ./cmd/gpustack-operator/...

# Run Python engine-sentinel tests (after removing forge_step.py and test_forge_step.py)
cd engine-sentinel/python && uv run pytest -W error::ResourceWarning

# Run linters across all touched domains
make lint
make lint python
make lint docs
```

### Project Structure

```text
cmd/
  gpustack-operator/
    main.go                  # Existing operator entrypoint (bypasses signalx for model-forger run-step)
  gpustack-forge-step/
    main.go                  # New static standalone step-wrapper CLI (CGO_ENABLED=0, stdlib flag)
    main_test.go             # CLI subprocess & import-boundary tests
pkg/
  modelforger/
    step/
      protocol.go            # gpustack-step-v1 formatting, LastNonEmptyLine, 0o644 atomic runner-exit-code, RecordOutcome
      step.go                # Core PID 1 process supervisor, signal state machine, Wait4 loop, os.Pipe drain
      step_test.go           # Table-driven unit & live process/signal/reap/drain/import-boundary tests
    cmd.go                   # model-forger run-step delegates to pkg/modelforger/step
    cmd_test.go              # RunForgeStep + gpustack-operator model-forger run-step signal tests
    sandbox.go               # forge-tools volume, forge-stage-sentinel staging, runner/verifier wiring
    sandbox_test.go          # Pod spec & staging/isolation matrix tests
  modelstore/
    step_termination.go      # Delegates StepTerminationPrefix, StepTerminationSkipped, LastNonEmptyLine to pkg/modelforger/step
hack/
  build.sh                   # Build targets defaulting to gpustack-operator + gpustack-forge-step
  lib/build.sh               # CGO_ENABLED=0 static build & readelf -lW verification for gpustack-forge-step
pack/
  gpustack-operator/
    Dockerfile               # Build, verify --version, and install /usr/bin/gpustack-forge-step (0755)
docs/
  README.md                  # Module map index entry for this spec
  contribute/
    development.md           # Document dual build targets for make build
  reference/
    model-deployment-forger-internals.md  # Document forge-tools, gpustack-forge-step, and stage-engine-plugin caveat
AGENTS.md                    # Update cmd/ description for gpustack-operator and gpustack-forge-step
```

### Code Style

Follow repository Go conventions (`snake_case` multi-word filenames, explicit error handling, plain concise comments without decorative symbols or spec task IDs, table-driven tests). Example contract shape for `pkg/modelforger/step`:

```go
package step

import (
	"context"
	"io"
	"time"
)

type Options struct {
	Role               string
	StepDir            string
	TerminationLogPath string
	SkipIfRunnerFailed bool
	PipeDrainGrace     time.Duration
	Command            []string
	Stdout             io.Writer
	Stderr             io.Writer
}

// Run executes opts.Command in its own process group, forwards SIGTERM and SIGINT
// to that process group, records runner-exit-code (0o644) and gpustack-step-v1
// termination metadata, and returns nil on child exit so kubelet starts subsequent containers.
func Run(ctx context.Context, opts Options) error

// RecordOutcome persists an explicit logical exit code and diagnostic message for a step
// without launching a child process (used by cmd/gpustack-forge-step when no command is given).
func RecordOutcome(role, stepDir, termLogPath string, exitCode int32, message string) error
```

### Implementation Plan

- [x] **T1 · Build zero-k8s `pkg/modelforger/step` supervisor and share protocol with `pkg/modelstore`**
      Blocked by: None
      Owns: `pkg/modelforger/step/**`, `pkg/modelstore/step_termination.go`
      Gate: review
      Acceptance: `pkg/modelforger/step` imports only stdlib + `golang.org/x/sys/unix`; implements `gpustack-step-v1:` UTF-8-safe formatting (`<= 4096` B), `0o755` `stepDir` + `0o644` atomic `runner-exit-code`, `--skip-if-runner-failed`, `RecordOutcome`, `Setpgid: true` + `-pgid` (`+childPid` `ESRCH` fallback) signal forwarding, mutex-guarded lifecycle state (`notStarted -> starting -> running -> exited`) with `ctx.Done()` handling and late `defer signal.Stop`, `Wait4(-1)` only when `os.Getpid()==1 || reapAll` (else `Wait4(childPid)`) with `EINTR` retry and `proc.Release()`, explicit `os.Pipe()` + `1s` default `PipeDrainGrace` + `wg.Wait()` before `Flush()`, stdout-before-stderr flush, and `EPIPE`-tolerant draining. `pkg/modelstore/step_termination.go` delegates constants and `LastNonEmptyLine` to `pkg/modelforger/step`.
      Verify: `go test -race -shuffle=on -count=1 ./pkg/modelforger/step/... ./pkg/modelstore/...`

- [x] **T2 · Add standalone static CLI `cmd/gpustack-forge-step`**
      Blocked by: T1
      Owns: `cmd/gpustack-forge-step/**`
      Acceptance: `cmd/gpustack-forge-step` parses `--role`, `--step-dir`, `--termination-log`, `--skip-if-runner-failed`, `--version`, and `-- <command> [args...]` with stdlib `flag` only (no `cobra`, `k8s.io/*`, or `pkg/utils/version`); prints `main.version`/`main.gitCommit` on `--version`; records exit `2` via `step.RecordOutcome` and exits `0` when `<command>` is missing; exits non-zero on invalid flags or role; passes child flags after `--` verbatim; verified by subprocess CLI tests and import-boundary test.
      Verify: `go test -race -shuffle=on -count=1 ./cmd/gpustack-forge-step/... && (tmp=$(mktemp) && trap 'rm -f "$tmp"' EXIT && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-w -s" -o "$tmp" ./cmd/gpustack-forge-step)`

- [x] **T3 · Wire dual build profiles in `hack/build.sh`, `hack/lib/build.sh`, and `pack/gpustack-operator/Dockerfile`**
      Blocked by: T2
      Owns: `hack/build.sh`, `hack/lib/build.sh`, `pack/gpustack-operator/Dockerfile`
      Gate: review
      Acceptance: Default `make build` builds both `gpustack-operator` (`CGO_ENABLED=1`, `-Wl,-z,lazy`, unchanged `readelf -d` lazy-binding check) and `gpustack-forge-step` (`CGO_ENABLED=0`, `-X main.version`/`-X main.gitCommit`, no cross-gcc required, no `-extldflags=-Wl,-z,lazy`); Linux verification for `gpustack-forge-step` asserts via `readelf -h` + `readelf -lW` that neither `INTERP` nor `DYNAMIC` segment exists; `pack/gpustack-operator/Dockerfile` copies `.dist/build/gpustack-forge-step` -> `/out/bin/gpustack-forge-step`, checks `--version`, and installs `/usr/bin/gpustack-forge-step` (`0755`).
      Verify: `make build gpustack-forge-step && BUILD_OS=linux BUILD_ARCH=amd64 make build gpustack-forge-step && BUILD_OS=linux BUILD_ARCH=arm64 make build gpustack-forge-step && make lint`

- [x] **T4 · Wire `pkg/modelforger` External and Mock sandboxes to `gpustack-forge-step` and remove `model-forger run-step`**
      Blocked by: T1
      Owns: `pkg/modelforger/sandbox.go`, `pkg/modelforger/sandbox_test.go`, `pkg/modelforger/cmd.go`, `pkg/modelforger/cmd_test.go`
      Gate: review
      Acceptance: `cmd/gpustack-operator/main.go` remains untouched; `NewForgeRunStepCommand`, `ForgeRunStepOptions`, `RunForgeStep`, `buildExternalRunnerStepScript`, `externalRunnerStepScript`, and duplicate stream/termination helpers are removed; `FormatStep*` delegates to `pkg/modelforger/step`; in `Mock` + `stateOutput.enabled=true`, `forge-runner` and `forge-verifier` execute `/usr/bin/gpustack-forge-step` directly from `operatorImage` (no `forge-tools` volume); in `External` + `stateOutput.enabled=true`, `forge-stage-sentinel` runs first (`InitContainers[0]`), mounts `forge-tools` (`16Mi`) writable, runs `cp -R` for `engine-sentinel` plus `install -m 0755 /usr/bin/gpustack-forge-step /var/run/gpustack/forge/tools/gpustack-forge-step` (keeping `Args` empty and `TerminationMessagePolicy` unset), mounts `forge-tools` read-only on `forge-runner` and `forge-verifier` (never `forge-sentinel` on `forge-runner`; never `forge-tools` on `stage-engine-plugin`, `forge-baseline`, or `forge-hold`), and wraps both with `/var/run/gpustack/forge/tools/gpustack-forge-step`.
      Verify: `go test -race -shuffle=on -count=1 ./pkg/modelforger/...`

- [x] **T5 · Remove Python `forge_step.py` and `test_forge_step.py`**
      Blocked by: T4
      Owns: `engine-sentinel/python/gpustack_engine_sentinel/forge_step.py`, `engine-sentinel/python/tests/test_forge_step.py`
      Acceptance: Both files are removed; no references to `gpustack_engine_sentinel.forge_step` remain in the repository; the full `engine-sentinel` pytest suite and Python lint pass.
      Verify: `cd engine-sentinel/python && uv run pytest -W error::ResourceWarning && cd ../.. && make lint python`

- [x] **T6 · Update internals docs, module map index, development guide, and `AGENTS.md`**
      Blocked by: T3, T4, T5
      Owns: `docs/README.md`, `docs/reference/model-deployment-forger-internals.md`, `docs/contribute/development.md`, `AGENTS.md`
      Acceptance: `docs/README.md` indexes `specs/2026-12-18-static-forge-step-wrapper.md` under `Model Deployment`; `model-deployment-forger-internals.md` documents `forge-tools`, `gpustack-forge-step`, `forge-stage-sentinel` ordering, and the `stage-engine-plugin` distroless caveat; `development.md` and `AGENTS.md` describe `cmd/gpustack-forge-step` and dual build profiles; `make lint docs` passes with 0 errors.
      Verify: `make lint docs`

### Test Plan

[x] I/we understand the owners of the involved components may require updates to existing tests to make this code solid enough prior to committing the changes necessary to implement this enhancement.

#### Prerequisite testing updates

None. Existing tests in [sandbox_test.go](../pkg/modelforger/sandbox_test.go) and [cmd_test.go](../pkg/modelforger/cmd_test.go) are updated in place under T4.

#### Unit tests

- `pkg/modelforger/step`: `2026-12-18` - target `>= 85%` coverage, covering:
  - Cross-UID permissions (`stepDir` `0o755`, `runner-exit-code` `0o644`) and `--skip-if-runner-failed` gating.
  - Pre-start `SIGTERM` (`143`), `SIGINT` (`130`), and canceled `ctx` (`143`) skipping child launch.
  - Repeated `SIGTERM` during child graceful shutdown and post-exit persistence without crashing or misreporting exit codes (`0`, `42`, `127`, `143`).
  - Process-group forwarding (`-pgid`) terminating multi-process child trees (`sh -c 'sleep 30 & wait'`).
  - Detached grandchild holding stdout/stderr open (`setsid` / ignored `SIGTERM`) bounded by `PipeDrainGrace` with zero `-race` or fd leaks.
  - Unified `Wait4(-1)` orphan-reaping path (`reapAll` / Linux `PR_SET_CHILD_SUBREAPER` subprocess test) reaping exited grandchildren without stealing direct child status.
  - Non-PID-1 `t.Parallel()` isolation test verifying concurrent `Run` calls never steal sibling subtests' children.
  - Live unbuffered streaming passthrough, partial stdout/stderr lines (stderr precedence), `\r` progress lines, multi-byte UTF-8 truncation at `4096` bytes, downstream `io.ErrClosedPipe` tolerance, and `exec` missing-binary exit `127`.
  - Automated import-boundary test asserting only stdlib + `golang.org/x/sys/unix` dependencies.
- `cmd/gpustack-forge-step`: `2026-12-18` - target `>= 80%` coverage, covering `--version`, missing `<command>` exit `2` + exit `0`, invalid role/flags non-zero exit, verbatim forwarding of child flags after `--`, live `SIGTERM` forwarding, and import-boundary check (no `k8s.io/*`, `cobra`, or `pkg/utils/version`).
- `pkg/modelforger` and `pkg/modelstore`: `2026-12-18` - target `>= 80%` coverage, covering the full Sandbox Pod matrix (`External` + `stateOutput.enabled=true` with `EnableEnginePlugin=false` and `true`, `stateOutput.enabled=false`, `Mock` + `stateOutput.enabled=true`), volume isolation (`forge-tools` RO on runner/verifier only, `forge-sentinel` never on runner), and a subprocess test invoking `gpustack-operator model-forger run-step` under single and double `SIGTERM`.
- `engine-sentinel/python`: `2026-12-18` - full `uv run pytest -W error::ResourceWarning` pass after removing `forge_step.py` and `test_forge_step.py`.

#### Integration tests

- Build and static ELF verification via `hack/build.sh` and `hack/lib/build.sh`:
  - `make build gpustack-forge-step` (native host + `--version`).
  - `BUILD_OS=linux BUILD_ARCH=amd64 make build gpustack-forge-step` and `BUILD_OS=linux BUILD_ARCH=arm64 make build gpustack-forge-step` (verified via `readelf -h` + `readelf -lW` for zero `INTERP` and `DYNAMIC` segments and binary size `< 16Mi`).
  - `make build gpustack-operator` verifying unchanged `CGO_ENABLED=1` lazy-binding check on Linux builds.
- Multi-arch operator image build (`pack/gpustack-operator/Dockerfile`) via `gpustack-operator-xbuild-and-verify` (when Docker is available locally or in CI), verifying `/usr/bin/gpustack-forge-step --version` and `0755` permissions inside the built image.

#### e2e tests

- Container runtime PID 1 verification (run in local Docker once started or in Linux CI): execute the built static `gpustack-forge-step` binary as PID 1 inside `scratch` / `alpine` / `ubuntu:24.04` containers to verify shell-less execution, cross-UID `0o644` `runner-exit-code` reads under dropped capabilities, and `-pgid` `SIGTERM` forwarding.
- Full Kubernetes cluster E2E (`gpustack-operator-e2e`) is optional for this change because Pod rendering, volume isolation, static ELF linkage, and live PID 1 signal supervision are covered deterministically by unit and container tests; run `gpustack-operator-e2e` before release if cluster validation is desired.

## Alternatives

1. **Keep patching `buildExternalRunnerStepScript` (`/bin/sh` + `awk`)**:
   - Rejected because POSIX shell implementations (`dash`, BusyBox `ash`, `bash`), `awk` dialects (`mawk`, `gawk`, BSD `awk`), and distroless images without `/bin/sh` remain permanent failure sources. Three bugs occurred in three weeks.
2. **Stage `gpustack-operator` itself into `forge-tools`**:
   - Rejected because `gpustack-operator` is dynamically linked (`CGO_ENABLED=1`, glibc) and tens of megabytes in size. It fails on musl/Alpine and older-glibc user images and slows every sandbox Pod startup.
3. **Reuse Argo Workflows `argoexec` or Tekton Pipelines `entrypoint`**:
   - Rejected because both enforce incompatible output/termination protocols, carry much larger dependency trees, and add external image or supply-chain maintenance for ~200 lines of standard-library Go logic we already own.
4. **Replace only `forge-runner` and keep `forge_step.py` for `forge-verifier`**:
   - Rejected because it preserves two parallel implementations of `gpustack-step-v1` and leaves `forge-verifier` without `SIGTERM`/`SIGINT` forwarding or orphan reaping.
5. **Add a separate `forge-stage-tools` initContainer**:
   - Rejected because `forge-stage-sentinel` already runs `operatorImage` in `External` mode. Adding a second trusted `operatorImage` staging container adds per-Pod startup latency and another container name without improving isolation (isolation comes from keeping `forge-tools` and `forge-sentinel` as separate volumes).
6. **Forward signals only to the direct child PID (`+pid`) instead of its process group (`-pgid`)**:
   - Rejected because shell-wrapped or multi-process runner commands often fail to forward `SIGTERM` to GPU worker children, leading to kubelet `SIGKILL` and lost state/diagnostics.

## Open Questions

None. All scope, staging, naming, signal-forwarding, and build-profile decisions are resolved.
