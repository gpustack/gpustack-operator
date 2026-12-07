package modelforger

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"gpustack.ai/gpustack/pkg/utils/json"
)

const (
	// KernelLaunchTableSchemaVersion identifies the operator-owned launch-table.json schema.
	KernelLaunchTableSchemaVersion = "gpustack-kernel-launch/v1"

	// MaxLaunchExprLength bounds arithmetic launch expressions in gpustack-kernel-launch/v1.
	MaxLaunchExprLength = 256
	// MaxLaunchExprNodes bounds arithmetic launch expression AST nodes.
	MaxLaunchExprNodes = 64
	// MaxDispatchVersionStringLength bounds version and architecture metadata strings.
	MaxDispatchVersionStringLength = 64

	// LaunchTensorRoleTensor marks a required tensor input or output binding.
	LaunchTensorRoleTensor = "tensor"
	// LaunchTensorRoleOptionalTensor marks an optional tensor input or output binding.
	LaunchTensorRoleOptionalTensor = "optional_tensor"

	// LaunchScaleLayoutRowMajor marks row-major quantization scale buffers.
	LaunchScaleLayoutRowMajor = "row_major"
	// LaunchScaleLayoutNVFP4Swizzled128x4 marks 128x4 swizzled NVFP4 scale buffers.
	LaunchScaleLayoutNVFP4Swizzled128x4 = "nvfp4_swizzled_128x4"
)

var (
	dlpack11Dtypes = map[string]struct{}{
		"fp16":            {},
		"bf16":            {},
		"fp32":            {},
		"fp64":            {},
		"fp8_e4m3fn":      {},
		"fp8_e4m3fnuz":    {},
		"fp8_e5m2":        {},
		"fp8_e5m2fnuz":    {},
		"ue8m0":           {},
		"fp4_e2m1_packed": {},
		"int8":            {},
		"int16":           {},
		"int32":           {},
		"int64":           {},
		"uint8":           {},
		"uint16":          {},
		"uint32":          {},
		"uint64":          {},
		"bool":            {},
	}

	launchScalarByteSize = map[string]int64{
		"f32":  4,
		"f64":  8,
		"i32":  4,
		"i64":  8,
		"u32":  4,
		"u64":  8,
		"enum": 4,
	}

	launchPredicateKinds = map[string]struct{}{
		"ptr_align":     {},
		"dim_divisible": {},
		"dim_eq":        {},
		"stride_eq":     {},
		"dtype_exact":   {},
		"contiguous":    {},
	}

	tmaSwizzleModes = map[string]struct{}{
		"NONE": {},
		"32B":  {},
		"64B":  {},
		"128B": {},
	}

	tmaInterleaveModes = map[string]struct{}{
		"NONE": {},
		"16B":  {},
		"32B":  {},
	}

	tmaL2PromotionModes = map[string]struct{}{
		"NONE": {},
		"64B":  {},
		"128B": {},
		"256B": {},
	}

	tmaOOBFillModes = map[string]struct{}{
		"ZERO":                 {},
		"NAN_REQUEST_ZERO_FMA": {},
	}

	launchTargetRe          = regexp.MustCompile(`^(input|output):(\d+)$`)
	launchPtrSourceRe       = regexp.MustCompile(`^(input_ptr|output_ptr):(\d+)$`)
	launchDimStrideSourceRe = regexp.MustCompile(`^(dim|stride):(input|output):(\d+):(-?\d+)$`)
)

// LaunchTensorBinding describes one ordered input or output tensor in abiBinding.
type LaunchTensorBinding struct {
	Name          string `json:"name"`
	Role          string `json:"role,omitempty"`
	Dtype         string `json:"dtype"`
	MinAlignBytes *int64 `json:"minAlignBytes,omitempty"`
	AliasOf       *int   `json:"aliasOf,omitempty"`
	ScaleLayout   string `json:"scaleLayout,omitempty"`
}

// LaunchScalarBinding describes one ordered non-tensor scalar parameter in abiBinding.
type LaunchScalarBinding struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// LaunchABIBinding declares exact ordered inputs, outputs, and scalars for a device kernel.
// Slices are used throughout so argument order is preserved unambiguously across serialization.
type LaunchABIBinding struct {
	Inputs  []LaunchTensorBinding `json:"inputs"`
	Outputs []LaunchTensorBinding `json:"outputs"`
	Scalars []LaunchScalarBinding `json:"scalars"`
}

// LaunchPredicateValue holds an integer or string predicate parameter value.
type LaunchPredicateValue struct {
	Int    *int64
	String *string
}

// MarshalJSON encodes LaunchPredicateValue as a JSON integer, string, or null.
func (v LaunchPredicateValue) MarshalJSON() ([]byte, error) {
	if v.Int != nil {
		return json.Marshal(*v.Int)
	}
	if v.String != nil {
		return json.Marshal(*v.String)
	}
	return []byte("null"), nil
}

// UnmarshalJSON decodes LaunchPredicateValue from a JSON integer, string, or null.
func (v *LaunchPredicateValue) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		v.Int = nil
		v.String = nil
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		v.Int = nil
		v.String = &s
		return nil
	}
	n, err := strconv.ParseInt(string(trimmed), 10, 64)
	if err != nil {
		return fmt.Errorf("predicate value %s must be an integer or string", string(trimmed))
	}
	v.Int = &n
	v.String = nil
	return nil
}

// LaunchSpecializationPredicate declares a runtime dispatch guard checked before kernel launch.
type LaunchSpecializationPredicate struct {
	Kind       string                `json:"kind"`
	Target     string                `json:"target"`
	AlignBytes *int64                `json:"alignBytes,omitempty"`
	Dim        *int                  `json:"dim,omitempty"`
	Divisor    *int64                `json:"divisor,omitempty"`
	Value      *LaunchPredicateValue `json:"value,omitempty"`
}

// LaunchTMADescriptor declares a per-launch host-encoded CUtensorMap descriptor.
type LaunchTMADescriptor struct {
	Name        string  `json:"name"`
	Target      string  `json:"target"`
	Rank        int     `json:"rank"`
	BoxDims     []int64 `json:"boxDims"`
	Swizzle     string  `json:"swizzle,omitempty"`
	Interleave  string  `json:"interleave,omitempty"`
	L2Promotion string  `json:"l2Promotion,omitempty"`
	OOBFill     string  `json:"oobFill,omitempty"`
}

// LaunchKernelParam maps one kernarg byte slot to a tensor pointer, dim, stride, scalar, scratch,
// or TMA descriptor.
type LaunchKernelParam struct {
	Offset int64  `json:"offset"`
	Size   int64  `json:"size"`
	Source string `json:"source"`
}

// LaunchBucket declares one range-selected tile and launch configuration over a dynamic axis.
type LaunchBucket struct {
	Axis               string              `json:"axis"`
	MinInclusive       int64               `json:"minInclusive"`
	MaxInclusive       *int64              `json:"maxInclusive"`
	KernelSymbol       string              `json:"kernelSymbol"`
	GridExpr           []string            `json:"gridExpr"`
	BlockDims          []int64             `json:"blockDims"`
	ClusterDims        []int64             `json:"clusterDims,omitempty"`
	DynamicSmemBytes   int64               `json:"dynamicSmemBytes"`
	WorkspaceBytesExpr string              `json:"workspaceBytesExpr,omitempty"`
	CooperativeGrid    bool                `json:"cooperativeGrid"`
	PDLEnabled         bool                `json:"pdlEnabled"`
	KernelParams       []LaunchKernelParam `json:"kernelParams"`
}

// KernelLaunchTable matches gpustack-kernel-launch/v1 launch-table.json artifacts.
type KernelLaunchTable struct {
	SchemaVersion            string                          `json:"schemaVersion"`
	SourceDSL                string                          `json:"sourceDsl"`
	Architecture             string                          `json:"architecture"`
	MinDriverVersion         string                          `json:"minDriverVersion"`
	ToolkitVersion           string                          `json:"toolkitVersion"`
	MaxWorkspaceBytes        int64                           `json:"maxWorkspaceBytes"`
	ABIBinding               LaunchABIBinding                `json:"abiBinding"`
	SpecializationPredicates []LaunchSpecializationPredicate `json:"specializationPredicates"`
	TMADescriptors           []LaunchTMADescriptor           `json:"tmaDescriptors"`
	Buckets                  []LaunchBucket                  `json:"buckets"`
}

// ParseKernelLaunchTable decodes and validates a gpustack-kernel-launch/v1 JSON document.
func ParseKernelLaunchTable(raw []byte, maxWorkspaceBytesCap int64) (*KernelLaunchTable, error) {
	var table KernelLaunchTable
	if err := json.Unmarshal(raw, &table); err != nil {
		return nil, fmt.Errorf("parse launch table: %w", err)
	}
	if err := ValidateKernelLaunchTable(&table, maxWorkspaceBytesCap); err != nil {
		return nil, err
	}
	return &table, nil
}

// ValidateKernelLaunchTable validates a gpustack-kernel-launch/v1 launch table against ABI,
// predicate, TMA, bounded expression, kernarg layout, and workspace cap constraints.
func ValidateKernelLaunchTable(table *KernelLaunchTable, maxWorkspaceBytesCap int64) error {
	if table == nil {
		return errors.New("launch table must not be nil")
	}
	if maxWorkspaceBytesCap < 0 {
		return fmt.Errorf("maxWorkspaceBytesCap %d must not be negative", maxWorkspaceBytesCap)
	}
	if table.SchemaVersion != KernelLaunchTableSchemaVersion {
		return fmt.Errorf("unsupported launch table schemaVersion %q, want %q",
			table.SchemaVersion, KernelLaunchTableSchemaVersion)
	}
	if !isValidDeviceAOTSourceDSL(table.SourceDSL) {
		return fmt.Errorf("unsupported launch table sourceDsl %q", table.SourceDSL)
	}
	if err := validateBoundedCleanString(table.Architecture, "architecture"); err != nil {
		return err
	}
	archLower := strings.ToLower(strings.TrimSpace(table.Architecture))
	if err := validateLaunchDSLArchitecture(table.SourceDSL, archLower); err != nil {
		return err
	}
	if err := validateBoundedCleanString(table.MinDriverVersion, "minDriverVersion"); err != nil {
		return err
	}
	if err := validateBoundedCleanString(table.ToolkitVersion, "toolkitVersion"); err != nil {
		return err
	}
	if table.MaxWorkspaceBytes < 0 || table.MaxWorkspaceBytes > maxWorkspaceBytesCap {
		return fmt.Errorf("maxWorkspaceBytes %d must be in [0, %d]", table.MaxWorkspaceBytes, maxWorkspaceBytesCap)
	}

	scalarKinds, err := validateLaunchABIBinding(&table.ABIBinding)
	if err != nil {
		return err
	}
	if err := validateLaunchPredicates(table.SpecializationPredicates, &table.ABIBinding); err != nil {
		return err
	}
	tmaNames, err := validateLaunchTMADescriptors(table.TMADescriptors, &table.ABIBinding)
	if err != nil {
		return err
	}
	isROCm := strings.HasPrefix(archLower, "gfx")
	return validateLaunchBuckets(table.Buckets, &table.ABIBinding, scalarKinds, tmaNames, isROCm)
}

func validateLaunchDSLArchitecture(sourceDSL, archLower string) error {
	if strings.HasPrefix(archLower, "sm_") && sourceDSL == DeviceAOTSourceDSLHIPCPP {
		return fmt.Errorf(
			"LAUNCH_DSL_ARCH_MISMATCH: sourceDsl %q is incompatible with CUDA architecture %q",
			sourceDSL, archLower,
		)
	}
	if strings.HasPrefix(archLower, "gfx") &&
		(sourceDSL == DeviceAOTSourceDSLCUDACPPPTX || sourceDSL == DeviceAOTSourceDSLCuTeDSL) {
		return fmt.Errorf(
			"LAUNCH_DSL_ARCH_MISMATCH: sourceDsl %q is incompatible with ROCm architecture %q",
			sourceDSL, archLower,
		)
	}
	return nil
}

func validateLaunchABIBinding(abi *LaunchABIBinding) (map[string]string, error) {
	if len(abi.Inputs) == 0 {
		return nil, errors.New("abiBinding.inputs must not be empty")
	}
	seenIn := make(map[string]struct{}, len(abi.Inputs))
	for i, tb := range abi.Inputs {
		label := fmt.Sprintf("abiBinding.inputs[%d]", i)
		if err := validateLaunchTensorBinding(tb, false, len(abi.Inputs), label); err != nil {
			return nil, err
		}
		if _, dup := seenIn[tb.Name]; dup {
			return nil, fmt.Errorf("duplicate input tensor %q", tb.Name)
		}
		seenIn[tb.Name] = struct{}{}
	}

	seenOut := make(map[string]struct{}, len(abi.Outputs))
	for i, tb := range abi.Outputs {
		label := fmt.Sprintf("abiBinding.outputs[%d]", i)
		if err := validateLaunchTensorBinding(tb, true, len(abi.Inputs), label); err != nil {
			return nil, err
		}
		if _, dup := seenOut[tb.Name]; dup {
			return nil, fmt.Errorf("duplicate output tensor %q", tb.Name)
		}
		seenOut[tb.Name] = struct{}{}
	}

	scalarKinds := make(map[string]string, len(abi.Scalars))
	for i, sc := range abi.Scalars {
		name := strings.TrimSpace(sc.Name)
		if name == "" {
			return nil, fmt.Errorf("abiBinding.scalars[%d].name must not be empty", i)
		}
		if _, ok := launchScalarByteSize[sc.Kind]; !ok {
			return nil, fmt.Errorf("abiBinding.scalars[%d].kind %q is unsupported", i, sc.Kind)
		}
		if _, dup := scalarKinds[name]; dup {
			return nil, fmt.Errorf("duplicate scalar %q", name)
		}
		scalarKinds[name] = sc.Kind
	}
	return scalarKinds, nil
}

func validateLaunchTensorBinding(tb LaunchTensorBinding, isOutput bool, inputCount int, label string) error {
	if strings.TrimSpace(tb.Name) == "" {
		return fmt.Errorf("%s.name must not be empty", label)
	}
	role := tb.Role
	if role == "" {
		role = LaunchTensorRoleTensor
	}
	if role != LaunchTensorRoleTensor && role != LaunchTensorRoleOptionalTensor {
		return fmt.Errorf("%s.role %q is unsupported", label, tb.Role)
	}
	if _, ok := dlpack11Dtypes[tb.Dtype]; !ok {
		return fmt.Errorf("%s.dtype %q is not a supported DLPack 1.1 dtype", label, tb.Dtype)
	}
	if tb.MinAlignBytes != nil && !isPowerOfTwo(*tb.MinAlignBytes) {
		return fmt.Errorf("%s.minAlignBytes must be a power of 2, got %d", label, *tb.MinAlignBytes)
	}
	if tb.AliasOf != nil {
		idx := *tb.AliasOf
		if !isOutput || idx < 0 || idx >= inputCount {
			return fmt.Errorf("%s.aliasOf=%d is invalid", label, idx)
		}
	}
	if tb.ScaleLayout != "" &&
		tb.ScaleLayout != LaunchScaleLayoutRowMajor &&
		tb.ScaleLayout != LaunchScaleLayoutNVFP4Swizzled128x4 {
		return fmt.Errorf("%s.scaleLayout %q is unsupported", label, tb.ScaleLayout)
	}
	return nil
}

func validateLaunchPredicates(preds []LaunchSpecializationPredicate, abi *LaunchABIBinding) error {
	for i, p := range preds {
		label := fmt.Sprintf("specializationPredicates[%d]", i)
		if _, ok := launchPredicateKinds[p.Kind]; !ok {
			return fmt.Errorf("%s.kind %q is unsupported", label, p.Kind)
		}
		if err := validateLaunchTargetRef(p.Target, abi, label+".target"); err != nil {
			return err
		}
		switch p.Kind {
		case "ptr_align":
			if p.AlignBytes == nil || !isPowerOfTwo(*p.AlignBytes) {
				return fmt.Errorf("%s: ptr_align requires power-of-2 alignBytes", label)
			}
		case "dim_divisible":
			if p.Dim == nil || p.Divisor == nil || *p.Divisor < 1 {
				return fmt.Errorf("%s: dim_divisible requires dim and divisor >= 1", label)
			}
		case "dim_eq":
			if p.Dim == nil || p.Value == nil || p.Value.Int == nil || *p.Value.Int < 1 {
				return fmt.Errorf("%s: dim_eq requires dim and positive integer value", label)
			}
		case "stride_eq":
			if p.Dim == nil || p.Value == nil || p.Value.Int == nil || *p.Value.Int < 0 {
				return fmt.Errorf("%s: stride_eq requires dim and non-negative integer value", label)
			}
		case "dtype_exact":
			if p.Value == nil || p.Value.String == nil {
				return fmt.Errorf("%s: dtype_exact requires string DLPack 1.1 dtype value", label)
			}
			if _, ok := dlpack11Dtypes[*p.Value.String]; !ok {
				return fmt.Errorf("%s: dtype_exact value %q is not a supported DLPack 1.1 dtype", label, *p.Value.String)
			}
		}
	}
	return nil
}

func validateLaunchTMADescriptors(descs []LaunchTMADescriptor, abi *LaunchABIBinding) (map[string]struct{}, error) {
	names := make(map[string]struct{}, len(descs))
	for i, d := range descs {
		label := fmt.Sprintf("tmaDescriptors[%d]", i)
		name := strings.TrimSpace(d.Name)
		if name == "" {
			return nil, fmt.Errorf("%s.name must not be empty", label)
		}
		if _, dup := names[name]; dup {
			return nil, fmt.Errorf("duplicate TMA descriptor %q", name)
		}
		names[name] = struct{}{}
		if err := validateLaunchTargetRef(d.Target, abi, label+".target"); err != nil {
			return nil, err
		}
		if d.Rank < 1 || d.Rank > 5 {
			return nil, fmt.Errorf("%s.rank %d must be in [1, 5]", label, d.Rank)
		}
		if len(d.BoxDims) != d.Rank {
			return nil, fmt.Errorf("%s.boxDims length %d must equal rank %d", label, len(d.BoxDims), d.Rank)
		}
		for j, dim := range d.BoxDims {
			if dim < 1 {
				return nil, fmt.Errorf("%s.boxDims[%d] must be >= 1", label, j)
			}
		}
		if d.Swizzle != "" {
			if _, ok := tmaSwizzleModes[d.Swizzle]; !ok {
				return nil, fmt.Errorf("%s.swizzle %q is unsupported", label, d.Swizzle)
			}
		}
		if d.Interleave != "" {
			if _, ok := tmaInterleaveModes[d.Interleave]; !ok {
				return nil, fmt.Errorf("%s.interleave %q is unsupported", label, d.Interleave)
			}
		}
		if d.L2Promotion != "" {
			if _, ok := tmaL2PromotionModes[d.L2Promotion]; !ok {
				return nil, fmt.Errorf("%s.l2Promotion %q is unsupported", label, d.L2Promotion)
			}
		}
		if d.OOBFill != "" {
			if _, ok := tmaOOBFillModes[d.OOBFill]; !ok {
				return nil, fmt.Errorf("%s.oobFill %q is unsupported", label, d.OOBFill)
			}
		}
	}
	return names, nil
}

func validateLaunchBuckets(
	buckets []LaunchBucket,
	abi *LaunchABIBinding,
	scalarKinds map[string]string,
	tmaNames map[string]struct{},
	isROCm bool,
) error {
	if len(buckets) == 0 {
		return errors.New("launch table must define at least 1 bucket")
	}
	primaryAxis := buckets[0].Axis
	for i, b := range buckets {
		label := fmt.Sprintf("buckets[%d]", i)
		if strings.TrimSpace(b.Axis) == "" {
			return fmt.Errorf("%s.axis must not be empty", label)
		}
		if b.Axis != primaryAxis {
			return fmt.Errorf(
				"LAUNCH_MULTI_AXIS_UNSUPPORTED: %s.axis %q differs from primary axis %q",
				label, b.Axis, primaryAxis,
			)
		}
		if b.MinInclusive < 1 {
			return fmt.Errorf("%s.minInclusive %d must be >= 1", label, b.MinInclusive)
		}
		if b.MaxInclusive != nil && *b.MaxInclusive < b.MinInclusive {
			return fmt.Errorf("%s.maxInclusive %d must be >= minInclusive %d", label, *b.MaxInclusive, b.MinInclusive)
		}
		if strings.TrimSpace(b.KernelSymbol) == "" {
			return fmt.Errorf("%s.kernelSymbol must not be empty", label)
		}
		if len(b.GridExpr) != 3 {
			return fmt.Errorf("%s.gridExpr must have 3 elements, got %d", label, len(b.GridExpr))
		}
		for j, expr := range b.GridExpr {
			if err := ValidateBoundedLaunchExpr(expr); err != nil {
				return fmt.Errorf("%s.gridExpr[%d]: %w", label, j, err)
			}
		}
		if len(b.BlockDims) != 3 {
			return fmt.Errorf("%s.blockDims must have 3 elements, got %d", label, len(b.BlockDims))
		}
		for j, dim := range b.BlockDims {
			if dim < 1 {
				return fmt.Errorf("%s.blockDims[%d] must be >= 1", label, j)
			}
		}
		if len(b.ClusterDims) > 0 {
			if len(b.ClusterDims) != 3 {
				return fmt.Errorf("%s.clusterDims must have 3 elements, got %d", label, len(b.ClusterDims))
			}
			for j, dim := range b.ClusterDims {
				if dim < 1 {
					return fmt.Errorf("%s.clusterDims[%d] must be >= 1", label, j)
				}
			}
		}
		if isROCm {
			if b.CooperativeGrid {
				return fmt.Errorf(
					"LAUNCH_ROCM_UNSUPPORTED_FEATURE: %s.cooperativeGrid is not supported on ROCm",
					label,
				)
			}
			if b.PDLEnabled {
				return fmt.Errorf(
					"LAUNCH_ROCM_UNSUPPORTED_FEATURE: %s.pdlEnabled is not supported on ROCm",
					label,
				)
			}
			if len(b.ClusterDims) == 3 &&
				(b.ClusterDims[0] != 1 || b.ClusterDims[1] != 1 || b.ClusterDims[2] != 1) {
				return fmt.Errorf(
					"LAUNCH_ROCM_UNSUPPORTED_FEATURE: %s.clusterDims %v must be [1, 1, 1] on ROCm",
					label, b.ClusterDims,
				)
			}
		}
		if b.DynamicSmemBytes < 0 {
			return fmt.Errorf("%s.dynamicSmemBytes %d must be >= 0", label, b.DynamicSmemBytes)
		}
		if b.WorkspaceBytesExpr != "" {
			if err := ValidateBoundedLaunchExpr(b.WorkspaceBytesExpr); err != nil {
				return fmt.Errorf("%s.workspaceBytesExpr: %w", label, err)
			}
		}
		if err := validateLaunchKernelParams(b.KernelParams, abi, scalarKinds, tmaNames, label); err != nil {
			return err
		}
	}

	ordered := slices.Clone(buckets)
	slices.SortFunc(ordered, func(a, b LaunchBucket) int {
		switch {
		case a.MinInclusive < b.MinInclusive:
			return -1
		case a.MinInclusive > b.MinInclusive:
			return 1
		default:
			return 0
		}
	})
	for i := 1; i < len(ordered); i++ {
		prev := ordered[i-1]
		curr := ordered[i]
		if prev.MaxInclusive == nil || curr.MinInclusive <= *prev.MaxInclusive {
			return fmt.Errorf("overlapping buckets on axis %q", primaryAxis)
		}
	}
	return nil
}

func validateLaunchKernelParams(
	params []LaunchKernelParam,
	abi *LaunchABIBinding,
	scalarKinds map[string]string,
	tmaNames map[string]struct{},
	bucketLabel string,
) error {
	for i, kp := range params {
		if kp.Offset < 0 {
			return fmt.Errorf("%s.kernelParams[%d].offset %d must be >= 0", bucketLabel, i, kp.Offset)
		}
		if kp.Size < 1 {
			return fmt.Errorf("%s.kernelParams[%d].size %d must be >= 1", bucketLabel, i, kp.Size)
		}
		if strings.TrimSpace(kp.Source) == "" {
			return fmt.Errorf("%s.kernelParams[%d].source must not be empty", bucketLabel, i)
		}
	}

	ordered := slices.Clone(params)
	slices.SortFunc(ordered, func(a, b LaunchKernelParam) int {
		switch {
		case a.Offset < b.Offset:
			return -1
		case a.Offset > b.Offset:
			return 1
		default:
			return 0
		}
	})

	var prevEnd int64
	for _, kp := range ordered {
		if kp.Offset < prevEnd {
			return fmt.Errorf("%s: kernelParam at offset %d overlaps previous end %d", bucketLabel, kp.Offset, prevEnd)
		}
		if kp.Offset > math.MaxInt64-kp.Size {
			return fmt.Errorf("%s: kernelParam offset+size overflows int64", bucketLabel)
		}
		prevEnd = kp.Offset + kp.Size

		if m := launchPtrSourceRe.FindStringSubmatch(kp.Source); m != nil {
			idx, err := strconv.Atoi(m[2])
			limit := len(abi.Inputs)
			if m[1] == "output_ptr" {
				limit = len(abi.Outputs)
			}
			if err != nil || idx < 0 || idx >= limit {
				return fmt.Errorf("%s: pointer index out of range in %q", bucketLabel, kp.Source)
			}
			if kp.Size != 8 {
				return fmt.Errorf("%s: pointer param %q must have size 8", bucketLabel, kp.Source)
			}
			continue
		}
		if kp.Source == "workspace_ptr" ||
			kp.Source == "triton_global_scratch" ||
			kp.Source == "triton_profile_scratch" {
			if kp.Size != 8 {
				return fmt.Errorf("%s: scratch/workspace param %q must have size 8", bucketLabel, kp.Source)
			}
			continue
		}
		if sname, ok := strings.CutPrefix(kp.Source, "scalar:"); ok {
			skind, exists := scalarKinds[sname]
			if !exists {
				return fmt.Errorf("%s: unknown scalar reference %q", bucketLabel, kp.Source)
			}
			wantSize := launchScalarByteSize[skind]
			if kp.Size != wantSize {
				return fmt.Errorf("%s: scalar %q expects size %d, got %d", bucketLabel, kp.Source, wantSize, kp.Size)
			}
			continue
		}
		if m := launchDimStrideSourceRe.FindStringSubmatch(kp.Source); m != nil {
			idx, err := strconv.Atoi(m[3])
			limit := len(abi.Inputs)
			if m[2] == "output" {
				limit = len(abi.Outputs)
			}
			if err != nil || idx < 0 || idx >= limit {
				return fmt.Errorf("%s: tensor index out of range in %q", bucketLabel, kp.Source)
			}
			if kp.Size != 4 && kp.Size != 8 {
				return fmt.Errorf("%s: dim/stride param %q must have size 4 or 8", bucketLabel, kp.Source)
			}
			continue
		}
		if tname, ok := strings.CutPrefix(kp.Source, "tma_desc:"); ok {
			if _, exists := tmaNames[tname]; !exists {
				return fmt.Errorf("%s: unknown TMA descriptor %q", bucketLabel, kp.Source)
			}
			if kp.Size != 128 {
				return fmt.Errorf("%s: TMA descriptor %q must have size 128", bucketLabel, kp.Source)
			}
			continue
		}
		return fmt.Errorf("%s: unsupported kernelParam source %q", bucketLabel, kp.Source)
	}
	return nil
}

func validateLaunchTargetRef(target string, abi *LaunchABIBinding, label string) error {
	m := launchTargetRe.FindStringSubmatch(target)
	if m == nil {
		return fmt.Errorf("%s: target must be 'input:<idx>' or 'output:<idx>', got %q", label, target)
	}
	idx, err := strconv.Atoi(m[2])
	limit := len(abi.Inputs)
	if m[1] == "output" {
		limit = len(abi.Outputs)
	}
	if err != nil || idx < 0 || idx >= limit {
		return fmt.Errorf("%s: target %q out of range (len=%d)", label, target, limit)
	}
	return nil
}

func isPowerOfTwo(v int64) bool {
	return v >= 1 && (v&(v-1)) == 0
}

func validateBoundedCleanString(raw, label string) error {
	if !utf8.ValidString(raw) {
		return fmt.Errorf("%s must be valid UTF-8", label)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("%s must not be empty", label)
	}
	if len(trimmed) > MaxDispatchVersionStringLength {
		return fmt.Errorf("%s exceeds max length %d", label, MaxDispatchVersionStringLength)
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%s contains forbidden control character", label)
		}
	}
	return nil
}

type launchExprTokenKind int

const (
	tokenInt launchExprTokenKind = iota
	tokenIdent
	tokenOp
	tokenLParen
	tokenRParen
	tokenComma
)

type launchExprToken struct {
	kind  launchExprTokenKind
	value string
}

func tokenizeBoundedLaunchExpr(expr string) ([]launchExprToken, error) {
	var tokens []launchExprToken
	for i := 0; i < len(expr); {
		ch := expr[i]
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			i++
			continue
		}
		if ch >= '0' && ch <= '9' {
			j := i
			for j < len(expr) && expr[j] >= '0' && expr[j] <= '9' {
				j++
			}
			if j < len(expr) && (expr[j] == '.' || expr[j] == 'e' || expr[j] == 'E') {
				return nil, fmt.Errorf("floating-point constants are forbidden in %q", expr)
			}
			tokens = append(tokens, launchExprToken{kind: tokenInt, value: expr[i:j]})
			i = j
			continue
		}
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_' {
			j := i + 1
			for j < len(expr) {
				c := expr[j]
				if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
					j++
				} else {
					break
				}
			}
			ident := expr[i:j]
			if ident == "True" || ident == "False" || ident == "None" {
				return nil, fmt.Errorf("boolean/null literal %s is forbidden in %q", ident, expr)
			}
			tokens = append(tokens, launchExprToken{kind: tokenIdent, value: ident})
			i = j
			continue
		}
		switch ch {
		case '+', '-', '%':
			tokens = append(tokens, launchExprToken{kind: tokenOp, value: string(ch)})
			i++
		case '*':
			if i+1 < len(expr) && expr[i+1] == '*' {
				return nil, fmt.Errorf("exponentiation operator '**' is forbidden in %q", expr)
			}
			tokens = append(tokens, launchExprToken{kind: tokenOp, value: "*"})
			i++
		case '/':
			if i+1 < len(expr) && expr[i+1] == '/' {
				tokens = append(tokens, launchExprToken{kind: tokenOp, value: "//"})
				i += 2
				continue
			}
			return nil, fmt.Errorf("true division '/' is forbidden (use '//') in %q", expr)
		case '(':
			tokens = append(tokens, launchExprToken{kind: tokenLParen, value: "("})
			i++
		case ')':
			tokens = append(tokens, launchExprToken{kind: tokenRParen, value: ")"})
			i++
		case ',':
			tokens = append(tokens, launchExprToken{kind: tokenComma, value: ","})
			i++
		default:
			return nil, fmt.Errorf("forbidden token %q in launch expression %q", string(ch), expr)
		}
	}
	return tokens, nil
}

// ValidateBoundedLaunchExpr validates a bounded integer arithmetic expression (no eval, no floats,
// no arbitrary calls) matching gpustack-kernel-launch/v1.
func ValidateBoundedLaunchExpr(expr string) error {
	if strings.TrimSpace(expr) == "" {
		return errors.New("launch expression must not be empty")
	}
	if len(expr) > MaxLaunchExprLength {
		return fmt.Errorf("launch expression exceeds max length %d", MaxLaunchExprLength)
	}
	tokens, err := tokenizeBoundedLaunchExpr(expr)
	if err != nil {
		return err
	}
	if len(tokens) == 0 {
		return errors.New("launch expression must not be empty")
	}

	p := &launchExprParser{expr: expr, tokens: tokens, nodes: 1}
	if err := p.parseAdditive(); err != nil {
		return err
	}
	if p.pos != len(p.tokens) {
		return fmt.Errorf("trailing tokens in launch expression %q", expr)
	}
	return nil
}

type launchExprParser struct {
	expr   string
	tokens []launchExprToken
	pos    int
	nodes  int
}

func (p *launchExprParser) bumpNodes(delta int) error {
	p.nodes += delta
	if p.nodes > MaxLaunchExprNodes {
		return fmt.Errorf("launch expression exceeds max AST node count %d", MaxLaunchExprNodes)
	}
	return nil
}

func (p *launchExprParser) peek() (launchExprToken, bool) {
	if p.pos >= len(p.tokens) {
		return launchExprToken{}, false
	}
	return p.tokens[p.pos], true
}

func (p *launchExprParser) parseAdditive() error {
	if err := p.parseMultiplicative(); err != nil {
		return err
	}
	for {
		tok, ok := p.peek()
		if !ok || tok.kind != tokenOp || (tok.value != "+" && tok.value != "-") {
			return nil
		}
		p.pos++
		if err := p.bumpNodes(2); err != nil {
			return err
		}
		if err := p.parseMultiplicative(); err != nil {
			return err
		}
	}
}

func (p *launchExprParser) parseMultiplicative() error {
	if err := p.parseUnary(); err != nil {
		return err
	}
	for {
		tok, ok := p.peek()
		if !ok || tok.kind != tokenOp || (tok.value != "*" && tok.value != "//" && tok.value != "%") {
			return nil
		}
		p.pos++
		if err := p.bumpNodes(2); err != nil {
			return err
		}
		if err := p.parseUnary(); err != nil {
			return err
		}
	}
}

func (p *launchExprParser) parseUnary() error {
	tok, ok := p.peek()
	if ok && tok.kind == tokenOp && (tok.value == "+" || tok.value == "-") {
		p.pos++
		if err := p.bumpNodes(2); err != nil {
			return err
		}
		return p.parseUnary()
	}
	return p.parsePrimary()
}

func (p *launchExprParser) parsePrimary() error {
	tok, ok := p.peek()
	if !ok {
		return fmt.Errorf("unexpected end of launch expression %q", p.expr)
	}
	switch tok.kind {
	case tokenInt:
		p.pos++
		if err := p.bumpNodes(1); err != nil {
			return err
		}
		if _, err := strconv.ParseInt(tok.value, 10, 64); err != nil {
			return fmt.Errorf("integer constant %s exceeds int64 bounds", tok.value)
		}
		return nil
	case tokenIdent:
		p.pos++
		if next, hasNext := p.peek(); hasNext && next.kind == tokenLParen {
			p.pos++
			fn := tok.value
			if fn != "cdiv" && fn != "min" && fn != "max" {
				return fmt.Errorf("unsupported function %q in launch expression", fn)
			}
			if err := p.bumpNodes(2); err != nil {
				return err
			}
			argc := 0
			if cur, hasCur := p.peek(); !hasCur || cur.kind != tokenRParen {
				for {
					if err := p.parseAdditive(); err != nil {
						return err
					}
					argc++
					if sep, hasSep := p.peek(); hasSep && sep.kind == tokenComma {
						p.pos++
						continue
					}
					break
				}
			}
			endTok, hasEnd := p.peek()
			if !hasEnd || endTok.kind != tokenRParen {
				return fmt.Errorf("missing closing ')' for %s() in %q", fn, p.expr)
			}
			p.pos++
			if fn == "cdiv" && argc != 2 {
				return fmt.Errorf("cdiv requires exactly 2 arguments, got %d", argc)
			}
			if (fn == "min" || fn == "max") && argc < 2 {
				return fmt.Errorf("%s requires at least 2 arguments, got %d", fn, argc)
			}
			return nil
		}
		return p.bumpNodes(2)
	case tokenLParen:
		p.pos++
		if err := p.parseAdditive(); err != nil {
			return err
		}
		endTok, hasEnd := p.peek()
		if !hasEnd || endTok.kind != tokenRParen {
			return fmt.Errorf("missing closing ')' in %q", p.expr)
		}
		p.pos++
		return nil
	default:
		return fmt.Errorf("unexpected token %q in launch expression %q", tok.value, p.expr)
	}
}
