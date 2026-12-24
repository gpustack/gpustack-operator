# Model Artifact API

Evidence: contract. GPUStack server and consoles use `worker.gpustack.ai/v1` to manage model artifacts and inspect
node caches. A node's download progress [is stored on
thresholds](model-delivery-node-store.md#resource); `progress` answers between them, on request, and
stores nothing.

## Contents

- [Resources](#resources)
- [Progress subresource](#progress-subresource)
- [Source subresource](#source-subresource)
- [Authorization](#authorization)
- [GPUStack server capabilities](#gpustack-server-capabilities)
- [Prerequisites and limitations](#prerequisites-and-limitations)

## Resources

| Resource | Scope | Verbs | Printer columns |
| --- | --- | --- | --- |
| `modelartifacts.v1.worker.gpustack.ai` | namespaced | create, get, list, watch, update, patch, delete; subresource `progress` | Name, Source, Revision (12 characters), Size, Ready, Downloading, Resolved; Age with `-o wide` |
| `modelkernelartifacts.v1.worker.gpustack.ai` | namespaced | create, get, list, watch, update, patch, delete; subresource `source` | Name, Source, Engine, Arch, Size, Ready, Resolved, Quarantined; Age with `-o wide` |
| `modelprefetches.v1.worker.gpustack.ai` | namespaced | create, get, list, watch, update, patch, delete | Name, Artifact, Binding, Ready, Desired, Available; Age with `-o wide` |
| `nodemodelstores.v1.worker.gpustack.ai` | cluster | `get`, `list`, `watch`, `delete` | Name, Ready, Used, Models, Downloading; Age with `-o wide` |

```bash
kubectl get modelartifacts.v1.worker.gpustack.ai,modelprefetches.v1.worker.gpustack.ai -n team-a
kubectl get nodemodelstores.v1.worker.gpustack.ai
```

`worker.gpustack.ai/v1` is the public API. A bare `kubectl get nms` or
`kubectl get modelartifacts.worker.gpustack.ai` uses it.

- `ModelArtifact` and `ModelPrefetch` expose no writable *`status`* subresource. The worker owns their
  status; updating either main resource preserves its stored status, and `ModelPrefetch` adds no
  `progress` subresource because per-node facts already live on `NodeModelStore`.
- `NodeModelStore` supports reads and deletion. The worker manages its *`spec`*, and each node's plugin
  reports *`status`*. Deletion supports Kubernetes garbage collection; the worker recreates the object
  while its node runs the plugin.
- Resource fields are described in [Model Artifact](../docs/modules/model-delivery/artifact/index.md#configuration),
  [Model Prefetch](../docs/modules/model-delivery/prefetch/index.md), and [Node Model Store](model-delivery-node-store.md#resource).

## Progress subresource

```bash
kubectl get --raw "/apis/worker.gpustack.ai/v1/namespaces/<ns>/modelartifacts/<name>/progress"
```

```yaml
kind: ModelArtifactProgress
apiVersion: worker.gpustack.ai/v1
metadata:
  name: qwen-72b
  namespace: team-a
timestamp: "2026-09-26T00:00:00Z"  # when it was computed
manifestDigest: sha256:...
sizeBytes: 145424101604
ready: 1  # nodes holding the content published
downloading: 2  # nodes downloading it
failed: 1  # nodes waiting to retry a failed attempt
downloadingPercent: 42  # the downloading nodes' mean, whole percent
downloadingBytes: 123482472448  # what the downloading nodes hold, summed
live: 2  # nodes contributing live bytes; other nodes contribute stored progress
failureReasons:
  - reason: SourceUnavailable
    count: 1
```

- **It is computed on each request and never written.** The worker reads the artifact and the
  `NodeModelStore`s listing its digest; for each node downloading it, it reads that node's plugin
  for its running downloads. The request is bounded at 13 seconds. Live reads cover at most
  64 downloading nodes; a node past that cap,
  or one that does not answer within the request's budget, contributes the bytes it last wrote and
  is not counted in `live`.
- **It names no node.** It is namespaced and tenants read it; node names would give every tenant the
  cluster's topology. Read `NodeModelStore` for the node-level details.
- **The mean covers the downloading nodes only**, each downloading a whole copy; a node starting a
  download does not pull the ready ones down. *`downloadingPercent`* is absent while none downloads.
- **Nothing to count** answers zeros and a *`reason`*: the artifact is not resolved yet, or its claim
  source is mounted from its volume and never downloaded.
- **The counts describe the content.** Artifacts with the same digest, in any namespace, see the same
  nodes; only numbers cross.

## Source subresource

`GET /apis/worker.gpustack.ai/v1/namespaces/<ns>/modelkernelartifacts/<name>/source` streams
allowlisted plain-text GPU kernel sources (`.cu`, `.hip`, `.py`) from a ready `model-manager`
plugin `Pod`. It supports `ModelKernelArtifactSourceOptions` query parameters `format` (`text`
default, or `tar.gz`) and `kernelKey` (one canonical `LocalKernelKey`, `/` URL-encoded as `%2F`).

```bash
kubectl get --raw \
  "/apis/worker.gpustack.ai/v1/namespaces/<ns>/modelkernelartifacts/<name>/source"

kubectl get --raw \
  "/apis/worker.gpustack.ai/v1/namespaces/<ns>/modelkernelartifacts/<name>/source?format=tar.gz" \
  > kernel-sources.tar.gz
```

- **`format=text` (`text/plain; charset=utf-8`)**: Streams entries sorted by ascending
  `LocalKernelKey`, each preceded by `=== <localKernelKey> (sources/<slug>.<ext>) ===` and
  separated by one blank line.
- **`format=tar.gz` (`application/gzip`)**: Streams a deterministic gzipped tar archive (`mode`
  `0444`, `uid`/`gid` `0`, `mtime` epoch `0`) containing only `dispatch-manifest.json`, `LICENSE`,
  and `sources/<slug>.<ext>` sorted lexicographically.
- **Status codes**: `200` streams verified source; `400` (`ImageSourceUnsupported`) rejects
  *`spec.source.image`*; `404` reports a missing artifact, absent `kernelKey`, or legacy artifact
  without a resolvable sibling `ModelDeploymentForgerStateArtifact`; `409` (`ArtifactNotResolved`)
  reports an unresolved artifact; `422` rejects invalid options; `503` (`SourceUnavailable`)
  reports no ready plugin `Pod` holding the digest.
- **Quarantine and legacy fallback**: Quarantined artifacts remain readable for post-mortem
  inspection. Pre-embedded `nodeStore` artifacts transparently resolve allowlisted plain-text
  source blobs from the sibling `ModelDeploymentForgerStateArtifact` without exposing binaries.

## Authorization

The aggregated API server authorizes each request with Kubernetes RBAC through delegated
authorization: `get` on `modelartifacts/progress` or `modelkernelartifacts/source` in the
artifact's namespace. `get modelartifacts` or `get modelkernelartifacts` alone does not grant
either subresource. The chart grants tenants nothing in this group; an administrator gives a
tenant's subjects a `Role` such as:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: model-artifact-reader
  namespace: team-a
rules:
  - apiGroups:
      - worker.gpustack.ai
    resources:
      - modelartifacts
      - modelartifacts/progress
    verbs:
      - get
      - list
      - watch
```

Grant forged kernel source inspection separately with a dedicated `Role`:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: kernel-source-auditor
  namespace: team-a
rules:
  - apiGroups:
      - worker.gpustack.ai
    resources:
      - modelkernelartifacts
    verbs:
      - get
      - list
  - apiGroups:
      - worker.gpustack.ai
    resources:
      - modelkernelartifacts/source
    verbs:
      - get
```

A subject with that `Role` in `team-a` reads `team-a`'s progress and is refused another namespace's.
`nodemodelstores` is cluster-scoped: grant it with a `ClusterRole` to administrators and GPUStack
server only.

## GPUStack server capabilities

The table matches each GPUStack server capability to the API surface that covers it; the gap
column names what is missing and who owns it.

| GPUStack server | Operator API | Gap and owner |
| --- | --- | --- |
| A source: Hugging Face repository, ModelScope model, local path | `ModelArtifact.spec.source`: *`huggingFace`* or *`modelScope`*; a local path is a *`persistentVolumeClaim`* source | none |
| One file of a repository (`huggingface_filename`, a GGUF) | *`allowPatterns`* with a single `<file>` entry | none |
| A model file per worker, its `state` and `state_message` | the node's *`status.models[]`* entry: `state`, *`reason`*, *`message`* | none |
| `download_progress` and *`size`* | the entry's *`downloadedBytes`* and *`sizeBytes`*; live through `progress`; the artifact's *`status.nodes`* | none |
| `resolved_paths` on the worker | the fixed mount path in the consumer's container; host paths are never exposed | by design |
| `local_dir` | none: the plugin owns the cache layout | by design |
| Listing a worker's model files | `NodeModelStore` get, list, watch | none |
| Download to a worker ahead of use | a [ModelPrefetch](../docs/modules/model-delivery/prefetch/index.md) naming nodes | none |
| Delete with `cleanup_on_delete` | delete the prefetch; collection after the last reference and its grace | none |
| `reset` (retry now) | automatic backoff to *`retryTime`* | not planned |
| One row per source per worker | one entry per digest per node, shared by artifacts with the same content | none |
| Prefer workers holding the files | [placement preference](topology-scheduling.md#node-delivered-model-placement), compute first | none |
| LoRA and draft-model files | not in this batch | later |
| Tenant scope | the artifact's namespace; the node store names no tenant | none |

## Prerequisites and limitations

- **The aggregated API**, `apiregistration.k8s.io/v1`, and delegated authentication and
  authorization (`TokenReview`, `SubjectAccessReview`): available on every version the chart
  installs on.
- **Live bytes need the plugin's `Pod` reachable from the worker** on its HTTPS port. A `NetworkPolicy`
  that blocks it leaves the stored values, and `live` says how many nodes answered.
- **No watch on `progress`**: it answers one request. Watch `NodeModelStore`s for changes.

---

**See also** — [Model Artifact](../docs/modules/model-delivery/artifact/index.md) for the artifact itself ·
[Node Model Store](model-delivery-node-store.md) for each node's entries and the progress write rule ·
[Node-to-Node Sync](../docs/modules/model-delivery/prefetch/index.md#node-to-node-sync) for where a node's bytes come from ·
[Model Deployment Metrics](model-deployment-metrics.md) for the other subresource built
the same way.
