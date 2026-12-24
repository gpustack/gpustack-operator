// Package modelstore holds a node model cache's effective configuration: the check of a
// NodeModelStoreSpec and the layered merge that produces one.
//
// The worker merges and checks before it writes a node's spec, and the model-manager plugin checks
// again before it uses one, because a hand edit of the object bypasses the worker. Both import this
// package, so the two checks cannot drift apart.
package modelstore

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/sets"
	kvalidation "k8s.io/apimachinery/pkg/util/validation"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelartifact"
)

// DriverName is the CSI driver the model-manager plugin registers, and the name of its CSIDriver
// object. A consumer renders node delivery only while that object exists.
const DriverName = "model.csi.gpustack.ai"

// The volume attributes a node-delivered volume names: the consumer's controller renders them and
// the node plugin reads them, so both take them from here.
const (
	VolumeAttrArtifact       = "artifact"
	VolumeAttrArtifactUID    = "artifactUID"
	VolumeAttrManifestDigest = "manifestDigest"
	VolumeAttrArtifactKind   = "artifactKind"
)

// The artifact kinds VolumeAttrArtifactKind selects. An omitted or empty attribute selects
// ModelArtifact so volumes rendered before the attribute existed keep their meaning.
const (
	ArtifactKindModel  = "ModelArtifact"
	ArtifactKindKernel = "ModelKernelArtifact"
	// ArtifactKindForgeState is a forger's campaign state, authorized by a
	// ModelDeploymentForgerStateArtifact and mounted read-only into the next sandbox.
	ArtifactKindForgeState = "ModelDeploymentForgerStateArtifact"
)

// ResolveArtifactKind normalizes a VolumeAttrArtifactKind value to its canonical kind, rejecting
// unknown values.
func ResolveArtifactKind(raw string) (string, error) {
	switch raw {
	case "", ArtifactKindModel:
		return ArtifactKindModel, nil
	case ArtifactKindKernel:
		return ArtifactKindKernel, nil
	case ArtifactKindForgeState:
		return ArtifactKindForgeState, nil
	default:
		return "", fmt.Errorf("unknown %s %q: want %q, %q or %q",
			VolumeAttrArtifactKind, raw, ArtifactKindModel, ArtifactKindKernel, ArtifactKindForgeState)
	}
}

// The bounds a spec's numbers and registry export lists must keep.
const (
	MaxHighWatermarkPercent           = 95
	MinLowWatermarkPercent            = 1
	MinDownloadConcurrency            = 1
	MaxDownloadConcurrency            = 64
	MaxRegistryExportProfiles         = 8
	MaxRegistryExportAllowedAuthHosts = 8
	MaxRegistryExportRepositoryLen    = 512
)

var (
	// registryExportPlaceholderPattern matches a single brace token in repositoryPrefix.
	registryExportPlaceholderPattern = regexp.MustCompile(`\{[^{}]*\}`)
	// registryExportPlaceholders is the allowed placeholder vocabulary in repositoryPrefix.
	registryExportPlaceholders = sets.New("{namespace}", "{forger}", "{role}", "{generation}")
	// registryExportRepositoryPattern is the OCI distribution repository name grammar.
	registryExportRepositoryPattern = regexp.MustCompile(
		`^[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*)*$`,
	)
)

// Layer is one source of configuration. A nil field leaves in place what the layers below it set,
// so a narrower layer (a node pool's) overrides only the fields it names.
type Layer struct {
	HighWatermarkPercent   *int32
	LowWatermarkPercent    *int32
	DownloadConcurrency    *int32
	DownloadBytesPerSecond *int64
	PeerSyncEnabled        *bool
	HuggingFaceEndpoint    *string
	ModelScopeEndpoint     *string
	HTTPSProxy             *string
	NoProxy                *string
	CABundleConfigMap      *string
	RegistryExport         *workercore.NodeModelStoreRegistryExport
}

// Merge overlays the layers in order, each over the ones before it, field by field.
func Merge(layers ...Layer) workercore.NodeModelStoreSpec {
	var spec workercore.NodeModelStoreSpec
	for _, l := range layers {
		overlay(&spec.Watermarks.HighPercent, l.HighWatermarkPercent)
		overlay(&spec.Watermarks.LowPercent, l.LowWatermarkPercent)
		overlay(&spec.Download.Concurrency, l.DownloadConcurrency)
		overlay(&spec.Download.BytesPerSecond, l.DownloadBytesPerSecond)
		if l.PeerSyncEnabled != nil {
			spec.PeerSyncEnabled = l.PeerSyncEnabled
		}
		overlay(&spec.Hub.HuggingFaceEndpoint, l.HuggingFaceEndpoint)
		overlay(&spec.Hub.ModelScopeEndpoint, l.ModelScopeEndpoint)
		overlay(&spec.Hub.HTTPSProxy, l.HTTPSProxy)
		overlay(&spec.Hub.NoProxy, l.NoProxy)
		overlay(&spec.Hub.CABundleConfigMap, l.CABundleConfigMap)
		if l.RegistryExport != nil {
			spec.RegistryExport = l.RegistryExport.DeepCopy()
		}
	}

	return spec
}

func overlay[T any](dst, src *T) {
	if src != nil {
		*dst = *src
	}
}

// Validate reports every rule a spec breaks, joined, or nil.
//
// A value that fails here is never used: the worker does not write it and the plugin does not
// download with it, rather than fall back to a value nobody chose.
func Validate(spec workercore.NodeModelStoreSpec) error {
	var errs []error

	w := spec.Watermarks
	if w.LowPercent < MinLowWatermarkPercent || w.HighPercent > MaxHighWatermarkPercent || w.LowPercent >= w.HighPercent {
		errs = append(errs, fmt.Errorf("watermarks: want %d <= low < high <= %d, got low %d and high %d",
			MinLowWatermarkPercent, MaxHighWatermarkPercent, w.LowPercent, w.HighPercent))
	}

	d := spec.Download
	if d.Concurrency < MinDownloadConcurrency || d.Concurrency > MaxDownloadConcurrency {
		errs = append(errs, fmt.Errorf("download concurrency: want %d to %d, got %d",
			MinDownloadConcurrency, MaxDownloadConcurrency, d.Concurrency))
	}
	if d.BytesPerSecond < 0 {
		errs = append(errs, fmt.Errorf("download bandwidth: want 0 or more bytes per second, got %d", d.BytesPerSecond))
	}

	h := spec.Hub
	if err := ValidateEndpoint(h.HuggingFaceEndpoint); err != nil {
		errs = append(errs, fmt.Errorf("hugging face endpoint: %w", err))
	}
	// The ModelScope endpoint is optional: a spec an older worker wrote names none, and a
	// ModelScope artifact on such a node waits with that named rather than being resolved
	// against another hub. A spec that names one must name a usable one.
	if h.ModelScopeEndpoint != "" {
		if err := ValidateEndpoint(h.ModelScopeEndpoint); err != nil {
			errs = append(errs, fmt.Errorf("modelscope endpoint: %w", err))
		}
	}
	if h.HTTPSProxy != "" {
		if err := modelartifact.ValidateProxy(h.HTTPSProxy); err != nil {
			errs = append(errs, fmt.Errorf("https proxy: %w", err))
		}
	}

	if k := spec.Kubelet; k != nil {
		for _, t := range []struct{ name, value string }{
			{"nodefsAvailable", k.NodefsAvailable}, {"imagefsAvailable", k.ImagefsAvailable},
		} {
			if t.value == "" {
				continue
			}
			if _, err := ParseThreshold(t.value); err != nil {
				errs = append(errs, fmt.Errorf("kubelet %s: %w", t.name, err))
			}
		}
		if p := k.ImageGCHighThresholdPercent; p != nil && (*p < 0 || *p > 100) {
			errs = append(errs, fmt.Errorf("kubelet imageGCHighThresholdPercent: want 0 to 100, got %d", *p))
		}
	}

	if re := spec.RegistryExport; re != nil {
		errs = append(errs, validateRegistryExport(re)...)
	}

	return errors.Join(errs...)
}

func validateRegistryExport(re *workercore.NodeModelStoreRegistryExport) []error {
	var errs []error
	if len(re.Profiles) > MaxRegistryExportProfiles {
		errs = append(errs, fmt.Errorf("registryExport.profiles: want at most %d profiles, got %d",
			MaxRegistryExportProfiles, len(re.Profiles)))
	}
	seenIDs := sets.New[string]()
	for i := range re.Profiles {
		p := &re.Profiles[i]
		prefix := fmt.Sprintf("registryExport.profiles[%d]", i)
		if msgs := kvalidation.IsDNS1123Label(p.ID); len(msgs) > 0 {
			errs = append(errs, fmt.Errorf("%s.id %q: %s", prefix, p.ID, strings.Join(msgs, "; ")))
		} else if seenIDs.Has(p.ID) {
			errs = append(errs, fmt.Errorf("%s.id: duplicate profile id %q", prefix, p.ID))
		} else {
			seenIDs.Insert(p.ID)
		}
		if err := validateRegistryExportEndpoint(p.Endpoint); err != nil {
			errs = append(errs, fmt.Errorf("%s.endpoint: %w", prefix, err))
		}
		if err := validateRegistryExportRepositoryPrefix(p.RepositoryPrefix); err != nil {
			errs = append(errs, fmt.Errorf("%s.repositoryPrefix: %w", prefix, err))
		}
		if err := validateRegistryExportKeyRef(p.CredentialSecretRef); err != nil {
			errs = append(errs, fmt.Errorf("%s.credentialSecretRef: %w", prefix, err))
		}
		if p.CABundleConfigMap != nil {
			if err := validateRegistryExportKeyRef(*p.CABundleConfigMap); err != nil {
				errs = append(errs, fmt.Errorf("%s.caBundleConfigMap: %w", prefix, err))
			}
		}
		if len(p.AllowedAuthHosts) > MaxRegistryExportAllowedAuthHosts {
			errs = append(errs, fmt.Errorf("%s.allowedAuthHosts: want at most %d entries, got %d",
				prefix, MaxRegistryExportAllowedAuthHosts, len(p.AllowedAuthHosts)))
		}
		for j, host := range p.AllowedAuthHosts {
			if err := ValidateRegistryExportAuthHost(host); err != nil {
				errs = append(errs, fmt.Errorf("%s.allowedAuthHosts[%d]: %w", prefix, j, err))
			}
		}
	}

	return errs
}

func validateRegistryExportEndpoint(raw string) error {
	if strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return fmt.Errorf("%q must not contain whitespace or control characters", raw)
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil, u.Scheme != "https", u.Host == "", u.Hostname() == "":
		return fmt.Errorf("%q is not an https URL with a host", raw)
	case u.User != nil:
		return fmt.Errorf("%q must carry no userinfo", raw)
	case u.RawQuery != "" || u.Fragment != "":
		return fmt.Errorf("%q must carry no query or fragment", raw)
	case u.Path != "" && u.Path != "/":
		return fmt.Errorf("%q must carry no path", raw)
	}
	if portStr := u.Port(); portStr != "" {
		portNum, perr := strconv.Atoi(portStr)
		if perr != nil || len(kvalidation.IsValidPortNum(portNum)) > 0 {
			return fmt.Errorf("%q carries an invalid port", raw)
		}
	}

	return nil
}

func validateRegistryExportRepositoryPrefix(prefix string) error {
	if prefix == "" {
		return errors.New("required")
	}
	if len(prefix) > MaxRegistryExportRepositoryLen {
		return fmt.Errorf("want at most %d characters, got %d", MaxRegistryExportRepositoryLen, len(prefix))
	}
	if strings.IndexFunc(prefix, func(r rune) bool { return r >= utf8.RuneSelf }) >= 0 {
		return errors.New("must be ASCII")
	}
	tokens := registryExportPlaceholderPattern.FindAllString(prefix, -1)
	for _, token := range tokens {
		if !registryExportPlaceholders.Has(token) {
			return fmt.Errorf("unsupported placeholder %q", token)
		}
	}
	if rest := registryExportPlaceholderPattern.ReplaceAllString(prefix, ""); strings.ContainsAny(rest, "{}") {
		return errors.New("contains a lone brace")
	}

	return ValidateRegistryExportRepositorySample(prefix)
}

// ValidateRegistryExportRepositorySample resolves the four allowed placeholders in prefix against
// representative valid words and verifies the result matches the OCI distribution repository name
// grammar with no leftover braces.
func ValidateRegistryExportRepositorySample(prefix string) error {
	sample := strings.NewReplacer(
		"{namespace}", "team",
		"{forger}", "forger",
		"{role}", "role",
		"{generation}", "1",
	).Replace(prefix)
	if strings.ContainsAny(sample, "{}") {
		return errors.New("the resolved repository still carries a brace")
	}
	if !registryExportRepositoryPattern.MatchString(sample) {
		return errors.New("must be lowercase alphanumeric words separated by single '/', with placeholders standing for words")
	}

	return nil
}

func validateRegistryExportKeyRef(ref workercore.NodeModelStoreRegistryExportKeyRef) error {
	var errs []error
	if msgs := kvalidation.IsDNS1123Subdomain(ref.Name); len(msgs) > 0 {
		errs = append(errs, fmt.Errorf("name %q: %s", ref.Name, strings.Join(msgs, "; ")))
	}
	if msgs := kvalidation.IsConfigMapKey(ref.Key); len(msgs) > 0 {
		errs = append(errs, fmt.Errorf("key %q: %s", ref.Key, strings.Join(msgs, "; ")))
	}

	return errors.Join(errs...)
}

// ValidateRegistryExportAuthHost checks one allowedAuthHosts entry: a non-empty plain host[:port]
// with no scheme, userinfo, path, query, fragment, or whitespace.
func ValidateRegistryExportAuthHost(raw string) error {
	if raw == "" {
		return errors.New("must not be empty")
	}
	if strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return fmt.Errorf("%q must not contain whitespace or control characters", raw)
	}
	if strings.Contains(raw, "://") || strings.ContainsAny(raw, "/?#@\\") {
		return fmt.Errorf("%q must be a plain host[:port] with no scheme, userinfo, path, query, or fragment", raw)
	}
	u, err := url.Parse("https://" + raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Host != raw {
		return fmt.Errorf("%q is not a valid host[:port]", raw)
	}
	host := u.Hostname()
	if strings.Contains(raw, ":") && !strings.HasSuffix(raw, "]") {
		h, p, serr := net.SplitHostPort(raw)
		if serr != nil || h == "" || p == "" {
			return fmt.Errorf("%q is not a valid host:port", raw)
		}
		portNum, perr := strconv.Atoi(p)
		if perr != nil || len(kvalidation.IsValidPortNum(portNum)) > 0 {
			return fmt.Errorf("%q carries an invalid port", raw)
		}
		host = h
	}
	if host == "" {
		return fmt.Errorf("%q is missing a host", raw)
	}
	if net.ParseIP(host) == nil {
		if msgs := kvalidation.IsDNS1123Subdomain(host); len(msgs) > 0 {
			return fmt.Errorf("%q is not a valid hostname: %s", raw, strings.Join(msgs, "; "))
		}
	}

	return nil
}

// Threshold is a kubelet eviction threshold: a percentage of the filesystem, or a quantity of bytes.
type Threshold struct {
	IsPercent bool
	Percent   float64
	Bytes     int64
}

// ParseThreshold reads an eviction threshold the way kubelet writes one: "10%" or a quantity such
// as "20Gi".
func ParseThreshold(raw string) (Threshold, error) {
	if p, ok := strings.CutSuffix(raw, "%"); ok {
		f, err := strconv.ParseFloat(p, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 100 {
			return Threshold{}, fmt.Errorf("%q is not a percentage from 0 to 100", raw)
		}
		return Threshold{IsPercent: true, Percent: f}, nil
	}
	q, err := resource.ParseQuantity(raw)
	if err != nil || q.Sign() < 0 {
		return Threshold{}, fmt.Errorf("%q is neither a percentage nor a non-negative quantity", raw)
	}

	return Threshold{Bytes: q.Value()}, nil
}

// ValidateEndpoint accepts an absolute http or https URL with a host. The endpoint Setting admits
// through it, so a value a node would refuse never reaches the Settings store by an API write.
func ValidateEndpoint(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("parse %q: %w", raw, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%q is not an http or https URL with a host", raw)
	}

	return nil
}

// ParseBandwidth reads a download bandwidth, a non-negative quantity of bytes per second such as
// "200Mi"; "0" is unlimited.
func ParseBandwidth(raw string) (int64, error) {
	q, err := resource.ParseQuantity(raw)
	if err != nil {
		return 0, fmt.Errorf("parse bandwidth %q: %w", raw, err)
	}
	if q.Sign() < 0 {
		return 0, fmt.Errorf("bandwidth %q is negative", raw)
	}
	v, ok := q.AsInt64()
	if !ok {
		return 0, fmt.Errorf("bandwidth %q is not a whole number of bytes", raw)
	}

	return v, nil
}

// DownloadsPath is the model-manager plugin's read-only path answering its running downloads, on its
// secure port. The worker's progress subresource reads it for live progress.
const DownloadsPath = "/model/downloads"

// Downloads is the answer at DownloadsPath. It names no tenant: a digest, sizes and a source.
type Downloads struct {
	Downloads []Download `json:"downloads"`
}

// Download is one running download on a node.
type Download struct {
	Digest          string `json:"digest"`
	DownloadedBytes int64  `json:"downloadedBytes"`
	SizeBytes       int64  `json:"sizeBytes"`
	Source          string `json:"source,omitempty"`
}

// IngestTreesPath is the model-manager plugin's authenticated local ingestion path on its secure
// port, used by the worker to publish verified ForgeSandbox emptyDir output trees.
const IngestTreesPath = "/ingest/v1/trees"

// IngestAudience and IngestTokenFile are the projected ServiceAccount token audience and mount
// path the worker authenticates to IngestTreesPath with.
const (
	IngestAudience  = "gpustack-model-ingest"
	IngestTokenFile = "/var/run/secrets/gpustack-model-ingest/token"
)

// The kinds of tree IngestTreesPath ingests. An omitted kind is a kernel tree.
const (
	IngestKindKernel     = "kernel"
	IngestKindForgeState = "forgeState"

	// UsageSummaryFileName is the optional JSON file written by a sandbox runner alongside kernel
	// or state outputs carrying per-generation token, cost, and duration accounting.
	UsageSummaryFileName = "usage-summary.json"
)

// IngestTreeRequest identifies the worker-owned ForgeSandbox Pod whose emptyDir output tree the
// node's model-manager plugin should ingest and publish.
type IngestTreeRequest struct {
	Namespace  string `json:"namespace"`
	ForgerName string `json:"forgerName"`
	ForgerUID  string `json:"forgerUID,omitempty"`
	PodName    string `json:"podName"`
	PodUID     string `json:"podUID"`
	// Kind selects which tree: "kernel", also the default, for the verified kernel output, or
	// "forgeState" for the campaign state.
	Kind string `json:"kind,omitempty"`
	// RegistryExportProfile names a registryExport profile of the node's NodeModelStore, so that the
	// published tree is replicated to that registry. It is an id: no credential travels with it.
	RegistryExportProfile string `json:"registryExportProfile,omitempty"`
	// BaseArtifactDigest optionally names the currently active published kernel artifact manifest
	// digest on this node whose non-superseded verified kernel entries should be merged into the
	// newly ingested kernel tree so multi-generation promotions accumulate kernels rather than
	// replacing previously promoted kernels.
	BaseArtifactDigest string `json:"baseArtifactDigest,omitempty"`
}

// IngestTreeResponse reports the content-addressed tree published by IngestTreesPath. The worker
// and its model-manager ship and upgrade together, so the answer names no version and no kind:
// it carries the tree's figures, and the profile when an export was queued.
type IngestTreeResponse struct {
	// RegistryExportProfile is the request's profile, set only when an export was queued.
	RegistryExportProfile string `json:"registryExportProfile,omitempty"`
	// RegistryExportReason is why an export was not queued when the request named a profile:
	// RegistryExportQueueFull or RegistryExportDisabled, the refusal the ledger answered with.
	RegistryExportReason string `json:"registryExportReason,omitempty"`

	ManifestDigest         string              `json:"manifestDigest"`
	DispatchManifestDigest string              `json:"dispatchManifestDigest"`
	SnapshotManifestDigest string              `json:"snapshotManifestDigest,omitempty"`
	SizeBytes              int64               `json:"sizeBytes"`
	FileCount              int64               `json:"fileCount"`
	SeedNode               string              `json:"seedNode"`
	KernelKeys             []string            `json:"kernelKeys,omitempty"`
	SourceSHA256ByKey      map[string]string   `json:"sourceSha256ByKey,omitempty"`
	Usage                  *IngestUsageSummary `json:"usage,omitempty"`
}

// KernelSourcesPath is the model-manager plugin's authenticated, read-only path serving
// allowlisted plain-text kernel sources from verified Kernel or ForgeState trees.
const KernelSourcesPath = "/model/v1/kernel-sources"

// Modes, formats, and structured error reasons for KernelSourcesPath.
const (
	KernelSourceModeKernel     = "kernel"
	KernelSourceModeForgeState = "forgeState"

	KernelSourceFormatText  = "text"
	KernelSourceFormatTarGz = "tar.gz"

	KernelSourceReasonLegacySourcesMissing = "LegacySourcesMissing"
	KernelSourceReasonKernelKeyNotFound    = "KernelKeyNotFound"
)

// KernelSourceAllowlistEntry binds one LocalKernelKey to its expected plain-text source or
// device binary SHA-256 digest when extracting legacy sources from a ForgeState snapshot.
type KernelSourceAllowlistEntry struct {
	LocalKernelKey     string `json:"localKernelKey"`
	Slug               string `json:"slug"`
	Extension          string `json:"extension"` // ".cu", ".hip", or ".py"
	SourceSHA256       string `json:"sourceSha256,omitempty"`
	DeviceBinarySHA256 string `json:"deviceBinarySha256,omitempty"`
}

// KernelSourceRequest is the POST payload sent by the operator worker to KernelSourcesPath.
type KernelSourceRequest struct {
	Mode           string                       `json:"mode"` // "kernel" or "forgeState"
	ManifestDigest string                       `json:"manifestDigest"`
	Format         string                       `json:"format,omitempty"` // "text" or "tar.gz"
	KernelKey      string                       `json:"kernelKey,omitempty"`
	Allowlist      []KernelSourceAllowlistEntry `json:"allowlist,omitempty"`
}

// KernelSourceLegacyEntry describes one pre-Plan-A dispatch-manifest entry whose plain-text source
// is absent from the Kernel tree and must be resolved from a sibling ForgeState snapshot.
type KernelSourceLegacyEntry struct {
	LocalKernelKey     string `json:"localKernelKey"`
	Slug               string `json:"slug"`
	Extension          string `json:"extension"`
	ArtifactFormat     string `json:"artifactFormat,omitempty"`
	SourceDSL          string `json:"sourceDsl,omitempty"`
	DeviceBinarySHA256 string `json:"deviceBinarySha256,omitempty"`
}

// KernelSourceLegacyMissingResponse is returned with HTTP 404 when a pre-Plan-A Kernel tree lacks
// embedded sources/* files. It carries only verified metadata (dispatch-manifest.json and optional
// LICENSE) and never touches kernels/* binaries.
type KernelSourceLegacyMissingResponse struct {
	Reason              string                    `json:"reason"`
	Message             string                    `json:"message,omitempty"`
	Entries             []KernelSourceLegacyEntry `json:"entries"`
	DispatchManifestRaw string                    `json:"dispatchManifestRaw"`
	LicenseRaw          string                    `json:"licenseRaw,omitempty"`
}

// KernelSourceForgeStateResponse returns verified plain-text source files extracted from
// allowlisted entries in a ForgeState campaign-snapshot.tar.zst archive, keyed by LocalKernelKey.
type KernelSourceForgeStateResponse struct {
	Sources map[string]string `json:"sources"`
}
