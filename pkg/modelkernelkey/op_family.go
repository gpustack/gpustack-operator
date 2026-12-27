package modelkernelkey

import (
	"fmt"
	"slices"
	"strings"
)

// Allowed single-GPU operator family names accepted by LocalKernelKey.
const (
	OpFamilyRMSNorm                  = "rmsnorm"
	OpFamilyFusedAddRMSNorm          = "fused_add_rmsnorm"
	OpFamilyLayerNorm                = "layernorm"
	OpFamilyRopeKVAppend             = "rope_kv_append"
	OpFamilyActivationQuant          = "activation_quant"
	OpFamilyMoERouterTopK            = "moe_router_topk"
	OpFamilyMoEPermuteUnpermute      = "moe_permute_unpermute"
	OpFamilyPagedAttention           = "paged_attention"
	OpFamilyRaggedPrefillAttention   = "ragged_prefill_attention"
	OpFamilyMLALocal                 = "mla_local"
	OpFamilyLinearAttentionRecurrent = "linear_attention_recurrent"
	OpFamilySpeculativeVerify        = "speculative_verify"
	OpFamilySamplingLogits           = "sampling_logits"
	OpFamilyCustomElementwiseFusion  = "custom_elementwise_fusion"
	OpFamilyMoEGroupedGEMM           = "moe_grouped_gemm"
	OpFamilyMoEFusedBlock            = "moe_fused_block"
	OpFamilyFP8BlockScaledGEMM       = "fp8_block_scaled_gemm"
	OpFamilyDenseGEMV                = "dense_gemv"
	OpFamilyCustomOp                 = "custom_op"
	OpFamilyFXSubgraph               = "fx_subgraph"

	// Allowed canonical variant constants for linear_attention_recurrent.
	LinearAttentionVariantGDN    = "gdn"
	LinearAttentionVariantKDA    = "kda"
	LinearAttentionVariantMamba2 = "mamba2"
)

var allowedLinearAttentionVariants = map[string]struct{}{
	LinearAttentionVariantGDN:    {},
	LinearAttentionVariantKDA:    {},
	LinearAttentionVariantMamba2: {},
}

// IsAllowedLinearAttentionVariant reports whether variant is in the allowlisted
// linear_attention_recurrent variant set ("gdn", "kda", "mamba2").
func IsAllowedLinearAttentionVariant(variant string) bool {
	_, ok := allowedLinearAttentionVariants[strings.ToLower(strings.TrimSpace(variant))]
	return ok
}

var allowedOpFamilies = []string{
	OpFamilyRMSNorm,
	OpFamilyFusedAddRMSNorm,
	OpFamilyLayerNorm,
	OpFamilyRopeKVAppend,
	OpFamilyActivationQuant,
	OpFamilyMoERouterTopK,
	OpFamilyMoEPermuteUnpermute,
	OpFamilyPagedAttention,
	OpFamilyRaggedPrefillAttention,
	OpFamilyMLALocal,
	OpFamilyLinearAttentionRecurrent,
	OpFamilySpeculativeVerify,
	OpFamilySamplingLogits,
	OpFamilyCustomElementwiseFusion,
	OpFamilyMoEGroupedGEMM,
}

var allowedOpFamilySet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(allowedOpFamilies))
	for _, op := range allowedOpFamilies {
		m[op] = struct{}{}
	}
	return m
}()

// OpCategory classifies an operator or kernel name against the single-GPU allowlist
// and the hard-excluded GEMM and collective categories.
type OpCategory string

const (
	OpCategoryAllowed                 OpCategory = "allowed"
	OpCategoryExcludedDenseGEMM       OpCategory = "excluded_dense_gemm"
	OpCategoryExcludedBlockScaledGEMM OpCategory = "excluded_block_scaled_gemm"
	OpCategoryExcludedCollective      OpCategory = "excluded_collective"
	OpCategoryExcludedHostSync        OpCategory = "excluded_host_sync"
	OpCategoryUnknown                 OpCategory = "unknown"
)

// OpClassification describes the result of classifying an operator or kernel symbol name.
type OpClassification struct {
	Name     string
	Category OpCategory
	OpFamily string
	Reason   string
}

// Allowed reports whether the classified operator is an allowed single-GPU OpFamily.
func (c OpClassification) Allowed() bool {
	return c.Category == OpCategoryAllowed
}

// Excluded reports whether the classified operator belongs to a hard-excluded category.
func (c OpClassification) Excluded() bool {
	return c.Category == OpCategoryExcludedDenseGEMM ||
		c.Category == OpCategoryExcludedBlockScaledGEMM ||
		c.Category == OpCategoryExcludedCollective ||
		c.Category == OpCategoryExcludedHostSync
}

// OpCapabilities describes target hardware and runtime capability advertisement
// required to unlock capability-gated single-GPU operator families.
type OpCapabilities struct {
	Manufacturer       string
	Arch               string
	FP8BlockScaledGEMM bool
	MoEFusedBlock      bool
	AllowCaptureUnits  bool
	OpHooks            map[string]string
}

// SupportsFP8BlockScaledGEMMArch reports whether manufacturer and arch are valid
// hardware coordinates for capability-gated fp8_block_scaled_gemm. The operator does
// not hardcode a closed architecture allowlist; actual hardware support is determined
// by the staged ForgeEnginePlugin/v1 and live GPU verification.
func SupportsFP8BlockScaledGEMMArch(manufacturer, arch string) bool {
	manu, err := NormalizeManufacturer(manufacturer)
	if err != nil {
		return false
	}
	normArch, err := NormalizeArch(manu, arch)
	if err != nil {
		return false
	}
	if manu == "amd" && strings.HasPrefix(normArch, "sm_") {
		return false
	}
	if manu == "nvidia" && strings.HasPrefix(normArch, "gfx") {
		return false
	}
	return true
}

func isHookCapabilityEnabled(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "serving_hooked", "true", "enabled":
		return true
	default:
		return false
	}
}

// HasFP8BlockScaledGEMMCapability reports whether c explicitly advertises
// fp8_block_scaled_gemm support.
func (c OpCapabilities) HasFP8BlockScaledGEMMCapability() bool {
	if c.FP8BlockScaledGEMM {
		return true
	}
	if len(c.OpHooks) == 0 {
		return false
	}
	return isHookCapabilityEnabled(c.OpHooks[OpFamilyFP8BlockScaledGEMM])
}

// AllowsFP8BlockScaledGEMM reports whether c both advertises fp8_block_scaled_gemm
// capability and targets valid manufacturer/arch coordinates.
func (c OpCapabilities) AllowsFP8BlockScaledGEMM() bool {
	if !c.HasFP8BlockScaledGEMMCapability() {
		return false
	}
	return SupportsFP8BlockScaledGEMMArch(c.Manufacturer, c.Arch)
}

// HasMoEFusedBlockCapability reports whether c explicitly advertises
// moe_fused_block support via MoEFusedBlock or an enabled OpHooks entry.
func (c OpCapabilities) HasMoEFusedBlockCapability() bool {
	if c.MoEFusedBlock {
		return true
	}
	if len(c.OpHooks) == 0 {
		return false
	}
	return isHookCapabilityEnabled(c.OpHooks[OpFamilyMoEFusedBlock])
}

// AllowsMoEFusedBlock reports whether c permits moe_fused_block via explicit
// capability, an enabled OpHooks entry, or AllowCaptureUnits.
func (c OpCapabilities) AllowsMoEFusedBlock() bool {
	return c.HasMoEFusedBlockCapability() || c.AllowCaptureUnits
}

// IsCaptureUnitOpFamily reports whether opFamily is a capture-backed operator family
// (custom_op or fx_subgraph).
func IsCaptureUnitOpFamily(opFamily string) bool {
	switch strings.ToLower(strings.TrimSpace(opFamily)) {
	case OpFamilyCustomOp, OpFamilyFXSubgraph:
		return true
	default:
		return false
	}
}

// AllowsCaptureUnitOpFamily reports whether c permits the named capture-backed opFamily
// (custom_op or fx_subgraph) via AllowCaptureUnits or an enabled OpHooks entry.
func (c OpCapabilities) AllowsCaptureUnitOpFamily(opFamily string) bool {
	norm := strings.ToLower(strings.TrimSpace(opFamily))
	if !IsCaptureUnitOpFamily(norm) {
		return false
	}
	if c.AllowCaptureUnits {
		return true
	}
	if len(c.OpHooks) == 0 {
		return false
	}
	return isHookCapabilityEnabled(c.OpHooks[norm])
}

// AllowsCaptureUnits reports whether c permits capture-backed operator families.
func (c OpCapabilities) AllowsCaptureUnits() bool {
	if c.AllowCaptureUnits {
		return true
	}
	if len(c.OpHooks) == 0 {
		return false
	}
	return isHookCapabilityEnabled(c.OpHooks[OpFamilyCustomOp]) ||
		isHookCapabilityEnabled(c.OpHooks[OpFamilyFXSubgraph])
}

// IsCapabilityGatedOpFamily reports whether opFamily requires explicit hardware
// and probe capability gating.
func IsCapabilityGatedOpFamily(opFamily string) bool {
	norm := strings.ToLower(strings.TrimSpace(opFamily))
	return norm == OpFamilyFP8BlockScaledGEMM ||
		norm == OpFamilyMoEFusedBlock ||
		IsCaptureUnitOpFamily(norm)
}

// AllowedOpFamilies returns a copy of all unconditionally supported single-GPU OpFamily names.
func AllowedOpFamilies() []string {
	return slices.Clone(allowedOpFamilies)
}

// allowsFP8BlockScaledGEMMInAnyMode reports whether fp8_block_scaled_gemm is permitted
// via explicit FP8 capability or CaptureUnit/plugin mode on a supported arch.
func (c OpCapabilities) allowsFP8BlockScaledGEMMInAnyMode() bool {
	return c.AllowsFP8BlockScaledGEMM() ||
		(c.AllowsCaptureUnits() && SupportsFP8BlockScaledGEMMArch(c.Manufacturer, c.Arch))
}

// AllowedOpFamiliesWithCapabilities returns all allowed single-GPU OpFamily names
// for caps, adding fp8_block_scaled_gemm and capture-backed families only when their
// respective capability and arch gates pass.
func AllowedOpFamiliesWithCapabilities(caps OpCapabilities) []string {
	out := slices.Clone(allowedOpFamilies)
	if caps.allowsFP8BlockScaledGEMMInAnyMode() {
		out = append(out, OpFamilyFP8BlockScaledGEMM)
	}
	if caps.AllowsMoEFusedBlock() {
		out = append(out, OpFamilyMoEFusedBlock)
	}
	if caps.AllowsCaptureUnitOpFamily(OpFamilyCustomOp) {
		out = append(out, OpFamilyCustomOp)
	}
	if caps.AllowsCaptureUnitOpFamily(OpFamilyFXSubgraph) {
		out = append(out, OpFamilyFXSubgraph)
	}
	return out
}

// IsAllowedOpFamily reports whether opFamily is in the unconditional single-GPU allowlist.
func IsAllowedOpFamily(opFamily string) bool {
	_, ok := allowedOpFamilySet[opFamily]
	return ok
}

// IsAllowedOpFamilyWithCapabilities reports whether opFamily is allowed under caps.
func IsAllowedOpFamilyWithCapabilities(opFamily string, caps OpCapabilities) bool {
	if IsAllowedOpFamily(opFamily) {
		return true
	}
	if opFamily == OpFamilyFP8BlockScaledGEMM {
		return caps.allowsFP8BlockScaledGEMMInAnyMode()
	}
	if opFamily == OpFamilyMoEFusedBlock {
		return caps.AllowsMoEFusedBlock()
	}
	return caps.AllowsCaptureUnitOpFamily(opFamily)
}

// ClassifyOp classifies an operator name, OpFamily, or kernel symbol into allowed,
// excluded (collective, block-scaled GEMM, dense GEMM), or unknown when no optional
// capability flags are advertised.
//
// Collectives are checked first so hybrid names such as "fused_all_reduce_rmsnorm"
// or "alltoall_moe_grouped_gemm" never bypass exclusion. moe_grouped_gemm
// is allowed, while fp8_block_scaled_gemm fails closed unless capability and arch
// gates are satisfied via ClassifyOpWithCapabilities.
func ClassifyOp(name string) OpClassification {
	return ClassifyOpWithCapabilities(name, OpCapabilities{})
}

// ClassifyOpWithCapabilities classifies name under explicit hardware and capability gates.
func ClassifyOpWithCapabilities(name string, caps OpCapabilities) OpClassification {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return OpClassification{Name: name, Category: OpCategoryUnknown, Reason: "empty operator name"}
	}

	lower := strings.ToLower(trimmed)
	tokens := splitIdentifierTokens(lower)

	if reason, ok := matchCollectiveExclusion(lower, tokens); ok {
		return OpClassification{
			Name:     name,
			Category: OpCategoryExcludedCollective,
			Reason:   reason,
		}
	}

	if reason, ok := matchHostSyncExclusion(lower, tokens); ok {
		return OpClassification{
			Name:     name,
			Category: OpCategoryExcludedHostSync,
			Reason:   reason,
		}
	}

	if reason, ok := matchVendorOrUnscaledDenseGEMMExclusion(lower, tokens); ok {
		return OpClassification{
			Name:     name,
			Category: OpCategoryExcludedDenseGEMM,
			Reason:   reason,
		}
	}

	if lower == OpFamilyMoEGroupedGEMM {
		return OpClassification{
			Name:     name,
			Category: OpCategoryAllowed,
			OpFamily: OpFamilyMoEGroupedGEMM,
		}
	}
	if strings.HasPrefix(lower, OpFamilyMoEGroupedGEMM+"_") && !caps.AllowsCaptureUnits() {
		return OpClassification{
			Name:     name,
			Category: OpCategoryUnknown,
			Reason:   fmt.Sprintf("operator %q is a derived moe_grouped_gemm identifier, not a canonical opFamily", name),
		}
	}

	if lower == OpFamilyMoEFusedBlock {
		if caps.AllowsMoEFusedBlock() || caps.AllowsCaptureUnits() {
			return OpClassification{
				Name:     name,
				Category: OpCategoryAllowed,
				OpFamily: OpFamilyMoEFusedBlock,
			}
		}
		return OpClassification{
			Name:     name,
			Category: OpCategoryUnknown,
			Reason:   fmt.Sprintf("operator %q requires MoEFusedBlock or AllowCaptureUnits capability", name),
		}
	}
	if strings.HasPrefix(lower, OpFamilyMoEFusedBlock+"_") && !caps.AllowsCaptureUnits() {
		return OpClassification{
			Name:     name,
			Category: OpCategoryUnknown,
			Reason:   fmt.Sprintf("operator %q is a derived moe_fused_block identifier, not a canonical opFamily", name),
		}
	}

	if lower == OpFamilyFP8BlockScaledGEMM {
		if caps.allowsFP8BlockScaledGEMMInAnyMode() {
			return OpClassification{
				Name:     name,
				Category: OpCategoryAllowed,
				OpFamily: OpFamilyFP8BlockScaledGEMM,
			}
		}
		return OpClassification{
			Name:     name,
			Category: OpCategoryExcludedBlockScaledGEMM,
			Reason:   fp8BlockScaledGateReason(caps),
		}
	}
	if strings.HasPrefix(lower, OpFamilyFP8BlockScaledGEMM+"_") && caps.AllowsFP8BlockScaledGEMM() && !caps.AllowsCaptureUnits() {
		return OpClassification{
			Name:     name,
			Category: OpCategoryUnknown,
			Reason:   fmt.Sprintf("operator %q is a derived fp8_block_scaled_gemm identifier, not a canonical opFamily", name),
		}
	}

	if cat, reason, excluded := classifyGenericGEMMTokens(lower, tokens, caps); excluded {
		return OpClassification{
			Name:     name,
			Category: cat,
			Reason:   reason,
		}
	}

	if lower == OpFamilyCustomOp || lower == OpFamilyFXSubgraph {
		if caps.AllowsCaptureUnitOpFamily(lower) {
			return OpClassification{
				Name:     name,
				Category: OpCategoryAllowed,
				OpFamily: lower,
			}
		}
		return OpClassification{
			Name:     name,
			Category: OpCategoryUnknown,
			Reason:   fmt.Sprintf("operator %q requires AllowCaptureUnits capability", name),
		}
	}

	if IsAllowedOpFamily(lower) {
		return OpClassification{
			Name:     name,
			Category: OpCategoryAllowed,
			OpFamily: lower,
		}
	}

	// Plugin mode (AllowsCaptureUnits): accept any valid non-excluded snake_case opFamily slug
	// so new model/engine operators never require operator-side allowlist churn.
	if caps.AllowsCaptureUnits() && isSafePluginOpFamilySlug(lower) {
		return OpClassification{
			Name:     name,
			Category: OpCategoryAllowed,
			OpFamily: lower,
		}
	}

	return OpClassification{
		Name:     name,
		Category: OpCategoryUnknown,
		Reason:   fmt.Sprintf("operator %q is not a recognized single-GPU opFamily", name),
	}
}

func isSafePluginOpFamilySlug(s string) bool {
	if len(s) < 2 || len(s) > 64 {
		return false
	}
	if s[len(s)-1] == '_' || strings.Contains(s, "__") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLower {
			return false
		}
		if !isLower && !isDigit && c != '_' {
			return false
		}
	}
	return true
}

func fp8BlockScaledGateReason(caps OpCapabilities) string {
	if !caps.HasFP8BlockScaledGEMMCapability() {
		return "block-scaled GEMM kernel (fp8_block_scaled_gemm capability not advertised)"
	}
	if strings.TrimSpace(caps.Arch) == "" {
		return "block-scaled GEMM kernel (fp8_block_scaled_gemm target architecture absent)"
	}
	return fmt.Sprintf(
		"block-scaled GEMM kernel (fp8_block_scaled_gemm invalid manufacturer/architecture pairing %s/%s)",
		strings.TrimSpace(caps.Manufacturer),
		strings.TrimSpace(caps.Arch),
	)
}

// IsExcluded reports whether name matches any hard-excluded GEMM or collective pattern,
// returning a human-readable exclusion category reason when true.
func IsExcluded(name string) (bool, string) {
	return IsExcludedWithCapabilities(name, OpCapabilities{})
}

// IsExcludedWithCapabilities reports whether name is excluded under caps.
func IsExcludedWithCapabilities(name string, caps OpCapabilities) (bool, string) {
	cls := ClassifyOpWithCapabilities(name, caps)
	if cls.Excluded() {
		return true, cls.Reason
	}
	return false, ""
}

// ValidateOpFamily ensures opFamily is strictly in the unconditional single-GPU allowlist
// and returns a descriptive error for excluded GEMM/collective ops or unknown families.
func ValidateOpFamily(opFamily string) error {
	return ValidateOpFamilyWithCapabilities(opFamily, OpCapabilities{})
}

// ValidateOpFamilyWithCapabilities validates opFamily against canonical formatting and caps.
func ValidateOpFamilyWithCapabilities(opFamily string, caps OpCapabilities) error {
	trimmed := strings.TrimSpace(opFamily)
	if trimmed == "" {
		return fmt.Errorf("opFamily must not be empty")
	}
	cls := ClassifyOpWithCapabilities(trimmed, caps)
	if cls.Excluded() {
		return fmt.Errorf("opFamily %q is excluded (%s)", opFamily, cls.Reason)
	}
	if opFamily != trimmed || opFamily != strings.ToLower(trimmed) {
		return fmt.Errorf("opFamily %q must be canonical lowercase without surrounding whitespace", opFamily)
	}
	if !cls.Allowed() {
		return fmt.Errorf("unsupported opFamily %q", opFamily)
	}
	return nil
}

func matchCollectiveExclusion(lower string, tokens []string) (string, bool) {
	collectivePrefixes := []string{"nccl", "rccl", "hccl", "fused_all_reduce", "nvshmem", "rocshmem", "msccl"}
	for _, prefix := range collectivePrefixes {
		if strings.HasPrefix(lower, prefix) || hasTokenPrefix(tokens, prefix) {
			return "multi-gpu collective kernel (" + prefix + ")", true
		}
	}

	collectiveSubstrings := []string{
		"all_reduce", "allreduce",
		"all_gather", "allgather",
		"reduce_scatter", "reducescatter",
		"all_to_all", "alltoall",
		"fused_all_reduce",
		"c10d::", "dist::",
	}
	for _, sub := range collectiveSubstrings {
		if strings.Contains(lower, sub) {
			return "multi-gpu collective kernel (" + sub + ")", true
		}
	}
	return "", false
}

func matchNamespacedOp(lower, op string) bool {
	if lower == op {
		return true
	}
	searchFrom := 0
	for {
		idx := strings.Index(lower[searchFrom:], op)
		if idx < 0 {
			return false
		}
		pos := searchFrom + idx
		end := pos + len(op)
		startOK := pos == 0 || lower[pos-1] == '.' || lower[pos-1] == ':'
		endOK := end == len(lower) || lower[end] == '.' || lower[end] == ':'
		if startOK && endOK {
			return true
		}
		searchFrom = pos + 1
	}
}

func matchVendorOrUnscaledDenseGEMMExclusion(lower string, tokens []string) (string, bool) {
	blasPrefixes := []string{"cublas", "hipblas", "rocblas"}
	for _, prefix := range blasPrefixes {
		if strings.HasPrefix(lower, prefix) || hasTokenPrefix(tokens, prefix) {
			return "regular dense GEMM kernel (" + prefix + ")", true
		}
	}

	if strings.Contains(lower, "cutlass::gemm") || strings.Contains(lower, "cutlass_gemm") {
		return "regular dense GEMM kernel (cutlass_gemm)", true
	}

	exactBareDense := []string{
		"gemm", "sgemm", "hgemm", "bgemm", "igemm", "dgemm",
		"matmul", "bmm", "addmm", "baddbmm", "mm", "linear",
	}
	for _, bare := range exactBareDense {
		if lower == bare {
			return "regular dense GEMM operator (" + bare + ")", true
		}
	}

	exactDenseOps := []string{
		"aten::mm", "aten.mm", "torch.mm",
		"aten::addmm", "aten.addmm", "torch.addmm",
		"aten::bmm", "aten.bmm", "torch.bmm",
		"aten::baddbmm", "aten.baddbmm", "torch.baddbmm",
		"aten::matmul", "aten.matmul", "torch.matmul",
		"aten::linear", "aten.linear", "torch.nn.functional.linear", "nn.linear",
	}
	for _, op := range exactDenseOps {
		if matchNamespacedOp(lower, op) {
			return "regular dense GEMM operator (" + op + ")", true
		}
	}
	return "", false
}

func hasGroupedMoEQualifier(tokens []string) bool {
	for _, tok := range []string{"grouped", "moe", "expert", "experts"} {
		if hasToken(tokens, tok) {
			return true
		}
	}
	return false
}

func matchBlockScaledQualifier(lower string, tokens []string) (string, bool) {
	for _, sub := range []string{"deep_gemm", "deepgemm", "block_scaled", "blockwise", "subchannel"} {
		if strings.Contains(lower, sub) {
			return "block-scaled GEMM kernel (" + sub + ")", true
		}
	}
	for _, tok := range []string{"mxfp8", "mxfp4", "nvfp4", "fp4"} {
		if hasToken(tokens, tok) {
			return "block-scaled GEMM kernel (" + tok + ")", true
		}
	}
	return "", false
}

func classifyGenericGEMMTokens(lower string, tokens []string, caps OpCapabilities) (OpCategory, string, bool) {
	isGEMMLike := false
	for _, tok := range []string{
		"gemm", "sgemm", "hgemm", "bgemm", "igemm", "dgemm",
		"matmul", "bmm", "addmm", "baddbmm", "mm",
	} {
		if hasToken(tokens, tok) {
			isGEMMLike = true
			break
		}
	}
	if !isGEMMLike {
		if strings.Contains(lower, "gemm") || strings.Contains(lower, "matmul") || strings.Contains(lower, "addmm") {
			isGEMMLike = true
		}
	}
	if !isGEMMLike {
		return OpCategoryUnknown, "", false
	}

	// Grouped / MoE GEMMs are precision-agnostic and never excluded as dense BLAS.
	if hasGroupedMoEQualifier(tokens) {
		return OpCategoryUnknown, "", false
	}

	// Block-scaled GEMMs (FP8, MXFP8, NVFP4, MXFP4, deep_gemm, etc.) are admitted when
	// CaptureUnit / plugin capability is enabled, and excluded when zero-cap legacy mode runs.
	if reason, ok := matchBlockScaledQualifier(lower, tokens); ok {
		if caps.AllowsCaptureUnits() {
			return OpCategoryUnknown, "", false
		}
		return OpCategoryExcludedBlockScaledGEMM, reason, true
	}

	return OpCategoryExcludedDenseGEMM, "regular dense GEMM kernel", true
}

func matchHostSyncExclusion(lower string, tokens []string) (string, bool) {
	exactBareHostSync := []string{"item", "nonzero", "cudamemcpy", "hipmemcpy"}
	for _, op := range exactBareHostSync {
		if lower == op {
			return "host-synchronizing operator (" + op + ")", true
		}
	}
	namespacedHostSyncOps := []string{
		"aten::item", "aten.item", "tensor.item",
		"aten::_local_scalar_dense", "aten._local_scalar_dense",
		"aten::nonzero", "aten.nonzero", "torch.nonzero",
		"aten::tolist", "aten.tolist", "tensor.tolist",
		"aten::numpy", "aten.numpy", "tensor.numpy",
		"aten::cpu", "aten.cpu", "tensor.cpu",
	}
	for _, op := range namespacedHostSyncOps {
		if matchNamespacedOp(lower, op) {
			return "host-synchronizing operator (" + op + ")", true
		}
	}
	fuzzyHostSyncSubstrings := []string{
		"_local_scalar_dense",
		"cuda.synchronize", "torch.cuda.synchronize",
		"cuda_synchronize", "hip_synchronize",
		"device_synchronize", "stream_synchronize",
		"cudadevicesynchronize", "cudastreamsynchronize",
		"hipdevicesynchronize", "hipstreamsynchronize",
		"memcpy_d2h", "memcpy_h2d",
		"host_sync", "cpu_sync",
	}
	for _, op := range fuzzyHostSyncSubstrings {
		if strings.Contains(lower, op) {
			return "host-synchronizing operator (" + op + ")", true
		}
	}
	for _, tok := range []string{"d2h", "h2d", "dtoh", "htod", "cudamemcpy", "hipmemcpy"} {
		if hasToken(tokens, tok) {
			return "host-synchronizing transfer (" + tok + ")", true
		}
	}
	return "", false
}

func splitIdentifierTokens(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
}

func hasToken(tokens []string, want string) bool {
	for _, tok := range tokens {
		if tok == want {
			return true
		}
	}
	return false
}

func hasTokenPrefix(tokens []string, prefix string) bool {
	pTokens := splitIdentifierTokens(prefix)
	if len(pTokens) == 0 {
		return false
	}
	if len(pTokens) == 1 {
		for _, tok := range tokens {
			if strings.HasPrefix(tok, pTokens[0]) {
				return true
			}
		}
		return false
	}
	for i := 0; i+len(pTokens) <= len(tokens); i++ {
		match := true
		for j := range pTokens {
			if j == len(pTokens)-1 {
				if !strings.HasPrefix(tokens[i+j], pTokens[j]) {
					match = false
					break
				}
			} else if tokens[i+j] != pTokens[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// dynamicVarAxes contains batch, sequence, and token-count axes that must never
// enter ConstAxes or signatureHash16 so compiled kernels stay batch-size invariant.
var dynamicVarAxes = map[string]struct{}{
	"batch":              {},
	"batch_size":         {},
	"bs":                 {},
	"context_len":        {},
	"kv_len":             {},
	"max_num_tokens":     {},
	"max_seq_len":        {},
	"num_decode_tokens":  {},
	"num_prefill_tokens": {},
	"num_requests":       {},
	"num_seqs":           {},
	"num_tokens":         {},
	"q_len":              {},
	"seq_len":            {},
	"seq_length":         {},
	"sequence_length":    {},
	"token_count":        {},
	"total_tokens":       {},
}

// IsDynamicVarAxis reports whether an axis name represents a runtime-variable
// batch or sequence dimension excluded from ConstAxes hashing.
func IsDynamicVarAxis(name string) bool {
	_, ok := dynamicVarAxes[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// FilterConstAxes clones axes into a non-nil map after trimming keys, rejecting
// empty axis names, and dropping dynamic runtime var axes.
func FilterConstAxes(axes map[string]int64) (map[string]int64, error) {
	out := make(map[string]int64, len(axes))
	for k, v := range axes {
		trimmed := strings.TrimSpace(k)
		if trimmed == "" {
			return nil, fmt.Errorf("constAxes contains an empty axis name")
		}
		if IsDynamicVarAxis(trimmed) {
			continue
		}
		out[trimmed] = v
	}
	return out, nil
}
