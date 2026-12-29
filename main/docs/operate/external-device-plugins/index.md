# External Device Plugins

GPUStack's managed accelerator allocator (`deviceManager.allocator.accelerator.enabled: true`) stays
the default and recommended mode because it provides logical slicing and hardware partitioning.

Clusters that already run a vendor device plugin (such as NVIDIA or MetaX GPU Operator) can opt out
of GPUStack's allocator to reuse the external plugin, while unified `gpustack-sshd` provides
accelerated SSH `Instance`s across both `Managed` and `External` pools.
The recorded end-to-end example is the [External Device Plugin Walkthrough](/gpustack-operator/main/docs/walkthroughs/devices/external-gpu-operator/index.md).

## Contents

- [Allocator switches](#allocator-switches)
- [External shared mapping](#external-shared-mapping)
- [External mode boundaries](#external-mode-boundaries)
- [Mode switching runbook](#mode-switching-runbook)


## Allocator switches

Disable GPUStack's accelerator device plugins cluster-wide or per manufacturer while keeping
discovery, single-node topology, metrics, and *RDMA* allocation active:

```yaml
deviceManager:
  allocator:
    accelerator:
      enabled: true   # default; set false to reuse external vendor plugins cluster-wide
    rdma:
      enabled: true   # default; independent of accelerator allocation
global:
  manufacturers:
    nvidia:
      allocator:
        enabled: null  # null inherits cluster-wide; false uses external, true forces managed
        external:
          shared:
            enabled: false
            resourceName: ""
    ascend:  # every manufacturer accepts the same allocator tree; shown for the resourceName override
      resourceName: huawei.com/Ascend910  # override for external Ascend910 (Ascend310P uses huawei.com/Ascend310P)
```

- **Per-manufacturer override**: `global.manufacturers.<mfr>.allocator.enabled` accepts `true`,
  `false`, or `null` (default, inherits `deviceManager.allocator.accelerator.enabled`), letting mixed
  clusters run one vendor in external mode and another in managed mode. To clear a prior override
  back to `null` in Helm 3, pass `--reset-then-reuse-values --set global.manufacturers.<mfr>.allocator.enabled=null`
  (plain `--reuse-values --set ...=null` preserves the stored boolean override).
- **Independent *RDMA* allocation**: `deviceManager.allocator.rdma.enabled` controls
  `device.gpustack.ai/rdma*` plugins separately from accelerator allocation.
- **Ascend and Intel resource names**: Override `global.manufacturers.<mfr>.resourceName` for a
  matching external key (for example `huawei.com/Ascend910`, `huawei.com/Ascend310P`,
  `gpu.intel.com/i915`, or `gpu.intel.com/xe`). Only one extended resource name per manufacturer is
  supported per cluster; heterogeneous multi-resource-name Ascend or Intel pools are unsupported.
- **CDI-only vendor operators**: On clusters where an external operator uses Container Device
  Interface (CDI) without a `RuntimeClass` handler (such as NVIDIA GPU Operator with
  `cdi.enabled: true`), set `global.manufacturers.<mfr>.runtimeInjectsDriver: false` and
  `deviceManager.runtimeClasses.enabled: false` so `device-manager` omits `runtimeClassName` and
  the chart does not create an unused `RuntimeClass`.

See [Installation Modes](/gpustack-operator/main/docs/operate/installation-modes/index.md#configuration) for every component and subchart
switch with its default, and the image-mode flag each maps to.

## External shared mapping

When a manufacturer runs in external mode, set
`global.manufacturers.<mfr>.allocator.external.shared.enabled=true` to borrow a vendor plugin
configured for **10 shares per physical card** (`SharedResourceMaxSize = 10`, `160,000` credits).

Setting `external.shared.enabled=true` while the manufacturer's effective mode is `Managed` fails
Helm template validation, even when `deviceManager.enabled=false`.

- **Pattern A (dedicated shared resource name)**: Set `allocator.external.shared.resourceName` to
  the vendor shared key (NVIDIA `nvidia.com/gpu.shared`, MetaX `metax-tech.com/shared-gpu`, or
  Enflame `enflame.com/shared-gcu`). Exclusive and shared nodes coexist; advertising both
  `<base> > 0` and `<sharedRes> > 0` on one `Node` fails closed (`AmbiguousExternalResources`).
  See [External Device Plugin Walkthrough](/gpustack-operator/main/docs/walkthroughs/devices/external-gpu-operator/index.md).
- **Pattern B (same-name overcommit)**: Leave `allocator.external.shared.resourceName` empty (or
  equal to `<base>`) for plugins advertising 10 shares under `<base>` (NVIDIA un-renamed
  time-slicing, Ascend 310B/310P, Biren, Cambricon, Iluvatar, or Kunlunxin). Kueue maps `<base>`
  to `0.1` card (`160,000` credits), making external nodes shared-only (`EX=0`,
  `SH=10 * physicalCards`).
- **Workload request contract**: Standalone Kueue `Pod`s requesting `<base>.shared` are rewritten to
  `<sharedRes>` (or `<base>` in Pattern B) at `Pod` creation. Because Kueue TAS evaluates `Job`,
  `Deployment`, and other controller `Workload` templates before any `Pod` exists, those templates
  must request `<sharedRes>` (Pattern A) or `<base>` (Pattern B) directly.
- **Multi-share and capacity conditions**: Multi-share external requests (`qty > 1`) count total
  free shares on a node and do not guarantee distinct-card spread (vendor plugins may place shares
  on the same card). Advertising fewer than `10 * physicalCards` shares reports
  `ExternalCapacityDegraded=True` (`PartialExternalSharedCapacity`); advertising more caps usable
  shares at `10 * physicalCards` with `ExternalCapacityWarning=True`
  (`ExternalSharedCapacityOverAdvertised`).

| Manufacturer | Whole resource | External shared pattern | External shared key |
|---|---|---|---|
| Ascend | `huawei.com/npu` | Pattern B | `huawei.com/npu` (310B/310P `--shareDevCount=10`) |
| Biren | `birentech.com/gpu` | Pattern B | `birentech.com/gpu` |
| Cambricon | `cambricon.com/mlu` | Pattern B | `cambricon.com/mlu` (`--mode=env-share`) |
| Enflame | `enflame.com/gcu` | Pattern A | `enflame.com/shared-gcu` (`gcushare`) |
| Iluvatar | `iluvatar.com/gpu` | Pattern B | `iluvatar.com/gpu` (`timeSlicing`) |
| Kunlunxin | `kunlunxin.com/xpu` | Pattern B | `kunlunxin.com/xpu` (`xpu-device-plugin --enable-xpushare=true`) |
| MetaX | `metax-tech.com/gpu` | Pattern A | `metax-tech.com/shared-gpu` (`shareNum: 10`) |
| NVIDIA | `nvidia.com/gpu` | Pattern A or B | `nvidia.com/gpu.shared` (`renameByDefault: true`) or `nvidia.com/gpu` |

## External mode boundaries

External mode supports whole-card `Exclusive` and (when opted in) 10-shares-per-card `Shared`
allocations:

- **Supported workloads**: Whole-card `Pod`s and external `.shared` / `<sharedRes>` `Pod`s (including
  foreign non-Kueue `Pod`s), `Instance`s (with or without SSH), `ModelDeployment`s (create, rollout,
  graceful retirement, Elastic *EP*), and `ModelDeploymentForger`.
- **Rejected capabilities**: Requests for `.sliced*` and `.partitioned*` are rejected at admission
  on `External` pools.
- **Shared vs exclusive pool boundaries**: Requests for `.shared` / `<sharedRes>` are rejected on
  External `Exclusive`-only pools (`SH == 0`). Whole-card `Exclusive` submissions (`Pod`, `Instance`,
  `ModelDeployment`, and `ModelDeploymentForger`) are rejected on External `Shared`-only pools
  (`EX == 0 && SH > 0`).
- **Unified SSH support**: Newly created SSH-enabled `Instance`s run static `gpustack-sshd` inside
  `main`, so accelerated SSH `Instance`s work on `External`, `Mixed`, and `Managed` pools alike. The
  legacy `device.gpustack.ai/<mfr>.visibility` resource is deprecated for two releases (tracked in
  [gpustack/gpustack-operator#1043](https://github.com/gpustack/gpustack-operator/issues/1043)).
- **Vendor MIG**: Vendor-managed MIG resources (`nvidia.com/mig-*`) are not modeled as GPUStack
  partitioning pools.

## Mode switching runbook

Same-node, same-manufacturer `Managed` and `External` plugins cannot share kubelet simultaneously.
Live hot-swap without draining is unsupported because kubelet does not transfer live device leases
between device plugins, and un-drained `Pod`s fail `Devices` reconciliation closed:

1. Cordon every `Node` of the switched manufacturer: `kubectl cordon <node>`.
2. Drain live accelerated `Pod`s off those nodes:
   `kubectl drain <node> --ignore-daemonsets --delete-emptydir-data`.
3. Update Helm values (`deviceManager.allocator.accelerator.enabled` or
   `global.manufacturers.<mfr>.allocator.enabled`) and start or stop the external vendor plugin, then
   wait until `Node.status.allocatable` reflects the target plugin.
4. Uncordon the `Node`s: `kubectl uncordon <node>`.

Because the chart hardcodes `RollingUpdate` (`maxUnavailable: 1`) on `device-manager` `DaemonSet`s
with no `updateStrategy` value, a `helm upgrade` rolls every node of that manufacturer together —
drain all of them before upgrading. On clusters with pre-installed NVIDIA drivers, verify nodes
omit `nvidia.com/gpu.deploy.operands=false` when reusing NVIDIA GPU Operator's device plugin.

When switching a manufacturer that used a custom Pattern A `allocator.external.shared.resourceName`
(such as `metax-tech.com/shared-gpu` or Enflame `enflame.com/shared-gcu`) back to `Managed` mode,
drain all running external shared `Pod`s first. Keep `resourceName` set with `enabled: false`
during the transition upgrade so `device-manager` catches un-drained `Pod`s with `DrainRequired`.

On Enflame, keeping `resourceName: enflame.com/shared-gcu` set during the transition upgrade is
essential because `gcushare` issues hyphenated shared device IDs that cannot match the physical-ID
fallback if `resourceName` is cleared before all running external shared `Pod`s are drained.

When switching a Pattern B manufacturer (`allocator.external.shared.resourceName` empty or equal to
`<base>`) back to whole-card external mode, drain active GPU `Pod`s and revert the vendor device
plugin to `replicas: 1` before or alongside setting `allocator.external.shared.enabled=false`.
Leaving `replicas: 10` active under `<base>` while `external.shared.enabled=false` makes GPUStack
treat `<base>` as whole cards and flag `ExternalCapacityWarning`.

---

**See also** — [Vendor Prerequisites](/gpustack-operator/main/docs/getting-started/vendor-prerequisites/index.md) (per-vendor driver and toolkit preparation) · [Installation Modes](/gpustack-operator/main/docs/operate/installation-modes/index.md) (exhaustive chart-toggle inventory) · [Accelerator Requests](/gpustack-operator/main/docs/modules/devices/requests/index.md) (resource keys and request rules) · [External Device Plugin Walkthrough](/gpustack-operator/main/docs/walkthroughs/devices/external-gpu-operator/index.md) (recorded end-to-end example)

**Next** → [High Availability Operations](/gpustack-operator/main/docs/operate/high-availability/index.md) — configure control-plane replicas and disruption budgets.
