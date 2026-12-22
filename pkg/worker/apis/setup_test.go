package apis

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authz "k8s.io/api/authorization/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
	apireg "k8s.io/kube-aggregator/pkg/apis/apiregistration/v1"
	"k8s.io/utils/ptr"

	gpustack "gpustack.ai/gpustack/api/v1"
	worker "gpustack.ai/gpustack/api/worker/v1"
	kubefake "gpustack.ai/gpustack/pkg/kubeclients/kubernetes/fake"
)

func allowSelfSubjectAccessReviews(cli *kubefake.Clientset) {
	cli.PrependReactor("create", "selfsubjectaccessreviews",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			sar, ok := action.(k8stesting.CreateAction).GetObject().(*authz.SelfSubjectAccessReview)
			if !ok {
				return false, nil, nil
			}
			sar = sar.DeepCopy()
			sar.Status.Allowed = true
			return true, sar, nil
		})
}

// Test_InstallServices verifies that both worker extension APIServices (v1.worker.gpustack.ai and
// v1.gpustack.ai) converge onto the current routing Service when stale registrations remain from an
// earlier release name or namespace.
func Test_InstallServices(t *testing.T) {
	currentRef := apireg.ServiceReference{
		Namespace: "gpustack-system",
		Name:      "gpustack-operator-worker",
		Port:      ptr.To[int32](443),
	}
	staleRef := apireg.ServiceReference{
		Namespace: "gpustack-system",
		Name:      "gpustack-server-operator-worker",
		Port:      ptr.To[int32](443),
	}
	expectedCA := []byte("current-ca")

	testCases := []struct {
		name string
		seed []runtime.Object
	}{
		{
			name: "creates both absent extension API services",
		},
		{
			name: "reconciles both stale extension API services",
			seed: []runtime.Object{
				worker.GetAPIService(staleRef, []byte("stale-ca")),
				gpustack.GetAPIService(staleRef, []byte("stale-ca")),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cli := kubefake.NewSimpleClientset(tc.seed...)
			allowSelfSubjectAccessReviews(cli)

			require.NoError(t, InstallServices(t.Context(), cli, currentRef, expectedCA))

			for _, name := range []string{"v1.worker.gpustack.ai", "v1.gpustack.ai"} {
				actual, err := cli.ApiregistrationV1().APIServices().
					Get(t.Context(), name, meta.GetOptions{})
				require.NoError(t, err)
				require.NotNil(t, actual.Spec.Service)
				assert.Equal(t, currentRef, *actual.Spec.Service)
				assert.Equal(t, expectedCA, actual.Spec.CABundle)
				assert.False(t, actual.Spec.InsecureSkipTLSVerify)
			}
		})
	}
}
