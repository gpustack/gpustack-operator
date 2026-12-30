{{/*
Chart name, optionally overridden by .Values.nameOverride.
*/}}
{{- define "gpustack-operator.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Fully qualified app name used as the base of resource names.
When the release name already contains the chart name, it is used as-is so that
`helm install gpustack-operator .` yields the conventional "gpustack-operator" base.
*/}}
{{- define "gpustack-operator.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := include "gpustack-operator.name" . -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Namespace to deploy into.
*/}}
{{- define "gpustack-operator.namespace" -}}
{{- default .Release.Namespace .Values.namespaceOverride -}}
{{- end -}}

{{/*
Chart label value, e.g. "gpustack-operator-0.5.0".
*/}}
{{- define "gpustack-operator.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Worker (control plane) resource name: "<fullname>-worker".
*/}}
{{- define "gpustack-operator.worker.fullname" -}}
{{- printf "%s-worker" (include "gpustack-operator.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Device-manager resource name: "<fullname>-device-manager".
*/}}
{{- define "gpustack-operator.deviceManager.fullname" -}}
{{- printf "%s-device-manager" (include "gpustack-operator.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Model-manager resource name: "<fullname>-model-manager".
*/}}
{{- define "gpustack-operator.modelManager.fullname" -}}
{{- printf "%s-model-manager" (include "gpustack-operator.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Resolved operator image reference "{registry/}{namespace/}repository:tag" for a component.
Overlays the component's `image` overrides on the chart-level `image` defaults.
When global.imageNamespace is non-empty it replaces the namespace segment of
`image.repository`; when global.imageRegistry is non-empty it replaces the registry
segment, which is the first path segment carrying a "." or a ":". Each falls back to
what `image.repository` already encodes.
Pass a dict: (dict "root" $ "overrides" .Values.worker.image).
Tag defaults to "v<.Chart.AppVersion>" when unset, with any "v" the appVersion already carries
trimmed first: whoever packages this chart decides that spelling, and a doubled "v" names an
image tag no registry serves.
*/}}
{{- define "gpustack-operator.image" -}}
{{- $root := .root -}}
{{- $image := merge (deepCopy .overrides) $root.Values.image -}}
{{- $repository := $image.repository -}}
{{- $registry := "" -}}
{{- $segments := splitList "/" $repository -}}
{{- if and (gt (len $segments) 1) (or (contains "." (first $segments)) (contains ":" (first $segments))) -}}
{{- $registry = first $segments -}}
{{- $repository = join "/" (rest $segments) -}}
{{- end -}}
{{- with $root.Values.global.imageNamespace -}}
{{- $repository = printf "%s/%s" . (last (splitList "/" $repository)) -}}
{{- end -}}
{{- /*
    `global.hub` is accepted as an alias so an umbrella chart carrying Istio-derived
    subcharts — which read `hub` and will keep doing so upstream — can mirror every
    image with one value instead of two that must be kept equal. `imageRegistry` wins
    when both are set, so a release already setting it is unaffected.
  */ -}}
{{- with (coalesce $root.Values.global.imageRegistry $root.Values.global.hub) -}}
{{- $registry = trimSuffix "/" . -}}
{{- end -}}
{{- with $registry -}}
{{- $repository = printf "%s/%s" . $repository -}}
{{- end -}}
{{- $tag := default (printf "v%s" (trimPrefix "v" $root.Chart.AppVersion)) $image.tag -}}
{{- printf "%s:%s" $repository $tag -}}
{{- end -}}

{{/*
Resolved image reference "{registry/}{namespace/}repository{:tag|@digest}" for a full image
string (such as an entry of `modelTransfer.images`). Applies `global.imageNamespace` and
`global.imageRegistry` (or `global.hub`) with the same rules as `gpustack-operator.image`, while
preserving the reference's own tag or digest verbatim.
Pass a dict: (dict "root" $ "ref" $image).
*/}}
{{- define "gpustack-operator.imageRef" -}}
{{- $root := .root -}}
{{- $ref := .ref | toString -}}
{{- $repository := $ref -}}
{{- $suffix := "" -}}
{{- if contains "@" $ref -}}
{{- $parts := splitList "@" $ref -}}
{{- $repository = first $parts -}}
{{- $suffix = printf "@%s" (join "@" (rest $parts)) -}}
{{- else -}}
{{- $slashParts := splitList "/" $ref -}}
{{- $lastSeg := last $slashParts -}}
{{- if contains ":" $lastSeg -}}
{{- $colonParts := splitList ":" $lastSeg -}}
{{- $tag := last $colonParts -}}
{{- $nameOnly := join ":" (initial $colonParts) -}}
{{- if gt (len $slashParts) 1 -}}
{{- $repository = printf "%s/%s" (join "/" (initial $slashParts)) $nameOnly -}}
{{- else -}}
{{- $repository = $nameOnly -}}
{{- end -}}
{{- $suffix = printf ":%s" $tag -}}
{{- end -}}
{{- end -}}
{{- $registry := "" -}}
{{- $segments := splitList "/" $repository -}}
{{- if and (gt (len $segments) 1) (or (contains "." (first $segments)) (contains ":" (first $segments))) -}}
{{- $registry = first $segments -}}
{{- $repository = join "/" (rest $segments) -}}
{{- end -}}
{{- with $root.Values.global.imageNamespace -}}
{{- $repository = printf "%s/%s" . (last (splitList "/" $repository)) -}}
{{- end -}}
{{- with (coalesce $root.Values.global.imageRegistry $root.Values.global.hub) -}}
{{- $registry = trimSuffix "/" . -}}
{{- end -}}
{{- with $registry -}}
{{- $repository = printf "%s/%s" . $repository -}}
{{- end -}}
{{- printf "%s%s" $repository $suffix -}}
{{- end -}}

{{/*
Resolved image pull policy for a component, overlaying its `image` overrides on
the chart-level `image` defaults. A non-empty global.imagePullPolicy outranks both,
so that one value governs this chart's workloads and its subcharts' alike. It has to
outrank rather than fill a gap: `image.pullPolicy` carries a non-empty default, which
a fallback could never displace.
Pass a dict: (dict "root" $ "overrides" .Values.worker.image).
*/}}
{{- define "gpustack-operator.imagePullPolicy" -}}
{{- $image := merge (deepCopy .overrides) .root.Values.image -}}
{{- default $image.pullPolicy .root.Values.global.imagePullPolicy -}}
{{- end -}}

{{/*
Common labels added to every resource.
*/}}
{{- define "gpustack-operator.commonLabels" -}}
helm.sh/chart: {{ include "gpustack-operator.chart" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/part-of: gpustack-operator
{{- with .Values.commonLabels }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{/*
Worker metadata labels.
*/}}
{{- define "gpustack-operator.worker.labels" -}}
{{ include "gpustack-operator.commonLabels" . }}
app.kubernetes.io/component: operator
app.kubernetes.io/name: {{ include "gpustack-operator.worker.fullname" . }}
{{- end -}}

{{/*
Worker selector labels. Kept minimal and stable across upgrades (immutable selectors).
*/}}
{{- define "gpustack-operator.worker.selectorLabels" -}}
app.kubernetes.io/part-of: gpustack-operator
app.kubernetes.io/component: operator
app.kubernetes.io/name: {{ include "gpustack-operator.worker.fullname" . }}
{{- end -}}

{{/*
Device-manager metadata labels.
*/}}
{{- define "gpustack-operator.deviceManager.labels" -}}
{{ include "gpustack-operator.commonLabels" . }}
app.kubernetes.io/component: device-manager
app.kubernetes.io/name: {{ include "gpustack-operator.deviceManager.fullname" . }}
{{- end -}}

{{/*
Device-manager selector labels. Kept minimal and stable across upgrades.
*/}}
{{- define "gpustack-operator.deviceManager.selectorLabels" -}}
app.kubernetes.io/part-of: gpustack-operator
app.kubernetes.io/component: device-manager
app.kubernetes.io/name: {{ include "gpustack-operator.deviceManager.fullname" . }}
{{- end -}}

{{/*
Model-manager metadata labels.
*/}}
{{- define "gpustack-operator.modelManager.labels" -}}
{{ include "gpustack-operator.commonLabels" . }}
app.kubernetes.io/component: model-manager
app.kubernetes.io/name: {{ include "gpustack-operator.modelManager.fullname" . }}
{{- end -}}

{{/*
Model-manager selector labels. Kept minimal and stable across upgrades.
*/}}
{{- define "gpustack-operator.modelManager.selectorLabels" -}}
app.kubernetes.io/part-of: gpustack-operator
app.kubernetes.io/component: model-manager
app.kubernetes.io/name: {{ include "gpustack-operator.modelManager.fullname" . }}
{{- end -}}

{{/*
Model-transfer resource name: "<fullname>-model-transfer". The per-manufacturer
resources suffix it: "<name>-<manufacturer>". Both the DaemonSet names and the
serving-certificate Secret names are derived from this one helper, so the Go
renderer that has to find a vendor's public CA can derive the same names.
*/}}
{{- define "gpustack-operator.modelTransfer.fullname" -}}
{{- printf "%s-model-transfer" (include "gpustack-operator.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Model-transfer metadata labels.
*/}}
{{- define "gpustack-operator.modelTransfer.labels" -}}
{{ include "gpustack-operator.commonLabels" . }}
app.kubernetes.io/component: model-transfer
app.kubernetes.io/name: {{ include "gpustack-operator.modelTransfer.fullname" . }}
{{- end -}}

{{/*
Model-transfer selector labels. Kept minimal and stable across upgrades; the
per-manufacturer `gpustack.ai/manufacturer` label is added beside these in the
DaemonSet's selector, matching the device-manager's identity pattern.
*/}}
{{- define "gpustack-operator.modelTransfer.selectorLabels" -}}
app.kubernetes.io/part-of: gpustack-operator
app.kubernetes.io/component: model-transfer
app.kubernetes.io/name: {{ include "gpustack-operator.modelTransfer.fullname" . }}
{{- end -}}

{{/*
Parse a Kubernetes memory quantity into a whole number of bytes, so a rendered
limit can be checked against a rendered byte budget instead of silently
coexisting with it. Accepts the plain-integer and the binary (KiEi) and decimal
(kE) suffix spellings a quantity accepts; anything else returns an empty string
and the caller decides whether that is fatal. Helm has no quantity type, so the
check runs on strings and a mis-spelled value must not quietly pass as zero.
*/}}
{{- define "gpustack-operator.memoryBytes" -}}
{{- $quantity := toString . -}}
{{- $match := regexFind "^[0-9]+(\\.[0-9]+)?" $quantity -}}
{{- if $match -}}
{{- $suffix := trimPrefix $match $quantity -}}
{{- $factor := 0.0 -}}
{{- if eq $suffix "Ki" -}}{{- $factor = 1024.0 -}}
{{- else if eq $suffix "Mi" -}}{{- $factor = 1048576.0 -}}
{{- else if eq $suffix "Gi" -}}{{- $factor = 1073741824.0 -}}
{{- else if eq $suffix "Ti" -}}{{- $factor = 1099511627776.0 -}}
{{- else if eq $suffix "Pi" -}}{{- $factor = 1125899906842624.0 -}}
{{- else if eq $suffix "Ei" -}}{{- $factor = 1152921504606846976.0 -}}
{{- else if eq $suffix "k" -}}{{- $factor = 1000.0 -}}
{{- else if eq $suffix "K" -}}{{- $factor = 1000.0 -}}
{{- else if eq $suffix "M" -}}{{- $factor = 1000000.0 -}}
{{- else if eq $suffix "G" -}}{{- $factor = 1000000000.0 -}}
{{- else if eq $suffix "T" -}}{{- $factor = 1000000000000.0 -}}
{{- else if eq $suffix "P" -}}{{- $factor = 1000000000000000.0 -}}
{{- else if eq $suffix "E" -}}{{- $factor = 1000000000000000000.0 -}}
{{- else if eq $suffix "" -}}{{- $factor = 1.0 -}}
{{- end -}}
{{- if gt $factor 0.0 -}}
{{- mulf (float64 $match) $factor | int64 -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Kueue's "resources.transformations": every accelerator resource key mapped onto its
manufacturer's single credits resource, so a ClusterQueue can advertise one credit budget
instead of one per allocation mode. Derived from global.manufacturers rather than stated, so a
row added there is admissible with no second edit — and rendered here, in the parent, because
a subchart's values are merged rather than templated (a patch has Kueue's manager-config
include this).

The credit basis is pkg/nodefeature's: one whole card is CreditsPerCard credits, a shared
ownership CreditsPerCard/SharedResourceMaxSize, and one fine-grained unit — sliced or
partitioned — CreditsPerCard/ResourceMaxUnits. Every per-mode value stays an integer, so
Kueue's int64 quantization (which ceils a non-CPU resource) never rounds a fractional credit up
to 1. The three constants are restated here; a Go test renders this chart and holds the result
equal to what pkg/nodefeature computes.
*/}}
{{- define "gpustack-operator.kueue.transformations" -}}
{{- include "gpustack-operator.validateManufacturers" . -}}
{{- $creditsPerCard := 1600000 -}}
{{- $sharedMaxSize := 10 -}}
{{- $resourceMaxUnits := 1600000 -}}
{{- $sharedCredits := div $creditsPerCard $sharedMaxSize -}}
{{- range $manu := (keys .Values.global.manufacturers | sortAlpha) }}
{{- $row := index $.Values.global.manufacturers $manu }}
{{- if kindIs "map" $row }}
{{- $credits := printf "credits.gpustack.ai/%s" $manu }}
{{- $base := $row.resourceName }}
{{- $extSharedEnabled := false }}
{{- $extSharedRes := "" }}
{{- if and (hasKey $row "allocator") (kindIs "map" $row.allocator) }}
{{-   if and (hasKey $row.allocator "external") (kindIs "map" $row.allocator.external) }}
{{-     if and (hasKey $row.allocator.external "shared") (kindIs "map" $row.allocator.external.shared) }}
{{-       $extShared := $row.allocator.external.shared }}
{{-       if and (hasKey $extShared "enabled") (kindIs "bool" $extShared.enabled) $extShared.enabled }}
{{-         $extSharedEnabled = true }}
{{-         if and (hasKey $extShared "resourceName") (kindIs "string" $extShared.resourceName) }}
{{-           $extSharedRes = trim $extShared.resourceName }}
{{-         end }}
{{-       end }}
{{-     end }}
{{-   end }}
{{- end }}
{{- $patternB := and $extSharedEnabled (or (eq $extSharedRes "") (eq $extSharedRes $base)) }}
- input: {{ $base }}
  strategy: Replace
  outputs:
    {{ $credits }}: {{ ternary $sharedCredits $creditsPerCard $patternB | quote }}
- input: {{ $base }}.shared
  strategy: Replace
  outputs:
    {{ $credits }}: {{ $sharedCredits | quote }}
{{- if and $extSharedEnabled (not $patternB) (ne $extSharedRes (printf "%s.shared" $base)) }}
- input: {{ $extSharedRes }}
  strategy: Replace
  outputs:
    {{ $credits }}: {{ $sharedCredits | quote }}
{{- end }}
- input: {{ $base }}.sliced.units
  strategy: Replace
  multiplyBy: {{ $base }}.sliced
  outputs:
    {{ $credits }}: {{ div $creditsPerCard $resourceMaxUnits | quote }}
{{- if $row.partitionKind }}
{{- /*
  A partition request is confined to a single card, so its units already carry the whole charge
  and are multiplied by no counting resource — unlike the logical/sliced family, whose units are
  spread across however many cards the ".sliced" token grants.
*/}}
- input: {{ $base }}.partitioned.units
  strategy: Replace
  outputs:
    {{ $credits }}: {{ div $creditsPerCard $resourceMaxUnits | quote }}
{{- end }}
{{- end }}
{{- end }}
{{- end -}}

{{/*
The namespaces Kueue manages jobs in, defaulted to every namespace but kube-system and this
release's own. Kueue refuses to start when this selector matches the namespace it runs in, and
a subchart value cannot be templated, so rendering the default here is what lets the release
install anywhere. A "managedJobsNamespaceSelector" stated in values takes precedence.
*/}}
{{- define "gpustack-operator.kueue.managedJobsNamespaceSelector" -}}
matchExpressions:
  - key: kubernetes.io/metadata.name
    operator: NotIn
    values: [ kube-system, {{ .Release.Namespace }} ]
{{- end -}}

{{/*
One manufacturer's identity as the environment variables pkg/nodefeature reads it from, so a
row of global.manufacturers decides those facts instead of restating them. Only the fields the
row states are emitted: an unstated one leaves the operator's own default in force.
Takes a dict of "name" (the manufacturer) and "identity" (its row).
*/}}
{{- define "gpustack-operator.manufacturer.env" -}}
{{- $prefix := printf "GPUSTACK_%s" (upper .name) -}}
{{- with .identity.pciVendorID }}
- name: {{ $prefix }}_PCI_VENDOR_ID
  value: {{ . | quote }}
{{- end }}
{{- with .identity.resourceName }}
- name: {{ $prefix }}_ACCELERATABLE_RESOURCE_NAME
  value: {{ . | quote }}
{{- end }}
{{- if .omitRuntimeName }}
- name: {{ $prefix }}_ACCELERATABLE_RUNTIME_NAME
  value: ""
{{- else }}
{{- with .identity.runtimeName }}
- name: {{ $prefix }}_ACCELERATABLE_RUNTIME_NAME
  value: {{ . | quote }}
{{- end }}
{{- end }}
{{- with .identity.partitionKind }}
- name: {{ $prefix }}_PARTITION_KIND
  value: {{ . | quote }}
{{- end }}
{{- $alloc := dict }}
{{- if and (hasKey .identity "allocator") (kindIs "map" .identity.allocator) }}
{{-   $alloc = .identity.allocator }}
{{- end }}
{{- $ext := dict }}
{{- if and (hasKey $alloc "external") (kindIs "map" $alloc.external) }}
{{-   $ext = $alloc.external }}
{{- end }}
{{- $shared := dict }}
{{- if and (hasKey $ext "shared") (kindIs "map" $ext.shared) }}
{{-   $shared = $ext.shared }}
{{- end }}
{{- if and (hasKey $shared "enabled") (kindIs "bool" $shared.enabled) $shared.enabled }}
- name: {{ $prefix }}_EXTERNAL_SHARED_ENABLED
  value: "true"
{{- end }}
{{- if and (hasKey $shared "resourceName") (kindIs "string" $shared.resourceName) }}
{{-   $sharedRes := trim $shared.resourceName }}
{{-   if $sharedRes }}
- name: {{ $prefix }}_EXTERNAL_SHARED_RESOURCE_NAME
  value: {{ $sharedRes | quote }}
{{-   end }}
{{- end }}
{{- end -}}

{{/*
Validate chart toggle types and cross-field constraints independently of component enablement.
*/}}
{{- define "gpustack-operator.validateCleanup" -}}
{{- $cleanup := dict -}}
{{- if and (hasKey .Values "cleanup") (not (kindIs "invalid" .Values.cleanup)) -}}
{{-   if not (kindIs "map" .Values.cleanup) -}}
{{-     fail (printf "cleanup must be a map, got %v (%T)" .Values.cleanup .Values.cleanup) -}}
{{-   end -}}
{{-   $cleanup = .Values.cleanup -}}
{{- end -}}
{{- if and (hasKey $cleanup "enabled") (not (kindIs "invalid" $cleanup.enabled)) -}}
{{-   if not (kindIs "bool" $cleanup.enabled) -}}
{{-     fail (printf "cleanup.enabled must be a boolean, got %v (%T)" $cleanup.enabled $cleanup.enabled) -}}
{{-   end -}}
{{- end -}}
{{- end -}}

{{- define "gpustack-operator.validateKVCacheBackend" -}}
{{- $kvCfg := dict -}}
{{- if and (hasKey .Values "kvCacheBackend") (not (kindIs "invalid" .Values.kvCacheBackend)) -}}
{{-   if not (kindIs "map" .Values.kvCacheBackend) -}}
{{-     fail (printf "kvCacheBackend must be a map, got %v (%T)" .Values.kvCacheBackend .Values.kvCacheBackend) -}}
{{-   end -}}
{{-   $kvCfg = .Values.kvCacheBackend -}}
{{- end -}}
{{- $npCfg := dict -}}
{{- if and (hasKey $kvCfg "networkPolicy") (not (kindIs "invalid" $kvCfg.networkPolicy)) -}}
{{-   if not (kindIs "map" $kvCfg.networkPolicy) -}}
{{-     fail (printf "kvCacheBackend.networkPolicy must be a map, got %v (%T)" $kvCfg.networkPolicy $kvCfg.networkPolicy) -}}
{{-   end -}}
{{-   $npCfg = $kvCfg.networkPolicy -}}
{{- end -}}
{{- if and (hasKey $npCfg "enabled") (not (kindIs "invalid" $npCfg.enabled)) -}}
{{-   if not (kindIs "bool" $npCfg.enabled) -}}
{{-     fail (printf "kvCacheBackend.networkPolicy.enabled must be a boolean, got %v (%T)" $npCfg.enabled $npCfg.enabled) -}}
{{-   end -}}
{{- end -}}
{{- end -}}

{{- define "gpustack-operator.validateObservability" -}}
{{- $obsCfg := dict -}}
{{- if and (hasKey .Values "observability") (not (kindIs "invalid" .Values.observability)) -}}
{{-   if not (kindIs "map" .Values.observability) -}}
{{-     fail (printf "observability must be a map, got %v (%T)" .Values.observability .Values.observability) -}}
{{-   end -}}
{{-   $obsCfg = .Values.observability -}}
{{- end -}}
{{- $mrCfg := dict -}}
{{- if and (hasKey $obsCfg "metricsReader") (not (kindIs "invalid" $obsCfg.metricsReader)) -}}
{{-   if not (kindIs "map" $obsCfg.metricsReader) -}}
{{-     fail (printf "observability.metricsReader must be a map, got %v (%T)" $obsCfg.metricsReader $obsCfg.metricsReader) -}}
{{-   end -}}
{{-   $mrCfg = $obsCfg.metricsReader -}}
{{- end -}}
{{- if and (hasKey $mrCfg "subjects") (not (kindIs "invalid" $mrCfg.subjects)) -}}
{{-   if not (kindIs "slice" $mrCfg.subjects) -}}
{{-     fail (printf "observability.metricsReader.subjects must be a list, got %v (%T)" $mrCfg.subjects $mrCfg.subjects) -}}
{{-   end -}}
{{-   range $idx, $subj := $mrCfg.subjects -}}
{{-     if not (kindIs "map" $subj) -}}
{{-       fail (printf "observability.metricsReader.subjects[%d] must be a map with non-empty namespace and name, got %v (%T)" $idx $subj $subj) -}}
{{-     end -}}
{{-     if or (not (hasKey $subj "namespace")) (not (kindIs "string" $subj.namespace)) (eq (trim $subj.namespace) "") -}}
{{-       fail (printf "observability.metricsReader.subjects[%d].namespace must be a non-empty string" $idx) -}}
{{-     end -}}
{{-     if or (not (hasKey $subj "name")) (not (kindIs "string" $subj.name)) (eq (trim $subj.name) "") -}}
{{-       fail (printf "observability.metricsReader.subjects[%d].name must be a non-empty string" $idx) -}}
{{-     end -}}
{{-   end -}}
{{- end -}}
{{- end -}}

{{- define "gpustack-operator.validateWorker" -}}
{{- $workerCfg := dict -}}
{{- if and (hasKey .Values "worker") (not (kindIs "invalid" .Values.worker)) -}}
{{-   if not (kindIs "map" .Values.worker) -}}
{{-     fail (printf "worker must be a map, got %v (%T)" .Values.worker .Values.worker) -}}
{{-   end -}}
{{-   $workerCfg = .Values.worker -}}
{{- end -}}
{{- $npCfg := dict -}}
{{- if and (hasKey $workerCfg "networkPolicy") (not (kindIs "invalid" $workerCfg.networkPolicy)) -}}
{{-   if not (kindIs "map" $workerCfg.networkPolicy) -}}
{{-     fail (printf "worker.networkPolicy must be a map, got %v (%T)" $workerCfg.networkPolicy $workerCfg.networkPolicy) -}}
{{-   end -}}
{{-   $npCfg = $workerCfg.networkPolicy -}}
{{- end -}}
{{- if and (hasKey $npCfg "enabled") (not (kindIs "invalid" $npCfg.enabled)) -}}
{{-   if not (kindIs "bool" $npCfg.enabled) -}}
{{-     fail (printf "worker.networkPolicy.enabled must be a boolean, got %v (%T)" $npCfg.enabled $npCfg.enabled) -}}
{{-   end -}}
{{- end -}}
{{- end -}}

{{- define "gpustack-operator.validateDeviceManager" -}}
{{- $dmCfg := .Values.deviceManager | default dict -}}
{{- $allocatorCfg := $dmCfg.allocator | default dict -}}
{{- $accAllocatorCfg := $allocatorCfg.accelerator | default dict -}}
{{- $rdmaAllocatorCfg := $allocatorCfg.rdma | default dict -}}
{{- if and (hasKey $accAllocatorCfg "enabled") (not (kindIs "invalid" $accAllocatorCfg.enabled)) -}}
{{-   if not (kindIs "bool" $accAllocatorCfg.enabled) -}}
{{-     fail (printf "deviceManager.allocator.accelerator.enabled must be a boolean, got %v (%T)" $accAllocatorCfg.enabled $accAllocatorCfg.enabled) -}}
{{-   end -}}
{{- end -}}
{{- if and (hasKey $rdmaAllocatorCfg "enabled") (not (kindIs "invalid" $rdmaAllocatorCfg.enabled)) -}}
{{-   if not (kindIs "bool" $rdmaAllocatorCfg.enabled) -}}
{{-     fail (printf "deviceManager.allocator.rdma.enabled must be a boolean, got %v (%T)" $rdmaAllocatorCfg.enabled $rdmaAllocatorCfg.enabled) -}}
{{-   end -}}
{{- end -}}
{{- $rcCfg := dict -}}
{{- if and (hasKey $dmCfg "runtimeClasses") (not (kindIs "invalid" $dmCfg.runtimeClasses)) -}}
{{-   if not (kindIs "map" $dmCfg.runtimeClasses) -}}
{{-     fail (printf "deviceManager.runtimeClasses must be a map, got %v (%T)" $dmCfg.runtimeClasses $dmCfg.runtimeClasses) -}}
{{-   end -}}
{{-   $rcCfg = $dmCfg.runtimeClasses -}}
{{- end -}}
{{- if and (hasKey $rcCfg "enabled") (not (kindIs "invalid" $rcCfg.enabled)) -}}
{{-   if not (kindIs "bool" $rcCfg.enabled) -}}
{{-     fail (printf "deviceManager.runtimeClasses.enabled must be a boolean, got %v (%T)" $rcCfg.enabled $rcCfg.enabled) -}}
{{-   end -}}
{{- end -}}
{{- $mockCfg := $dmCfg.mock | default dict -}}
{{- $mockRCCfg := dict -}}
{{- if and (hasKey $mockCfg "runtimeClasses") (not (kindIs "invalid" $mockCfg.runtimeClasses)) -}}
{{-   if not (kindIs "map" $mockCfg.runtimeClasses) -}}
{{-     fail (printf "deviceManager.mock.runtimeClasses must be a map, got %v (%T)" $mockCfg.runtimeClasses $mockCfg.runtimeClasses) -}}
{{-   end -}}
{{-   $mockRCCfg = $mockCfg.runtimeClasses -}}
{{- end -}}
{{- if and (hasKey $mockRCCfg "enabled") (not (kindIs "invalid" $mockRCCfg.enabled)) -}}
{{-   if not (kindIs "bool" $mockRCCfg.enabled) -}}
{{-     fail (printf "deviceManager.mock.runtimeClasses.enabled must be a boolean, got %v (%T)" $mockRCCfg.enabled $mockRCCfg.enabled) -}}
{{-   end -}}
{{- end -}}
{{- end -}}

{{- define "gpustack-operator.validateManufacturers" -}}
{{- $dmCfg := .Values.deviceManager | default dict -}}
{{- $allocatorCfg := $dmCfg.allocator | default dict -}}
{{- $accAllocatorCfg := $allocatorCfg.accelerator | default dict -}}
{{- $globalAccAllocator := true -}}
{{- if and (hasKey $accAllocatorCfg "enabled") (not (kindIs "invalid" $accAllocatorCfg.enabled)) -}}
{{-   if kindIs "bool" $accAllocatorCfg.enabled -}}
{{-     $globalAccAllocator = $accAllocatorCfg.enabled -}}
{{-   else -}}
{{-     fail (printf "deviceManager.allocator.accelerator.enabled must be a boolean, got %v (%T)" $accAllocatorCfg.enabled $accAllocatorCfg.enabled) -}}
{{-   end -}}
{{- end -}}
{{- $baseOwners := dict -}}
{{- range $manu := (keys .Values.global.manufacturers | sortAlpha) -}}
{{-   $identity := index $.Values.global.manufacturers $manu -}}
{{-   if and (kindIs "map" $identity) (hasKey $identity "resourceName") (kindIs "string" $identity.resourceName) -}}
{{-     $b := trim $identity.resourceName -}}
{{-     if $b -}}
{{-       $_ := set $baseOwners $b $manu -}}
{{-       $_ := set $baseOwners (printf "%s.shared" $b) $manu -}}
{{-     end -}}
{{-   end -}}
{{- end -}}
{{- $sharedOwners := dict -}}
{{- range $manu := (keys .Values.global.manufacturers | sortAlpha) -}}
{{-   $identity := index $.Values.global.manufacturers $manu -}}
{{-   if kindIs "map" $identity -}}
{{-     $effectiveManaged := $globalAccAllocator -}}
{{-     $alloc := dict -}}
{{-     if and (hasKey $identity "allocator") (not (kindIs "invalid" $identity.allocator)) -}}
{{-       if not (kindIs "map" $identity.allocator) -}}
{{-         fail (printf "global.manufacturers.%s.allocator must be a map, got %v (%T)" $manu $identity.allocator $identity.allocator) -}}
{{-       end -}}
{{-       $alloc = $identity.allocator -}}
{{-     end -}}
{{-     if and (hasKey $alloc "enabled") (not (kindIs "invalid" $alloc.enabled)) -}}
{{-       if kindIs "bool" $alloc.enabled -}}
{{-         $effectiveManaged = $alloc.enabled -}}
{{-       else -}}
{{-         fail (printf "global.manufacturers.%s.allocator.enabled must be a boolean or null, got %v (%T)" $manu $alloc.enabled $alloc.enabled) -}}
{{-       end -}}
{{-     end -}}
{{-     $ext := dict -}}
{{-     if and (hasKey $alloc "external") (not (kindIs "invalid" $alloc.external)) -}}
{{-       if not (kindIs "map" $alloc.external) -}}
{{-         fail (printf "global.manufacturers.%s.allocator.external must be a map, got %v (%T)" $manu $alloc.external $alloc.external) -}}
{{-       end -}}
{{-       $ext = $alloc.external -}}
{{-     end -}}
{{-     $shared := dict -}}
{{-     if and (hasKey $ext "shared") (not (kindIs "invalid" $ext.shared)) -}}
{{-       if not (kindIs "map" $ext.shared) -}}
{{-         fail (printf "global.manufacturers.%s.allocator.external.shared must be a map, got %v (%T)" $manu $ext.shared $ext.shared) -}}
{{-       end -}}
{{-       $shared = $ext.shared -}}
{{-     end -}}
{{-     $sharedEnabled := false -}}
{{-     if and (hasKey $shared "enabled") (not (kindIs "invalid" $shared.enabled)) -}}
{{-       if kindIs "bool" $shared.enabled -}}
{{-         $sharedEnabled = $shared.enabled -}}
{{-       else -}}
{{-         fail (printf "global.manufacturers.%s.allocator.external.shared.enabled must be a boolean, got %v (%T)" $manu $shared.enabled $shared.enabled) -}}
{{-       end -}}
{{-     end -}}
{{-     $sharedRes := "" -}}
{{-     if and (hasKey $shared "resourceName") (not (kindIs "invalid" $shared.resourceName)) -}}
{{-       if not (kindIs "string" $shared.resourceName) -}}
{{-         fail (printf "global.manufacturers.%s.allocator.external.shared.resourceName must be a string, got %v (%T)" $manu $shared.resourceName $shared.resourceName) -}}
{{-       end -}}
{{-       $sharedRes = trim $shared.resourceName -}}
{{-     end -}}
{{-     if and $sharedEnabled $effectiveManaged -}}
{{-       fail (printf "global.manufacturers.%s.allocator.external.shared.enabled=true requires external allocator mode (set global.manufacturers.%s.allocator.enabled=false or deviceManager.allocator.accelerator.enabled=false)" $manu $manu) -}}
{{-     end -}}
{{-     $base := "" -}}
{{-     if and (hasKey $identity "resourceName") (kindIs "string" $identity.resourceName) -}}
{{-       $base = trim $identity.resourceName -}}
{{-     end -}}
{{-     if and (ne $sharedRes "") (ne $sharedRes $base) -}}
{{-       $parts := splitList "/" $sharedRes -}}
{{-       $validExtRes := regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$" $sharedRes -}}
{{-       if or (not $validExtRes) (ne (len $parts) 2) (gt (len (index $parts 0)) 253) (gt (len (index $parts 1)) 63) -}}
{{-         fail (printf "global.manufacturers.%s.allocator.external.shared.resourceName (%q) must be a qualified extended resource name (<dns-subdomain>/<name>)" $manu $sharedRes) -}}
{{-       end -}}
{{-       if or (hasPrefix "credits.gpustack.ai/" $sharedRes) (hasPrefix "device.gpustack.ai/" $sharedRes) -}}
{{-         fail (printf "global.manufacturers.%s.allocator.external.shared.resourceName (%q) cannot use reserved GPUStack prefix" $manu $sharedRes) -}}
{{-       end -}}
{{-       if or (contains ".sliced" $sharedRes) (contains ".partitioned" $sharedRes) -}}
{{-         fail (printf "global.manufacturers.%s.allocator.external.shared.resourceName (%q) cannot use reserved .sliced or .partitioned suffix" $manu $sharedRes) -}}
{{-       end -}}
{{-       if and (hasKey $baseOwners $sharedRes) (ne (index $baseOwners $sharedRes) $manu) -}}
{{-         fail (printf "global.manufacturers.%s.allocator.external.shared.resourceName (%q) collides with manufacturer %s resource" $manu $sharedRes (index $baseOwners $sharedRes)) -}}
{{-       end -}}
{{-       if hasKey $sharedOwners $sharedRes -}}
{{-         fail (printf "global.manufacturers.%s.allocator.external.shared.resourceName (%q) duplicates external shared resourceName of manufacturer %s" $manu $sharedRes (index $sharedOwners $sharedRes)) -}}
{{-       end -}}
{{-       $_ := set $sharedOwners $sharedRes $manu -}}
{{-     end -}}
{{-   end -}}
{{- end -}}
{{- end -}}

{{- define "gpustack-operator.validate" -}}
{{- include "gpustack-operator.validateCleanup" . -}}
{{- include "gpustack-operator.validateKVCacheBackend" . -}}
{{- include "gpustack-operator.validateObservability" . -}}
{{- include "gpustack-operator.validateWorker" . -}}
{{- include "gpustack-operator.validateDeviceManager" . -}}
{{- include "gpustack-operator.validateManufacturers" . -}}
{{- end -}}

{{/*
Report whether this release suppresses vendor RuntimeClass creation and worker RuntimeClass
injection because the CPU-only mock device-manager is enabled with mock.runtimeClasses.enabled=false.
Returns "true" when suppressed and "" otherwise, matching gpustack-operator.certmanager.enabled.
*/}}
{{- define "gpustack-operator.deviceManager.suppressRuntimeClass" -}}
{{- $mockCfg := .Values.deviceManager.mock | default dict -}}
{{- $mockRCCfg := $mockCfg.runtimeClasses | default dict -}}
{{- if and (hasKey $mockRCCfg "enabled") (not (kindIs "invalid" $mockRCCfg.enabled)) (not (kindIs "bool" $mockRCCfg.enabled)) -}}
{{-   fail (printf "deviceManager.mock.runtimeClasses.enabled must be a boolean, got %v (%T)" $mockRCCfg.enabled $mockRCCfg.enabled) -}}
{{- end -}}
{{- if and .Values.deviceManager.enabled $mockCfg.enabled (not $mockRCCfg.enabled) -}}
true
{{- end -}}
{{- end -}}

{{/*
Resolve whether this release's serving certificates are issued by cert-manager. One answer for
every component that needs one — the worker and the vendored Kueue alike, whose templates a patch
has call this through a helper of their own. Returns "true" when enabled and "" (empty) otherwise,
so that both `if` and `if not` read it correctly.
.Values.global.certmanager.enabled is a string:
  - "true"  always enables it (cert-manager must be installed);
  - "false" disables it (each component self-manages its certificate);
  - "auto"  (default) enables it only when the cert-manager CRD is present,
            mirroring the operator bootstrap apply.sh CRD probe via Helm lookup.
*/}}
{{- define "gpustack-operator.certmanager.enabled" -}}
{{- $mode := .Values.global.certmanager.enabled | toString -}}
{{- if eq $mode "true" -}}
true
{{- else if eq $mode "false" -}}
{{- else if lookup "apiextensions.k8s.io/v1" "CustomResourceDefinition" "" "certificates.cert-manager.io" -}}
true
{{- end -}}
{{- end -}}

{{/*
Standalone Prometheus resource name and labels (rendered only when observability.standaloneMonitoring.enabled is true).
*/}}
{{- define "gpustack-operator.prometheus.fullname" -}}
{{- printf "%s-prometheus" (include "gpustack-operator.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "gpustack-operator.prometheus.labels" -}}
{{ include "gpustack-operator.commonLabels" . }}
app.kubernetes.io/component: prometheus
app.kubernetes.io/name: {{ include "gpustack-operator.prometheus.fullname" . }}
{{- end -}}

{{- define "gpustack-operator.prometheus.selectorLabels" -}}
app.kubernetes.io/part-of: gpustack-operator
app.kubernetes.io/component: prometheus
app.kubernetes.io/name: {{ include "gpustack-operator.prometheus.fullname" . }}
{{- end -}}

{{/*
Standalone Grafana resource name and labels (rendered only when observability.standaloneMonitoring.enabled is true).
*/}}
{{- define "gpustack-operator.grafana.fullname" -}}
{{- printf "%s-grafana" (include "gpustack-operator.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "gpustack-operator.grafana.labels" -}}
{{ include "gpustack-operator.commonLabels" . }}
app.kubernetes.io/component: grafana
app.kubernetes.io/name: {{ include "gpustack-operator.grafana.fullname" . }}
{{- end -}}

{{- define "gpustack-operator.grafana.selectorLabels" -}}
app.kubernetes.io/part-of: gpustack-operator
app.kubernetes.io/component: grafana
app.kubernetes.io/name: {{ include "gpustack-operator.grafana.fullname" . }}
{{- end -}}
