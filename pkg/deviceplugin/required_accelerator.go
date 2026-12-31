package deviceplugin

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
)

const (
	// RequiredAcceleratorIDAnnoKey names the comma-separated Devices accelerator IDs a Pod may
	// take. Unlike the preferred annotations it never falls back. Presence of this key — even with
	// an empty value — takes precedence over RequiredAcceleratorIndexAnnoKey.
	RequiredAcceleratorIDAnnoKey = "device.gpustack.ai/accelerator.required-id"
	// RequiredAcceleratorIndexAnnoKey names the comma-separated non-negative integer Devices
	// accelerator indices a Pod may take on its manufacturer's resource server. Evaluated only
	// when RequiredAcceleratorIDAnnoKey is absent, and never falls back.
	RequiredAcceleratorIndexAnnoKey = "device.gpustack.ai/accelerator.required-index"
)

// RequiredAccelerators is the set of accelerators a Pod's required-placement annotations allow it
// to take. The zero value is unconstrained (neither required annotation is present).
type RequiredAccelerators struct {
	// ids is nil when unconstrained, non-nil (possibly empty) when constrained.
	ids sets.Set[string]
	// invalid is non-empty when an annotation is malformed or cannot be resolved; every card is
	// then refused (fail closed).
	invalid string
	// label describes the constraint in error messages when ids is empty (e.g. an unmatched index).
	label string
}

// ValidateRequiredAcceleratorAnnotations validates the syntax of RequiredAcceleratorIDAnnoKey and
// RequiredAcceleratorIndexAnnoKey on a Pod's annotation map. It returns the offending annotation
// key and error message on the first failure, or empty strings when valid or absent.
func ValidateRequiredAcceleratorAnnotations(annotations map[string]string) (key, detail string) {
	if raw, ok := annotations[RequiredAcceleratorIDAnnoKey]; ok {
		if _, err := parseRequiredIDs(raw); err != nil {
			return RequiredAcceleratorIDAnnoKey, err.Error()
		}
	}
	if raw, ok := annotations[RequiredAcceleratorIndexAnnoKey]; ok {
		if _, err := parseRequiredIndexes(raw); err != nil {
			return RequiredAcceleratorIndexAnnoKey, err.Error()
		}
	}
	return "", ""
}

// RequiredAcceleratorsOf reads the required-placement constraint from pod and resolves
// RequiredAcceleratorIndexAnnoKey against devs (scoped to manufacturer when non-empty).
// Presence of RequiredAcceleratorIDAnnoKey always takes precedence over
// RequiredAcceleratorIndexAnnoKey, matching the preferred-card annotation precedence.
func RequiredAcceleratorsOf(
	pod *core.Pod,
	devs *workercore.Devices,
	manufacturer string,
) RequiredAccelerators {
	if pod == nil || pod.Annotations == nil {
		return RequiredAccelerators{}
	}

	if raw, ok := pod.Annotations[RequiredAcceleratorIDAnnoKey]; ok {
		ids, err := parseRequiredIDs(raw)
		if err != nil {
			return RequiredAccelerators{invalid: err.Error()}
		}
		return RequiredAccelerators{ids: ids}
	}

	if raw, ok := pod.Annotations[RequiredAcceleratorIndexAnnoKey]; ok {
		indexes, err := parseRequiredIndexes(raw)
		if err != nil {
			return RequiredAccelerators{invalid: err.Error()}
		}
		if devs == nil {
			return RequiredAccelerators{
				invalid: "device inventory is unavailable to resolve " + RequiredAcceleratorIndexAnnoKey,
			}
		}
		resolved := sets.New[string]()
		for i := range devs.Spec.Groups {
			grp := &devs.Spec.Groups[i]
			if manufacturer != "" && grp.Manufacturer != manufacturer {
				continue
			}
			for j := range grp.Accelerators {
				acc := &grp.Accelerators[j]
				if indexes.Has(int(acc.Index)) {
					resolved.Insert(acc.ID)
				}
			}
		}
		return RequiredAccelerators{
			ids:   resolved,
			label: fmt.Sprintf("required accelerator indices %v", sets.List(indexes)),
		}
	}

	return RequiredAccelerators{}
}

// Constrained reports whether the Pod declared any required-accelerator annotation.
func (r RequiredAccelerators) Constrained() bool {
	return r.ids != nil || r.invalid != ""
}

// String describes the constraint for refusal messages and claim disambiguation.
func (r RequiredAccelerators) String() string {
	switch {
	case r.invalid != "":
		return "no accelerator (" + r.invalid + ")"
	case r.ids != nil && r.ids.Len() > 0:
		return fmt.Sprintf("required accelerators %v", sets.List(r.ids))
	case r.label != "":
		return r.label
	case r.ids != nil:
		return "required accelerators []"
	default:
		return "any accelerator"
	}
}

// Refusal returns why this constraint forbids acceleratorID, or "" when allowed.
func (r RequiredAccelerators) Refusal(acceleratorID string) string {
	switch {
	case r.invalid != "":
		return r.invalid
	case r.ids != nil && !r.ids.Has(acceleratorID):
		return "it is not one of the required accelerators"
	default:
		return ""
	}
}

func parseRequiredIDs(raw string) (sets.Set[string], error) {
	if strings.Trim(raw, ", \t\r\n") == "" {
		return nil, fmt.Errorf("annotation %s names no accelerator", RequiredAcceleratorIDAnnoKey)
	}
	ids := sets.New[string]()
	for _, part := range strings.Split(raw, ",") {
		id := strings.TrimSpace(part)
		if id == "" {
			return nil, fmt.Errorf("annotation %s contains an empty accelerator ID", RequiredAcceleratorIDAnnoKey)
		}
		ids.Insert(id)
	}
	return ids, nil
}

func parseRequiredIndexes(raw string) (sets.Set[int], error) {
	if strings.Trim(raw, ", \t\r\n") == "" {
		return nil, fmt.Errorf("annotation %s names no accelerator index", RequiredAcceleratorIndexAnnoKey)
	}
	indexes := sets.New[int]()
	for _, part := range strings.Split(raw, ",") {
		token := strings.TrimSpace(part)
		if token == "" {
			return nil, fmt.Errorf("annotation %s contains an empty accelerator index", RequiredAcceleratorIndexAnnoKey)
		}
		idx, err := strconv.Atoi(token)
		if err != nil || idx < 0 {
			return nil, fmt.Errorf("annotation %s has invalid accelerator index %q", RequiredAcceleratorIndexAnnoKey, token)
		}
		indexes.Insert(idx)
	}
	return indexes, nil
}

// Equal reports whether r and o impose the exact same constraint.
func (r RequiredAccelerators) Equal(o RequiredAccelerators) bool {
	if r.invalid != o.invalid || r.label != o.label {
		return false
	}
	if (r.ids == nil) != (o.ids == nil) {
		return false
	}
	if r.ids == nil {
		return true
	}
	return slices.Equal(sets.List(r.ids), sets.List(o.ids))
}
