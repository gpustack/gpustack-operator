package worker

import (
	"context"
	"fmt"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrladmission "sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/webhook"
)

// ModelStoreWebhook validates a v1alpha1.ModelStore.
//
// nolint: lll
// +k8s:webhook-gen:validating:group="worker.gpustack.ai",version="v1alpha1",resource="modelstores",scope="Cluster"
// +k8s:webhook-gen:validating:operations=["CREATE","UPDATE"],failurePolicy="Fail",sideEffects="None",matchPolicy="Equivalent",timeoutSeconds=10
type ModelStoreWebhook struct {
	webhook.DefaultValidator
}

func (r *ModelStoreWebhook) SetupWebhook(_ context.Context, _ webhook.SetupOptions) (runtime.Object, error) {
	return &workercore.ModelStore{}, nil
}

var (
	_ ctrladmission.Validator[runtime.Object] = (*ModelStoreWebhook)(nil)
	_ webhook.ReceiveDeletionUpdate           = (*ModelStoreWebhook)(nil)
)

// ReceiveDeletionUpdate keeps validation active during deletion; every rule is pure over the
// submitted object and makes no live API reads.
func (*ModelStoreWebhook) ReceiveDeletionUpdate() {}

func (r *ModelStoreWebhook) ValidateCreate(
	_ context.Context, obj runtime.Object,
) (ctrladmission.Warnings, error) {
	store := obj.(*workercore.ModelStore)
	warnings, errs := validateModelStoreSpec(&store.Spec)
	if len(errs) > 0 {
		return warnings, kerrors.NewInvalid(workercore.Kind("ModelStore"), store.Name, errs)
	}

	return warnings, nil
}

func (r *ModelStoreWebhook) ValidateUpdate(
	ctx context.Context, _, newObj runtime.Object,
) (ctrladmission.Warnings, error) {
	if isStatusRequest(ctx) {
		return nil, nil
	}
	store := newObj.(*workercore.ModelStore)
	warnings, errs := validateModelStoreSpec(&store.Spec)
	if len(errs) > 0 {
		return warnings, kerrors.NewInvalid(workercore.Kind("ModelStore"), store.Name, errs)
	}

	return warnings, nil
}

func validateModelStoreSpec(spec *workercore.ModelStoreSpec) (ctrladmission.Warnings, field.ErrorList) {
	specPath := field.NewPath("spec")
	var errs field.ErrorList

	errs = append(errs, metav1validation.ValidateLabelSelector(
		&spec.NodeSelector,
		metav1validation.LabelSelectorValidationOptions{},
		specPath.Child("nodeSelector"),
	)...)

	if w := spec.Watermarks; w != nil {
		if w.LowPercent < modelstore.MinLowWatermarkPercent ||
			w.HighPercent > modelstore.MaxHighWatermarkPercent ||
			w.LowPercent >= w.HighPercent {
			errs = append(errs, field.Invalid(
				specPath.Child("watermarks"),
				w,
				fmt.Sprintf("want %d <= lowPercent < highPercent <= %d, got lowPercent %d and highPercent %d",
					modelstore.MinLowWatermarkPercent, modelstore.MaxHighWatermarkPercent, w.LowPercent, w.HighPercent),
			))
		}
	}

	if d := spec.Download; d != nil {
		if d.Concurrency != nil &&
			(*d.Concurrency < modelstore.MinDownloadConcurrency || *d.Concurrency > modelstore.MaxDownloadConcurrency) {
			errs = append(errs, field.Invalid(
				specPath.Child("download", "concurrency"),
				*d.Concurrency,
				fmt.Sprintf("must be between %d and %d",
					modelstore.MinDownloadConcurrency, modelstore.MaxDownloadConcurrency),
			))
		}
		if d.BytesPerSecond != nil && *d.BytesPerSecond < 0 {
			errs = append(errs, field.Invalid(
				specPath.Child("download", "bytesPerSecond"),
				*d.BytesPerSecond,
				"must be greater than or equal to 0",
			))
		}
	}

	warnings, reErrs := validateRegistryExport(spec.RegistryExport, specPath.Child("registryExport"))
	errs = append(errs, reErrs...)

	return warnings, errs
}
