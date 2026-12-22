package api

import (
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authz "k8s.io/api/authorization/v1"
	apiext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"
	apireg "k8s.io/kube-aggregator/pkg/apis/apiregistration/v1"
	"k8s.io/utils/ptr"

	kubefake "gpustack.ai/gpustack/pkg/kubeclients/kubernetes/fake"
)

const (
	testCRDName        = "devices.worker.gpustack.ai"
	testCRDResource    = "customresourcedefinitions"
	testAPIServiceName = "v1alpha1.worker.gpustack.ai"
	testAPIResource    = "apiservices"
)

// newTestCRD builds a custom resource definition distinguished by its short name.
func newTestCRD(shortName string) *apiext.CustomResourceDefinition {
	return &apiext.CustomResourceDefinition{
		ObjectMeta: meta.ObjectMeta{
			Name: testCRDName,
		},
		Spec: apiext.CustomResourceDefinitionSpec{
			Group: "worker.gpustack.ai",
			Names: apiext.CustomResourceDefinitionNames{
				Plural:     "devices",
				Singular:   "devices",
				Kind:       "Devices",
				ListKind:   "DevicesList",
				ShortNames: []string{shortName},
			},
			Scope: apiext.ClusterScoped,
			Versions: []apiext.CustomResourceDefinitionVersion{
				{
					Name:    "v1alpha1",
					Served:  true,
					Storage: true,
				},
			},
		},
	}
}

// newTerminatingTestCRD builds a custom resource definition the api server is deleting: it keeps
// serving reads until its custom resources drain, and the cleanup finalizer is what holds it.
func newTerminatingTestCRD(shortName string) *apiext.CustomResourceDefinition {
	crd := newTestCRD(shortName)
	crd.DeletionTimestamp = ptr.To(meta.Now())
	crd.Finalizers = []string{"customresourcecleanup.apiextensions.k8s.io"}
	return crd
}

// newTestAPIService builds an api service carrying the given service reference and CA bundle.
func newTestAPIService(svc apireg.ServiceReference, ca []byte) *apireg.APIService {
	return &apireg.APIService{
		ObjectMeta: meta.ObjectMeta{
			Name: testAPIServiceName,
		},
		Spec: apireg.APIServiceSpec{
			Group:                 "worker.gpustack.ai",
			Version:               "v1alpha1",
			GroupPriorityMinimum:  100,
			VersionPriority:       100,
			InsecureSkipTLSVerify: len(ca) == 0,
			Service: &apireg.ServiceReference{
				Namespace: svc.Namespace,
				Name:      svc.Name,
				Port:      svc.Port,
			},
			CABundle: ca,
		},
	}
}

// testServiceReference is the routing service every api service in these tests points at.
var testServiceReference = apireg.ServiceReference{
	Namespace: "gpustack-system",
	Name:      "gpustack-worker",
	Port:      ptr.To[int32](443),
}

// flakyUpdates rejects the first n update calls of the given resource with a conflict error,
// which is the only way to drive the losing writer: the fake object tracker implements no
// optimistic concurrency, so a conflict never arises on its own.
type flakyUpdates struct {
	mu       sync.Mutex
	resource string
	remain   int
	calls    int
}

func (f *flakyUpdates) react(action k8stesting.Action) (bool, runtime.Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls++
	if f.remain > 0 {
		f.remain--
		return true, nil, kerrors.NewConflict(
			schema.GroupResource{
				Group:    action.GetResource().Group,
				Resource: f.resource,
			},
			action.GetResource().Resource,
			errors.New("the object has been modified"),
		)
	}

	return false, nil, nil
}

func (f *flakyUpdates) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// allowSelfSubjectAccessReviews makes the permission checks the installers run pass, which a
// fake client denies by default.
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

// Test_InstallCRDs drives the concurrent-boot path of the definition installer: N replicas run
// it before leader election, so a replica that loses the update must retry instead of failing
// and crashing the boot.
func Test_InstallCRDs(t *testing.T) {
	expected := newTestCRD("expected")
	getters := []CRDGetter{
		func() map[string]*apiext.CustomResourceDefinition {
			return map[string]*apiext.CustomResourceDefinition{
				"Devices": expected,
			}
		},
	}

	testCases := []struct {
		name            string
		seed            *apiext.CustomResourceDefinition
		conflicts       int
		wantUpdateCalls int
		wantShortNames  []string
	}{
		{
			name:            "creates an absent definition",
			wantUpdateCalls: 0,
			wantShortNames:  []string{"expected"},
		},
		{
			name:            "retries a conflicting update",
			seed:            newTestCRD("stale"),
			conflicts:       1,
			wantUpdateCalls: 2,
			wantShortNames:  []string{"expected"},
		},
		{
			name:            "skips an aligned definition",
			seed:            newTestCRD("expected"),
			wantUpdateCalls: 0,
			wantShortNames:  []string{"expected"},
		},
		{
			// A terminating definition is on its way out whatever we write to it, so the
			// installer must leave it alone instead of aligning it as if it were installed.
			name:            "skips a terminating definition",
			seed:            newTerminatingTestCRD("stale"),
			wantUpdateCalls: 0,
			wantShortNames:  []string{"stale"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var objs []runtime.Object
			if tc.seed != nil {
				objs = append(objs, tc.seed)
			}
			cli := kubefake.NewSimpleClientset(objs...)
			allowSelfSubjectAccessReviews(cli)

			updates := &flakyUpdates{resource: testCRDResource, remain: tc.conflicts}
			cli.PrependReactor("update", testCRDResource, updates.react)

			err := InstallCRDs(t.Context(), cli, getters)
			require.NoError(t, err)

			assert.Equal(t, tc.wantUpdateCalls, updates.count(), "update calls")

			actual, err := cli.ApiextensionsV1().CustomResourceDefinitions().
				Get(t.Context(), testCRDName, meta.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tc.wantShortNames, actual.Spec.Names.ShortNames)
		})
	}
}

// Test_restoreCRDs drives the pass the ensure loop runs on every tick: it brings a definition
// that went missing back, and touches nothing else — a rolling update overlaps two replicas, and
// the outgoing one runs this pass too. It reviews no permission of its own either, which the fake
// client, denying reviews unless told otherwise, is what pins here.
func Test_restoreCRDs(t *testing.T) {
	crds := []*apiext.CustomResourceDefinition{newTestCRD("expected")}

	testCases := []struct {
		name            string
		seed            *apiext.CustomResourceDefinition
		wantUpdateCalls int
		wantShortNames  []string
	}{
		{
			name:            "creates a missing definition",
			wantUpdateCalls: 0,
			wantShortNames:  []string{"expected"},
		},
		{
			name:            "leaves another version of the definition alone",
			seed:            newTestCRD("other"),
			wantUpdateCalls: 0,
			wantShortNames:  []string{"other"},
		},
		{
			name:            "leaves a terminating definition alone",
			seed:            newTerminatingTestCRD("other"),
			wantUpdateCalls: 0,
			wantShortNames:  []string{"other"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var objs []runtime.Object
			if tc.seed != nil {
				objs = append(objs, tc.seed)
			}
			cli := kubefake.NewSimpleClientset(objs...)

			updates := &flakyUpdates{resource: testCRDResource}
			cli.PrependReactor("update", testCRDResource, updates.react)

			require.NoError(t, restoreCRDs(t.Context(), cli, crds))

			assert.Equal(t, tc.wantUpdateCalls, updates.count(), "update calls")

			actual, err := cli.ApiextensionsV1().CustomResourceDefinitions().
				Get(t.Context(), testCRDName, meta.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tc.wantShortNames, actual.Spec.Names.ShortNames)
		})
	}
}

// Test_restoreServices is Test_restoreCRDs for the extension api services, which go missing the
// same way and are restored under the same constraints.
func Test_restoreServices(t *testing.T) {
	svcs := []*apireg.APIService{newTestAPIService(testServiceReference, []byte("expected-ca"))}
	otherRef := apireg.ServiceReference{
		Namespace: "gpustack-system",
		Name:      "gpustack-server-operator-worker",
		Port:      ptr.To[int32](443),
	}

	testCases := []struct {
		name            string
		seed            *apireg.APIService
		wantUpdateCalls int
		wantService     apireg.ServiceReference
		wantCA          []byte
	}{
		{
			name:            "creates a missing service",
			wantUpdateCalls: 0,
			wantService:     testServiceReference,
			wantCA:          []byte("expected-ca"),
		},
		{
			name:            "leaves another version of the service alone",
			seed:            newTestAPIService(testServiceReference, []byte("other-ca")),
			wantUpdateCalls: 0,
			wantService:     testServiceReference,
			wantCA:          []byte("other-ca"),
		},
		{
			name:            "leaves a service referencing another backing service alone",
			seed:            newTestAPIService(otherRef, []byte("other-ca")),
			wantUpdateCalls: 0,
			wantService:     otherRef,
			wantCA:          []byte("other-ca"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var objs []runtime.Object
			if tc.seed != nil {
				objs = append(objs, tc.seed)
			}
			cli := kubefake.NewSimpleClientset(objs...)

			updates := &flakyUpdates{resource: testAPIResource}
			cli.PrependReactor("update", testAPIResource, updates.react)

			require.NoError(t, restoreServices(t.Context(), cli, svcs))

			assert.Equal(t, tc.wantUpdateCalls, updates.count(), "update calls")

			actual, err := cli.ApiregistrationV1().APIServices().
				Get(t.Context(), testAPIServiceName, meta.GetOptions{})
			require.NoError(t, err)
			require.NotNil(t, actual.Spec.Service)
			assert.Equal(t, tc.wantService, *actual.Spec.Service)
			assert.Equal(t, tc.wantCA, actual.Spec.CABundle)
		})
	}
}

// Test_InstallServices drives the boot path for the extension api services, covering absent
// creation, concurrent-boot conflict retries, zero-write idempotence, and stale backing service
// reconciliation.
func Test_InstallServices(t *testing.T) {
	expectedCA := []byte("expected-ca")
	getters := []ServiceGetter{newTestAPIService}

	staleNameRef := apireg.ServiceReference{
		Namespace: "gpustack-system",
		Name:      "gpustack-server-operator-worker",
		Port:      ptr.To[int32](443),
	}
	staleNamespaceRef := apireg.ServiceReference{
		Namespace: "old-system",
		Name:      "gpustack-worker",
		Port:      ptr.To[int32](443),
	}
	stalePortRef := apireg.ServiceReference{
		Namespace: "gpustack-system",
		Name:      "gpustack-worker",
		Port:      ptr.To[int32](31443),
	}
	nilServiceSeed := func() *apireg.APIService {
		s := newTestAPIService(testServiceReference, expectedCA)
		s.Spec.Service = nil
		return s
	}

	testCases := []struct {
		name            string
		seed            *apireg.APIService
		ca              []byte
		conflicts       int
		wantUpdateCalls int
	}{
		{
			name:            "creates an absent service",
			ca:              expectedCA,
			wantUpdateCalls: 0,
		},
		{
			name:            "retries a conflicting update",
			seed:            newTestAPIService(testServiceReference, []byte("stale-ca")),
			ca:              expectedCA,
			conflicts:       1,
			wantUpdateCalls: 2,
		},
		{
			name:            "skips an aligned service",
			seed:            newTestAPIService(testServiceReference, expectedCA),
			ca:              expectedCA,
			wantUpdateCalls: 0,
		},
		{
			name:            "reconciles a stale service name with unchanged CA",
			seed:            newTestAPIService(staleNameRef, expectedCA),
			ca:              expectedCA,
			wantUpdateCalls: 1,
		},
		{
			name:            "reconciles a stale service namespace with unchanged CA",
			seed:            newTestAPIService(staleNamespaceRef, expectedCA),
			ca:              expectedCA,
			wantUpdateCalls: 1,
		},
		{
			name:            "reconciles a stale port with matching service and CA",
			seed:            newTestAPIService(stalePortRef, expectedCA),
			ca:              expectedCA,
			wantUpdateCalls: 1,
		},
		{
			name:            "reconciles a non-empty CA bundle to enforce TLS verify",
			seed:            newTestAPIService(testServiceReference, nil),
			ca:              expectedCA,
			wantUpdateCalls: 1,
		},
		{
			name:            "reconciles an empty CA bundle to skip TLS verify",
			seed:            newTestAPIService(testServiceReference, expectedCA),
			ca:              nil,
			wantUpdateCalls: 1,
		},
		{
			name:            "reconciles a nil service reference with unchanged CA",
			seed:            nilServiceSeed(),
			ca:              expectedCA,
			wantUpdateCalls: 1,
		},
		{
			name:            "retries a conflicting update on a stale service reference",
			seed:            newTestAPIService(staleNameRef, expectedCA),
			ca:              expectedCA,
			conflicts:       1,
			wantUpdateCalls: 2,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var objs []runtime.Object
			if tc.seed != nil {
				objs = append(objs, tc.seed)
			}
			cli := kubefake.NewSimpleClientset(objs...)
			allowSelfSubjectAccessReviews(cli)

			updates := &flakyUpdates{resource: testAPIResource, remain: tc.conflicts}
			cli.PrependReactor("update", testAPIResource, updates.react)

			err := InstallServices(t.Context(), cli, testServiceReference, tc.ca, getters)
			require.NoError(t, err)

			assert.Equal(t, tc.wantUpdateCalls, updates.count(), "update calls")

			actual, err := cli.ApiregistrationV1().APIServices().
				Get(t.Context(), testAPIServiceName, meta.GetOptions{})
			require.NoError(t, err)
			require.NotNil(t, actual.Spec.Service)
			assert.Equal(t, testServiceReference, *actual.Spec.Service)
			assert.Equal(t, tc.ca, actual.Spec.CABundle)
			assert.Equal(t, len(tc.ca) == 0, actual.Spec.InsecureSkipTLSVerify)
		})
	}
}

// Test_DeleteServicesBackedBy pins the namespace match of the teardown sweep: every api
// service backed by a service in the given namespace goes, and anything else — another
// namespace's, or a Local one with no service at all — stays.
func Test_DeleteServicesBackedBy(t *testing.T) {
	backed := func(name, namespace string) *apireg.APIService {
		s := newTestAPIService(testServiceReference, nil)
		s.Name = name
		s.Spec.Service.Namespace = namespace
		return s
	}
	local := newTestAPIService(testServiceReference, nil)
	local.Name = "v1.local.example.io"
	local.Spec.Service = nil

	cli := kubefake.NewSimpleClientset(
		backed("v1.worker.gpustack.ai", "gpustack-system"),
		backed("v1beta1.visibility.kueue.x-k8s.io", "gpustack-system"),
		backed("v1.other.io", "other-system"),
		local,
	)

	require.NoError(t, DeleteServicesBackedBy(t.Context(), cli, "gpustack-system"))

	remaining, err := cli.ApiregistrationV1().APIServices().List(t.Context(), meta.ListOptions{})
	require.NoError(t, err)
	names := make([]string, 0, len(remaining.Items))
	for i := range remaining.Items {
		names = append(names, remaining.Items[i].Name)
	}
	assert.ElementsMatch(t, []string{"v1.other.io", "v1.local.example.io"}, names)

	// An absent service is already deleted: a second run is a no-op, not an error.
	require.NoError(t, DeleteServicesBackedBy(t.Context(), cli, "gpustack-system"))
}
