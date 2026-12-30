package worker

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	authn "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrlinterceptor "sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrladmission "sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/setting/settingtest"
	workerctrl "gpustack.ai/gpustack/pkg/worker/controllers/worker"
	"gpustack.ai/gpustack/pkg/worker/kvcache/inject"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
	"gpustack.ai/gpustack/pkg/worker/settings"
)

// modelDeployment builds a valid single-role deployment for the given engine, which every case then
// makes invalid in exactly one way.
func modelDeployment(engine string, roles ...workercore.ModelDeploymentRole) *workercore.ModelDeployment {
	if len(roles) == 0 {
		roles = []workercore.ModelDeploymentRole{{
			Name:            "server",
			Replicas:        4,
			AcceleratorType: "h20-8x",
		}}
	}

	return &workercore.ModelDeployment{
		ObjectMeta: meta.ObjectMeta{Name: "qwen-72b", Namespace: "team-a"},
		Spec: workercore.ModelDeploymentSpec{
			Model: workercore.ModelDeploymentModel{Name: "Qwen/Qwen2.5-72B-Instruct"},
			Engine: workercore.ModelDeploymentEngine{
				Name: engine, Image: "vllm/vllm-openai:v0.25.1", Version: "0.25.1",
			},
			KVCache: &workercore.ModelDeploymentKVCache{PoolRef: core.LocalObjectReference{Name: "shared-kv"}},
			Roles:   roles,
		},
	}
}

func role(mutate func(*workercore.ModelDeploymentRole)) workercore.ModelDeploymentRole {
	r := workercore.ModelDeploymentRole{Name: "server", Replicas: 4, AcceleratorType: "h20-8x"}
	mutate(&r)

	return r
}

func TestValidateModelDeploymentHostAccess(t *testing.T) {
	md := modelDeployment(workercore.ModelDeploymentEngineVLLM)
	md.Spec.Roles[0].Privileged = true
	md.Spec.Roles[0].AdditionalVolumes = []workercore.ModelDeploymentAdditionalVolume{{
		MountPath: "/driver", HostPath: &core.HostPathVolumeSource{Path: "/usr/local/driver"},
	}}
	testCases := []struct {
		name              string
		old               *workercore.ModelDeployment
		privilegedAllowed bool
		hostPathAllowed   bool
		wantFields        []string
	}{
		{name: "closed gates reject both", wantFields: []string{"spec.roles[0].privileged", "spec.roles[0].additionalVolumes[0].hostPath"}},
		{name: "open gates admit the same deployment", privilegedAllowed: true, hostPathAllowed: true},
		{name: "privileged gate is independent", privilegedAllowed: true, wantFields: []string{"spec.roles[0].additionalVolumes[0].hostPath"}},
		{name: "host path gate is independent", hostPathAllowed: true, wantFields: []string{"spec.roles[0].privileged"}},
		{name: "held access survives closed gates", old: md.DeepCopy()},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			errs := validateModelDeploymentHostAccess(tc.old, md, tc.privilegedAllowed, tc.hostPathAllowed)
			var fields []string
			for _, err := range errs {
				assert.Equal(t, field.ErrorTypeForbidden, err.Type)
				fields = append(fields, err.Field)
			}
			assert.Equal(t, tc.wantFields, fields)
		})
	}
}

func TestModelDeploymentWebhook_PoolTransportBinding(t *testing.T) {
	cases := []struct {
		name         string
		second       string
		manufacturer string
		wantReject   bool
	}{
		{"mixed unconstrained", "RDMA", nodefeature.ManufacturerNVIDIA, true},
		{"one effective transport", "TCP", nodefeature.ManufacturerNVIDIA, false},
		{"mixed constrained and satisfied", "CANN", nodefeature.ManufacturerAscend, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			objs := kvCacheFixture()
			backend := objs[2].(*workercore.KVCacheBackend)
			backend.Spec.Connection.Managed = &workercore.KVCacheBackendManaged{Members: []workercore.KVCacheBackendMember{
				{NodeSelector: map[string]string{"cache": "dram"}, Medium: "DRAM", CapacityPerMember: resource.MustParse("64Gi")},
				{
					NodeSelector: map[string]string{"cache": "vram"}, Medium: "VRAM", CapacityPerMember: resource.MustParse("16Gi"),
					Transport: &workercore.KVCacheBackendMemberTransport{Protocol: tc.second},
				},
			}}
			objs = append(objs, servingInstanceType("h20-8x", 8, func(it *worker.InstanceType) {
				it.Status.Detail.Manufacturer = tc.manufacturer
			}))
			md := modelDeployment(workercore.ModelDeploymentEngineVLLM)
			md.Spec.KVCache.PoolRef.Name = "chat"
			w := newModelDeploymentWebhookWith(objs)
			_, err := w.ValidateCreate(context.Background(), md)
			if tc.wantReject {
				require.Error(t, err)
				assert.Contains(t, err.Error(), `["tcp" "rdma"]`)
				assert.Contains(t, err.Error(), "NotSupportedTransport")
				assert.Contains(t, err.Error(), "spec.kvCache.poolRef.name")
				old := md.DeepCopy()
				md.Spec.Roles[0].Replicas++
				_, err = w.ValidateUpdate(context.Background(), old, md)
				assert.NoError(t, err, "an unchanged binding remains editable after an upgrade")
				return
			}
			require.NoError(t, err)
		})
	}
}

// routedModelDeployment builds a one-server-role deployment carrying spec.router, so the router cases
// differ from one another in the router alone and never in the roles.
func routedModelDeployment(mutate func(*workercore.ModelDeploymentRouter)) *workercore.ModelDeployment {
	md := modelDeployment(workercore.ModelDeploymentEngineVLLM)
	router := &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
	if mutate != nil {
		mutate(router)
	}
	md.Spec.Router = router

	return md
}

// numberedRoles builds n roles that differ only in name, for the cases about how many there may be.
// Every other rule passes on them, so a refusal is the count rule's and nothing else's.
func numberedRoles(n int) []workercore.ModelDeploymentRole {
	roles := make([]workercore.ModelDeploymentRole, 0, n)
	for i := range n {
		roles = append(roles, role(func(r *workercore.ModelDeploymentRole) {
			r.Name = fmt.Sprintf("role-%d", i)
		}))
	}

	return roles
}

// cards builds a resources block asking for n accelerator cards per member.
func cards(n int64) *workercore.ModelDeploymentRoleResources {
	return &workercore.ModelDeploymentRoleResources{
		Accelerator: resource.NewQuantity(n, resource.DecimalSI),
	}
}

func TestValidateModelDeploymentInterfaceQuantity(t *testing.T) {
	tests := []struct {
		name string
		qty  string
		bad  bool
	}{
		{name: "zero", qty: "0"},
		{name: "one", qty: "1"},
		{name: "multiple", qty: "2"},
		{name: "negative", qty: "-1", bad: true},
		{name: "fraction", qty: "0.5", bad: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			role := role(func(r *workercore.ModelDeploymentRole) {
				r.Resources = &workercore.ModelDeploymentRoleResources{Interface: ptr.To(resource.MustParse(tc.qty))}
			})
			errs := validateModelDeploymentRoleResources(&role, field.NewPath("spec", "roles").Index(0))
			if tc.bad {
				require.Len(t, errs, 1)
				assert.Equal(t, "spec.roles[0].resources.interface", errs[0].Field)
				return
			}
			assert.Empty(t, errs)
		})
	}
}

func TestModelDeploymentWebhook_InterfaceProtocol(t *testing.T) {
	tests := []struct {
		name          string
		store         []string
		awsEFAEnabled bool
		pureDirect    bool
		custom        bool
		artifact      bool
		roleKind      workercore.ModelDeploymentRoleKind
		wantErr       string
	}{
		{name: "cache RDMA", store: []string{"rdma"}},
		{name: "pure direct EFA", awsEFAEnabled: true, pureDirect: true},
		{name: "mixed cache groups", store: []string{"tcp", "rdma"}, wantErr: "conflicting protocols"},
		{name: "mixed legs", store: []string{"rdma"}, awsEFAEnabled: true, wantErr: "rdma and efa"},
		{name: "no fabric on non-standalone Prefill role", store: []string{"tcp"}, roleKind: workercore.ModelDeploymentRoleKindPrefill, wantErr: "no effective RDMA or EFA"},
		{name: "single-Pod Server with TCP cache grants standalone RDMA", store: []string{"tcp"}},
		{name: "custom command take-over grants standalone RDMA", store: []string{"rdma"}, custom: true},
		{name: "artifact with RDMA cache pool and declared EFA", store: []string{"rdma"}, awsEFAEnabled: true, artifact: true, wantErr: "rdma and efa"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.awsEFAEnabled {
				settingtest.MergeDelegatedSettings(t, map[string]string{
					"aws-efa-enabled": "true",
				})
			}
			md := modelDeployment(workercore.ModelDeploymentEngineVLLM)
			if tc.artifact {
				md.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "qwen"}
			}
			md.Spec.Roles[0].Resources = &workercore.ModelDeploymentRoleResources{
				Interface: ptr.To(resource.MustParse("1")),
			}
			if tc.custom {
				md.Spec.Roles[0].Command = []string{"custom-server"}
			}
			if tc.roleKind != "" {
				md.Spec.Roles[0].Kind = tc.roleKind
			}
			objs := []ctrlcli.Object{servingInstanceType("h20-8x", 8)}
			if tc.pureDirect || (tc.awsEFAEnabled && !tc.artifact) {
				md.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindPrefill
				md.Spec.Roles = append(md.Spec.Roles, role(func(r *workercore.ModelDeploymentRole) {
					r.Name = "decode"
					r.Kind = workercore.ModelDeploymentRoleKindDecode
					r.Resources = &workercore.ModelDeploymentRoleResources{
						Interface: ptr.To(resource.MustParse("1")),
					}
				}))
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
			}
			if tc.pureDirect {
				md.Spec.KVCache = nil
			} else {
				md.Spec.KVCache.PoolRef.Name = "chat"
				cache := kvCacheFixture()
				backend := cache[2].(*workercore.KVCacheBackend)
				backend.Spec.Transport.Protocol = strings.ToUpper(tc.store[0])
				if len(tc.store) > 1 {
					backend.Spec.Connection.Managed = &workercore.KVCacheBackendManaged{Members: []workercore.KVCacheBackendMember{
						{NodeSelector: map[string]string{"cache": "dram"}, Medium: "DRAM", CapacityPerMember: resource.MustParse("64Gi")},
						{
							NodeSelector: map[string]string{"cache": "vram"}, Medium: "VRAM", CapacityPerMember: resource.MustParse("16Gi"),
							Transport: &workercore.KVCacheBackendMemberTransport{Protocol: strings.ToUpper(tc.store[1])},
						},
					}}
				}
				objs = append(objs, cache...)
			}
			w := newModelDeploymentWebhookWith(objs)
			errs, err := w.validateModelDeploymentInterfaceRequests(context.Background(), nil, md)
			require.NoError(t, err)
			if tc.wantErr != "" {
				require.GreaterOrEqual(t, len(errs), 1)
				assert.Equal(t, "spec.roles[0].resources.interface", errs[0].Field)
				assert.Contains(t, errs[0].Error(), tc.wantErr)
				return
			}
			assert.Empty(t, errs)
		})
	}
}

func TestModelDeploymentWebhook_InterfaceCreate(t *testing.T) {
	md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		role(func(r *workercore.ModelDeploymentRole) {
			r.Name = "prefill"
			r.Kind = workercore.ModelDeploymentRoleKindPrefill
			r.Resources = &workercore.ModelDeploymentRoleResources{Interface: ptr.To(resource.MustParse("1"))}
		}),
		role(func(r *workercore.ModelDeploymentRole) {
			r.Name = "decode"
			r.Kind = workercore.ModelDeploymentRoleKindDecode
			r.Resources = &workercore.ModelDeploymentRoleResources{Interface: ptr.To(resource.MustParse("1"))}
		}),
	)
	md.Spec.KVCache = nil
	md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
	w := newModelDeploymentWebhookWith([]ctrlcli.Object{servingInstanceType("h20-8x", 8)})
	_, err := w.ValidateCreate(context.Background(), md)
	require.NoError(t, err, "pure direct transfer needs no cache backend when both halves request interfaces")

	md.Spec.Roles[1].Resources = nil
	_, err = w.ValidateCreate(context.Background(), md)
	require.ErrorContains(t, err, "spec.roles[0].resources.interface")
	require.ErrorContains(t, err, "no effective RDMA or EFA")

	serverMulti := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		role(func(r *workercore.ModelDeploymentRole) {
			r.Name = "server"
			r.Kind = workercore.ModelDeploymentRoleKindServer
			r.ReplicaSize = 2
			r.Resources = &workercore.ModelDeploymentRoleResources{
				Accelerator: ptr.To(resource.MustParse("2")),
				Interface:   ptr.To(resource.MustParse("2")),
			}
		}),
	)
	serverMulti.Spec.KVCache = nil
	_, err = w.ValidateCreate(context.Background(), serverMulti)
	require.NoError(t, err, "multi-member Server role can request RDMA interfaces without a KV transfer leg")

	serverElastic := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		role(func(r *workercore.ModelDeploymentRole) {
			r.Name = "server"
			r.Kind = workercore.ModelDeploymentRoleKindServer
			r.Replicas = 1
			r.ReplicaSize = 1
			runtimecontrol.SetElasticWidth(r, 2)
			r.ExtraArgs = []string{"--tensor-parallel-size", "2"}
			r.Resources = &workercore.ModelDeploymentRoleResources{
				Accelerator: ptr.To(resource.MustParse("2")),
				Interface:   ptr.To(resource.MustParse("2")),
			}
		}),
	)
	serverElastic.Spec.KVCache = nil
	_, err = w.ValidateCreate(context.Background(), serverElastic)
	require.NoError(t, err, "elastic-EP Server role can request RDMA interfaces without a KV transfer leg")
}

func TestModelDeploymentWebhook_InterfaceUpdateRejectsProtocolChange(t *testing.T) {
	md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		role(func(r *workercore.ModelDeploymentRole) {
			r.Name = "prefill"
			r.Kind = workercore.ModelDeploymentRoleKindPrefill
			r.Resources = &workercore.ModelDeploymentRoleResources{Interface: ptr.To(resource.MustParse("1"))}
		}),
		role(func(r *workercore.ModelDeploymentRole) {
			r.Name = "decode"
			r.Kind = workercore.ModelDeploymentRoleKindDecode
			r.Resources = &workercore.ModelDeploymentRoleResources{Interface: ptr.To(resource.MustParse("1"))}
		}),
	)
	md.Spec.KVCache = nil
	md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
	w := newModelDeploymentWebhookWith([]ctrlcli.Object{servingInstanceType("h20-8x", 8)})
	old := md.DeepCopy()
	md.Spec.Roles[1].Resources = nil
	_, err := w.ValidateUpdate(context.Background(), old, md)
	require.ErrorContains(t, err, "spec.roles[0].resources.interface")
	require.ErrorContains(t, err, "no effective RDMA or EFA")
}

// TestModelDeploymentWebhook_InterfaceUpdateJudgesACountChange pins what an editable count means
// for the fabric check: a count change is an ordinary resources edit, so the raised count is
// re-judged against the leg the pair renders instead of being refused for having moved. One EFA
// leg accepts both one and two interfaces, so the raised count is admitted; the unchanged update
// is the baseline that proves admission is not an accident of skipping the check.
func TestModelDeploymentWebhook_InterfaceUpdateJudgesACountChange(t *testing.T) {
	settingtest.MergeDelegatedSettings(t, map[string]string{
		"aws-efa-enabled": "true",
	})
	md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		role(func(r *workercore.ModelDeploymentRole) {
			r.Name = "prefill"
			r.Kind = workercore.ModelDeploymentRoleKindPrefill
			r.Resources = &workercore.ModelDeploymentRoleResources{Interface: ptr.To(resource.MustParse("1"))}
		}),
		role(func(r *workercore.ModelDeploymentRole) {
			r.Name = "decode"
			r.Kind = workercore.ModelDeploymentRoleKindDecode
			r.Resources = &workercore.ModelDeploymentRoleResources{Interface: ptr.To(resource.MustParse("1"))}
		}),
	)
	md.Spec.KVCache = nil
	md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
	w := newModelDeploymentWebhookWith([]ctrlcli.Object{servingInstanceType("h20-8x", 8)})
	old := md.DeepCopy()
	_, err := w.ValidateUpdate(context.Background(), old, md)
	require.NoError(t, err, "an unchanged update is admitted")

	md.Spec.Roles[0].Resources.Interface = ptr.To(resource.MustParse("2"))
	_, err = w.ValidateUpdate(context.Background(), old, md)
	require.NoError(t, err,
		"two interfaces on one EFA leg is a valid request, judged now that the count moved")
}

func TestValidateModelDeployment(t *testing.T) {
	testCases := []struct {
		name string
		md   *workercore.ModelDeployment
		// wantMessage is a substring the refusal must carry. Empty means the case must be accepted.
		// A refusal is asserted by its message and not merely by its existence, because the whole
		// point of refusing here rather than in the schema is that the message is actionable.
		wantMessage string
	}{
		{
			name: "roles_one",
			md:   modelDeployment(workercore.ModelDeploymentEngineVLLM),
		},
		{
			name: "roles_two",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) { r.Name = "prefill" }),
				role(func(r *workercore.ModelDeploymentRole) { r.Name = "decode" }),
			),
		},
		{
			// The bound is THIS PROJECT'S, so the refusal has to say so. It was Kueue's while every
			// role was one PodSet of a single Workload, and a message naming Kueue would now send a
			// user to look at a Workload their roles no longer become -- each replica carries its
			// own. Naming this operator sends them to ask for the limit to be raised instead,
			// which is where that decision now lives.
			name:        "roles_eleven",
			md:          modelDeployment(workercore.ModelDeploymentEngineVLLM, numberedRoles(11)...),
			wantMessage: "a shape this operator does not serve",
		},
		{
			name: "roles_ten",
			md:   modelDeployment(workercore.ModelDeploymentEngineVLLM, numberedRoles(10)...),
		},
		{
			// A duplicate name does not collide, it MERGES: the name is the PodSet name, so two
			// roles sharing one become a single PodSet whose count is their sum.
			name: "role_names_duplicate",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) { r.Name = "worker" }),
				role(func(r *workercore.ModelDeploymentRole) { r.Name = "worker" }),
			),
			wantMessage: "group that declares a single member",
		},
		{
			// The Service fronting a role is named <deployment>-<role>, and a Service name is a DNS
			// LABEL -- 63 characters, where an object name runs to 253. Both halves are legal
			// separately, which is why neither field's own maxLength can catch this.
			name: "role_service_name_too_long",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					// "qwen-72b" is 8, plus the hyphen, so 55 here is the first length that overflows.
					r.Name = strings.Repeat("d", 55)
				}),
			),
			wantMessage: "which is not a valid Service name: must be no more than 63 characters",
		},
		{
			// The boundary itself must be ACCEPTED, or the case above would also pass against a rule
			// that refuses one character too early.
			name: "role_service_name_at_the_bound",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) { r.Name = strings.Repeat("d", 54) }),
			),
		},
		{
			// A LENGTH CHECK ALONE MISSES THIS. An object name is a DNS SUBDOMAIN, so a dotted
			// deployment name is legal and its combined Service name is not -- well inside 63
			// characters, which is why the rule has to check the shape rather than the size.
			name: "role_service_name_from_a_dotted_deployment",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) { r.Name = "prefill" }))
				md.Name = "team.model.serving"

				return md
			}(),
			wantMessage: "which is not a valid Service name",
		},
		{
			// REPLACES the case that asserted this was refused, rather than dropping it: this input
			// shape would otherwise have no coverage at all, and it is now the shape the design
			// exists to enable. One Workload still carries one queue name -- what changed is that
			// the roles become two pod groups instead of one, so two queue names are no longer a
			// contradiction. That two groups are actually rendered is asserted where the rendering
			// lives, in TestModelDeployment_TwoTypesAreCreatedAsTwoGroupsInOnePass; what belongs
			// here is that admission lets the shape through.
			name: "role_instance_types_differ",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) { r.Name = "prefill" }),
				role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.AcceleratorType = "decode", "a100-8x"
				}),
			),
		},
		{
			// THE OUTLIER IS FIRST, which is the arrangement a roles[0]-anchored comparison reports
			// backwards: it blames the two roles that already agree with each other and says nothing
			// about the one that has to change. Both types have to appear in the message, because
			// which one the user meant to keep is not knowable here.
			//
			// The case above cannot catch that -- its outlier is last, so anchoring on roles[0]
			// happens to name the right role and both implementations pass it.
			name: "role_instance_types_differ_with_the_outlier_first",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.AcceleratorType = "prefill", "a100-8x"
				}),
				role(func(r *workercore.ModelDeploymentRole) { r.Name = "decode" }),
				role(func(r *workercore.ModelDeploymentRole) { r.Name = "decode2" }),
			),
			// REPLACES the outlier-first refusal case. Its value was never the refusal: it was the
			// ARRANGEMENT -- an outlier at index 0, which a roles[0]-anchored comparison reports
			// backwards. Keeping the arrangement keeps that coverage pointed at whatever rule reads
			// the set next, and three roles over two types is exactly the input the grouping keys on.
		},
		{
			// The rule is vacuous at length 1, asserted so the single-role behavior cannot regress
			// into needing a second role to agree with.
			name: "role_instance_type_single",
			md:   modelDeployment(workercore.ModelDeploymentEngineVLLM),
		},
		{
			// The legal value is ACCEPTED, not merely defaulted: a role stating one instance of one
			// Pod is the shape every deployment has, and refusing it would make the field unusable
			// rather than merely capped.
			name: "role_size_one",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) { r.ReplicaSize = 1 }),
			),
		},
		{
			// A size above one is ACCEPTED ON CREATE, which is the whole of what create has to say
			// about it: an instance of several Pods is a shape the renderer builds, not a request
			// some later rule has to talk the user out of. What cannot happen to it is a change,
			// and that is an update rule, asserted against a stored object rather than here.
			name: "role_size_two",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) { r.ReplicaSize = 2 }),
			),
		},
		{
			name: "role_kinds_prefill_and_decode",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
				}),
				role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
				}),
			),
		},
		{
			// "One plain server plus a prefiller" is not a shape anything consumes, and rendering a
			// transfer configuration for it would mean inventing what it means.
			name: "role_kinds_server_beside_prefill",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "server", workercore.ModelDeploymentRoleKindServer
				}),
				role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
				}),
			),
			wantMessage: "cannot be combined with another kind",
		},
		{
			// The kind is unset, which the schema defaults to server. The rules have to read the
			// zero value the same way, or an object built in Go and the same object round-tripped
			// through the API server would be judged differently.
			name: "role_kinds_unset_beside_prefill",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) { r.Name = "server" }),
				role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
				}),
			),
			wantMessage: "cannot be combined with another kind",
		},
		{
			// SGLang renders the split as its own disaggregation arguments, so this pair is now
			// admitted. The row is kept as the witness: the rule below still stands, and this is
			// what says it stopped answering for this engine.
			name: "role_kind_prefill_and_decode_on_sglang",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang,
				role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
				}),
				role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
				}),
			),
		},
		{
			// The rule that used to refuse the row above, on the shape it still answers for: a kind
			// no renderer has a term for. The schema's enum keeps this value off the API, so the
			// object is built here in Go -- which is also how an engine added to the renderer
			// without a support-table entry would reach the rule, and is why it is kept.
			name: "role_kind_with_no_rendering_term",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "router", "router"
				}),
			),
			wantMessage: `has no rendering term for kind "router"`,
		},
		{
			// The same engine with the kind it does render is accepted, so the case above fails for
			// the engine and not because two roles or a kind field are refused outright.
			name: "role_kind_server_on_sglang",
			md:   modelDeployment(workercore.ModelDeploymentEngineSGLang),
		},
		{
			// Nothing consuming these roles expresses a second prefiller, so the extra role would
			// render into a configuration nothing downstream can reach.
			name: "role_kinds_two_prefills",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "prefill-a", workercore.ModelDeploymentRoleKindPrefill
				}),
				role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "prefill-b", workercore.ModelDeploymentRoleKindPrefill
				}),
			),
			wantMessage: `kind "Prefill" is already declared by role "prefill-a"`,
		},
		{
			// The other non-server kind, so the rule is not a check spelled against prefill alone.
			name: "role_kinds_two_decodes",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "decode-a", workercore.ModelDeploymentRoleKindDecode
				}),
				role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "decode-b", workercore.ModelDeploymentRoleKindDecode
				}),
			),
			wantMessage: `kind "Decode" is already declared by role "decode-a"`,
		},
		{
			// THE CASE THE RULE EXISTS TO NOT CATCH, and the one the two above cannot stand without: a
			// table holding only repeated non-server kinds passes just as well against a rule refusing
			// ANY repeated kind, which would refuse this. A set of servers is a set of equals and
			// something in front of them can pick between them.
			name: "role_kinds_two_servers",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "server-a", workercore.ModelDeploymentRoleKindServer
				}),
				role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "server-b", workercore.ModelDeploymentRoleKindServer
				}),
			),
		},
		{
			// Three, so the exemption is not "a second server is tolerated" read as a bound.
			name: "role_kinds_three_servers",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) { r.Name = "server-a" }),
				role(func(r *workercore.ModelDeploymentRole) { r.Name = "server-b" }),
				role(func(r *workercore.ModelDeploymentRole) { r.Name = "server-c" }),
			),
		},
		{
			name: "extra_args_owned_key",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.ExtraArgs = []string{`--kv-transfer-config={"kv_connector":"Other"}`}
			})),
			wantMessage: "--kv-transfer-config",
		},
		{
			name: "extra_args_owned_key_sglang",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang, role(func(r *workercore.ModelDeploymentRole) {
				r.ExtraArgs = []string{"--hicache-storage-backend-extra-config", "{}"}
			})),
			wantMessage: "--hicache-storage-backend-extra-config",
		},
		{
			// vLLM rewrites the underscores before matching, so this is the owned flag.
			name: "extra_args_owned_key_underscore_spelling",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.ExtraArgs = []string{`--kv_transfer_config={"kv_connector":"Other"}`}
			})),
			wantMessage: `"--kv_transfer_config" is "--kv-transfer-config"`,
		},
		{
			// vLLM merges a dotted member into a whole document that replaces the operator's.
			name: "extra_args_owned_key_dotted_member",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.ExtraArgs = []string{"--kv-transfer-config.kv_role=kv_producer"}
			})),
			wantMessage: `"--kv-transfer-config.kv_role" is "--kv-transfer-config"`,
		},
		{
			name: "extra_args_owned_key_prefix",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.ExtraArgs = []string{`--kv-transfer-conf={"kv_connector":"Other"}`}
			})),
			wantMessage: `"--kv-transfer-conf" is "--kv-transfer-config"`,
		},
		{
			name: "extra_args_owned_key_prefix_sglang",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang, role(func(r *workercore.ModelDeploymentRole) {
				r.ExtraArgs = []string{"--disaggregation-mo", "decode"}
			})),
			wantMessage: `"--disaggregation-mo" is "--disaggregation-mode"`,
		},
		{
			// The baseline for the three spellings above: a flag sharing the owned keys' stem that is
			// neither a prefix of one nor starts with one is an ordinary argument.
			name: "extra_args_unowned_key_sharing_a_stem",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.ExtraArgs = []string{"--kv-cache-dtype=fp8"}
			})),
		},
		{
			// Ownership is per (engine, key): a vLLM-owned key is an ordinary user argument on
			// SGLang, and refusing it there would refuse something harmless.
			name: "extra_args_owned_key_wrong_engine",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang, role(func(r *workercore.ModelDeploymentRole) {
				r.ExtraArgs = []string{`--kv-transfer-config={"kv_connector":"MooncakeStoreConnector"}`}
			})),
		},
		{
			name: "extra_args_unowned_key",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.ExtraArgs = []string{"--max-model-len=32768"}
			})),
		},
		{
			// An unknown flag stays admitted on SGLang as on vLLM: rejecting what the
			// operator does not know is the engine's own work.
			name: "extra_args_unowned_key_sglang",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang, role(func(r *workercore.ModelDeploymentRole) {
				r.ExtraArgs = []string{"--max-model-len=32768"}
			})),
		},
		{
			// THE ATTENTION WIDTH IS AN ORDINARY USER ARGUMENT. It is not operator-owned,
			// so a role may declare it; the operator reads it rather than refusing it.
			name: "extra_args_attention_dp_is_user_admissible",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang, role(func(r *workercore.ModelDeploymentRole) {
				r.ExtraArgs = []string{"--attn-dp-size=2"}
				r.Resources = cards(1)
			})),
		},
		{
			name: "env_owned_key",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.Env = []workercore.ModelDeploymentEnvVar{{Name: "MOONCAKE_CONFIG_PATH", Value: "/tmp/mine.json"}}
			})),
			wantMessage: "MOONCAKE_CONFIG_PATH",
		},
		{
			// The config-path variable is owned per engine too: SGLang reads its own, and
			// MOONCAKE_CONFIG_PATH is not what the operator rendered for it.
			name: "env_owned_key_wrong_engine",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang, role(func(r *workercore.ModelDeploymentRole) {
				r.Env = []workercore.ModelDeploymentEnvVar{{Name: "MOONCAKE_CONFIG_PATH", Value: "/tmp/mine.json"}}
			})),
		},
		{
			name: "env_defaulted_key",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.Env = []workercore.ModelDeploymentEnvVar{{Name: "MC_TE_METRIC", Value: "0"}}
			})),
		},
		{
			// The TCP pin is defaulted too: the operator renders it for a tcp leg, and a user
			// setting it has asked for the same thing, so it is honored rather than refused.
			name: "env_defaulted_tcp_pin",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.Env = []workercore.ModelDeploymentEnvVar{{Name: "MC_FORCE_TCP", Value: "true"}}
			})),
		},
		{
			// The rank keys are owned WHATEVER THE ENGINE, because they describe the Pod's shape
			// rather than anything an engine reads by name. Refusing them is not tidiness: the
			// index is rendered as a fieldRef, a user entry of that name would be merged onto it by
			// value, and an EnvVar carrying both a value and a source is refused by the API server
			// -- so an unowned key here turns a legal deployment into one that cannot render.
			name: "env_rank_key_is_owned_on_every_engine",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang, role(func(r *workercore.ModelDeploymentRole) {
				r.Env = []workercore.ModelDeploymentEnvVar{{Name: "GPUSTACK_MEMBER_INDEX", Value: "0"}}
			})),
			wantMessage: "GPUSTACK_MEMBER_INDEX",
		},
		{
			// Owned at size one as well, where nothing renders it. A rule that switched on with a
			// field value would let the key through on create and refuse it only once an instance
			// was widened -- and `size` is frozen, so that edit is a new deployment away.
			name: "env_rank_key_is_owned_at_size_one",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.ReplicaSize = 1
				r.Env = []workercore.ModelDeploymentEnvVar{{Name: "GPUSTACK_REPLICA_SIZE", Value: "8"}}
			})),
			wantMessage: "GPUSTACK_REPLICA_SIZE",
		},
		{
			// A role that took over the command line is refused too, because the renderer drops
			// owned keys unconditionally. Admission and rendering must agree on the set: whichever
			// way they disagree, the result is a value the user wrote and nothing reads.
			name: "env_owned_key_take_over",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.Image = "vllm/vllm-openai:latest"
				r.Command = []string{"python", "-m", "vllm.entrypoints.openai.api_server"}
				r.Env = []workercore.ModelDeploymentEnvVar{{Name: "MOONCAKE_CONFIG_PATH", Value: "/tmp/mine.json"}}
			})),
			wantMessage: "roles[0].env[0]",
		},
		{
			name: "env_unowned_key",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.Image = "vllm/vllm-openai:latest"
				r.Env = []workercore.ModelDeploymentEnvVar{{Name: "HF_HOME", Value: "/weights"}}
			})),
		},
		{
			// `required` makes the key present, not the value non-empty, and this field's type is
			// upstream's LocalObjectReference -- so a minLength marker cannot reach it and the
			// schema accepts `poolRef: {name: ""}` in full.
			name: "pool_ref_name_empty",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM)
				md.Spec.KVCache.PoolRef.Name = ""

				return md
			}(),
			wantMessage: "spec.kvCache.poolRef.name",
		},
		{
			name: "resources_accelerator_only",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: ptr.To(resource.MustParse("1")),
				}
			})),
		},
		{
			name: "resources_sliced_percentages",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator:                       ptr.To(resource.MustParse("1")),
					AcceleratorSlicedMemoryPercentage: 50,
					AcceleratorSlicedCoresPercentage:  50,
				}
			})),
		},
		{
			name: "resources_partition_profile_only",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator:                   ptr.To(resource.MustParse("1")),
					AcceleratorPartitionedProfile: "3g.40gb",
				}
			})),
		},
		{
			// One accelerator cannot serve both, and the renderer resolves the pair by precedence —
			// so accepting this would silently discard the percentages.
			name: "resources_partition_and_slice_together",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator:                       ptr.To(resource.MustParse("1")),
					AcceleratorSlicedMemoryPercentage: 50,
					AcceleratorPartitionedProfile:     "3g.40gb",
				}
			})),
			wantMessage: "cannot both apply to one accelerator",
		},
		{
			name: "resources_partition_and_cores_together",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator:                      ptr.To(resource.MustParse("1")),
					AcceleratorSlicedCoresPercentage: 25,
					AcceleratorPartitionedProfile:    "3g.40gb",
				}
			})),
			wantMessage: "cannot both apply to one accelerator",
		},
		{
			// A CPU-only replica is legitimate for a small model, so an absent resources block is
			// not a refusal.
			name: "resources_absent",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.Resources = nil
			})),
		},
		{
			name: "role_command",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
				r.Image = "vllm/vllm-openai:latest"
				r.Command = []string{"vllm", "serve", "/models/qwen"}
			})),
		},
		{
			// Every field set, and all of them legal: this operator runs the router, so there is no mode
			// in which any of them is meaningless. The case is here because the type once carried a mode
			// that made three of them conditional, and its removal has to be visible as acceptance rather
			// than as an absent test.
			name: "router_with_every_field",
			md: routedModelDeployment(func(r *workercore.ModelDeploymentRouter) {
				r.Replicas, r.Image, r.ExtraArgs = ptr.To(int32(2)), "ghcr.io/example/router:v1", []string{"--verbose"}
			}),
		},
		{
			name: "router_extra_args_owned_key",
			md: routedModelDeployment(func(r *workercore.ModelDeploymentRouter) {
				r.ExtraArgs = []string{"--endpoint-selector=mine"}
			}),
			wantMessage: "spec.router.extraArgs[0]",
		},
		{
			name: "router_secure_serving_is_owned",
			md: routedModelDeployment(func(r *workercore.ModelDeploymentRouter) {
				r.ExtraArgs = []string{"--secure-serving=true"}
			}),
			wantMessage: "spec.router.extraArgs[0]",
		},
		{
			// The other half of the east-west boundary. Asserted beside the case above rather than
			// left to it, because the two flags are refused together and a catalog that lost one of
			// them would still pass every assertion the other one carries.
			name: "router_metrics_endpoint_auth_is_owned",
			md: routedModelDeployment(func(r *workercore.ModelDeploymentRouter) {
				r.ExtraArgs = []string{"--metrics-endpoint-auth=true"}
			}),
			wantMessage: "spec.router.extraArgs[0]",
		},
		{
			name: "router_allow_experimental_plugins_is_owned",
			md: routedModelDeployment(func(r *workercore.ModelDeploymentRouter) {
				r.ExtraArgs = []string{"--allow-experimental-plugins"}
			}),
			wantMessage: "spec.router.extraArgs[0]",
		},
		{
			name: "router_allow_experimental_plugins_false_is_owned",
			md: routedModelDeployment(func(r *workercore.ModelDeploymentRouter) {
				r.ExtraArgs = []string{"--allow-experimental-plugins=false"}
			}),
			wantMessage: "spec.router.extraArgs[0]",
		},
		{
			name: "router_extra_args_unowned_key",
			md: routedModelDeployment(func(r *workercore.ModelDeploymentRouter) {
				r.ExtraArgs = []string{"--zap-log-level=debug"}
			}),
		},
		{
			name: "router_metric_unavailable",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Engine.Name = "engine-without-metrics"
				return md
			}(),
			wantMessage: `metric "queued requests" required by router "llm-d-router" is unavailable on engine "engine-without-metrics"`,
		},
		{
			name: "router_roles_use_different_serving_ports",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.Ports = []workercore.ModelDeploymentPort{{Port: 8000}}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.Ports = []workercore.ModelDeploymentPort{{Port: 8100}}
					}),
				)
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				return md
			}(),
			wantMessage: "every routed role must use the same serving port; got [8000 8100]",
		},
		{
			// The router dials a Pod on the port its engine opens, which a role declaring no ports
			// moves with its own --port.
			name: "router_role_moves_its_engine_port_alone",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) { r.Name = "prefill" }),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.ExtraArgs = []string{"--por", "8100"}
					}),
				)
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				return md
			}(),
			wantMessage: "every routed role must use the same serving port; got [8000 8100]",
		},
		{
			name: "router_roles_move_their_engine_port_together",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.ExtraArgs = []string{"--port=8100"}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.ExtraArgs = []string{"--por", "8100"}
					}),
				)
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				return md
			}(),
		},
		{
			name: "router_role_serving_port_is_not_tcp",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Roles[0].Ports = []workercore.ModelDeploymentPort{{Port: 8000, Protocol: core.ProtocolUDP}}
				return md
			}(),
			wantMessage: "every routed role must use TCP serving ports",
		},
		{
			name: "router_role_uses_tls",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Roles[0].ExtraArgs = []string{"--ssl-keyfile=/tls/key.pem"}
				return md
			}(),
			wantMessage: "managed router supports plaintext engine endpoints only",
		},
		{
			// vLLM rewrites the underscores and reads the key, so the listener is on TLS.
			name: "router_role_uses_tls_underscore_spelling",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Roles[0].ExtraArgs = []string{"--ssl_keyfile=/tls/key.pem"}
				return md
			}(),
			wantMessage: "managed router supports plaintext engine endpoints only",
		},
		{
			// The ZMQ publisher is synthesized onto the same container, so the collision is two
			// processes binding one port -- which the replica reports as a crash, not admission.
			name: "router_role_declares_kv_events_port",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Roles[0].Ports = []workercore.ModelDeploymentPort{{Port: 5557, Protocol: core.ProtocolTCP}}
				return md
			}(),
			wantMessage: `role "server" declares port 5557, which the operator reserves`,
		},
		{
			name: "router_role_declares_kv_replay_port",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Roles[0].Ports = []workercore.ModelDeploymentPort{{Port: 8000, Protocol: core.ProtocolTCP}, {Port: 5558, Protocol: core.ProtocolTCP}}
				return md
			}(),
			wantMessage: `role "server" declares port 5558, which the operator reserves`,
		},
		{
			// The bootstrap server runs on the PREFILLER, so that is the role the port is reserved
			// on. The decode half below it is what says the reservation follows the listener, which
			// renders on a prefiller of a declared pair alone.
			name: "router_role_declares_mooncake_bootstrap_port",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindPrefill
				md.Spec.Roles = append(md.Spec.Roles, role(func(r *workercore.ModelDeploymentRole) {
					r.Name = "decode"
					r.Kind = workercore.ModelDeploymentRoleKindDecode
				}))
				md.Spec.Roles[0].Ports = []workercore.ModelDeploymentPort{{Port: 8998, Protocol: core.ProtocolTCP}}
				return md
			}(),
			wantMessage: `role "server" declares port 8998, which the operator reserves`,
		},
		{
			// THE ROW THAT SAYS THE RESERVATION DOES NOT FOLLOW A ROUTER NAME. The leg binding this
			// listener renders under every router on a vendor that can drive it, and this rule
			// cannot read the vendor, so a rule keyed to one router releases the port here while
			// the render still binds it -- two container ports numbered alike, which admission is
			// the last place able to refuse. The row above covers the same declaration under the
			// other router, so the pair pins that the two agree rather than that either one passes.
			name: "vllm_router_prefill_role_declares_mooncake_bootstrap_port",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Router.Name = workercore.ModelDeploymentRouterVLLM
				md.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindPrefill
				md.Spec.Roles = append(md.Spec.Roles, role(func(r *workercore.ModelDeploymentRole) {
					r.Name = "decode"
					r.Kind = workercore.ModelDeploymentRoleKindDecode
				}))
				md.Spec.Roles[0].Ports = []workercore.ModelDeploymentPort{{Port: 8998, Protocol: core.ProtocolTCP}}
				return md
			}(),
			wantMessage: `role "server" declares port 8998, which the operator reserves`,
		},
		{
			// THE PAIR DISCRIMINATOR ON THE vLLM SIDE: the leg renders on a prefiller of a declared
			// pair alone, so a lone prefiller under a router binds no bootstrap server and keeps
			// the port free -- the reservation reads the same pair axis the render reads, because
			// unlike the vendor it is knowable here.
			name: "lone_prefill_under_a_router_declares_the_bootstrap_port",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindPrefill
				md.Spec.Roles[0].Ports = []workercore.ModelDeploymentPort{{Port: 8998, Protocol: core.ProtocolTCP}}
				return md
			}(),
		},
		{
			// A server role binds no bootstrap listener -- the transfer leg is rendered on the two
			// halves alone -- so the same declaration is an ordinary port. Reserving it here would
			// refuse a port nothing uses.
			name: "router_server_role_declares_the_bootstrap_port",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Roles[0].Ports = []workercore.ModelDeploymentPort{{Port: 8998, Protocol: core.ProtocolTCP}}
				return md
			}(),
		},
		{
			// The mirror on the other engine, which the vLLM-only rule released: SGLang renders its
			// own bootstrap registry on a prefiller of a declared pair, under any router and under
			// none.
			name: "sglang_prefill_role_declares_the_bootstrap_port",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Engine.Name = workercore.ModelDeploymentEngineSGLang
				md.Spec.Router.Name = workercore.ModelDeploymentRouterSGLang
				md.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindPrefill
				md.Spec.Roles = append(md.Spec.Roles, role(func(r *workercore.ModelDeploymentRole) {
					r.Name = "decode"
					r.Kind = workercore.ModelDeploymentRoleKindDecode
				}))
				md.Spec.Roles[0].Ports = []workercore.ModelDeploymentPort{{Port: 8998, Protocol: core.ProtocolTCP}}
				return md
			}(),
			wantMessage: `role "server" declares port 8998, which the operator reserves`,
		},
		{
			// And a decoder on that engine does not serve the registry, so it is released there.
			name: "sglang_decode_role_declares_the_bootstrap_port",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Engine.Name = workercore.ModelDeploymentEngineSGLang
				md.Spec.Router.Name = workercore.ModelDeploymentRouterSGLang
				md.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindDecode
				md.Spec.Roles[0].Ports = []workercore.ModelDeploymentPort{{Port: 8998, Protocol: core.ProtocolTCP}}
				return md
			}(),
		},
		{
			// THE ROW THAT SAYS THE RESERVATION DOES NOT FOLLOW A ROUTER AT ALL. SGLang's bootstrap
			// registry follows the role of a declared pair, and a prefiller attached to a shared
			// pool binds it with nothing routing the halves -- so the same declaration is refused
			// on an unrouted deployment too, where the router-gated walk never ran.
			name: "unrouted_sglang_prefill_of_a_pair_declares_the_bootstrap_port",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Engine.Name = workercore.ModelDeploymentEngineSGLang
				md.Spec.Router = nil
				md.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindPrefill
				md.Spec.Roles = append(md.Spec.Roles, role(func(r *workercore.ModelDeploymentRole) {
					r.Name = "decode"
					r.Kind = workercore.ModelDeploymentRoleKindDecode
				}))
				md.Spec.Roles[0].Ports = []workercore.ModelDeploymentPort{{Port: 8998, Protocol: core.ProtocolTCP}}
				return md
			}(),
			wantMessage: `role "server" declares port 8998, which the operator reserves`,
		},
		{
			// And without a cache either, nothing synthesizes a connector onto an unrouted pair, so
			// the registry is not rendered and the same declaration is an ordinary port.
			name: "unrouted_cacheless_sglang_prefill_of_a_pair_declares_the_bootstrap_port",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Engine.Name = workercore.ModelDeploymentEngineSGLang
				md.Spec.Router = nil
				md.Spec.KVCache = nil
				md.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindPrefill
				md.Spec.Roles = append(md.Spec.Roles, role(func(r *workercore.ModelDeploymentRole) {
					r.Name = "decode"
					r.Kind = workercore.ModelDeploymentRoleKindDecode
				}))
				md.Spec.Roles[0].Ports = []workercore.ModelDeploymentPort{{Port: 8998, Protocol: core.ProtocolTCP}}
				return md
			}(),
		},
		{
			// THE PAIR DISCRIMINATOR ON THE SGLANG SIDE: without the decode half the registry does
			// not render either -- the split follows the pair on this engine -- so an unrouted lone
			// prefiller feeding a shared pool keeps the port free.
			name: "unrouted_sglang_lone_prefill_declares_the_bootstrap_port",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Engine.Name = workercore.ModelDeploymentEngineSGLang
				md.Spec.Router = nil
				md.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindPrefill
				md.Spec.Roles[0].Ports = []workercore.ModelDeploymentPort{{Port: 8998, Protocol: core.ProtocolTCP}}
				return md
			}(),
		},
		{
			// The two vLLM listeners render only under a router -- the event publisher feeds one
			// router's data layer, and the bootstrap server follows a routed pair -- so an unrouted
			// vLLM role reserves nothing and the same declaration is an ordinary port.
			name: "unrouted_vllm_prefill_role_declares_the_bootstrap_port",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Router = nil
				md.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindPrefill
				md.Spec.Roles[0].Ports = []workercore.ModelDeploymentPort{{Port: 8998, Protocol: core.ProtocolTCP}}
				return md
			}(),
		},
		{
			// The reserved ports are vLLM's synthesized listeners; on another engine nothing binds
			// them and the same declaration is an ordinary port.
			name: "router_role_declares_5557_on_sglang",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Engine.Name = workercore.ModelDeploymentEngineSGLang
				md.Spec.Roles[0].Ports = []workercore.ModelDeploymentPort{{Port: 5557, Protocol: core.ProtocolTCP}}
				return md
			}(),
		},
		{
			// A take-over role owns its command line and the render synthesizes no listener onto
			// it, so a reserved number is an ordinary port there too.
			name: "router_take_over_role_declares_kv_events_port",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Roles[0].Command = []string{"/bin/my-server"}
				md.Spec.Roles[0].Ports = []workercore.ModelDeploymentPort{{Port: 5557, Protocol: core.ProtocolTCP}}
				return md
			}(),
		},
		{
			// A direct decode role is fronted by a proxy that takes the serving port, so a role that
			// pins its model server to that same port fails the render on every pass -- permanently.
			name: "router_direct_decode_binds_the_serving_port",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
						r.ExtraArgs = []string{"--port=8000"}
					}),
				)
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				return md
			}(),
			wantMessage: `role "decode" passes --port=8000, the port its Service publishes`,
		},
		{
			// The same flag in the split spelling, so the check cannot be ducked by formatting.
			name: "router_direct_decode_binds_the_serving_port_split_spelling",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
						r.ExtraArgs = []string{"--port", "8000"}
					}),
				)
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				return md
			}(),
			wantMessage: `role "decode" passes --port=8000, the port its Service publishes`,
		},
		{
			// The engine reads a unique prefix as --port, so the check does too.
			name: "router_direct_decode_binds_the_serving_port_abbreviated",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
						r.ExtraArgs = []string{"--por=8000"}
					}),
				)
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				return md
			}(),
			wantMessage: `role "decode" passes --port=8000, the port its Service publishes`,
		},
		{
			// The engine keeps the last entry naming the flag in any spelling, so this one listens on 8000.
			name: "router_direct_decode_binds_the_serving_port_last_spelling_wins",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
						r.ExtraArgs = []string{"--port=9000", "--por", "8000"}
					}),
				)
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				return md
			}(),
			wantMessage: `role "decode" passes --port=8000, the port its Service publishes`,
		},
		{
			// The baseline of the row above: the last entry moves the model server off the serving port.
			name: "router_direct_decode_leaves_the_serving_port_last_spelling_wins",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
						r.ExtraArgs = []string{"--por", "8000", "--port=9000"}
					}),
				)
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				return md
			}(),
		},
		{
			// Any other value is the proxy's own target port and is exactly what the render wants.
			name: "router_direct_decode_binds_another_port",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
						r.ExtraArgs = []string{"--port=8200"}
					}),
				)
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				return md
			}(),
		},
		{
			// A take-over decode role gets no proxy, so its --port is the whole command line's own
			// business and naming the serving port is correct rather than fatal.
			name: "router_unmanaged_decode_binds_the_serving_port",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
						r.Command = []string{"/bin/my-server", "--port=8000"}
					}),
				)
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				return md
			}(),
		},
		{
			name: "kv_cache_absent",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.KVCache = nil
				return md
			}(),
		},
		{
			// A deployment whose roles are all servers may be routed. A router here is east-west
			// traffic management rather than a prefill/decode pairer: one that scores on a cache view
			// picks between several servers in a way a Service cannot.
			name: "router_in_front_of_servers_only",
			md: func() *workercore.ModelDeployment {
				md := routedModelDeployment(nil)
				md.Spec.Roles = append(md.Spec.Roles,
					role(func(r *workercore.ModelDeploymentRole) { r.Name = "server-b" }))

				return md
			}(),
		},
		{
			name: "extra_args_parallel_degree_missing_value",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--max-model-len=8192", "--tensor-parallel-size"}
				})),
			wantMessage: "the --tensor-parallel-size declaration has no value",
		},
		{
			name: "extra_args_parallel_degree_not_an_integer",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tensor-parallel-size=two"}
				})),
			wantMessage: `the --tensor-parallel-size value "two" is not an integer`,
		},
		{
			name: "extra_args_parallel_degree_out_of_range",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tensor-parallel-size=99999999999999999999"}
				})),
			wantMessage: `the --tensor-parallel-size value "99999999999999999999" is out of range`,
		},
		{
			name: "extra_args_parallel_degree_below_bound",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--pipeline-parallel-size=0"}
				})),
			wantMessage: "the --pipeline-parallel-size value 0 is below 1",
		},
		{
			// The variable is vLLM's second spelling of the data-parallel degree, and it is on the
			// books exactly when no flag drives data parallelism -- as here.
			name: "extra_args_parallel_dp_env_malformed",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.Env = []workercore.ModelDeploymentEnvVar{{Name: "VLLM_DP_SIZE", Value: "two"}}
				})),
			wantMessage: `the VLLM_DP_SIZE value "two" is not an integer`,
		},
		{
			// The engine's own precedence resolves a doubly stated DP: the flag drives data
			// parallelism, so the malformed variable is never read and costs nothing.
			name: "extra_args_parallel_dp_env_shadowed_by_flag",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--data-parallel-size=2"}
					r.Env = []workercore.ModelDeploymentEnvVar{{Name: "VLLM_DP_SIZE", Value: "two"}}
				})),
		},
		{
			// A take-over role's books are its command: a broken degree on the very line that
			// runs is refused the same as a managed role's.
			name: "extra_args_parallel_takeover_command_is_parsed",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.Command = []string{
						"python", "-m", "vllm.entrypoints.openai.api_server", "--tensor-parallel-size=two",
					}
				})),
			wantMessage: `the --tensor-parallel-size value "two" is not an integer`,
		},
		{
			// The inert extra arguments beside a take-over command are no stream at all: nobody
			// parses them, not even to refuse them.
			name: "extra_args_parallel_inert_beside_takeover_is_not_parsed",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.Command = []string{"python", "-m", "vllm.entrypoints.openai.api_server"}
					r.ExtraArgs = []string{"--tensor-parallel-size=two"}
				})),
		},
		{
			name: "parallel_width_fits_the_cards",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tensor-parallel-size=2"}
					r.Resources = cards(2)
				})),
		},
		{
			name: "parallel_width_exceeds_the_cards",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tensor-parallel-size=2"}
					r.Resources = cards(1)
				})),
			wantMessage: "the engine needs 2 per member",
		},
		{
			// The width is per member: two members of one card each are not a two-card member.
			name: "parallel_width_size_rescues_nothing",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tensor-parallel-size=2"}
					r.Resources = cards(1)
					r.ReplicaSize = 2
				})),
			wantMessage: "does not rescue it",
		},
		{
			name: "parallel_width_data_parallel_multiplies",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tensor-parallel-size=2", "--data-parallel-size=2"}
					r.Resources = cards(3)
				})),
			wantMessage: "3 cards cannot hold the width the role declares (tensor-parallel 2, data-parallel 2): the engine needs 4 per member",
		},
		{
			name: "parallel_width_data_parallel_multiplies_admitted",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tensor-parallel-size=2", "--data-parallel-size=2"}
					r.Resources = cards(4)
				})),
		},
		{
			name: "parallel_width_pipeline_parallel_multiplies",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--pipeline-parallel-size=2"}
					r.Resources = cards(1)
				})),
			wantMessage: "the engine needs 2 per member",
		},
		{
			name: "parallel_width_sglang_pipeline_parallel_multiplies",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--pp-size=2"}
					r.Resources = cards(1)
				})),
			wantMessage: "the engine needs 2 per member",
		},
		{
			// Prefill context parallelism is not one of the modes that narrows the SGLang
			// width, so the data-parallel width still multiplies beside it.
			name: "parallel_width_sglang_prefill_cp_does_not_narrow",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tp-size=2", "--dp-size=2", "--enable-prefill-cp"}
					r.Resources = cards(3)
				})),
			wantMessage: "the engine needs 4 per member",
		},
		{
			// A declared zero local share is the engine's own sentinel for DP specified
			// externally; the check reads it as undeclared, so the width still multiplies.
			name: "parallel_width_declared_zero_local_still_multiplies",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{
						"--tensor-parallel-size=2", "--data-parallel-size=2", "--data-parallel-size-local=0",
					}
					r.Resources = cards(3)
				})),
			wantMessage: "the engine needs 4 per member",
		},
		{
			// A declared local share of one places exactly one DP rank on the member, so the
			// width multiplies by one and the two cards hold the tensor pair.
			name: "parallel_width_declared_local_share_of_one_multiplies_by_one",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{
						"--tensor-parallel-size=2", "--data-parallel-size=2", "--data-parallel-size-local=1",
					}
					r.Resources = cards(2)
				})),
		},
		{
			// With no wiring flag, a declared local share is exactly the DP ranks this member
			// runs: eight of them on a two-card member cannot start.
			name: "parallel_width_declared_local_share_multiplies",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{
						"--data-parallel-size=8", "--data-parallel-size-local=8",
					}
					r.Resources = cards(2)
				})),
			wantMessage: "2 cards cannot hold the width the role declares (data-parallel-local 8): the engine needs 8 per member",
		},
		{
			name: "parallel_width_declared_local_share_admitted_when_it_fits",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{
						"--tensor-parallel-size=2", "--data-parallel-size=2", "--data-parallel-size-local=2",
					}
					r.Resources = cards(4)
				})),
		},
		{
			// Degrees each inside the host int still overflow the product: the width pins one
			// past the cards rather than wrap, and the refusal names no wrapped figure.
			name: "parallel_width_overflowing_product_still_refuses",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{
						"--tensor-parallel-size=4000000000", "--pipeline-parallel-size=3000000000",
					}
					r.Resources = cards(8)
				})),
			wantMessage: "the engine needs more than 8 per member",
		},
		{
			name: "parallel_width_wiring_flag_silences",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tensor-parallel-size=2", "--nnodes=2"}
					r.Resources = cards(1)
				})),
		},
		{
			name: "parallel_width_prefill_context_parallel_multiplies",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tensor-parallel-size=2", "--prefill-context-parallel-size=2"}
					r.Resources = cards(3)
				})),
			wantMessage: "the engine needs 4 per member",
		},
		{
			// Decode-context parallelism reuses the tensor-parallel ranks, so it adds no cards.
			name: "parallel_width_decode_context_parallel_reuses_tp_ranks",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--decode-context-parallel-size=4"}
					r.Resources = cards(1)
				})),
		},
		{
			// An explicit zero request is a value the user wrote; the check stays silent on it.
			name: "parallel_width_zero_cards_stays_silent",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tensor-parallel-size=2"}
					r.Resources = cards(0)
				})),
		},
		{
			// A fractional card count is not a readable count of cards.
			name: "parallel_width_fractional_cards_stay_silent",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tensor-parallel-size=2"}
					r.Resources = &workercore.ModelDeploymentRoleResources{
						Accelerator: resource.NewMilliQuantity(1500, resource.DecimalSI),
					}
				})),
		},
		{
			// The env spelling of the degree is on the same books, so it enters the width too.
			name: "parallel_width_dp_env_is_on_the_books",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tensor-parallel-size=2"}
					r.Env = []workercore.ModelDeploymentEnvVar{{Name: "VLLM_DP_SIZE", Value: "2"}}
					r.Resources = cards(3)
				})),
			wantMessage: "the engine needs 4 per member",
		},
		{
			name: "parallel_width_sglang_data_parallel_multiplies",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tp-size=2", "--dp-size=2"}
					r.Resources = cards(3)
				})),
			wantMessage: "the engine needs 4 per member",
		},
		{
			// DP attention moves the data-parallel width inside the tensor world.
			name: "parallel_width_sglang_dp_attention_narrows",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tp-size=2", "--dp-size=2", "--enable-dp-attention"}
					r.Resources = cards(2)
				})),
		},
		{
			name: "parallel_width_sglang_dwdp_narrows",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tp-size=2", "--dp-size=2", "--dwdp-size=2"}
					r.Resources = cards(2)
				})),
		},
		{
			name: "parallel_width_sglang_moe_dp_narrows",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tp-size=2", "--dp-size=2", "--moe-dp-size=2"}
					r.Resources = cards(2)
				})),
		},
		{
			name: "parallel_width_sglang_attention_cp_narrows",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tp-size=2", "--dp-size=2", "--attn-cp-size=2"}
					r.Resources = cards(2)
				})),
		},
		{
			name: "parallel_width_sglang_wiring_silences",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tp-size=2", "--dp-size=2", "--nnodes=2"}
					r.Resources = cards(1)
				})),
		},
		{
			// A take-over role's books are its command, so a degree on that line enters the
			// width exactly as a managed role's does.
			name: "parallel_width_takeover_command_counts",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.Command = []string{"/bin/my-server", "--tensor-parallel-size=2"}
					r.Resources = cards(1)
				})),
			wantMessage: "the engine needs 2 per member",
		},
		{
			// The inert extra arguments beside a take-over command enter no width.
			name: "parallel_width_inert_args_beside_takeover_stay_silent",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.Command = []string{"/bin/my-server"}
					r.ExtraArgs = []string{"--tensor-parallel-size=2"}
					r.Resources = cards(1)
				})),
		},
		{
			// A resources block that asks for no accelerator carries no card count to compare.
			name: "parallel_width_nil_accelerator_stays_silent",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tensor-parallel-size=2"}
					r.Resources = &workercore.ModelDeploymentRoleResources{
						AcceleratorSlicedMemoryPercentage: 50,
					}
				})),
		},
		{
			// Expert parallelism is a mode in vLLM: it adds no ranks and never enters the product.
			name: "parallel_width_vllm_expert_parallel_mode_adds_no_cards",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--enable-expert-parallel"}
					r.Resources = cards(1)
				})),
		},
		{
			// SGLang's expert-parallel DEGREE is stored by the parse but is not part of the width.
			name: "parallel_width_sglang_expert_parallel_adds_no_cards",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--ep-size=4"}
					r.Resources = cards(1)
				})),
		},
		{
			// THE ATTENTION WIDTH IS NOT A DATA-PARALLEL MULTIPLIER. The attention groups
			// share one model, so a member holding two of them still holds the tensor width
			// alone and asks for no card beside it.
			name: "parallel_width_sglang_attention_dp_adds_no_cards",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tp-size=1", "--attn-dp-size=2"}
					r.Resources = cards(1)
				})),
		},
		{
			// THE SINGLE-POD ATTENTION-DP USER IS ADMITTED BEFORE AND AFTER. Two cards and
			// an attention width of two ask for the two cards the tensor width already
			// accounts for, and reading the attention width must not add a card beside them
			// nor refuse a role that has always been admitted.
			name: "parallel_width_sglang_single_pod_attention_dp_stays_admitted",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tp-size=2", "--attn-dp-size=2"}
					r.Resources = cards(2)
				})),
		},
		{
			// THE ATTENTION WIDTH DOES NOT NARROW THE DATA-PARALLEL MULTIPLIER EITHER. The
			// width the check multiplies is the one the engine's own degrees declare, and a
			// second attention width beside a data-parallel width changes neither.
			name: "parallel_width_sglang_attention_dp_does_not_narrow_the_dp_multiplier",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--tp-size=2", "--dp-size=2", "--attn-dp-size=2"}
					r.Resources = cards(3)
				})),
			wantMessage: "the engine needs 4 per member",
		},
		{
			// A malformed attention width is refused where the engine would refuse it, with
			// the flag named.
			name: "parallel_width_sglang_attention_dp_must_be_an_integer",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{"--attn-dp-size=two"}
					r.Resources = cards(1)
				})),
			wantMessage: `the --attn-dp-size value "two" is not an integer`,
		},
		{
			// THE EXTERNAL SHAPE NEEDS A ROUTER, like every other external shape: the groups
			// are served through a Router and need it to supervise them.
			name: "sedp_external_shape_needs_a_router",
			md: modelDeployment(workercore.ModelDeploymentEngineSGLang,
				role(func(r *workercore.ModelDeploymentRole) {
					r.ExtraArgs = []string{
						"--tp-size=2", "--attn-dp-size=2", "--nnodes=2",
						"--node-rank=$(GPUSTACK_MEMBER_INDEX)",
						"--dist-init-addr=$(GPUSTACK_REPLICA_LEADER_ADDRESS):29500",
					}
					r.Env = []workercore.ModelDeploymentEnvVar{{Name: "SGLANG_RUST_SERVER", Value: "1"}}
					r.Resources = cards(1)
				})),
			wantMessage: "RouterRequired",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			errs := validateModelDeployment(tc.md, nil)

			if tc.wantMessage == "" {
				assert.Empty(t, errs, "expected acceptance")

				return
			}

			require.NotEmpty(t, errs, "expected a refusal")
			assert.True(t, errsContain(errs.ToAggregate().Error(), tc.wantMessage),
				"refusal must name %q, got: %s", tc.wantMessage, errs.ToAggregate().Error())
		})
	}
}

// TestValidateModelDeployment_SGLangExternalDPIsAdmittedWithARouter pins the SGLang external
// shape through admission: with a Router to supervise the groups, and the wiring flag that says
// the width lives across the members, the role is admitted on one card per member.
func TestValidateModelDeployment_SGLangExternalDPIsAdmittedWithARouter(t *testing.T) {
	md := modelDeployment(workercore.ModelDeploymentEngineSGLang,
		role(func(r *workercore.ModelDeploymentRole) {
			r.ExtraArgs = []string{
				"--tp-size=2", "--attn-dp-size=2", "--nnodes=2",
				"--node-rank=$(GPUSTACK_MEMBER_INDEX)",
				"--dist-init-addr=$(GPUSTACK_REPLICA_LEADER_ADDRESS):29500",
			}
			r.Env = []workercore.ModelDeploymentEnvVar{{Name: "SGLANG_RUST_SERVER", Value: "1"}}
			r.Resources = cards(1)
		}))
	md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterSGLang}

	assert.Empty(t, validateModelDeployment(md, nil), "the external shape with a Router is admitted")
}

// TestValidateModelDeployment_TwoRolesPassTheWholePath is the seam the single-role spec left, now
// spent.
//
// It used to call the rules that outlive that version WITHOUT the length predicate, to prove the
// restriction was one deletable call. It now calls the FULL path and expects the same two roles to
// pass, which is what that seam was for: the predicate is gone and nothing took its place.
func TestValidateModelDeployment_TwoRolesPassTheWholePath(t *testing.T) {
	md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		role(func(r *workercore.ModelDeploymentRole) { r.Name = "prefill" }),
		role(func(r *workercore.ModelDeploymentRole) { r.Name = "decode" }),
	)

	assert.Empty(t, validateModelDeploymentRoles(md), "the per-role rules are unchanged by the lift")
	assert.Empty(t, validateModelDeployment(md, nil), "nothing refuses two roles any more")
}

func errsContain(aggregate, want string) bool {
	return strings.Contains(aggregate, want)
}

// TestValidateModelDeploymentRoleExtraArgs_AnEngineWithNoTableAdmitsEverything pins the parse's
// open world: an engine the table does not know parses to all ones without error, so its flags --
// known or not -- stay the engine's own business.
func TestValidateModelDeploymentRoleExtraArgs_AnEngineWithNoTableAdmitsEverything(t *testing.T) {
	r := role(func(r *workercore.ModelDeploymentRole) {
		r.ExtraArgs = []string{"--tensor-parallel-size", "2", "--such-a-flag"}
	})

	assert.Empty(t, validateModelDeploymentRoleExtraArgs(
		"test-engine", &r, field.NewPath("spec", "roles").Index(0),
	))
}

// TestValidateModelDeploymentRoleParallelWidth_DoesNotRefuseTwice pins the silence rule: a
// declaration the parse cannot read is the parse's refusal and only the parse's refusal -- the
// width check has no books to multiply and adds no second error of its own.
func TestValidateModelDeploymentRoleParallelWidth_DoesNotRefuseTwice(t *testing.T) {
	md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		role(func(r *workercore.ModelDeploymentRole) {
			r.ExtraArgs = []string{"--tensor-parallel-size=two"}
			r.Resources = cards(1)
		}))

	errs := validateModelDeployment(md, nil)
	require.Len(t, errs, 1, "the unreadable declaration is the parse's refusal alone")
	assert.Contains(t, errs[0].Error(), "is not an integer")
}

// TestValidateModelDeploymentRoleAdditionalVolumes covers the three rules the field documentation
// states and the schema cannot carry: a mount path used twice, a subPath that climbs out of its
// volume, and an entry naming no source. The first two used to reach the API server as a rejected
// Pod on every reconcile pass; the third reached nothing at all, because the renderer skips such an
// entry and the container simply comes up without the mount.
//
// The ".." cases are the pair that matters: a segment equal to ".." is the traversal, while a NAME
// merely containing those characters is an ordinary directory and must pass.
//
// THE SOURCELESS CASE IS PAIRED WITH ONE PER SOURCE, because the rule is a three-way disjunction: an
// implementation testing only configMap accepts the same table, and each accepting case is what says
// the other two sources still satisfy it.
func TestValidateModelDeploymentRoleShmSize(t *testing.T) {
	for _, tc := range []struct {
		name    string
		size    string
		refused bool
	}{
		{name: "omitted"},
		{name: "binary", size: "16Gi"},
		{name: "decimal", size: "500M"},
		{name: "zero", size: "0", refused: true},
		{name: "negative", size: "-1Gi", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md := modelDeployment(workercore.ModelDeploymentEngineVLLM)
			if tc.size != "" {
				md.Spec.Roles[0].ShmSize = ptr.To(resource.MustParse(tc.size))
			}
			errs := validateModelDeploymentRoles(md)
			if !tc.refused {
				require.Empty(t, errs)

				return
			}
			require.Len(t, errs, 1)
			require.Equal(t, "spec.roles[0].shmSize", errs[0].Field)
			require.Contains(t, errs[0].Detail, "must be greater than zero")
		})
	}
}

func TestValidateModelDeploymentRoleAdditionalVolumes(t *testing.T) {
	volumes := func(avs ...workercore.ModelDeploymentAdditionalVolume) *workercore.ModelDeployment {
		return modelDeployment(workercore.ModelDeploymentEngineVLLM,
			role(func(r *workercore.ModelDeploymentRole) { r.AdditionalVolumes = avs }))
	}
	cm := &core.LocalObjectReference{Name: "weights"}

	testCases := []struct {
		name        string
		md          *workercore.ModelDeployment
		wantMessage string
	}{
		{
			name: "duplicate_mount_path",
			md: volumes(
				workercore.ModelDeploymentAdditionalVolume{MountPath: "/data", ConfigMap: cm},
				workercore.ModelDeploymentAdditionalVolume{MountPath: "/data", ConfigMap: cm},
			),
			wantMessage: "is already mounted by",
		},
		{
			name: "sub_path_climbs_out",
			md: volumes(workercore.ModelDeploymentAdditionalVolume{
				MountPath: "/data", SubPath: "a/../../etc", ConfigMap: cm,
			}),
			wantMessage: `must not contain a ".." element`,
		},
		{
			name: "sub_path_is_only_dot_dot",
			md: volumes(workercore.ModelDeploymentAdditionalVolume{
				MountPath: "/data", SubPath: "..", ConfigMap: cm,
			}),
			wantMessage: `must not contain a ".." element`,
		},
		{
			name: "no_source_named",
			md:   volumes(workercore.ModelDeploymentAdditionalVolume{MountPath: "/data"}),
			// Named by mount path, because that is the only thing the entry carries: an error
			// quoting the index alone leaves the writer counting list entries.
			wantMessage: `"/data" names something to mount`,
		},
		{
			name: "secret_source_passes",
			md: volumes(workercore.ModelDeploymentAdditionalVolume{
				MountPath: "/creds", Secret: &core.LocalObjectReference{Name: "hf-token"},
			}),
			wantMessage: "",
		},
		{
			name: "host_path_source_passes",
			md: volumes(workercore.ModelDeploymentAdditionalVolume{
				MountPath: "/dev/shm", HostPath: &core.HostPathVolumeSource{Path: "/dev/shm"},
			}),
			wantMessage: "",
		},
		{
			name: "distinct_paths_and_an_ordinary_sub_path_pass",
			md: volumes(
				workercore.ModelDeploymentAdditionalVolume{
					MountPath: "/data", SubPath: "a..b/c", ConfigMap: cm,
				},
				workercore.ModelDeploymentAdditionalVolume{MountPath: "/cache", ConfigMap: cm},
			),
			wantMessage: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			errs := validateModelDeploymentRoles(tc.md)
			if tc.wantMessage == "" {
				assert.Empty(t, errs, "a legal set of volumes is not refused")

				return
			}
			require.NotEmpty(t, errs, "the rule must refuse this shape")
			assert.True(t, errsContain(errs.ToAggregate().Error(), tc.wantMessage),
				"the refusal names what is wrong; got %q", errs.ToAggregate().Error())
		})
	}
}

func TestValidateModelDeploymentRoleServiceNames_ExemptsRolesTheObjectAlreadyHad(t *testing.T) {
	tooLong := strings.Repeat("d", 55)

	md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		role(func(r *workercore.ModelDeploymentRole) { r.Name = tooLong }))

	testCases := []struct {
		name     string
		existing sets.Set[string]
		refused  bool
		why      string
	}{
		{
			name:    "on create, nothing is grandfathered",
			refused: true,
			why:     "the mistake is being made now, where the message can still help",
		},
		{
			name:     "on update, a role the object already had is left alone",
			existing: sets.New(tooLong),
			why:      "refusing it would strand the object: md.Name cannot be shortened and every edit runs through here",
		},
		{
			name:     "on update, a role that is new is still refused",
			existing: sets.New("some-other-role"),
			refused:  true,
			why:      "the exemption is for what was stored, not for the update verb",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			errs := validateModelDeploymentRoleServiceNames(md, tc.existing)
			if !tc.refused {
				assert.Empty(t, errs, tc.why)

				return
			}
			require.Len(t, errs, 1, tc.why)
			assert.Contains(t, errs[0].Error(), "not a valid Service name", tc.why)
		})
	}
}

// TestModelDeploymentWebhook_ADeclaredPortAndTheEnginesPortMustAgree covers a role that declares
// ports and also names its engine's port in its own arguments. The engine listens on one port and
// the Service targets the first declared one, so two different values cannot both be true: the
// refusal names both and where each came from. It runs on create and on an update that changes the
// role's ports or arguments, and leaves an object stored before the rule editable otherwise.
func TestModelDeploymentWebhook_ADeclaredPortAndTheEnginesPortMustAgree(t *testing.T) {
	r := newModelDeploymentWebhookWith([]ctrlcli.Object{servingInstanceType("h20-8x", 8)})
	declared := func(port int32, args ...string) *workercore.ModelDeployment {
		return modelDeployment(workercore.ModelDeploymentEngineVLLM,
			role(func(r *workercore.ModelDeploymentRole) {
				r.Ports = []workercore.ModelDeploymentPort{{Port: port, Protocol: core.ProtocolTCP}}
				r.ExtraArgs = args
			}))
	}
	directDecode := func(port int32, args ...string) *workercore.ModelDeployment {
		md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
				r.Ports = []workercore.ModelDeploymentPort{{Port: port, Protocol: core.ProtocolTCP}}
			}),
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
				r.Ports = []workercore.ModelDeploymentPort{{Port: port, Protocol: core.ProtocolTCP}}
				r.ExtraArgs = args
			}))
		md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
		return md
	}

	testCases := []struct {
		name string
		// old is nil on create.
		old, md *workercore.ModelDeployment
		// wantMessages are substrings the refusal must carry. Empty means the case is accepted.
		wantMessages []string
	}{
		{
			// THE POSITIVE BASELINE: a declared port the role does not contradict.
			name: "a_declared_port_alone_is_accepted",
			md:   declared(9000),
		},
		{
			name: "an_agreeing_port_is_accepted",
			md:   declared(9100, "--port", "9100"),
		},
		{
			name: "a_disagreeing_port_is_refused",
			md:   declared(9000, "--port", "9100"),
			wantMessages: []string{
				"spec.roles[0].extraArgs", "--port=9100", "spec.roles[0].ports[0].port", "9000",
			},
		},
		{
			name:         "a_disagreeing_abbreviation_is_refused",
			md:           declared(9000, "--por=9100"),
			wantMessages: []string{"spec.roles[0].extraArgs", "--port=9100", "9000"},
		},
		{
			name:         "the_last_spelling_is_the_one_compared",
			md:           declared(9100, "--port", "9100", "--por", "9200"),
			wantMessages: []string{"--port=9200", "9100"},
		},
		{
			name: "a_take_over_command_is_read_too",
			md: modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.Ports = []workercore.ModelDeploymentPort{{Port: 9000, Protocol: core.ProtocolTCP}}
					r.Command = []string{"vllm", "serve", "m", "--port", "9100"}
				})),
			wantMessages: []string{"spec.roles[0].command", "--port=9100", "9000"},
		},
		{
			// THE PROXY OWNS THE DECLARED PORT on a direct decoder, and --port names the engine
			// behind it, so the two differ by design.
			name: "a_direct_decoder_keeps_its_engine_behind_the_proxy",
			md:   directDecode(8000, "--port", "8300"),
		},
		{
			name: "an_update_that_leaves_ports_and_arguments_alone_is_accepted",
			old:  declared(9000, "--port", "9100"),
			md: func() *workercore.ModelDeployment {
				md := declared(9000, "--port", "9100")
				md.Spec.Roles[0].Replicas = 2
				return md
			}(),
		},
		{
			name:         "an_update_to_the_arguments_is_refused",
			old:          declared(9000, "--port", "9100"),
			md:           declared(9000, "--port", "9100", "--max-model-len", "4096"),
			wantMessages: []string{"--port=9100", "9000"},
		},
		{
			name:         "an_update_to_the_ports_is_refused",
			old:          declared(9100, "--port", "9100"),
			md:           declared(9000, "--port", "9100"),
			wantMessages: []string{"--port=9100", "9000"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.old == nil {
				_, err = r.ValidateCreate(context.Background(), tc.md)
			} else {
				_, err = r.ValidateUpdate(context.Background(), tc.old, tc.md)
			}
			if len(tc.wantMessages) == 0 {
				assert.NoError(t, err)

				return
			}
			require.Error(t, err)
			for _, want := range tc.wantMessages {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

// TestModelDeploymentWebhook_AnUndeclaredRolesOwnPortMustClearTheReservedPorts covers the reserved
// ports against a role declaring none, which serves on the port its own --port names: the render
// places that port on the container beside the synthesized listeners.
func TestModelDeploymentWebhook_AnUndeclaredRolesOwnPortMustClearTheReservedPorts(t *testing.T) {
	r := newModelDeploymentWebhookWith([]ctrlcli.Object{servingInstanceType("h20-8x", 8)})
	// routed is a lone server role under the router that reserves the event publisher's ports.
	routed := func(args ...string) *workercore.ModelDeployment {
		md := routedModelDeployment(nil)
		md.Spec.Roles[0].ExtraArgs = args
		return md
	}
	unrouted := func(args ...string) *workercore.ModelDeployment {
		md := routed(args...)
		md.Spec.Router = nil
		return md
	}
	// sglangPrefill is an unrouted SGLang prefiller, alone or with the decode half that makes it
	// render the bootstrap registry.
	sglangPrefill := func(paired bool, args ...string) *workercore.ModelDeployment {
		md := unrouted(args...)
		md.Spec.Engine.Name = workercore.ModelDeploymentEngineSGLang
		md.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindPrefill
		if paired {
			md.Spec.Roles = append(md.Spec.Roles, role(func(r *workercore.ModelDeploymentRole) {
				r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
			}))
		}
		return md
	}

	testCases := []struct {
		name string
		// old is nil on create.
		old, md *workercore.ModelDeployment
		// wantMessages are substrings the refusal must carry. Empty means the case is accepted.
		wantMessages []string
	}{
		{
			// THE POSITIVE BASELINE: the default port is not reserved.
			name: "no_port_at_all_is_accepted",
			md:   routed(),
		},
		{
			name: "an_unreserved_port_is_accepted",
			md:   routed("--port", "9000"),
		},
		{
			name: "the_event_port_is_refused",
			md:   routed("--port=5557"),
			wantMessages: []string{
				"spec.router", `role "server" passes --port=5557 in spec.roles[0].extraArgs`,
				"which the operator reserves", "[5557 5558]",
			},
		},
		{
			name:         "the_event_port_as_an_abbreviation_is_refused",
			md:           routed("--por", "5557"),
			wantMessages: []string{`role "server" passes --port=5557 in spec.roles[0].extraArgs`},
		},
		{
			name:         "the_last_spelling_is_the_one_compared",
			md:           routed("--port", "9000", "--por=5558"),
			wantMessages: []string{`role "server" passes --port=5558`},
		},
		{
			// Without a router the refusal lands on the arguments, the field the object carries.
			name: "an_unrouted_prefiller_of_a_pair_is_refused_on_its_arguments",
			md:   sglangPrefill(true, "--port", "8998"),
			wantMessages: []string{
				"spec.roles[0].extraArgs: Invalid value", `role "server" passes --port=8998`,
			},
		},
		{
			// Without a router or a cache no connector is synthesized, so the pair's prefiller
			// binds no registry either.
			name: "a_prefiller_of_a_pair_with_neither_router_nor_cache_is_accepted",
			md: func() *workercore.ModelDeployment {
				md := sglangPrefill(true, "--port", "8998")
				md.Spec.KVCache = nil
				return md
			}(),
		},
		{
			// A lone prefiller binds no registry: the reservation follows the pair, as it does for
			// a declared port. The pairing cannot move on update, because the role set and each
			// role's kind are part of the deployment's identity.
			name: "a_lone_prefiller_is_accepted",
			md:   sglangPrefill(false, "--port", "8998"),
		},
		{
			name: "a_declared_port_keeps_the_role_off_this_rule",
			md: func() *workercore.ModelDeployment {
				md := routed()
				md.Spec.Roles[0].Ports = []workercore.ModelDeploymentPort{{Port: 9000, Protocol: core.ProtocolTCP}}
				return md
			}(),
		},
		{
			// The render synthesizes no listener onto a take-over role, so nothing is there to
			// collide with, whatever its command line passes.
			name: "a_take_over_command_is_exempt",
			md: func() *workercore.ModelDeployment {
				md := routed()
				md.Spec.Roles[0].Command = []string{"vllm", "serve", "m", "--port", "5557"}
				return md
			}(),
		},
		{
			name: "an_update_keeping_a_held_collision_is_accepted",
			old:  routed("--port=5557"),
			md: func() *workercore.ModelDeployment {
				md := routed("--port=5557", "--max-model-len", "4096")
				md.Spec.Roles[0].Replicas = 2
				return md
			}(),
		},
		{
			name:         "an_update_moving_to_another_reserved_port_is_refused",
			old:          routed("--port=5557"),
			md:           routed("--port=5558"),
			wantMessages: []string{`role "server" passes --port=5558`},
		},
		{
			// The reserved set moves with the router, so an edit that leaves the role alone can
			// still bring a listener onto its port.
			name:         "an_update_adding_the_router_is_refused",
			old:          unrouted("--port=5557"),
			md:           routed("--port=5557"),
			wantMessages: []string{`role "server" passes --port=5557`},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.old == nil {
				_, err = r.ValidateCreate(context.Background(), tc.md)
			} else {
				_, err = r.ValidateUpdate(context.Background(), tc.old, tc.md)
			}
			if len(tc.wantMessages) == 0 {
				assert.NoError(t, err)

				return
			}
			require.Error(t, err)
			for _, want := range tc.wantMessages {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

func acceleratorTypeFromInstanceType(it *worker.InstanceType) *worker.AcceleratorType {
	if it == nil {
		return nil
	}
	return &worker.AcceleratorType{
		ObjectMeta: it.ObjectMeta,
		Spec: workercore.AcceleratorTypeSpec{
			DisplayName:      it.Spec.DisplayName,
			Description:      it.Spec.Description,
			Inactive:         it.Spec.Inactive,
			AcceleratorGroup: it.Spec.AcceleratorGroup,
			GeneralGroup:     it.Spec.GeneralGroup,
			OS:               it.Spec.OS,
			Arch:             it.Spec.Arch,
		},
		Status: workercore.AcceleratorTypeStatus{
			Detail:                 it.Status.Detail,
			Entrance:               it.Status.Entrance,
			Phase:                  it.Status.Phase,
			PhaseMessage:           it.Status.PhaseMessage,
			Accelerator:            it.Status.Accelerator,
			AcceleratorShared:      it.Status.AcceleratorShared,
			AcceleratorSliced:      it.Status.AcceleratorSliced,
			AcceleratorPartitioned: it.Status.AcceleratorPartitioned,
		},
	}
}

func servingAcceleratorType(
	name string, ceiling int64, opts ...func(*worker.AcceleratorType),
) *worker.AcceleratorType {
	instType := servingInstanceType(name, ceiling)
	accType := acceleratorTypeFromInstanceType(instType)
	for _, opt := range opts {
		opt(accType)
	}
	return accType
}

// newModelDeploymentWebhookWith builds a handler over one API-server view. There is no second,
// cached view to pass: the defaulter reads through on purpose, so a fixture offering a stale one
// would model a client this handler does not have.
func newModelDeploymentWebhookWith(live []ctrlcli.Object) *ModelDeploymentWebhook {
	var expanded []ctrlcli.Object
	hasAcc := make(map[string]bool)
	for _, obj := range live {
		if at, ok := obj.(*worker.AcceleratorType); ok {
			hasAcc[at.Name] = true
		}
	}
	for _, obj := range live {
		expanded = append(expanded, obj)
		if it, ok := obj.(*worker.InstanceType); ok {
			if !hasAcc[it.Name] && it.Spec.Acceleratable {
				expanded = append(expanded, acceleratorTypeFromInstanceType(it))
				hasAcc[it.Name] = true
			}
		}
	}
	return &ModelDeploymentWebhook{
		APIReader: ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(expanded...).Build(),
	}
}

func acceleratableInstanceType(name string, acceleratable bool) *worker.InstanceType {
	return &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: name},
		Spec:       workercore.InstanceTypeSpec{Acceleratable: acceleratable},
	}
}

// servingInstanceType is an acceleratable InstanceType whose status the reconciler has computed: a
// non-empty Manufacturer is what marks the detail ready, and the ceiling is the pool's whole-card
// capacity. The pool is idle, so every one of those cards is free as well; saturated takes that away.
//
// It offers NEITHER slicing NOR partitioning unless an option adds one, because those are the two
// capabilities the mode rule reads and a fixture that quietly offered both would let a refusal case
// pass for the wrong reason. The not-yet-synced state is a separate fixture rather than an option
// here, so that "ready" is never something a case forgets to ask for.
func servingInstanceType(
	name string, ceiling int64, opts ...func(*worker.InstanceType),
) *worker.InstanceType {
	instType := acceleratableInstanceType(name, true)
	instType.Status.Detail.Manufacturer = nodefeature.ManufacturerNVIDIA
	instType.Status.Accelerator.OnceMaxRequest = *resource.NewQuantity(ceiling, resource.DecimalSI)
	instType.Status.Accelerator.Remaining = *resource.NewQuantity(ceiling, resource.DecimalSI)
	instType.Status.Accelerator.Capacity = *resource.NewQuantity(ceiling, resource.DecimalSI)

	for _, opt := range opts {
		opt(instType)
	}

	return instType
}

// offeringLogicalSlices makes the pool report a logically sliceable card. The count is what the
// predicate reads; the value beyond "non-zero" carries no meaning here.
func offeringLogicalSlices(instType *worker.InstanceType) {
	instType.Status.Detail.SlicedDetail.Logical.Count = 1
}

// offeringPartitionProfiles makes the pool report hardware partitioning AND the inventory it serves.
// The capability count and the profile list are independent fields, and a fixture setting only the
// list would model a pool that cannot partition while naming profiles -- a state the reconciler does
// not produce, and one that would let the capability branch go untested.
func offeringPartitionProfiles(profiles ...string) func(*worker.InstanceType) {
	return func(instType *worker.InstanceType) {
		instType.Status.Detail.SlicedDetail.Physical.Count = 1
		for _, name := range profiles {
			instType.Status.Detail.SlicedDetail.Physical.Profiles = append(
				instType.Status.Detail.SlicedDetail.Physical.Profiles,
				workercore.AcceleratorSlicedPhysicalDetailProfile{Name: name, Count: 1, MemoryMib: 10240},
			)
		}
	}
}

// notSyncedInstanceType is an acceleratable type whose reconciler has not run: an empty Detail, which
// a reader must treat as "not known yet" and never as "offers no modes".
func notSyncedInstanceType(name string) *worker.InstanceType {
	return acceleratableInstanceType(name, true)
}

func roleWithAccelerator(name string, accel *resource.Quantity) workercore.ModelDeploymentRole {
	role := workercore.ModelDeploymentRole{Name: name, Replicas: 1, AcceleratorType: "h20-8x"}
	if accel != nil {
		role.Resources = &workercore.ModelDeploymentRoleResources{Accelerator: accel}
	}

	return role
}

// TestModelDeploymentWebhook_Default covers the one value this API defaults from another object.
//
// A role that names no accelerator count on an AcceleratorType gets one card.
func TestModelDeploymentWebhook_Default(t *testing.T) {
	testCases := []struct {
		name  string
		roles []workercore.ModelDeploymentRole
		want  []*resource.Quantity // per role, nil meaning "left unset"
	}{
		{
			name:  "an unset count on an accelerator type becomes one card",
			roles: []workercore.ModelDeploymentRole{roleWithAccelerator("server", nil)},
			want:  []*resource.Quantity{resource.NewQuantity(1, resource.DecimalSI)},
		},
		{
			// THE SHAPE THE DEFAULT EXISTS FOR. Two roles requesting nothing the queue covers is
			// what makes the scheduler spin; one such role is admitted, so a single-role case
			// cannot show this.
			name: "every role of a multi-role deployment is defaulted",
			roles: []workercore.ModelDeploymentRole{
				roleWithAccelerator("prefill", nil), roleWithAccelerator("decode", nil),
			},
			want: []*resource.Quantity{
				resource.NewQuantity(1, resource.DecimalSI), resource.NewQuantity(1, resource.DecimalSI),
			},
		},
		{
			// AN EXPLICIT ZERO IS A VALUE THE USER WROTE. It is kept because replacing it would
			// make the request stop meaning what it says; validation owns unsafe combinations.
			name:  "an explicit zero is kept",
			roles: []workercore.ModelDeploymentRole{roleWithAccelerator("server", resource.NewQuantity(0, resource.DecimalSI))},
			want:  []*resource.Quantity{resource.NewQuantity(0, resource.DecimalSI)},
		},
		{
			name:  "a stated count is not touched",
			roles: []workercore.ModelDeploymentRole{roleWithAccelerator("server", resource.NewQuantity(4, resource.DecimalSI))},
			want:  []*resource.Quantity{resource.NewQuantity(4, resource.DecimalSI)},
		},
		{
			// CPU-only role: omitting acceleratorType means accelerator count is NOT defaulted.
			name: "a CPU-only role omitting acceleratorType is left alone",
			roles: []workercore.ModelDeploymentRole{{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "",
			}},
			want: []*resource.Quantity{nil},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			at := servingAcceleratorType("h20-8x", 8)
			w := newModelDeploymentWebhookWith([]ctrlcli.Object{at})
			md := modelDeployment(workercore.ModelDeploymentEngineVLLM, tc.roles...)

			require.NoError(t, w.Default(context.Background(), md))

			require.Len(t, md.Spec.Roles, len(tc.want))
			for i, want := range tc.want {
				got := md.Spec.Roles[i].Resources
				if want == nil {
					if got != nil {
						assert.Nil(t, got.Accelerator, "role %d must keep an unset count", i)
					}

					continue
				}
				require.NotNil(t, got, "role %d lost its resources", i)
				require.NotNil(t, got.Accelerator, "role %d was not defaulted", i)
				assert.Zero(t, want.Cmp(*got.Accelerator),
					"role %d: want %s, got %s", i, want, got.Accelerator)
				assert.Nil(t, got.CPU, "role %d: host cpu must not be defaulted", i)
				assert.Nil(t, got.RAM, "role %d: host ram must not be defaulted", i)
				assert.Nil(t, got.LocalStorage, "role %d: host localStorage must not be defaulted", i)
			}
		})
	}
}

// TestModelDeploymentWebhook_ValidateRefusesZeroAcceleratorInAMultiRoleGroup covers the explicit
// value that defaulting deliberately leaves alone. A role asking for no accelerator on an
// AcceleratorType requests nothing its queue accounts for, so its replicas are admitted and run
// while that queue charges them nothing.
func TestModelDeploymentWebhook_ValidateRefusesZeroAcceleratorInAMultiRoleGroup(t *testing.T) {
	zero := resource.NewQuantity(0, resource.DecimalSI)
	one := resource.NewQuantity(1, resource.DecimalSI)
	zeroOnA100 := roleWithAccelerator("decode", zero)
	zeroOnA100.AcceleratorType = "a100-8x"

	testCases := []struct {
		name      string
		roles     []workercore.ModelDeploymentRole
		types     []ctrlcli.Object
		refusedAt []string
	}{
		{
			name: "two zero-card roles sharing an accelerated type",
			roles: []workercore.ModelDeploymentRole{
				roleWithAccelerator("prefill", zero),
				roleWithAccelerator("decode", zero),
			},
			types: []ctrlcli.Object{servingAcceleratorType("h20-8x", 8)},
			refusedAt: []string{
				"spec.roles[0].resources.accelerator",
				"spec.roles[1].resources.accelerator",
			},
		},
		{
			name: "one zero-card role beside a covered role",
			roles: []workercore.ModelDeploymentRole{
				roleWithAccelerator("prefill", zero),
				roleWithAccelerator("decode", one),
			},
			types:     []ctrlcli.Object{servingAcceleratorType("h20-8x", 8)},
			refusedAt: []string{"spec.roles[0].resources.accelerator"},
		},
		{
			name:      "one zero-card role on an accelerated type",
			roles:     []workercore.ModelDeploymentRole{roleWithAccelerator("server", zero)},
			types:     []ctrlcli.Object{servingAcceleratorType("h20-8x", 8)},
			refusedAt: []string{"spec.roles[0].resources.accelerator"},
		},
		{
			name: "zero-card roles in separate scheduling groups",
			roles: []workercore.ModelDeploymentRole{
				roleWithAccelerator("prefill", zero),
				zeroOnA100,
			},
			types: []ctrlcli.Object{
				servingAcceleratorType("h20-8x", 8),
				servingAcceleratorType("a100-8x", 8),
			},
			refusedAt: []string{
				"spec.roles[0].resources.accelerator",
				"spec.roles[1].resources.accelerator",
			},
		},
		{
			name: "zero-card role omitting acceleratorType is refused by CPU-only role rule",
			roles: []workercore.ModelDeploymentRole{
				{Name: "prefill", Replicas: 1, Resources: &workercore.ModelDeploymentRoleResources{Accelerator: zero}},
				{Name: "decode", Replicas: 1, Resources: &workercore.ModelDeploymentRoleResources{Accelerator: zero}},
			},
			types: []ctrlcli.Object{servingAcceleratorType("h20-8x", 8)},
			refusedAt: []string{
				"spec.roles[0].resources.accelerator",
				"spec.roles[1].resources.accelerator",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			w := newModelDeploymentWebhookWith(tc.types)
			md := modelDeployment(workercore.ModelDeploymentEngineVLLM, tc.roles...)
			_, err := w.ValidateCreate(context.Background(), md)

			if len(tc.refusedAt) == 0 {
				require.NoError(t, err)

				return
			}

			require.Error(t, err)
			for _, path := range tc.refusedAt {
				assert.Contains(t, err.Error(), path)
			}
			if tc.name == "zero-card role omitting acceleratorType is refused by CPU-only role rule" {
				assert.Contains(t, err.Error(), "accelerator resources cannot be requested when acceleratorType is omitted")
			} else {
				assert.Contains(t, err.Error(), "omit acceleratorType to run a CPU-only role")
			}
		})
	}
}

// TestModelDeploymentWebhook_DefaultReadsTheAPIServer pins where the read goes and what a miss says.
//
// The handler holds no cached client, so a type the informers have not seen is still found and a
// type that is genuinely gone is reported as the NAME it is. Those two send a reader to different
// places, which is the whole reason the message is asserted rather than the error's existence.
func TestModelDeploymentWebhook_DefaultReadsTheAPIServer(t *testing.T) {
	at := servingAcceleratorType("h20-8x", 8)

	t.Run("a type only the API server has is still found", func(t *testing.T) {
		w := newModelDeploymentWebhookWith([]ctrlcli.Object{at})
		md := modelDeployment(workercore.ModelDeploymentEngineVLLM, roleWithAccelerator("server", nil))

		require.NoError(t, w.Default(context.Background(), md))
		require.NotNil(t, md.Spec.Roles[0].Resources)
		require.NotNil(t, md.Spec.Roles[0].Resources.Accelerator)
		assert.Equal(t, int64(1), md.Spec.Roles[0].Resources.Accelerator.Value())
	})

	t.Run("a type the API server does not have is reported as the name it is", func(t *testing.T) {
		w := newModelDeploymentWebhookWith(nil)
		md := modelDeployment(workercore.ModelDeploymentEngineVLLM, roleWithAccelerator("server", nil))

		err := w.Default(context.Background(), md)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "h20-8x",
			"the message must name the accelerator type so a reader checks the spelling, not the cluster")
		assert.Contains(t, err.Error(), "spec.roles[0].acceleratorType",
			"and name the field that carries it")
	})
}

// TestModelDeploymentWebhook_DefaultLeavesAnEmptyTypeToValidation pins what the defaulter does with
// a name the API would refuse.
//
// Mutating admission runs before the schema, so a role naming no instance type reaches the defaulter
// first. Looking that name up fails on the REQUEST rather than on the object, which would deny the
// write with a message about reading the cluster — sending a reader to check the cluster when the
// answer is a missing field.
func TestModelDeploymentWebhook_DefaultLeavesAnEmptyTypeToValidation(t *testing.T) {
	w := newModelDeploymentWebhookWith(nil)
	md := modelDeployment(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentRole{
		Name: "server", Replicas: 1, AcceleratorType: "",
	})

	require.NoError(t, w.Default(context.Background(), md),
		"an empty accelerator type is the schema's to report, not the defaulter's")
	if r := md.Spec.Roles[0].Resources; r != nil {
		assert.Nil(t, r.Accelerator, "and nothing is defaulted against a type that was never read")
	}
}

// TestModelDeploymentWebhook_DefaultDeclinesAnObjectBeingDeleted pins the one refusal nothing could
// recover from.
//
// This handler opts out of the shared deletion guard so it keeps validating updates while a
// deployment is being deleted, and that opt-out is one decision covering defaulting too. The
// deployment's own finalizer holds it until teardown releases the Binding, and teardown releases the
// finalizer with an UPDATE -- so a defaulter that refuses an absent InstanceType would refuse THAT
// update whenever the type was deleted first, leaving an object nothing can release.
func TestModelDeploymentWebhook_DefaultDeclinesAnObjectBeingDeleted(t *testing.T) {
	w := newModelDeploymentWebhookWith(nil)

	now := meta.Now()
	deleting := modelDeployment(workercore.ModelDeploymentEngineVLLM, roleWithAccelerator("server", nil))
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{"test.gpustack.ai/hold"}

	require.NoError(t, w.Default(context.Background(), deleting),
		"the update that clears the finalizer must not be refused for a type that is already gone")
	if r := deleting.Spec.Roles[0].Resources; r != nil {
		assert.Nil(t, r.Accelerator, "and nothing is defaulted onto an object that is going away")
	}

	// THE BASELINE THE CASE ABOVE NEEDS: a defaulter that declined every object would pass it too.
	live := modelDeployment(workercore.ModelDeploymentEngineVLLM, roleWithAccelerator("server", nil))
	require.Error(t, w.Default(context.Background(), live),
		"while the same shape that is not being deleted is still refused")
}

// TestModelDeploymentWebhook_DefaultKeepsTheRepairEditReachable bounds what a missing InstanceType
// costs a deployment that already exists.
//
// Refusing the write blocks every update to that deployment for as long as the type is absent. What
// keeps that bounded is WHICH name is read -- the one the incoming object carries -- so the edit
// that points the role at a type that does exist is admitted rather than refused along with it. The
// two halves run against the same cluster, so the refusal is shown to track the name and not an
// empty cluster.
func TestModelDeploymentWebhook_DefaultKeepsTheRepairEditReachable(t *testing.T) {
	at := servingAcceleratorType("h20-8x", 8)
	w := newModelDeploymentWebhookWith([]ctrlcli.Object{at})

	absent := modelDeployment(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentRole{
		Name: "server", Replicas: 1, AcceleratorType: "retired-type",
	})
	require.Error(t, w.Default(context.Background(), absent),
		"a role naming a type neither read has is still refused")

	repaired := modelDeployment(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentRole{
		Name: "server", Replicas: 1, AcceleratorType: "h20-8x",
	})
	require.NoError(t, w.Default(context.Background(), repaired),
		"and the edit that repairs the reference is not refused with it")
	require.NotNil(t, repaired.Spec.Roles[0].Resources)
	require.NotNil(t, repaired.Spec.Roles[0].Resources.Accelerator,
		"the repaired role is defaulted on the way through")
}

// modelDeploymentWithEveryField builds a deployment carrying a value in every field of spec, so a
// case in the identity table CHANGES a value instead of creating the struct that holds it. Those
// are different edits and only the first tests what the table claims to: comparing nil against a
// populated struct passes for a rule that refuses everything.
func modelDeploymentWithEveryField() *workercore.ModelDeployment {
	md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		role(func(r *workercore.ModelDeploymentRole) {
			r.Kind = workercore.ModelDeploymentRoleKindServer
			r.Resources = &workercore.ModelDeploymentRoleResources{
				Accelerator: resource.NewQuantity(1, resource.DecimalSI),
			}
			r.ExtraArgs = []string{"--max-model-len=8192"}
			r.Env = []workercore.ModelDeploymentEnvVar{{Name: "HF_HOME", Value: "/cache"}}
			r.Image = "vllm/vllm-openai:v0.25.1"
			r.ImagePullPolicy = core.PullIfNotPresent
			r.ImagePullSecrets = []core.LocalObjectReference{{Name: "registry"}}
			r.Command = []string{"/bin/serve"}
			r.Topology = &workercore.ModelDeploymentRoleTopology{
				RequiredLevel: "topology.kubernetes.io/zone",
			}
			r.Ports = []workercore.ModelDeploymentPort{{Port: 8000}}
			r.AdditionalVolumes = []workercore.ModelDeploymentAdditionalVolume{
				{MountPath: "/data", ConfigMap: &core.LocalObjectReference{Name: "weights"}},
			}
			r.Env = append(r.Env, []workercore.ModelDeploymentEnvVar{{Name: "VLLM_LOG", Value: "info"}}...)
		}),
	)
	// The connector's one legal value is a schema default and a schema enum, with no Go constant to
	// name it; the literal is what a stored object carries.
	md.Spec.KVCache.Connector = "mooncake"

	return md
}

// TestValidateModelDeploymentIdentity walks every field of spec, one case per field.
//
// BOTH DIRECTIONS ARE REQUIRED AND THAT IS THE POINT OF THE TABLE. A rule that refuses every update
// passes the refusal cases; a rule that refuses nothing passes the acceptance cases; and today's
// code, which has no rule at all, passes the acceptance cases too. Only the two halves together
// distinguish the rule from either. A refusal case asserts the TYPED ERROR ON ITS OWN PATH rather
// than that something was refused, because any other rule refusing the object would satisfy a
// weaker assertion just as convincingly.
//
// THE ROLE'S SHAPE FIELDS ARE EDITABLE, not frozen: size, instanceType, resources and command are
// accepted, and each edit is applied by replacing the role's replicas rather than by editing the
// running ones. What stays frozen is what the role IS: its name within the set and its kind. The
// elastic-EP profile pins its own role's shape fields, which
// TestValidateModelDeploymentElasticProfileKeepsItsShapeFrozen holds separately.
func TestValidateModelDeploymentIdentity(t *testing.T) {
	accel2 := resource.NewQuantity(2, resource.DecimalSI)

	cases := []struct {
		name string
		edit func(*workercore.ModelDeployment)
		// refuse is the field path the refusal must name, or "" to require acceptance.
		refuse string
	}{
		// Frozen: what makes this deployment the deployment it is.
		{"model", func(md *workercore.ModelDeployment) { md.Spec.Model.Name = "Qwen/Qwen3-32B" }, "spec.model"},
		{"engine", func(md *workercore.ModelDeployment) {
			md.Spec.Engine.Name = workercore.ModelDeploymentEngineSGLang
		}, "spec.engine.name"},
		{"kvcache_pool_ref", func(md *workercore.ModelDeployment) {
			md.Spec.KVCache.PoolRef.Name = "another-kv"
		}, "spec.kvCache"},
		{"kvcache_connector", func(md *workercore.ModelDeployment) {
			md.Spec.KVCache.Connector = "auto"
		}, "spec.kvCache"},
		{"role_kind", func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindPrefill
		}, "spec.roles[0].kind"},
		{"role_added", func(md *workercore.ModelDeployment) {
			md.Spec.Roles = append(md.Spec.Roles, role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "decode"
			}))
		}, "spec.roles[1].name"},
		{"role_removed", func(md *workercore.ModelDeployment) {
			md.Spec.Roles = nil
		}, "spec.roles"},

		// The role's shape fields: how the deployment is currently run. Each is applied by
		// replacing the role's replicas, not by editing running Pods.
		{"role_instance_type", func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].AcceleratorType = "a100-8x"
		}, ""},
		{"role_resources", func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].Resources.Accelerator = accel2
		}, ""},
		{"role_size", func(md *workercore.ModelDeployment) { md.Spec.Roles[0].ReplicaSize = 3 }, ""},
		{"role_command", func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].Command = []string{"/bin/other"}
		}, ""},

		// Editable: how the deployment is being run right now.
		{"engine_image", func(md *workercore.ModelDeployment) {
			md.Spec.Engine.Image = "vllm/vllm-openai:v0.26.0"
		}, ""},
		{"role_replicas", func(md *workercore.ModelDeployment) { md.Spec.Roles[0].Replicas = 8 }, ""},
		{"role_extra_args", func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].ExtraArgs = []string{"--max-model-len=16384"}
		}, ""},
		{"role_topology", func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].Topology.RequiredLevel = "topology.gpustack.ai/rack"
		}, ""},
		{"role_env", func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].Env = []workercore.ModelDeploymentEnvVar{{Name: "HF_HOME", Value: "/other"}}
		}, ""},
		{"role_image", func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].Image = "vllm/vllm-openai:v0.26.0"
		}, ""},
		{"role_image_pull_policy", func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].ImagePullPolicy = core.PullAlways
		}, ""},
		{"role_image_pull_secrets", func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].ImagePullSecrets = []core.LocalObjectReference{{Name: "other-registry"}}
		}, ""},
		{"role_privileged", func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].Privileged = true
		}, ""},
		{"role_ports", func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].Ports = []workercore.ModelDeploymentPort{{Port: 9000}}
		}, ""},
		{"role_additional_volumes", func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].AdditionalVolumes = []workercore.ModelDeploymentAdditionalVolume{
				{MountPath: "/other", ConfigMap: &core.LocalObjectReference{Name: "weights"}},
			}
		}, ""},

		// The no-op every controller and GitOps agent performs constantly.
		{"identical_reapply", func(*workercore.ModelDeployment) {}, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			old := modelDeploymentWithEveryField()
			md := old.DeepCopy()
			tc.edit(md)

			errs := validateModelDeploymentIdentity(md, old)
			if tc.refuse == "" {
				assert.Empty(t, errs, "this field says how the deployment is run, not which one it is")

				return
			}

			require.Len(t, errs, 1, "one changed field is one refusal, on its own path")
			assert.Equal(t, tc.refuse, errs[0].Field, "the refusal names the field the user edited")
			assert.Equal(t, field.ErrorTypeInvalid, errs[0].Type)
			assert.Contains(t, errs[0].Detail, "describes a different deployment",
				"the message states the rule, so a reader knows to create rather than to look for a conflict")
		})
	}
}

// TestValidateModelDeploymentIdentity_RolesAreMatchedByName pins the comparison against a reordered
// list. roles is a listType=map keyed by name, so the two orders are the same object to the API; a
// positional comparison would refuse a declarative apply that changed nothing.
func TestValidateModelDeploymentIdentity_RolesAreMatchedByName(t *testing.T) {
	old := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		role(func(r *workercore.ModelDeploymentRole) {
			r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
		}),
		role(func(r *workercore.ModelDeploymentRole) {
			r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
		}),
	)

	reordered := old.DeepCopy()
	reordered.Spec.Roles[0], reordered.Spec.Roles[1] = reordered.Spec.Roles[1], reordered.Spec.Roles[0]

	assert.Empty(t, validateModelDeploymentIdentity(reordered, old),
		"a reordered listType=map is the same set of roles")

	// The negative baseline: the same reorder, with a frozen field actually changed, is still
	// refused and still names the role's own index in the INCOMING list. Kind is the one role
	// field the update contract freezes.
	moved := reordered.DeepCopy()
	moved.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindServer // this is "decode" after the swap
	errs := validateModelDeploymentIdentity(moved, old)
	require.Len(t, errs, 1)
	assert.Equal(t, "spec.roles[0].kind", errs[0].Field)
}

// TestValidateModelDeploymentIdentity_DoesNotRunOnCreate pins that there is nothing to compare
// against on create, so the rule contributes no refusal there.
func TestValidateModelDeploymentIdentity_DoesNotRunOnCreate(t *testing.T) {
	assert.Nil(t, validateModelDeploymentIdentity(modelDeploymentWithEveryField(), nil))
}

func TestValidateModelDeploymentRouterName(t *testing.T) {
	cases := []struct {
		name    string
		old     *workercore.ModelDeploymentRouter
		current *workercore.ModelDeploymentRouter
		refuse  bool
	}{
		{
			name: "router name changed outside the schema",
			old:  &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD},
			// This becomes reachable through the API server when the router-name enum widens.
			current: &workercore.ModelDeploymentRouter{Name: "another-router"},
			refuse:  true,
		},
		{
			name:    "router name unchanged",
			old:     &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD},
			current: &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD},
		},
		{
			name:    "router added",
			current: &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD},
		},
		{
			name: "router removed",
			old:  &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			old := modelDeployment(workercore.ModelDeploymentEngineVLLM)
			old.Spec.Router = tc.old
			md := old.DeepCopy()
			md.Spec.Router = tc.current

			errs := validateModelDeploymentRouterName(md, old)
			if !tc.refuse {
				assert.Empty(t, errs)
				return
			}

			require.Len(t, errs, 1)
			assert.Equal(t, "spec.router.name", errs[0].Field)
			assert.Equal(t, field.ErrorTypeInvalid, errs[0].Type)
			assert.Equal(t, "field is immutable", errs[0].Detail)
			assert.NotEqual(t, modelDeploymentIdentityMessage, errs[0].Detail)
		})
	}
}

// TestModelDeploymentWebhook_ValidateUpdateStatesTheRuleNotTheMechanism pins the wording a user
// meets. The freeze was first argued as "shrink the surface two writers can disagree on" and that
// reason is no longer the one: a message giving it would send an operator hunting for a locking
// problem that does not exist.
func TestModelDeploymentWebhook_ValidateUpdateStatesTheRuleNotTheMechanism(t *testing.T) {
	// The type has to be live now that two of the rules read it; without it the handler answers
	// about the name instead, and this case would assert its wording against the wrong refusal.
	r := newModelDeploymentWebhookWith([]ctrlcli.Object{servingInstanceType("h20-8x", 8)})
	old := modelDeploymentWithEveryField()
	md := old.DeepCopy()
	md.Spec.Engine.Name = workercore.ModelDeploymentEngineSGLang

	_, err := r.ValidateUpdate(context.Background(), old, md)
	require.Error(t, err)

	got := err.Error()
	assert.True(t, errsContain(got, "describes a different deployment"), got)
	for _, wrongReason := range []string{"conflict", "concurrent", "lock", "race"} {
		assert.False(t, errsContain(got, wrongReason),
			"the message must not send the reader looking for %q", wrongReason)
	}
}

// TestModelDeploymentWebhook_RefusesMemberNamesThatCannotBeHostnames covers the budget a
// multi-Member role spends that a single-Member one does not.
//
// THE FIRST CASE IS THE ONE THAT MATTERS: its <deployment>-<role> is legal, so the Service-name rule
// accepts it, and only the member name it implies is too long. A test whose refused input was
// already refused by another rule would pass against a build where this rule does not exist.
func TestModelDeploymentWebhook_RefusesMemberNamesThatCannotBeHostnames(t *testing.T) {
	r := newModelDeploymentWebhookWith([]ctrlcli.Object{servingInstanceType("h20-8x", 8)})

	// 40 + 1 + 20 = 61 characters, which is a legal Service name; the member name it implies is 67.
	// The names end in an alphanumeric on purpose: a trailing hyphen is refused by the Service-name
	// rule for a reason that has nothing to do with length, and an input refused twice would let
	// this case pass against a build where the rule under test is missing.
	longName := "deploymentaaaaaaaaaaaaaaaaaaaaaaaaaaaaax"
	longRole := "roleaaaaaaaaaaaaaaay"

	build := func(name, role string, replicas, size int32) *workercore.ModelDeployment {
		md := modelDeploymentWithEveryField()
		md.Name = name
		md.Spec.Roles = md.Spec.Roles[:1]
		md.Spec.Roles[0].Name = role
		md.Spec.Roles[0].Replicas, md.Spec.Roles[0].ReplicaSize = replicas, size

		return md
	}

	t.Run("a_name_legal_at_size_one_is_refused_above_it", func(t *testing.T) {
		// The baseline: the same deployment at size one is ACCEPTED, which is what proves the
		// refusal below is about the member name and not about the role or deployment name.
		_, err := r.ValidateCreate(context.Background(), build(longName, longRole, 1, 1))
		require.NoError(t, err, "at one member per replica the render names nothing, so there is no budget")

		_, err = r.ValidateCreate(context.Background(), build(longName, longRole, 1, 2))
		require.Error(t, err)

		got := err.Error()
		assert.True(t, errsContain(got, "spec.roles[0]: Invalid value"),
			"the error belongs to the role, since four inputs spell the name it measured: %s", got)
		assert.True(t, errsContain(got, "cannot be a hostname"), got)
		assert.True(t, errsContain(got, longName+"-"+longRole+"-r0-m1"),
			"the message has to quote the name it measured, or nobody can tell what to shorten: %s", got)
	})

	t.Run("a_scale_that_lengthens_the_name_is_refused", func(t *testing.T) {
		// 57 characters of prefix, which is exact: -r9-m1 reaches 63 and fits, -r10-m1 reaches 64
		// and does not. This is the case the Service-name rule structurally cannot catch, since it
		// skips roles that already exist and the pair it measures never changes.
		// Ten replicas reach ordinal 9, which is one digit; eleven reach ordinal 10, which is two.
		name, role := "deploymentaaaaaaaaaaaaaaaaaaaaaaaaax", "roleaaaaaaaaaaaaaaay"
		old := build(name, role, 10, 2)
		_, err := r.ValidateCreate(context.Background(), old)
		require.NoError(t, err, "ten replicas reach ordinal 9, and -r9-m1 is exactly 63")

		_, err = r.ValidateUpdate(context.Background(), old, build(name, role, 11, 2))
		require.Error(t, err, "the eleventh reaches ordinal 10, adding a digit to the longest name")

		got := err.Error()
		assert.True(t, errsContain(got, "declare fewer replicas"), got)
		// THE ERROR STAYS ON THE ROLE, AND THE REASON IS STABLE ACROSS THE MUTABLE CONTRACT. Four
		// inputs spell the name and size is now as editable as replicas, so a refusal naming one
		// field would misread an edit made to another on exactly this kind of scale.
		assert.False(t, errsContain(got, "spec.roles[0].size"),
			"a replicas-only scale must not be reported against size, which did not change: %s", got)
		assert.True(t, errsContain(got, "spec.roles[0]: Invalid value"), got)
	})
}

// TestModelDeploymentWebhook_RefusesTwoServicesNamedTheSame covers the collision distinct role names
// do not prevent, because the two names come out of two different formulas: a role is fronted by
// <deployment>-<role>, and a role of several members publishes each instance behind
// <deployment>-<role>-r<ordinal>.
//
// THE TWO BASELINES ARE WHAT MAKE THE REFUSAL MEAN ANYTHING. The same pair of role names at one
// member per instance is ACCEPTED -- no instance Service is rendered there, so no name is claimed
// twice -- which is what proves the rule is about the derived Service and not about role names that
// look alike. And a sibling named something else is accepted at either size, which is what proves it
// is not simply refusing multi-member roles.
func TestModelDeploymentWebhook_RefusesTwoServicesNamedTheSame(t *testing.T) {
	r := newModelDeploymentWebhookWith([]ctrlcli.Object{servingInstanceType("h20-8x", 8)})

	// Role "x" runs two instances, so it derives <deployment>-x-r0 and <deployment>-x-r1. A sibling
	// named "x-r0" derives <deployment>-x-r0 for itself.
	build := func(sibling string, size int32) *workercore.ModelDeployment {
		md := modelDeploymentWithEveryField()
		md.Spec.Roles = md.Spec.Roles[:1]
		md.Spec.Roles[0].Name = "x"
		md.Spec.Roles[0].Replicas, md.Spec.Roles[0].ReplicaSize = 2, size

		second := *md.Spec.Roles[0].DeepCopy()
		second.Name, second.Replicas, second.ReplicaSize = sibling, 1, 1

		md.Spec.Roles = append(md.Spec.Roles, second)

		return md
	}

	t.Run("a_sibling_named_like_a_derived_instance_service_is_refused", func(t *testing.T) {
		_, err := r.ValidateCreate(context.Background(), build("x-r0", 1))
		require.NoError(t, err,
			"at one member per instance no headless Service is rendered, so the name is claimed once")

		_, err = r.ValidateCreate(context.Background(), build("x-r0", 2))
		require.Error(t, err)

		got := err.Error()
		assert.True(t, errsContain(got, "qwen-72b-x-r0"),
			"the message quotes the name both would carry, or nobody can tell what collides: %s", got)
		assert.True(t, errsContain(got, "spec.roles[1].name"),
			"the refusal belongs to the role that can be renamed, which is the one declared second: %s", got)
	})

	t.Run("an_unrelated_sibling_is_accepted_at_either_size", func(t *testing.T) {
		for _, size := range []int32{1, 2} {
			_, err := r.ValidateCreate(context.Background(), build("y", size))
			require.NoErrorf(t, err, "a sibling named y collides with nothing at size %d", size)
		}
	})
}

// TestModelDeploymentWebhook_ValidateUpdateAllowsSizeAndReplicas holds the two scaling fields
// against the same object, in one test.
//
// THE PAIR IS THE POINT, NOT EITHER HALF. Both fields are editable, and the two edits mean
// different things: replicas adds or removes whole instances and disturbs nothing already
// serving, while a size edit replaces every instance of the role so the new group shape can be
// admitted. A rule refusing either would pass every other acceptance case in this file, and
// only running both against the same stored object pins the contract rather than an accident.
func TestModelDeploymentWebhook_ValidateUpdateAllowsSizeAndReplicas(t *testing.T) {
	r := newModelDeploymentWebhookWith([]ctrlcli.Object{servingInstanceType("h20-8x", 8)})

	stored := func() *workercore.ModelDeployment {
		md := modelDeploymentWithEveryField()
		for i := range md.Spec.Roles {
			md.Spec.Roles[i].Replicas, md.Spec.Roles[i].ReplicaSize = 1, 2
		}

		return md
	}

	t.Run("size_change_is_accepted", func(t *testing.T) {
		old := stored()
		md := old.DeepCopy()
		md.Spec.Roles[0].ReplicaSize = 3

		_, err := r.ValidateUpdate(context.Background(), old, md)
		assert.NoError(t, err,
			"the size edit replaces the role's replicas, which is what the contract allows")
	})

	t.Run("replicas_change_is_accepted", func(t *testing.T) {
		old := stored()
		md := old.DeepCopy()
		md.Spec.Roles[0].Replicas = 4

		_, err := r.ValidateUpdate(context.Background(), old, md)
		assert.NoError(t, err, "scaling a role is the edit this whole shape exists to allow")
	})
}

// TestModelDeploymentWebhook_ValidateUpdateAcceptsOrdinaryShapeEdits walks the transitions the
// mutable role contract names, each through the full update handler.
//
// THE TABLE IS THE CONTRACT, NOT A SAMPLE. Size crosses one in both directions; instanceType
// moves to a second pool; resources change count, drop to nothing, and take a mode the type
// offers; command makes every transition between the managed and take-over tiers. A case here
// that stops passing is a rule that started refusing an update the contract admits.
func TestModelDeploymentWebhook_ValidateUpdateAcceptsOrdinaryShapeEdits(t *testing.T) {
	cases := []struct {
		name  string
		old   func(*workercore.ModelDeployment)
		edit  func(*workercore.ModelDeployment)
		types func() []ctrlcli.Object
	}{
		{
			name: "size increase above one",
			edit: func(md *workercore.ModelDeployment) { md.Spec.Roles[0].ReplicaSize = 4 },
		},
		{
			name: "size decrease to one",
			old:  func(md *workercore.ModelDeployment) { md.Spec.Roles[0].ReplicaSize = 2 },
			edit: func(md *workercore.ModelDeployment) { md.Spec.Roles[0].ReplicaSize = 1 },
		},
		{
			name: "size decrease across one",
			old:  func(md *workercore.ModelDeployment) { md.Spec.Roles[0].ReplicaSize = 3 },
			edit: func(md *workercore.ModelDeployment) { md.Spec.Roles[0].ReplicaSize = 2 },
		},
		{
			name: "size increase across one",
			old:  func(md *workercore.ModelDeployment) { md.Spec.Roles[0].ReplicaSize = 1 },
			edit: func(md *workercore.ModelDeployment) { md.Spec.Roles[0].ReplicaSize = 2 },
		},
		{
			name: "instanceType moves to another pool",
			edit: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].AcceleratorType = "a100-8x"
			},
			types: func() []ctrlcli.Object {
				return []ctrlcli.Object{servingInstanceType("h20-8x", 8), servingInstanceType("a100-8x", 8)}
			},
		},
		{
			name: "resources change card count",
			edit: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Resources.Accelerator = resource.NewQuantity(2, resource.DecimalSI)
			},
		},
		{
			name: "resources omitted entirely",
			edit: func(md *workercore.ModelDeployment) { md.Spec.Roles[0].Resources = nil },
		},
		{
			name: "resources take the slicing mode the type offers",
			old: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Resources = nil
			},
			edit: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator:                       resource.NewQuantity(1, resource.DecimalSI),
					AcceleratorSlicedMemoryPercentage: 50,
				}
			},
			types: func() []ctrlcli.Object {
				return []ctrlcli.Object{servingInstanceType("h20-8x", 8, offeringLogicalSlices)}
			},
		},
		{
			name: "managed role takes over its command line",
			old: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Command = nil
			},
			edit: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Command = []string{"vllm", "serve", "Qwen/Qwen2.5-72B-Instruct", "--port", "8000"}
			},
		},
		{
			name: "take-over role returns to managed",
			old: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Command = []string{"/bin/serve"}
			},
			edit: func(md *workercore.ModelDeployment) { md.Spec.Roles[0].Command = nil },
		},
		{
			name: "take-over role replaces its command line",
			edit: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Command = []string{"/bin/serve", "--else"}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var live []ctrlcli.Object
			if tc.types != nil {
				live = tc.types()
			} else {
				live = []ctrlcli.Object{servingInstanceType("h20-8x", 8)}
			}
			r := newModelDeploymentWebhookWith(live)

			old := modelDeploymentWithEveryField()
			if tc.old != nil {
				tc.old(old)
			}
			r.Default(context.Background(), old)

			md := old.DeepCopy()
			tc.edit(md)

			_, err := r.ValidateUpdate(context.Background(), old, md)
			assert.NoErrorf(t, err, "an ordinary shape edit is admitted: %s", tc.name)
		})
	}
}

// TestModelDeploymentWebhook_ValidateUpdateStillRefusesInvalidShapeEdits pins that mutability did
// not relax the rules that judge WHAT a shape edit asks for. Each edit is exactly one refusal on
// its own path; a case passing for any other reason would say nothing about this contract.
func TestModelDeploymentWebhook_ValidateUpdateStillRefusesInvalidShapeEdits(t *testing.T) {
	cases := []struct {
		name     string
		old      func(*workercore.ModelDeployment)
		edit     func(*workercore.ModelDeployment)
		types    func() []ctrlcli.Object
		refuse   string
		contains string
	}{
		{
			name: "a slice the new card count names on a type that offers none",
			old:  func(md *workercore.ModelDeployment) { md.Spec.Roles[0].Resources = nil },
			edit: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator:                       resource.NewQuantity(1, resource.DecimalSI),
					AcceleratorSlicedMemoryPercentage: 50,
				}
			},
			refuse:   "spec.roles[0].resources",
			contains: "does not offer logical slicing",
		},
		{
			name: "a whole-card request over the new pool's ceiling",
			edit: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Resources.Accelerator = resource.NewQuantity(16, resource.DecimalSI)
			},
			refuse:   "spec.roles[0].resources.accelerator",
			contains: "at most 8 whole accelerator(s)",
		},
		{
			name: "a size edit that makes member names impossible",
			old: func(md *workercore.ModelDeployment) {
				md.Name = "deploymentaaaaaaaaaaaaaaaaaaaaaaaaaaaaax"
				md.Spec.Roles[0].Name = "roleaaaaaaaaaaaaay" // 40 + 1 + 17 = 58; r0-m8 = 63, r0-m10 = 65
				md.Spec.Roles[0].ReplicaSize = 9
			},
			edit:     func(md *workercore.ModelDeployment) { md.Spec.Roles[0].ReplicaSize = 11 },
			refuse:   "spec.roles[0]",
			contains: "cannot be a hostname",
		},
		{
			name: "an explicit zero card on a type another role shares",
			old: func(md *workercore.ModelDeployment) {
				md.Spec.Roles = append(md.Spec.Roles, role(func(r *workercore.ModelDeploymentRole) {
					r.Name = "cpu-sidecar"
					r.Resources = &workercore.ModelDeploymentRoleResources{
						Accelerator: resource.NewQuantity(1, resource.DecimalSI),
					}
				}))
			},
			edit: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(0, resource.DecimalSI),
				}
			},
			refuse:   "spec.roles[0].resources.accelerator",
			contains: "must be greater than zero",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			live := []ctrlcli.Object{servingInstanceType("h20-8x", 8)}
			if tc.types != nil {
				live = tc.types()
			}
			r := newModelDeploymentWebhookWith(live)

			old := modelDeploymentWithEveryField()
			if tc.old != nil {
				tc.old(old)
			}
			r.Default(context.Background(), old)

			md := old.DeepCopy()
			tc.edit(md)

			_, err := r.ValidateUpdate(context.Background(), old, md)
			require.Error(t, err, "the shape the edit names is invalid and must be refused")

			got := err.Error()
			assert.True(t, errsContain(got, tc.refuse), got)
			assert.True(t, errsContain(got, tc.contains), got)
		})
	}
}

// TestModelDeploymentWebhook_ValidateUpdateRechecksInterfaceRequests pins the two directions of
// the dependency rule. Adding an interface request is judged against the fabric the deployment
// actually renders, even though the router and the transfer settings did not move; an edit that
// touches none of the inputs is still admitted when the fabric behind the object has drifted.
func TestModelDeploymentWebhook_ValidateUpdateRechecksInterfaceRequests(t *testing.T) {
	build := func(store string) ([]ctrlcli.Object, *workercore.ModelDeployment) {
		objs := kvCacheFixture()
		backend := objs[2].(*workercore.KVCacheBackend)
		backend.Spec.Transport.Protocol = store
		objs = append(objs, servingInstanceType("h20-8x", 8))
		md := modelDeploymentWithEveryField()
		// A role that took over its command line renders no managed leg, so its interface request
		// is refused for that reason before the store is ever read. The request under test is
		// judged against the fabric, so the role under test stays managed.
		md.Spec.Roles[0].Command = nil
		md.Spec.KVCache.PoolRef.Name = "chat"
		return objs, md
	}

	t.Run("a new request is judged against the leg that renders", func(t *testing.T) {
		objs, old := build("TCP")
		// An unrouted Prefill role is not a standalone single-Pod Server, so a TCP store cannot
		// justify its positive interface request.
		old.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindPrefill
		r := newModelDeploymentWebhookWith(objs)

		md := old.DeepCopy()
		md.Spec.Roles[0].Resources.Interface = ptr.To(resource.MustParse("1"))

		_, err := r.ValidateUpdate(context.Background(), old, md)
		require.Error(t, err,
			"the request names no interface a TCP store or a managed leg can use")
		assert.True(t, errsContain(err.Error(), "no effective RDMA or EFA"), err.Error())
		assert.True(t, errsContain(err.Error(), "spec.roles[0].resources.interface"), err.Error())
	})

	t.Run("the same request is admitted when the fabric backs it", func(t *testing.T) {
		objs, old := build("RDMA")
		r := newModelDeploymentWebhookWith(objs)

		md := old.DeepCopy()
		md.Spec.Roles[0].Resources.Interface = ptr.To(resource.MustParse("1"))

		_, err := r.ValidateUpdate(context.Background(), old, md)
		assert.NoError(t, err, "an RDMA store is an effective leg for the request")
	})

	t.Run("an unchanged input is not refused for a drifted fabric", func(t *testing.T) {
		objs, old := build("RDMA")
		r := newModelDeploymentWebhookWith(objs)
		if _, err := r.ValidateCreate(context.Background(), old); err != nil {
			t.Fatalf("the stored object was valid at creation: %s", err)
		}

		// The pool's transport is a fact about the cluster, not the object: the store now offers
		// TCP, which the stored interface request can no longer use. The object did not change.
		drifted := kvCacheFixture()
		drifted[2].(*workercore.KVCacheBackend).Spec.Transport.Protocol = "TCP"
		drifted = append(drifted, servingInstanceType("h20-8x", 8))
		r = newModelDeploymentWebhookWith(drifted)

		md := old.DeepCopy()
		_, err := r.ValidateUpdate(context.Background(), old, md)
		assert.NoError(t, err,
			"an edit that touches none of the interface inputs is admitted; repairing the pool is the remedy")
	})

	t.Run("a request count untouched by a card edit keeps the drift escape", func(t *testing.T) {
		objs, old := build("RDMA")
		old.Spec.Roles[0].Resources.Interface = ptr.To(resource.MustParse("1"))
		r := newModelDeploymentWebhookWith(objs)
		if _, err := r.ValidateCreate(context.Background(), old); err != nil {
			t.Fatalf("the stored object was valid at creation: %s", err)
		}

		drifted := kvCacheFixture()
		drifted[2].(*workercore.KVCacheBackend).Spec.Transport.Protocol = "TCP"
		drifted = append(drifted, servingInstanceType("h20-8x", 8))
		r = newModelDeploymentWebhookWith(drifted)

		// The card count moves; the interface request does not. The interface rule reads the
		// request, so raising the accelerator is not judged against the drifted fabric.
		md := old.DeepCopy()
		md.Spec.Roles[0].Resources.Accelerator = resource.NewQuantity(2, resource.DecimalSI)
		_, err := r.ValidateUpdate(context.Background(), old, md)
		assert.NoError(t, err,
			"the interface input did not move, so the drifted fabric is not re-judged")
	})

	t.Run("router tuning that leaves the leg named keeps the drift escape", func(t *testing.T) {
		objs, old := build("RDMA")
		old.Spec.Roles[0].Resources.Interface = ptr.To(resource.MustParse("1"))
		// A routed role must name its serving port TCP; the fixture's port carries no protocol.
		old.Spec.Roles[0].Ports = []workercore.ModelDeploymentPort{{Port: 8000, Protocol: "TCP"}}
		old.Spec.Router = &workercore.ModelDeploymentRouter{
			Name:      workercore.ModelDeploymentRouterLLMD,
			ExtraArgs: []string{"--log-level=info"},
		}
		r := newModelDeploymentWebhookWith(objs)
		if _, err := r.ValidateCreate(context.Background(), old); err != nil {
			t.Fatalf("the stored object was valid at creation: %s", err)
		}

		drifted := kvCacheFixture()
		drifted[2].(*workercore.KVCacheBackend).Spec.Transport.Protocol = "TCP"
		drifted = append(drifted, servingInstanceType("h20-8x", 8))
		r = newModelDeploymentWebhookWith(drifted)

		// The leg is decided by the router's presence and name, not by how it is tuned, so an
		// extraArgs change re-judges nothing.
		md := old.DeepCopy()
		md.Spec.Router.ExtraArgs = []string{"--log-level=debug"}
		_, err := r.ValidateUpdate(context.Background(), old, md)
		assert.NoError(t, err,
			"router parameter tuning moves no interface input, so the drifted fabric is not re-judged")
	})
}

// TestModelDeploymentWebhook_ValidateUpdateRechecksPoolTransportAfterInstanceTypeMove pins the
// pool-transport recheck an editable instanceType makes reachable. The rule reads each role's
// manufacturer through its InstanceType, so moving a role onto hardware whose engine transport
// cannot read the bound pool's blocks is refused, while a move within the same manufacturer is
// admitted with the binding unchanged.
func TestModelDeploymentWebhook_ValidateUpdateRechecksPoolTransportAfterInstanceTypeMove(t *testing.T) {
	typeFixture := func(name, manufacturer string) ctrlcli.Object {
		return servingInstanceType(name, 8, func(it *worker.InstanceType) {
			it.Status.Detail.Manufacturer = manufacturer
		})
	}
	live := func(first, second string) []ctrlcli.Object {
		objs := kvCacheFixture()
		backend := objs[2].(*workercore.KVCacheBackend)
		backend.Spec.Connection.Managed = &workercore.KVCacheBackendManaged{Members: []workercore.KVCacheBackendMember{
			{NodeSelector: map[string]string{"cache": "dram"}, Medium: "DRAM", CapacityPerMember: resource.MustParse("64Gi")},
			{
				NodeSelector: map[string]string{"cache": "vram"}, Medium: "VRAM", CapacityPerMember: resource.MustParse("16Gi"),
				Transport: &workercore.KVCacheBackendMemberTransport{Protocol: "CANN"},
			},
		}}
		objs = append(objs, typeFixture(first, nodefeature.ManufacturerAscend))
		if second != "" {
			objs = append(objs, typeFixture(second, nodefeature.ManufacturerNVIDIA))
		}

		return objs
	}

	stored := func(name string) *workercore.ModelDeployment {
		md := modelDeployment(workercore.ModelDeploymentEngineVLLM)
		md.Spec.KVCache.PoolRef.Name = "chat"
		md.Spec.Roles[0].AcceleratorType = name

		return md
	}

	t.Run("a move across manufacturers is judged against the bound pool", func(t *testing.T) {
		old := stored("ascend-type")
		r := newModelDeploymentWebhookWith(live("ascend-type", "nvidia-type"))
		if _, err := r.ValidateCreate(context.Background(), old); err != nil {
			t.Fatalf("the stored object was valid at creation: %s", err)
		}

		md := old.DeepCopy()
		md.Spec.Roles[0].AcceleratorType = "nvidia-type"

		_, err := r.ValidateUpdate(context.Background(), old, md)
		require.Error(t, err, "the mixed pool cannot serve the NVIDIA half of this binding")
		assert.True(t, errsContain(err.Error(), "spec.kvCache.poolRef.name"), err.Error())
	})

	t.Run("a move within one manufacturer is admitted", func(t *testing.T) {
		old := stored("ascend-type")
		objs := live("ascend-type", "")
		objs = append(objs, typeFixture("ascend-type-2", nodefeature.ManufacturerAscend))
		r := newModelDeploymentWebhookWith(objs)

		md := old.DeepCopy()
		md.Spec.Roles[0].AcceleratorType = "ascend-type-2"

		_, err := r.ValidateUpdate(context.Background(), old, md)
		assert.NoError(t, err, "the constrained engine still reads every offered protocol")
	})
}

// TestModelDeploymentWebhook_InterfaceRecheckJudgesOnlyTheMovedRoles pins the per-role scope of
// the interface recheck on a two-role object: a role whose own inputs did not move keeps the
// escape hatch its stored verdict provides when the fabric drifts, a role whose inputs did move
// is judged, and a shared router or transfer move rejudges every requesting role.
func TestModelDeploymentWebhook_InterfaceRecheckJudgesOnlyTheMovedRoles(t *testing.T) {
	// build stores a two-role object whose server role requests an interface against an RDMA
	// fabric, and drifted swaps the webhook's cluster for one whose store drifted to TCP.
	build := func(t *testing.T) (*ModelDeploymentWebhook, *workercore.ModelDeployment) {
		t.Helper()
		objs := kvCacheFixture()
		objs[2].(*workercore.KVCacheBackend).Spec.Transport.Protocol = "RDMA"
		objs = append(objs, servingInstanceType("h20-8x", 8))
		md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "server"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
					Interface:   ptr.To(resource.MustParse("1")),
				}
			}),
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "worker"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
				}
			}),
		)
		md.Spec.KVCache.PoolRef.Name = "chat"
		r := newModelDeploymentWebhookWith(objs)
		if _, err := r.ValidateCreate(context.Background(), md); err != nil {
			t.Fatalf("the stored object was valid at creation: %s", err)
		}

		drifted := kvCacheFixture()
		drifted[2].(*workercore.KVCacheBackend).Spec.Transport.Protocol = "TCP"
		drifted = append(drifted, servingInstanceType("h20-8x", 8))

		return newModelDeploymentWebhookWith(drifted), md
	}

	t.Run("a sibling's command edit does not rejudge an unchanged request", func(t *testing.T) {
		r, old := build(t)

		md := old.DeepCopy()
		md.Spec.Roles[1].Command = []string{"/bin/serve"}

		_, err := r.ValidateUpdate(context.Background(), old, md)
		assert.NoError(t, err,
			"the worker role's interface inputs did not move, so the drifted fabric is not re-judged against the server role")
	})

	t.Run("the moved role's own request is judged against the drifted fabric", func(t *testing.T) {
		r, old := build(t)
		old.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindPrefill
		old.Spec.Roles[1].Kind = workercore.ModelDeploymentRoleKindDecode

		md := old.DeepCopy()
		md.Spec.Roles[1].Resources.Interface = ptr.To(resource.MustParse("1"))

		_, err := r.ValidateUpdate(context.Background(), old, md)
		require.Error(t, err, "the new request names no interface a TCP store can use")
		assert.True(t, errsContain(err.Error(), "spec.roles[1].resources.interface"), err.Error())
		assert.True(t, errsContain(err.Error(), "no effective RDMA or EFA"), err.Error())
	})

	t.Run("the requesting role's command edit rejudges its own request", func(t *testing.T) {
		r, old := build(t)
		// Adding a take-over command on a Server role keeps standalone RDMA eligibility.
		md := old.DeepCopy()
		md.Spec.Roles[0].Command = []string{"/bin/serve"}
		_, err := r.ValidateUpdate(context.Background(), old, md)
		require.NoError(t, err, "a takeover command on a non-Encode role is allowed to request interfaces")

		// Removing a take-over command on an unrouted Prefill role against a drifted TCP fabric
		// rejudges and rejects.
		oldTakeOver := old.DeepCopy()
		oldTakeOver.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindPrefill
		oldTakeOver.Spec.Roles[1].Kind = workercore.ModelDeploymentRoleKindDecode
		oldTakeOver.Spec.Roles[0].Command = []string{"/bin/serve"}
		dropTakeOver := oldTakeOver.DeepCopy()
		dropTakeOver.Spec.Roles[0].Command = nil
		_, err = r.ValidateUpdate(context.Background(), oldTakeOver, dropTakeOver)
		require.Error(t, err, "dropping command on an unrouted Prefill role rejudges against the drifted TCP store")
		assert.True(t, errsContain(err.Error(), "spec.roles[0].resources.interface"), err.Error())
	})

	t.Run("a shared transfer move rejudges every requesting role", func(t *testing.T) {
		md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "prefill"
				r.Kind = workercore.ModelDeploymentRoleKindPrefill
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Interface: ptr.To(resource.MustParse("1")),
				}
			}),
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "decode"
				r.Kind = workercore.ModelDeploymentRoleKindDecode
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Interface: ptr.To(resource.MustParse("1")),
				}
			}),
		)
		md.Spec.KVCache = nil
		md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
		r := newModelDeploymentWebhookWith([]ctrlcli.Object{servingInstanceType("h20-8x", 8)})
		if _, err := r.ValidateCreate(context.Background(), md); err != nil {
			t.Fatalf("the stored object was valid at creation: %s", err)
		}

		newer := md.DeepCopy()
		newer.Spec.Roles[1].Resources = nil

		_, err := r.ValidateUpdate(context.Background(), md, newer)
		require.Error(t, err, "the pair-level interface condition is shared, so the unchanged prefill is rejudged")
		assert.True(t, errsContain(err.Error(), "spec.roles[0].resources.interface"), err.Error())
	})

	t.Run("a router that renders no direct leg keeps the drift escape", func(t *testing.T) {
		r, old := build(t)

		md := old.DeepCopy()
		md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterVLLM}

		// The leg the rule rejudges on a shared edit is the one the production helper renders,
		// and for plain Server roles it is empty on both sides of the edit: a router fronts no
		// pair here, so the edit moves no effective direct input.
		assert.Empty(t, workerctrl.ModelDeploymentDirectInterfaceProtocol(old, &old.Spec.Roles[0],
			nodefeature.ManufacturerNVIDIA, "", false, false))
		assert.Empty(t, workerctrl.ModelDeploymentDirectInterfaceProtocol(md, &md.Spec.Roles[0],
			nodefeature.ManufacturerNVIDIA, "", false, false))

		_, err := r.ValidateUpdate(context.Background(), old, md)
		assert.NoError(t, err,
			"the added router cannot create a direct leg, so the drifted fabric is not re-judged")
	})

	t.Run("a transfer declaration no pair renders keeps the drift escape", func(t *testing.T) {
		objs := kvCacheFixture()
		objs[2].(*workercore.KVCacheBackend).Spec.Transport.Protocol = "RDMA"
		objs = append(objs, servingInstanceType("h20-8x", 8))
		md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "server"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
					Interface:   ptr.To(resource.MustParse("1")),
				}
			}),
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "worker"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
				}
			}),
		)
		md.Spec.KVCache.PoolRef.Name = "chat"
		md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: workercore.ModelDeploymentKVTransferBackendNIXL}
		r := newModelDeploymentWebhookWith(objs)
		if _, err := r.ValidateCreate(context.Background(), md); err != nil {
			t.Fatalf("the stored object was valid at creation: %s", err)
		}

		drifted := kvCacheFixture()
		drifted[2].(*workercore.KVCacheBackend).Spec.Transport.Protocol = "TCP"
		drifted = append(drifted, servingInstanceType("h20-8x", 8))
		r = newModelDeploymentWebhookWith(drifted)

		newer := md.DeepCopy()
		newer.Spec.KVTransfer.Backend = workercore.ModelDeploymentKVTransferBackendMooncake

		// Without a pair the declaration renders no leg on either side, so the backend the
		// object carries is inert for this role and the drifted fabric is not re-judged.
		assert.Empty(t, workerctrl.ModelDeploymentDirectInterfaceProtocol(md, &md.Spec.Roles[0],
			nodefeature.ManufacturerNVIDIA, "", false, false))
		assert.Empty(t, workerctrl.ModelDeploymentDirectInterfaceProtocol(newer, &newer.Spec.Roles[0],
			nodefeature.ManufacturerNVIDIA, "", false, false))

		_, err := r.ValidateUpdate(context.Background(), md, newer)
		assert.NoError(t, err,
			"the transfer declaration renders no leg, so the drifted fabric is not re-judged")
	})

	t.Run("a transfer edit a pair cannot render keeps the Ascend escape", func(t *testing.T) {
		ascend := func(name string) ctrlcli.Object {
			return servingInstanceType(name, 8, func(it *worker.InstanceType) {
				it.Status.Detail.Manufacturer = nodefeature.ManufacturerAscend
			})
		}
		objs := kvCacheFixture()
		objs[2].(*workercore.KVCacheBackend).Spec.Transport.Protocol = "RDMA"
		objs = append(objs, ascend("ascend-type"))
		md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "prefill"
				r.Kind = workercore.ModelDeploymentRoleKindPrefill
				r.AcceleratorType = "ascend-type"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
					Interface:   ptr.To(resource.MustParse("1")),
				}
			}),
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "decode"
				r.Kind = workercore.ModelDeploymentRoleKindDecode
				r.AcceleratorType = "ascend-type"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
					Interface:   ptr.To(resource.MustParse("1")),
				}
			}),
		)
		md.Spec.KVCache.PoolRef.Name = "chat"
		md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: workercore.ModelDeploymentKVTransferBackendHIXL}
		md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
		r := newModelDeploymentWebhookWith(objs)
		if _, err := r.ValidateCreate(context.Background(), md); err != nil {
			t.Fatalf("the stored object was valid at creation: %s", err)
		}

		drifted := kvCacheFixture()
		drifted[2].(*workercore.KVCacheBackend).Spec.Transport.Protocol = "TCP"
		drifted = append(drifted, ascend("ascend-type"))
		r = newModelDeploymentWebhookWith(drifted)

		newer := md.DeepCopy()
		newer.Spec.KVTransfer = nil

		// The helper renders no leg on Ascend whatever the routed pair declares, so the backend
		// edit moves no effective direct input for this role either.
		assert.Empty(t, workerctrl.ModelDeploymentDirectInterfaceProtocol(md, &md.Spec.Roles[0],
			nodefeature.ManufacturerAscend, "", false, false))
		assert.Empty(t, workerctrl.ModelDeploymentDirectInterfaceProtocol(newer, &newer.Spec.Roles[0],
			nodefeature.ManufacturerAscend, "", false, false))

		_, err := r.ValidateUpdate(context.Background(), md, newer)
		assert.NoError(t, err,
			"the Ascend pair renders no direct leg, so the drifted fabric is not re-judged")
	})
}

// TestModelDeploymentWebhook_PoolTransportRecheckJudgesOnlyTheMovedRole pins the per-role scope
// of the pool-transport recheck: moving one role onto another type of the same manufacturer is
// judged for that role alone, so an unchanged role is not refused because the bound pool drifted
// into a mix its engine cannot read.
func TestModelDeploymentWebhook_PoolTransportRecheckJudgesOnlyTheMovedRole(t *testing.T) {
	typeFixture := func(name, manufacturer string) ctrlcli.Object {
		return servingInstanceType(name, 8, func(it *worker.InstanceType) {
			it.Status.Detail.Manufacturer = manufacturer
		})
	}
	// live assembles the cluster the webhook reads; second adds the member group whose transport
	// turns the pool into a CANN/RDMA mix, which is the drift an unconstrained engine cannot serve.
	live := func(second string, types ...ctrlcli.Object) []ctrlcli.Object {
		objs := kvCacheFixture()
		backend := objs[2].(*workercore.KVCacheBackend)
		backend.Spec.Transport.Protocol = "CANN"
		if second != "" {
			backend.Spec.Connection.Managed = &workercore.KVCacheBackendManaged{Members: []workercore.KVCacheBackendMember{
				{NodeSelector: map[string]string{"cache": "dram"}, Medium: "DRAM", CapacityPerMember: resource.MustParse("64Gi")},
				{
					NodeSelector: map[string]string{"cache": "vram"}, Medium: "VRAM", CapacityPerMember: resource.MustParse("16Gi"),
					Transport: &workercore.KVCacheBackendMemberTransport{Protocol: second},
				},
			}}
		}
		return append(objs, types...)
	}
	stored := func() *workercore.ModelDeployment {
		md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "server"
				r.AcceleratorType = "nvidia-type"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
				}
			}),
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "worker"
				r.AcceleratorType = "ascend-type"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
				}
			}),
		)
		md.Spec.KVCache.PoolRef.Name = "chat"

		return md
	}
	build := func(t *testing.T, types ...ctrlcli.Object) (*ModelDeploymentWebhook, *workercore.ModelDeployment) {
		t.Helper()
		old := stored()
		r := newModelDeploymentWebhookWith(live("", types...))
		if _, err := r.ValidateCreate(context.Background(), old); err != nil {
			t.Fatalf("the stored object was valid at creation: %s", err)
		}

		return newModelDeploymentWebhookWith(live("RDMA", types...)), old
	}

	t.Run("an Ascend move spares the unchanged NVIDIA role", func(t *testing.T) {
		r, old := build(t,
			typeFixture("nvidia-type", nodefeature.ManufacturerNVIDIA),
			typeFixture("ascend-type", nodefeature.ManufacturerAscend),
			typeFixture("ascend-type-2", nodefeature.ManufacturerAscend),
		)

		md := old.DeepCopy()
		md.Spec.Roles[1].AcceleratorType = "ascend-type-2"

		_, err := r.ValidateUpdate(context.Background(), old, md)
		assert.NoError(t, err,
			"the NVIDIA role's type did not move, so the pool's drift into a mixed offering is not re-judged against it")
	})

	t.Run("the moved role is judged against the drifted pool", func(t *testing.T) {
		r, old := build(t,
			typeFixture("nvidia-type", nodefeature.ManufacturerNVIDIA),
			typeFixture("ascend-type", nodefeature.ManufacturerAscend),
			typeFixture("nvidia-type-2", nodefeature.ManufacturerNVIDIA),
		)

		md := old.DeepCopy()
		md.Spec.Roles[1].AcceleratorType = "nvidia-type-2"

		_, err := r.ValidateUpdate(context.Background(), old, md)
		require.Error(t, err, "the Ascend role moved onto an engine that cannot read a CANN/RDMA pool")
		assert.True(t, errsContain(err.Error(), "spec.kvCache.poolRef.name"), err.Error())
	})
}

// TestModelDeploymentWebhook_ValidateUpdateAllowsMetadataAndTheDeletionWindow covers the two edits
// that must keep working, including the one that releases the object.
func TestModelDeploymentWebhook_ValidateUpdateAllowsMetadataAndTheDeletionWindow(t *testing.T) {
	// The deletion subtest deliberately keeps NO live InstanceType: an absent type is exactly the
	// state that would strand the object if the rules reading it ran in that window, so the fixture
	// has to be able to express it. The metadata subtest gets its own handler with the type present.
	r := newModelDeploymentWebhookWith(nil)

	t.Run("metadata_only_edit", func(t *testing.T) {
		r := newModelDeploymentWebhookWith([]ctrlcli.Object{servingInstanceType("h20-8x", 8)})

		old := modelDeploymentWithEveryField()
		md := old.DeepCopy()
		md.Labels = map[string]string{"team": "a"}
		md.Annotations = map[string]string{"note": "scaled for the demo"}

		_, err := r.ValidateUpdate(context.Background(), old, md)
		assert.NoError(t, err, "this operator writes labels itself; freezing them would break it")
	})

	t.Run("edit_during_deletion", func(t *testing.T) {
		old := modelDeploymentWithEveryField()
		old.DeletionTimestamp = ptr.To(meta.Now())
		old.Finalizers = []string{"worker.gpustack.ai/model-deployment"}
		md := old.DeepCopy()
		md.Finalizers = nil

		_, err := r.ValidateUpdate(context.Background(), old, md)
		assert.NoError(t, err, "a rule aimed at spec must not trap the edit that releases the object")
	})
}

// TestValidateRoleResourcesAgainstInstanceType covers the two rules that need the InstanceType.
//
// EACH CASE ASSERTS THE SET OF FIELD PATHS REFUSED, not that something was refused. The two rules
// answer about different fields, so an implementation running only one of them still refuses the
// case where both are violated — and a test asserting "an error came back" would call that a pass.
//
// THE INDEPENDENCE IS WHAT THE LAST THREE CASES ARE FOR. A request can satisfy the mode rule and
// break the ceiling, or the reverse, so each rule gets a case where the OTHER one is violated. A
// table whose acceptance cases all satisfied both rules at once would pass against an implementation
// that had only ever run one.
func TestValidateRoleResourcesAgainstAcceleratorType(t *testing.T) {
	plain := servingAcceleratorType("h20-8x", 8)
	sliceable := servingAcceleratorType("h20-8x", 8, func(at *worker.AcceleratorType) {
		at.Status.Detail.SlicedDetail.Logical.Count = 1
	})
	partitionable := servingAcceleratorType("h20-8x", 8, func(at *worker.AcceleratorType) {
		at.Status.Detail.SlicedDetail.Physical.Count = 1
		at.Status.Detail.SlicedDetail.Physical.Profiles = []workercore.AcceleratorSlicedPhysicalDetailProfile{
			{Name: "1g.10gb", Count: 1, MemoryMib: 10240},
			{Name: "2g.20gb", Count: 1, MemoryMib: 10240},
		}
	})
	// AN ALL-PARTITIONED POOL, WHOSE WHOLE-CARD CEILING IS ZERO. status.accelerator.onceMaxRequest
	// counts FREE UNPARTITIONED cards, so a pool that has carved all of its own reports none there
	// while its partitioned view serves requests all day. It is the only fixture on which the
	// whole-card ceiling and a valid partitioned request disagree, and without it an acceptance case
	// for one partitioned card passes whether or not the ceiling is applied to it.
	allPartitioned := servingAcceleratorType("h20-mig", 0, func(at *worker.AcceleratorType) {
		at.Status.Detail.SlicedDetail.Physical.Count = 1
		at.Status.Detail.SlicedDetail.Physical.Profiles = []workercore.AcceleratorSlicedPhysicalDetailProfile{
			{Name: "1g.10gb", Count: 1, MemoryMib: 10240},
		}
	})
	// A POOL WHOSE EVERY CARD IS HELD. The ceiling bounds what the pool can EVER serve; what is free
	// right now is the queue's question, and a deployment admitted here waits in it for a card.
	busy := servingAcceleratorType("h20-8x", 8, func(at *worker.AcceleratorType) {
		at.Status.Accelerator.OnceMaxRequest = *resource.NewQuantity(0, resource.DecimalSI)
		at.Status.Accelerator.Remaining = *resource.NewQuantity(0, resource.DecimalSI)
	})

	cards := func(n int64) *resource.Quantity { return resource.NewQuantity(n, resource.DecimalSI) }
	const (
		accelPath   = "spec.roles[0].resources.accelerator"
		slicePath   = "spec.roles[0].resources.acceleratorSlicedMemoryPercentage"
		profilePath = "spec.roles[0].resources.acceleratorPartitionedProfile"
	)

	cases := []struct {
		name    string
		accType *worker.AcceleratorType
		ress    *workercore.ModelDeploymentRoleResources
		// refuse is every field path the refusals must name, and nothing else.
		refuse []string
		// says is a phrase the refusal must carry, for the pairs of rules that answer on ONE field
		// path and are told apart only by what they say. A missing capability and a mistyped profile
		// both land on acceleratorPartitionedProfile, and a case asserting the path alone passes
		// whichever of the two the code happened to run.
		says string
		// aboutTheRequest lists the paths whose refusal is DELIBERATELY type-independent, and it is
		// an exemption from the type-naming assertion below rather than a relaxation of it.
		//
		// That assertion's reason is "the same request is correct against another type", and for the
		// single-card rule the premise is false: two cards at fifty percent each is wrong against
		// EVERY type, because a slice is a fraction of one card. Naming a type in such a message
		// sends the operator to inspect a pool that has nothing to do with the problem.
		aboutTheRequest []string
	}{
		{
			name: "whole_card_at_the_ceiling", accType: plain,
			ress: &workercore.ModelDeploymentRoleResources{Accelerator: cards(8)},
		},
		{
			name: "whole_card_over_the_ceiling", accType: plain,
			ress:   &workercore.ModelDeploymentRoleResources{Accelerator: cards(9)},
			refuse: []string{accelPath},
		},
		{
			name: "whole_card_on_a_saturated_pool", accType: busy,
			ress: &workercore.ModelDeploymentRoleResources{Accelerator: cards(8)},
		},
		{
			name: "whole_card_over_the_capacity_of_a_saturated_pool", accType: busy,
			ress:   &workercore.ModelDeploymentRoleResources{Accelerator: cards(9)},
			refuse: []string{accelPath},
			says:   "8",
		},
		{
			name: "sliced_on_a_type_that_offers_slicing", accType: sliceable,
			ress: &workercore.ModelDeploymentRoleResources{
				Accelerator: cards(1), AcceleratorSlicedMemoryPercentage: 50,
			},
		},
		{
			name: "sliced_on_a_type_that_offers_none", accType: plain,
			ress: &workercore.ModelDeploymentRoleResources{
				Accelerator: cards(1), AcceleratorSlicedMemoryPercentage: 50,
			},
			refuse: []string{slicePath},
		},
		{
			// The compute percentage alone is a slice request too; a rule reading only the memory
			// one would let this through.
			name: "sliced_by_cores_only_on_a_type_that_offers_none", accType: plain,
			ress: &workercore.ModelDeploymentRoleResources{
				Accelerator: cards(1), AcceleratorSlicedCoresPercentage: 50,
			},
			refuse: []string{slicePath},
		},
		{
			name: "partitioned_on_a_type_that_offers_none", accType: plain,
			ress: &workercore.ModelDeploymentRoleResources{
				Accelerator: cards(1), AcceleratorPartitionedProfile: "1g.10gb",
			},
			refuse: []string{profilePath},
			says:   "does not offer hardware partitioning",
		},
		{
			name: "partition_profile_in_the_inventory", accType: partitionable,
			ress: &workercore.ModelDeploymentRoleResources{
				Accelerator: cards(1), AcceleratorPartitionedProfile: "2g.20gb",
			},
		},
		{
			name: "partition_profile_outside_the_inventory", accType: partitionable,
			ress: &workercore.ModelDeploymentRoleResources{
				Accelerator: cards(1), AcceleratorPartitionedProfile: "7g.80gb",
			},
			refuse: []string{profilePath},
			says:   "does not offer this partition profile",
		},

		// The three that hold the two rules apart.
		{
			// A SLICED REQUEST IS BOUNDED BY BEING ONE CARD, NOT BY THE WHOLE-CARD CEILING. The
			// whole-card view counts free unpartitioned cards and reads zero on an all-partitioned
			// pool, so applying it here refused correct one-card requests while describing the type
			// rather than the request. What is wrong with nine cards at fifty percent is that a
			// slice is a fraction of ONE card, and that holds against every pool.
			name: "sliced_over_one_card", accType: sliceable,
			ress: &workercore.ModelDeploymentRoleResources{
				Accelerator: cards(9), AcceleratorSlicedMemoryPercentage: 50,
			},
			refuse:          []string{accelPath},
			says:            "must be exactly 1 for a sliced request",
			aboutTheRequest: []string{accelPath},
		},
		{
			// THE CASE THE OLD RULE REFUSED AND SHOULD NOT HAVE, and it needs the zero-ceiling pool to
			// say anything: on a pool with free whole cards the request clears the old ceiling too, so
			// an acceptance case there passes either way. One card against a profile this pool offers
			// is the ordinary partitioned request, and the count is the one this webhook's OWN
			// defaulting writes when the operator names none -- so the refusal it used to produce was
			// one nobody could avoid and nobody could act on.
			name: "partitioned_one_card_on_an_all_partitioned_pool", accType: allPartitioned,
			ress: &workercore.ModelDeploymentRoleResources{
				Accelerator: cards(1), AcceleratorPartitionedProfile: "1g.10gb",
			},
		},
		{
			// The same shape for a slice, so neither mode's acceptance rests on the other's.
			name: "sliced_one_card_is_accepted", accType: sliceable,
			ress: &workercore.ModelDeploymentRoleResources{
				Accelerator: cards(1), AcceleratorSlicedMemoryPercentage: 50,
			},
		},
		{
			// The same for a partition, which is one instance on one card.
			name: "partitioned_over_one_card", accType: partitionable,
			ress: &workercore.ModelDeploymentRoleResources{
				Accelerator: cards(2), AcceleratorPartitionedProfile: "2g.20gb",
			},
			refuse:          []string{accelPath},
			says:            "must be exactly 1 for a partitioned request",
			aboutTheRequest: []string{accelPath},
		},
		{
			// TWO INDEPENDENT FAULTS AND BOTH ARE REPORTED: the pool offers no slicing, and four
			// cards at fifty percent each describes nothing a scheduler can place. An operator who
			// saw only the first would fix the type and be refused again.
			name: "unoffered_mode_and_over_one_card", accType: plain,
			ress: &workercore.ModelDeploymentRoleResources{
				Accelerator: cards(4), AcceleratorSlicedMemoryPercentage: 50,
			},
			refuse:          []string{slicePath, accelPath},
			aboutTheRequest: []string{accelPath},
		},
		{
			name: "unoffered_mode_far_over_one_card", accType: plain,
			ress: &workercore.ModelDeploymentRoleResources{
				Accelerator: cards(9), AcceleratorSlicedMemoryPercentage: 50,
			},
			refuse:          []string{slicePath, accelPath},
			aboutTheRequest: []string{accelPath},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs := validateRoleResourcesAgainstAcceleratorType(
				tc.accType, tc.ress, field.NewPath("spec", "roles").Index(0).Child("resources"),
			)

			got := make([]string, 0, len(errs))
			joined := ""
			for _, e := range errs {
				got = append(got, e.Field)
				joined += e.Error() + "\n"
				if slices.Contains(tc.aboutTheRequest, e.Field) {
					assert.NotContains(t, e.Error(), tc.accType.Name,
						"this refusal is about the request and holds against every type; naming one "+
							"sends the operator to inspect a pool that is not the problem")

					continue
				}
				assert.Contains(t, e.Error(), tc.accType.Name,
					"the field alone does not locate the problem: the same request is correct against another type")
			}
			assert.ElementsMatch(t, tc.refuse, got)
			if tc.says != "" {
				assert.Contains(t, joined, tc.says,
					"two rules answer on this path and only the wording tells the reader which one fired")
			}
		})
	}
}

// TestValidateRoleResourcesAgainstAcceleratorType_TheCeilingIsInTheMessage pins the number, not only
// the refusal. "Exceeds the maximum" says the request was wrong; the ceiling says what would be
// right, and without it the next attempt is a guess.
func TestValidateRoleResourcesAgainstAcceleratorType_TheCeilingIsInTheMessage(t *testing.T) {
	errs := validateRoleResourcesAgainstAcceleratorType(
		servingAcceleratorType("h20-8x", 8),
		&workercore.ModelDeploymentRoleResources{Accelerator: resource.NewQuantity(9, resource.DecimalSI)},
		field.NewPath("spec", "roles").Index(0).Child("resources"),
	)

	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), "8", "the refusal carries the ceiling the request has to fit")
}

// TestModelDeploymentWebhook_ValidateRefusesAModeTheTypeDoesNotOffer drives the rule through the
// handler, so the read of the type and the wiring into the response are covered and not only the
// pure function.
func TestModelDeploymentWebhook_ValidateRefusesAModeTheTypeDoesNotOffer(t *testing.T) {
	r := newModelDeploymentWebhookWith([]ctrlcli.Object{servingInstanceType("h20-8x", 8)})

	md := modelDeploymentWithEveryField()
	md.Spec.Roles[0].Resources.AcceleratorSlicedMemoryPercentage = 50

	_, err := r.ValidateCreate(context.Background(), md)
	require.Error(t, err)
	assert.True(t, errsContain(err.Error(), "does not offer logical slicing"), err.Error())
	assert.True(t, errsContain(err.Error(), "h20-8x"), err.Error())
}

// TestModelDeploymentWebhook_ValidateTreatsAnUncomputedDetailAsTransient is the case that fails an
// implementation reading an empty detail as "this type offers no modes".
//
// The distinction is the whole point: a permanent field error tells the user their mode is wrong,
// and the fix is to wait. The error type is therefore the assertion — a test checking only that the
// request was refused passes against the bug this case exists for.
func TestModelDeploymentWebhook_ValidateTreatsAnUncomputedDetailAsTransient(t *testing.T) {
	r := newModelDeploymentWebhookWith([]ctrlcli.Object{notSyncedInstanceType("h20-8x")})

	md := modelDeploymentWithEveryField()
	md.Spec.Roles[0].Resources.AcceleratorSlicedMemoryPercentage = 50

	_, err := r.ValidateCreate(context.Background(), md)
	require.Error(t, err)
	assert.True(t, kerrors.IsInternalError(err),
		"an empty detail is not-yet-synced, and the user's fix is to wait: %v", err)
	assert.False(t, kerrors.IsInvalid(err), "a permanent refusal here names a mode the type does offer")
}

// TestModelDeploymentWebhook_ValidateSkipsTheTypeRulesDuringDeletion pins the window that would
// otherwise deadlock: the rules reading the type refuse when the type is absent, so an object whose
// type went first could never clear its own finalizer.
func TestModelDeploymentWebhook_ValidateSkipsTheTypeRulesDuringDeletion(t *testing.T) {
	r := newModelDeploymentWebhookWith(nil)

	old := modelDeploymentWithEveryField()
	old.DeletionTimestamp = ptr.To(meta.Now())
	old.Finalizers = []string{"worker.gpustack.ai/model-deployment"}
	md := old.DeepCopy()
	md.Finalizers = nil

	_, err := r.ValidateUpdate(context.Background(), old, md)
	assert.NoError(t, err, "the type is gone, and refusing here is the deadlock this skip exists for")

	// The same absent type on an object that is NOT being deleted still refuses, so the skip is
	// bounded by the deletion timestamp rather than by the type being missing.
	live := modelDeploymentWithEveryField()
	_, err = r.ValidateCreate(context.Background(), live)
	assert.Error(t, err, "outside the deletion window an absent type is still refused")
}

// inAcceleratorGroup puts an InstanceType over a named accelerator population. Two types sharing one
// draw from the same cards however differently they are named.
func inAcceleratorGroup(group string) func(*worker.InstanceType) {
	return func(instType *worker.InstanceType) {
		instType.Spec.AcceleratorGroup = group
	}
}

// pdRole builds one role of a prefill/decode pair.
func pdRole(name string, kind workercore.ModelDeploymentRoleKind, instanceType string,
	ress *workercore.ModelDeploymentRoleResources,
) workercore.ModelDeploymentRole {
	return workercore.ModelDeploymentRole{
		Name: name, Kind: kind, Replicas: 1, AcceleratorType: instanceType, Resources: ress,
	}
}

// TestModelDeploymentWebhook_APairMayNotShareOneAccelerator covers when a shared accelerator is
// refused and when it is not.
//
// THE QUALIFIER IS WHAT THE TABLE IS FOR. A rule with none refuses every sliced pair and blocks the
// heterogeneous shape two instanceTypes exist to enable; a rule keyed on the type NAMES being
// different accepts two names over one accelerator group, which is precisely the case the rule was
// written to close. Only a table carrying both wrong predicates' counterexamples tells the three
// implementations apart.
func TestModelDeploymentWebhook_APairMayNotShareOneAccelerator(t *testing.T) {
	const (
		sharedGroup = "nvidia-h20"
		otherGroup  = "nvidia-a100"
	)

	sliced := func() *workercore.ModelDeploymentRoleResources {
		return &workercore.ModelDeploymentRoleResources{
			Accelerator:                       resource.NewQuantity(1, resource.DecimalSI),
			AcceleratorSlicedMemoryPercentage: 50,
		}
	}
	wholeCard := func() *workercore.ModelDeploymentRoleResources {
		return &workercore.ModelDeploymentRoleResources{
			Accelerator: resource.NewQuantity(1, resource.DecimalSI),
		}
	}
	partitioned := func() *workercore.ModelDeploymentRoleResources {
		return &workercore.ModelDeploymentRoleResources{
			Accelerator:                   resource.NewQuantity(1, resource.DecimalSI),
			AcceleratorPartitionedProfile: "1g.10gb",
		}
	}

	// Three types: two over ONE accelerator group under different names, and one over another.
	// The sibling is what makes "the names differ" an insufficient answer; the disjoint one is what
	// makes "refuse every sliced pair" an over-refusal.
	live := []ctrlcli.Object{
		servingInstanceType("h20-8x", 8, offeringLogicalSlices, inAcceleratorGroup(sharedGroup),
			offeringPartitionProfiles("1g.10gb")),
		servingInstanceType("h20-8x-mig", 8, offeringLogicalSlices, inAcceleratorGroup(sharedGroup),
			offeringPartitionProfiles("1g.10gb")),
		servingInstanceType("a100-8x", 8, offeringLogicalSlices, inAcceleratorGroup(otherGroup),
			offeringPartitionProfiles("1g.10gb")),
	}

	cases := []struct {
		name   string
		roles  []workercore.ModelDeploymentRole
		refuse bool
	}{
		{
			name: "pd_both_sliced", refuse: true,
			roles: []workercore.ModelDeploymentRole{
				pdRole("prefill", workercore.ModelDeploymentRoleKindPrefill, "h20-8x", sliced()),
				pdRole("decode", workercore.ModelDeploymentRoleKindDecode, "h20-8x", sliced()),
			},
		},
		{
			// EITHER PERCENTAGE ALONE IS A SLICE REQUEST. The defaulting half copies one into the
			// other, so a compute-only pair holds two fractions of a card exactly as a memory-only
			// pair does -- and a rule reading only the memory percentage lets it through.
			name: "pd_both_sliced_by_cores_only", refuse: true,
			roles: []workercore.ModelDeploymentRole{
				pdRole("prefill", workercore.ModelDeploymentRoleKindPrefill, "h20-8x",
					&workercore.ModelDeploymentRoleResources{
						Accelerator:                      resource.NewQuantity(1, resource.DecimalSI),
						AcceleratorSlicedCoresPercentage: 50,
					}),
				pdRole("decode", workercore.ModelDeploymentRoleKindDecode, "h20-8x",
					&workercore.ModelDeploymentRoleResources{
						Accelerator:                      resource.NewQuantity(1, resource.DecimalSI),
						AcceleratorSlicedCoresPercentage: 50,
					}),
			},
		},
		{
			// TWO NAMES, ONE POPULATION. A predicate comparing the instanceType names accepts this,
			// and the pair then lands as two views of one card -- the exact state the rule exists
			// to refuse.
			name: "pd_sliced_sibling_types", refuse: true,
			roles: []workercore.ModelDeploymentRole{
				pdRole("prefill", workercore.ModelDeploymentRoleKindPrefill, "h20-8x", sliced()),
				pdRole("decode", workercore.ModelDeploymentRoleKindDecode, "h20-8x-mig", sliced()),
			},
		},
		{
			// The shape the split exists to enable. A blanket refusal of every sliced pair fails
			// here, and this is the only case that catches that.
			name: "pd_sliced_disjoint_types",
			roles: []workercore.ModelDeploymentRole{
				pdRole("prefill", workercore.ModelDeploymentRoleKindPrefill, "h20-8x", sliced()),
				pdRole("decode", workercore.ModelDeploymentRoleKindDecode, "a100-8x", sliced()),
			},
		},
		{
			name: "pd_whole_cards",
			roles: []workercore.ModelDeploymentRole{
				pdRole("prefill", workercore.ModelDeploymentRoleKindPrefill, "h20-8x", wholeCard()),
				pdRole("decode", workercore.ModelDeploymentRoleKindDecode, "h20-8x", wholeCard()),
			},
		},
		{
			// Accepted EVEN ON ONE CARD: hardware partitions are isolated by the device, which is
			// the property this rule is about. A slice is not, and that is the whole difference.
			name: "pd_partitioned",
			roles: []workercore.ModelDeploymentRole{
				pdRole("prefill", workercore.ModelDeploymentRoleKindPrefill, "h20-8x", partitioned()),
				pdRole("decode", workercore.ModelDeploymentRoleKindDecode, "h20-8x", partitioned()),
			},
		},
		{
			// The rule is about a pair; a lone role sharing a card with itself is what a slice is for.
			name: "single_role_sliced",
			roles: []workercore.ModelDeploymentRole{
				pdRole("server", workercore.ModelDeploymentRoleKindServer, "h20-8x", sliced()),
			},
		},
		{
			// One half of the pair sliced and the other not: the two cannot contend for one card
			// through a slice, so the rule does not fire.
			name: "pd_only_prefill_sliced",
			roles: []workercore.ModelDeploymentRole{
				pdRole("prefill", workercore.ModelDeploymentRoleKindPrefill, "h20-8x", sliced()),
				pdRole("decode", workercore.ModelDeploymentRoleKindDecode, "h20-8x", wholeCard()),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newModelDeploymentWebhookWith(live)

			md := modelDeployment(workercore.ModelDeploymentEngineVLLM, tc.roles...)
			md.Spec.KVCache.Connector = "Mooncake"

			_, err := r.ValidateCreate(context.Background(), md)
			if !tc.refuse {
				assert.NoError(t, err)

				return
			}

			require.Error(t, err)
			for _, role := range tc.roles {
				assert.True(t, errsContain(err.Error(), role.Name),
					"the refusal names both roles, and %q is missing: %v", role.Name, err)
			}
			assert.True(t, errsContain(err.Error(), "logical slice"),
				"and names the field that makes them shareable: %v", err)
		})
	}
}

// TestModelDeploymentWebhook_ThePairRuleReadsEveryPair covers a deployment declaring more than one
// role of one kind.
//
// TWO PREFILL ROLES ARE NOW REFUSED BY THE KIND RULE, so this fixture trips two rules rather than
// one, and the pair rule is the one under test here. It is kept because the pair rule iterates every
// prefill against every decode and that loop is the defense that survives if the kind rule is ever
// relaxed -- a rule proven only on shapes another rule already excludes is a rule nobody has tested.
//
// THE ASSERTIONS THEREFORE NAME WHICH RULE REFUSED, rather than searching the whole aggregate. Both
// rules mention "prefill-shared", so an aggregate-wide substring check passes on the kind rule's
// message alone and would keep passing if the pair rule were deleted.
//
// THE FIXTURE IS BUILT SO THE LAST PAIR IS THE INNOCENT ONE. A rule keeping one role per kind ends up
// holding the prefiller declared last, which here sits on a disjoint accelerator group, and it then
// admits the violating pair declared before it -- two slices of one card handed to the two roles the
// split exists to separate. Ordering the roles the other way round would let that rule pass.
func TestModelDeploymentWebhook_ThePairRuleReadsEveryPair(t *testing.T) {
	const (
		sharedGroup = "nvidia-h20"
		otherGroup  = "nvidia-a100"
	)

	sliced := func() *workercore.ModelDeploymentRoleResources {
		return &workercore.ModelDeploymentRoleResources{
			Accelerator:                       resource.NewQuantity(1, resource.DecimalSI),
			AcceleratorSlicedMemoryPercentage: 50,
		}
	}

	live := []ctrlcli.Object{
		servingInstanceType("h20-8x", 8, offeringLogicalSlices, inAcceleratorGroup(sharedGroup)),
		servingInstanceType("a100-8x", 8, offeringLogicalSlices, inAcceleratorGroup(otherGroup)),
	}

	r := newModelDeploymentWebhookWith(live)

	md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		pdRole("prefill-shared", workercore.ModelDeploymentRoleKindPrefill, "h20-8x", sliced()),
		pdRole("prefill-disjoint", workercore.ModelDeploymentRoleKindPrefill, "a100-8x", sliced()),
		pdRole("decode", workercore.ModelDeploymentRoleKindDecode, "h20-8x", sliced()),
	)
	md.Spec.KVCache.Connector = "mooncake"

	_, err := r.ValidateCreate(context.Background(), md)
	require.Error(t, err, "the prefiller declared first shares one accelerator group with the decoder")

	// pairRefusal is the one refusal carrying the pair rule's own wording. Requiring it to exist is
	// what makes the assertions below about THIS rule: without it they would read the kind rule's
	// message, which names two of the same roles.
	var pairRefusal string
	for _, line := range strings.Split(err.Error(), "\n") {
		if errsContain(line, "both request a logical slice") {
			pairRefusal = line

			break
		}
	}
	require.NotEmpty(t, pairRefusal, "the pair rule refused as well as the kind rule: %v", err)

	assert.True(t, errsContain(pairRefusal, "prefill-shared"),
		"the refusal names the prefiller that can land on the decoder's card: %s", pairRefusal)
	assert.True(t, errsContain(pairRefusal, "decode"),
		"and the decoder it would share it with: %s", pairRefusal)
	assert.False(t, errsContain(pairRefusal, "prefill-disjoint"),
		"and not the prefiller on a disjoint group, which is a shape this rule exists to allow: %s",
		pairRefusal)
}

// TestModelDeploymentWebhook_AMissingTypeDoesNotHideTheRest covers how a named-but-absent
// InstanceType comes back.
//
// IT IS A FACT ABOUT THIS OBJECT'S FIELD, so it belongs with the other field errors rather than
// ending the pass. Returned bare it did two things: the response was a plain denial instead of an
// Invalid naming the path, and it SHORT-CIRCUITED -- one mistyped instanceType hid every other
// validation error on the object, so the operator fixed one thing per apply.
func TestModelDeploymentWebhook_AMissingTypeDoesNotHideTheRest(t *testing.T) {
	r := newModelDeploymentWebhookWith(nil)

	md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		role(func(role *workercore.ModelDeploymentRole) {
			role.Name, role.AcceleratorType = "server", "no-such-type"
			role.Resources = &workercore.ModelDeploymentRoleResources{
				Accelerator: resource.NewQuantity(1, resource.DecimalSI),
			}
		}),
	)
	// A SECOND, UNRELATED FAULT that is answerable from the object alone. Without it this case cannot
	// tell "the missing type was reported" from "the missing type was the only thing reported".
	md.Spec.Engine.Name = ""

	_, err := r.ValidateCreate(context.Background(), md)
	require.Error(t, err)

	assert.True(t, kerrors.IsInvalid(err),
		"a field that names a missing object is Invalid, not a bare denial: %v", err)
	assert.True(t, errsContain(err.Error(), "acceleratorType"),
		"the refusal names the field that names the missing type: %v", err)
	assert.True(t, errsContain(err.Error(), "engine"),
		"and it does not short-circuit: the object's other faults are reported in the same pass: %v", err)
}

// TestModelDeploymentWebhook_AnUnsetAcceleratorGroupIsUnknown covers what two blanks mean.
//
// AN UNSET GROUP IS UNKNOWN, NOT A GROUP TWO TYPES SHARE. The InstanceType webhook requires the
// field on an acceleratable type, so only objects that passed that rule carry it; two empty strings
// comparing equal refuses a pair on the strength of what NEITHER type says. That is the wrong way for
// this rule to be wrong -- it blocks the heterogeneous shape the split exists to enable, and the
// operator has nothing to edit, because instanceType is frozen.
func TestModelDeploymentWebhook_AnUnsetAcceleratorGroupIsUnknown(t *testing.T) {
	sliced := func() *workercore.ModelDeploymentRoleResources {
		return &workercore.ModelDeploymentRoleResources{
			Accelerator:                       resource.NewQuantity(1, resource.DecimalSI),
			AcceleratorSlicedMemoryPercentage: 50,
		}
	}

	// Neither type names a group, which is what an object stored before that rule existed looks like.
	live := []ctrlcli.Object{
		servingInstanceType("h20-8x", 8, offeringLogicalSlices),
		servingInstanceType("a100-8x", 8, offeringLogicalSlices),
	}

	r := newModelDeploymentWebhookWith(live)

	md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		pdRole("prefill", workercore.ModelDeploymentRoleKindPrefill, "h20-8x", sliced()),
		pdRole("decode", workercore.ModelDeploymentRoleKindDecode, "a100-8x", sliced()),
	)
	md.Spec.KVCache.Connector = "mooncake"

	_, err := r.ValidateCreate(context.Background(), md)
	assert.NoError(t, err,
		"two types that say nothing about their accelerator population do not thereby say they share one")
}

// withDerivedFromNode makes the derived-from-node setting read the given value for one case.
//
// IT WRITES THE SECRET INTO THE LOOPBACK CLIENT RATHER THAN REPLACING THE CLIENT. That holder is a
// varx.Once: TestMain configures it and every later Configure is silently a no-op, so a helper that
// tried to swap in a seeded fake would leave the setting reading exactly what it read before -- and
// the case asserting the "on" behavior would fail for a reason that has nothing to do with the rule.
// The key-scoped merge/remove mechanics live in settingtest.MergeDelegatedSettings.
func withDerivedFromNode(t *testing.T, on bool) {
	t.Helper()
	settingtest.MergeDelegatedSettings(t, map[string]string{"instance-type-derived-from-node": strconv.FormatBool(on)})
}

// TestModelDeploymentWebhook_SeveralInstanceTypesAreAcceptedInEitherMode covers what replaced the
// refusal of roles on several instance types while instance-type-derived-from-node is off.
//
// THE REFUSAL EXISTED BECAUSE NO QUEUE CARRIED THE JOINT CHECK IN THAT MODE, and every operator-owned
// queue now does, whoever authored its InstanceType. The setting-on row is the control: without it a
// handler that refused this shape for some other reason would fail both rows alike.
func TestModelDeploymentWebhook_SeveralInstanceTypesAreAcceptedInEitherMode(t *testing.T) {
	whole := func() *workercore.ModelDeploymentRoleResources {
		return &workercore.ModelDeploymentRoleResources{Accelerator: resource.NewQuantity(1, resource.DecimalSI)}
	}

	for _, derived := range []bool{true, false} {
		t.Run("derived_"+strconv.FormatBool(derived), func(t *testing.T) {
			withDerivedFromNode(t, derived)

			r := newModelDeploymentWebhookWith([]ctrlcli.Object{
				servingInstanceType("h20-8x", 8),
				servingInstanceType("a100-8x", 8),
			})

			md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
				pdRole("prefill", workercore.ModelDeploymentRoleKindPrefill, "h20-8x", whole()),
				pdRole("decode", workercore.ModelDeploymentRoleKindDecode, "a100-8x", whole()),
			)
			md.Spec.KVCache.Connector = "mooncake"

			_, err := r.ValidateCreate(context.Background(), md)
			assert.NoError(t, err, "every queue carries the joint check, so the set is gated in this mode too")
		})
	}
}

// TestValidateModelDeploymentRouter_EngineMatched pins the pairing table, both directions.
//
// THE REFUSAL AND THE ACCEPTANCE ARE ONE CASE because either alone is consistent with a rule that
// answers the wrong question: a refusal on its own passes for a handler that refuses the router
// value outright, and an acceptance on its own passes for one with no rule at all.
func TestValidateModelDeploymentRouter_EngineMatched(t *testing.T) {
	cases := []struct {
		name        string
		engine      string
		router      string
		wantMessage string
	}{
		{
			name:   "the picker takes vllm",
			engine: workercore.ModelDeploymentEngineVLLM,
			router: workercore.ModelDeploymentRouterLLMD,
		},
		{
			// Upstream carries a handshake connector and a metrics configuration for each engine,
			// which is what makes this one value admitted with both.
			name:   "the picker takes sglang too",
			engine: workercore.ModelDeploymentEngineSGLang,
			router: workercore.ModelDeploymentRouterLLMD,
		},
		{
			name:   "the vllm router takes its own engine",
			engine: workercore.ModelDeploymentEngineVLLM,
			router: workercore.ModelDeploymentRouterVLLM,
		},
		{
			name:        "the vllm router does not front another project's engine",
			engine:      workercore.ModelDeploymentEngineSGLang,
			router:      workercore.ModelDeploymentRouterVLLM,
			wantMessage: `router "vllm-router" does not front engine "SGLang"`,
		},
		{
			name:   "the gateway takes its own engine",
			engine: workercore.ModelDeploymentEngineSGLang,
			router: workercore.ModelDeploymentRouterSGLang,
		},
		{
			// The mirror of the row above it, which is what says the table is a match rather than a
			// list of routers that happen to be refused with one engine.
			name:        "the gateway does not front another project's engine",
			engine:      workercore.ModelDeploymentEngineVLLM,
			router:      workercore.ModelDeploymentRouterSGLang,
			wantMessage: `router "sglang-gateway" does not front engine "vLLM"`,
		},
		{
			name:   "sgl-router takes its own engine",
			engine: workercore.ModelDeploymentEngineSGLang,
			router: workercore.ModelDeploymentRouterSGL,
		},
		{
			name:        "sgl-router does not front vllm",
			engine:      workercore.ModelDeploymentEngineVLLM,
			router:      workercore.ModelDeploymentRouterSGL,
			wantMessage: `router "sgl-router" does not front engine "vLLM"`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			md := modelDeployment(c.engine)
			md.Spec.Router = &workercore.ModelDeploymentRouter{Name: c.router}

			errs := validateModelDeploymentRouter(md)
			if c.wantMessage == "" {
				for _, err := range errs {
					assert.NotContains(t, err.Error(), "does not front engine",
						"this pair is admitted, so the pairing rule must not be what answers")
				}

				return
			}
			require.NotEmpty(t, errs)
			assert.True(t, errsContain(errs.ToAggregate().Error(), c.wantMessage),
				"the refusal names both sides; got %q", errs.ToAggregate().Error())
		})
	}
}

// TestValidateModelDeploymentRouter_OwnedArgumentsArePerRouter is what keeps the catalog from being
// read as one list shared by every value.
//
// The two routers derive different flags, so the same argument is refused in front of one and
// accepted in front of the other. A case that only asserted the refusal would pass for a handler
// that refused the flag for every router, which would reject a name the other router has no
// opinion about.
func TestValidateModelDeploymentRouter_OwnedArgumentsArePerRouter(t *testing.T) {
	cases := []struct {
		name    string
		router  string
		arg     string
		refused bool
		engine  string
	}{
		{
			name: "a bind address the vllm router derives", router: workercore.ModelDeploymentRouterVLLM,
			arg: "--host=127.0.0.1", refused: true, engine: workercore.ModelDeploymentEngineVLLM,
		},
		{
			name: "the connector the vllm router derives", router: workercore.ModelDeploymentRouterVLLM,
			arg: "--kv-connector=nixl", refused: true, engine: workercore.ModelDeploymentEngineVLLM,
		},
		{
			name:   "the same bind address in front of the picker, which has no such flag",
			router: workercore.ModelDeploymentRouterLLMD, arg: "--host=127.0.0.1", refused: false,
			engine: workercore.ModelDeploymentEngineVLLM,
		},
		{
			name: "a flag neither derives", router: workercore.ModelDeploymentRouterVLLM,
			arg: "--log-level=debug", refused: false, engine: workercore.ModelDeploymentEngineVLLM,
		},
		{
			// The disaggregation switch is spelled per project, so each catalog owns its own
			// spelling and neither owns the other's. A shared list would refuse a flag the router
			// in front has no concept of, and let through the one it does.
			name: "the gateway's own disaggregation switch", router: workercore.ModelDeploymentRouterSGLang,
			arg: "--pd-disaggregation", refused: true, engine: workercore.ModelDeploymentEngineSGLang,
		},
		{
			name:   "the vllm router's spelling of it, in front of the gateway",
			router: workercore.ModelDeploymentRouterSGLang, arg: "--vllm-pd-disaggregation",
			refused: false, engine: workercore.ModelDeploymentEngineSGLang,
		},
		{
			// The gateway has no transfer-connector flag at all, so this names nothing it reads.
			name:   "the connector flag the gateway does not have",
			router: workercore.ModelDeploymentRouterSGLang, arg: "--kv-connector=mooncake",
			refused: false, engine: workercore.ModelDeploymentEngineSGLang,
		},
		{
			name: "the epd config the vllm router derives", router: workercore.ModelDeploymentRouterVLLM,
			arg: `--epd-config={"encoder_urls":[]}`, refused: true, engine: workercore.ModelDeploymentEngineVLLM,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			md := modelDeployment(c.engine)
			md.Spec.Router = &workercore.ModelDeploymentRouter{
				Name: c.router, ExtraArgs: []string{c.arg},
			}

			errs := validateModelDeploymentRouter(md)
			owned := false
			for _, err := range errs {
				if errsContain(err.Error(), "is set by the operator for router") {
					owned = true
				}
			}
			assert.Equal(t, c.refused, owned,
				"the catalog is keyed by router; got %v", errs)
		})
	}
}

// TestValidateModelDeploymentServiceNamesAreDistinct_RouterClaimsItsOwnName covers the collision the
// set did not enumerate: every router value renders its objects under `<deployment>-router`, which
// is exactly the name a role called "router" derives for itself.
func TestValidateModelDeploymentServiceNamesAreDistinct_RouterClaimsItsOwnName(t *testing.T) {
	withRouter := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		role(func(r *workercore.ModelDeploymentRole) { r.Name = "router" }))
	withRouter.Spec.Router = &workercore.ModelDeploymentRouter{
		Name: workercore.ModelDeploymentRouterLLMD,
	}

	errs := validateModelDeploymentServiceNamesAreDistinct(withRouter)
	require.NotEmpty(t, errs, "the role and the router derive one name")
	assert.True(t, errsContain(errs.ToAggregate().Error(), "the Service fronting the managed router"),
		"the refusal names what it collides with; got %q", errs.ToAggregate().Error())

	// The same role without a router is legal, which is what says the claim follows the router
	// rather than the role's name being reserved outright.
	withoutRouter := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		role(func(r *workercore.ModelDeploymentRole) { r.Name = "router" }))
	assert.Empty(t, validateModelDeploymentServiceNamesAreDistinct(withoutRouter),
		"nothing claims that name when no router is asked for")
}

// TestValidateModelDeploymentRouter_MetricsTableIsThePickersAlone pins the gate on both halves of
// the reason it exists.
//
// The table feeds one router's metrics extractor; the other two score on their own observations.
// The refusal it produces names the router from the RENDERER PACKAGE'S OWN CONSTANT rather than
// from the object, so a call left unconditional would tell a user who asked for the gateway that
// `llm-d-router` requires a metric — a router they never named. Asserting the message's absence is
// therefore the assertion, not merely that admission passed.
func TestValidateModelDeploymentRouter_MetricsTableIsThePickersAlone(t *testing.T) {
	// An engine the table has no row for, so the gate is the only thing that can decide the answer.
	const unknownEngine = "an-engine-with-no-metrics-row"

	t.Run("the picker is refused, naming itself", func(t *testing.T) {
		md := modelDeployment(unknownEngine)
		md.Spec.Router = &workercore.ModelDeploymentRouter{
			Name: workercore.ModelDeploymentRouterLLMD,
		}

		errs := validateModelDeploymentRouter(md)
		require.NotEmpty(t, errs)
		assert.True(t, errsContain(errs.ToAggregate().Error(), "required by router"),
			"the picker's precondition is what answers; got %q", errs.ToAggregate().Error())
	})

	for _, name := range []string{
		workercore.ModelDeploymentRouterVLLM,
		workercore.ModelDeploymentRouterSGLang,
		workercore.ModelDeploymentRouterSGL,
	} {
		t.Run("the "+name+" never reaches it", func(t *testing.T) {
			md := modelDeployment(unknownEngine)
			md.Spec.Router = &workercore.ModelDeploymentRouter{Name: name}

			for _, err := range validateModelDeploymentRouter(md) {
				assert.NotContains(t, err.Error(), "required by router",
					"this router reads no engine metrics, so its user must not be told another "+
						"router's requirement")
				assert.NotContains(t, err.Error(), workercore.ModelDeploymentRouterLLMD,
					"nothing may name a router the object did not")
			}
		})
	}
}

// TestValidateModelDeploymentRouter_ThresholdIsThePickersAlone pins the refusal and, in the same
// case, the acceptance it is a refusal relative to.
//
// The field is meaningful where a scheduler decides per request whether to split one; the other two
// routers have no such decision, so a value there would be legal to write and render nothing. The
// accepted rows are what keep this from passing for a handler that refuses the field outright, and
// the explicit zero is a row of its own because zero is a value upstream defines rather than an
// absent field spelled differently.
func TestValidateModelDeploymentRouter_ThresholdIsThePickersAlone(t *testing.T) {
	cases := []struct {
		name      string
		router    string
		engine    string
		threshold *int32
		refused   bool
	}{
		{
			name: "the picker takes it", router: workercore.ModelDeploymentRouterLLMD,
			engine: workercore.ModelDeploymentEngineVLLM, threshold: ptr.To(int32(8)),
		},
		{
			name:   "and takes an explicit zero, which disables splitting",
			router: workercore.ModelDeploymentRouterLLMD,
			engine: workercore.ModelDeploymentEngineVLLM, threshold: ptr.To(int32(0)),
		},
		{
			name: "the vllm router has no such decision", router: workercore.ModelDeploymentRouterVLLM,
			engine: workercore.ModelDeploymentEngineVLLM, threshold: ptr.To(int32(8)),
			refused: true,
		},
		{
			name: "nor does the gateway", router: workercore.ModelDeploymentRouterSGLang,
			engine: workercore.ModelDeploymentEngineSGLang, threshold: ptr.To(int32(8)),
			refused: true,
		},
		{
			name: "nor does sgl-router", router: workercore.ModelDeploymentRouterSGL,
			engine: workercore.ModelDeploymentEngineSGLang, threshold: ptr.To(int32(8)),
			refused: true,
		},
		{
			name: "an absent field is refused nowhere", router: workercore.ModelDeploymentRouterVLLM,
			engine: workercore.ModelDeploymentEngineVLLM,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			md := modelDeployment(c.engine)
			md.Spec.Router = &workercore.ModelDeploymentRouter{
				Name: c.router, DisaggregationThresholdTokens: c.threshold,
			}

			refused := false
			for _, err := range validateModelDeploymentRouter(md) {
				if errsContain(err.Error(), "has no prompt-token threshold to set") {
					refused = true
				}
			}
			assert.Equal(t, c.refused, refused)
		})
	}
}

// modelDeploymentFenceContext returns a context carrying an admission request from username.
//
// The fence reads the caller out of the request, because the API server records the service
// account a bound token belongs to and that is the only identity that cannot be forged by
// whoever holds a user's credentials.
func modelDeploymentFenceContext(username string) context.Context {
	return ctrladmission.NewContextWithRequest(context.Background(), ctrladmission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Update,
			UserInfo:  authn.UserInfo{Username: username},
		},
	})
}

// modelDeploymentFenceWebhook builds the handler with the identity of the operator and the
// scalers it can see.
func modelDeploymentFenceWebhook(scalers ...*workercore.ModelDeploymentScaler) *ModelDeploymentWebhook {
	builder := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme)
	for _, scaler := range scalers {
		builder = builder.WithObjects(scaler)
	}

	return &ModelDeploymentWebhook{
		APIReader:      builder.Build(),
		Namespace:      testFenceNamespace,
		ServiceAccount: testFenceServiceAccount,
	}
}

const (
	testFenceNamespace      = "gpustack-system"
	testFenceServiceAccount = "gpustack-operator-worker"
	testFenceUser           = "system:serviceaccount:team-a:a-user"
)

// testFenceOperatorUser is the identity the operator writes under.
func testFenceOperatorUser() string {
	return serviceaccount.MakeUsername(testFenceNamespace, testFenceServiceAccount)
}

// boundModelDeployment builds a deployment a scaler is bound to.
func boundModelDeployment() *workercore.ModelDeployment {
	md := modelDeployment(workercore.ModelDeploymentEngineVLLM)
	md.Annotations = map[string]string{
		workercore.ModelDeploymentScalerBindingAnnotationKey: `{"scalerName":"qwen-scaler",` +
			`"scalerUID":"uid-1","term":1}`,
	}

	return md
}

// TestModelDeploymentWebhookScalerFenceHoldsTheSingleWriterRule pins the rule that a bound
// deployment has one writer of its replica count.
//
// THE TWO SIDES ARE PINNED SEPARATELY, because they are different rules. A user may change
// everything about a bound deployment except the count and the two annotations that record who
// owns it, and the operator may write all of them.
func TestModelDeploymentWebhookScalerFenceHoldsTheSingleWriterRule(t *testing.T) {
	scaler := &workercore.ModelDeploymentScaler{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "qwen-scaler", UID: "uid-1"},
	}

	cases := []struct {
		name      string
		scalers   []*workercore.ModelDeploymentScaler
		operator  bool
		mutate    func(old, md *workercore.ModelDeployment)
		wantField string
	}{
		{
			name: "a user cannot change the replica count of a bound deployment",
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Replicas++
			},
			wantField: "spec.roles",
		},
		{
			name: "a user cannot rename a role of a bound deployment",
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Name = "renamed"
			},
			wantField: "spec.roles",
		},
		{
			name: "a user may change anything else about a bound deployment",
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Image = "vllm/vllm-openai:v0.26.0"
			},
		},
		{
			name: "a user may edit runtimeControl on a bound deployment",
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Spec.Roles[0].RuntimeControl = &workercore.ModelDeploymentRoleRuntimeControl{
					Parameters: map[string]string{
						runtimecontrol.ParamSchedulingMaxActiveRequests: "32",
					},
				}
			},
		},
		{
			name: "a user may toggle pause on a bound deployment",
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Pause = true
			},
		},
		{
			name: "a user may edit router settings on a bound deployment",
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Spec.Router = &workercore.ModelDeploymentRouter{
					Name:     workercore.ModelDeploymentRouterLLMD,
					Replicas: ptr.To[int32](2),
				}
			},
		},
		{
			name: "a user cannot add a binding",
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Annotations[workercore.ModelDeploymentScalerBindingAnnotationKey] = `{"scalerName":"other","scalerUID":"uid-2","term":1}`
			},
			wantField: "metadata.annotations[" + workercore.ModelDeploymentScalerBindingAnnotationKey + "]",
		},
		{
			name: "a user cannot change the decision",
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Annotations[workercore.ModelDeploymentScalerDecisionAnnotationKey] = `{"decisionID":"d-1","term":1,"vector":{"server":8}}`
			},
			wantField: "metadata.annotations[" + workercore.ModelDeploymentScalerDecisionAnnotationKey + "]",
		},
		{
			name: "a user may give up a binding whose scaler is gone",
			mutate: func(old, md *workercore.ModelDeployment) {
				delete(md.Annotations, workercore.ModelDeploymentScalerBindingAnnotationKey)
			},
		},
		{
			name:    "a user may not give up a binding whose scaler still exists",
			scalers: []*workercore.ModelDeploymentScaler{scaler},
			mutate: func(old, md *workercore.ModelDeployment) {
				delete(md.Annotations, workercore.ModelDeploymentScalerBindingAnnotationKey)
			},
			wantField: "metadata.annotations[" + workercore.ModelDeploymentScalerBindingAnnotationKey + "]",
		},
		{
			name: "a user may give up a binding whose scaler was recreated",
			scalers: []*workercore.ModelDeploymentScaler{{
				ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "qwen-scaler", UID: "uid-2"},
			}},
			mutate: func(old, md *workercore.ModelDeployment) {
				delete(md.Annotations, workercore.ModelDeploymentScalerBindingAnnotationKey)
			},
		},
		{
			name: "a user may not change the replica count while giving up a binding",
			mutate: func(old, md *workercore.ModelDeployment) {
				delete(md.Annotations, workercore.ModelDeploymentScalerBindingAnnotationKey)
				md.Spec.Roles[0].Replicas++
			},
			wantField: "spec.roles",
		},
		{
			name:     "the operator may acquire a binding",
			operator: true,
			mutate: func(old, md *workercore.ModelDeployment) {
				old.Annotations = nil
				md.Annotations = map[string]string{
					workercore.ModelDeploymentScalerBindingAnnotationKey: `{"scalerName":"qwen-scaler","scalerUID":"uid-1","term":1}`,
				}
			},
		},
		{
			name:     "the operator may not acquire a binding with a term below one",
			operator: true,
			mutate: func(old, md *workercore.ModelDeployment) {
				old.Annotations = nil
				md.Annotations = map[string]string{
					workercore.ModelDeploymentScalerBindingAnnotationKey: `{"scalerName":"qwen-scaler","scalerUID":"uid-1","term":0}`,
				}
			},
			wantField: "metadata.annotations[" + workercore.ModelDeploymentScalerBindingAnnotationKey + "]",
		},
		{
			name:     "the operator may not give a term back",
			operator: true,
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Annotations[workercore.ModelDeploymentScalerBindingAnnotationKey] = `{"scalerName":"qwen-scaler","scalerUID":"uid-1","term":0}`
			},
			wantField: "metadata.annotations[" + workercore.ModelDeploymentScalerBindingAnnotationKey + "]",
		},
		{
			name:     "the operator may change the replica count with a decision under the same term",
			operator: true,
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Replicas++
				md.Annotations[workercore.ModelDeploymentScalerDecisionAnnotationKey] = `{"decisionID":"d-1","term":1,"vector":{"server":5}}`
			},
		},
		{
			name:     "the operator may not change the replica count without a decision",
			operator: true,
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Replicas++
			},
			wantField: "metadata.annotations[" + workercore.ModelDeploymentScalerDecisionAnnotationKey + "]",
		},
		{
			name:     "the operator may not change the replica count with a decision under another term",
			operator: true,
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Replicas++
				md.Annotations[workercore.ModelDeploymentScalerDecisionAnnotationKey] = `{"decisionID":"d-1","term":2,"vector":{"server":5}}`
			},
			wantField: "metadata.annotations[" + workercore.ModelDeploymentScalerDecisionAnnotationKey + "]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			old := boundModelDeployment()
			md := boundModelDeployment()
			tc.mutate(old, md)

			username := testFenceUser
			if tc.operator {
				username = testFenceOperatorUser()
			}

			w := modelDeploymentFenceWebhook(tc.scalers...)
			errs := w.validateModelDeploymentScalerFence(
				modelDeploymentFenceContext(username), old, md,
			)

			if tc.wantField == "" {
				assert.Empty(t, errs)
				return
			}
			require.NotEmpty(t, errs)
			fields := make([]string, 0, len(errs))
			for _, err := range errs {
				fields = append(fields, err.Field)
			}
			assert.Contains(t, fields, tc.wantField)
		})
	}
}

// TestModelDeploymentWebhookScalerFenceRefusesAUserWhoAddsABindingToAnUnboundDeployment pins that
// an unbound deployment is not free for a user to claim.
func TestModelDeploymentWebhookScalerFenceRefusesAUserWhoAddsABindingToAnUnboundDeployment(t *testing.T) {
	old := modelDeployment(workercore.ModelDeploymentEngineVLLM)
	md := modelDeployment(workercore.ModelDeploymentEngineVLLM)
	md.Annotations = map[string]string{
		workercore.ModelDeploymentScalerBindingAnnotationKey: `{"scalerName":"qwen-scaler","scalerUID":"uid-1","term":1}`,
	}

	w := modelDeploymentFenceWebhook()
	for _, prior := range []*workercore.ModelDeployment{nil, old} {
		errs := w.validateModelDeploymentScalerFence(
			modelDeploymentFenceContext(testFenceUser), prior, md,
		)

		require.NotEmpty(t, errs)
		assert.Equal(t,
			"metadata.annotations["+workercore.ModelDeploymentScalerBindingAnnotationKey+"]",
			errs[0].Field)
	}
}

// TestModelDeploymentWebhookScalerFenceRefusesAMalformedBinding pins that a binding nobody can
// read is a binding nobody may write under.
//
// A BINDING THAT DOES NOT PARSE is not a binding that is ignored: it is a claim of ownership
// that cannot be checked, and refusing under it is the only answer that keeps the rule.
func TestModelDeploymentWebhookScalerFenceRefusesAMalformedBinding(t *testing.T) {
	old := boundModelDeployment()
	md := boundModelDeployment()
	md.Annotations[workercore.ModelDeploymentScalerBindingAnnotationKey] = "not a binding"

	w := modelDeploymentFenceWebhook()
	errs := w.validateModelDeploymentScalerFence(
		modelDeploymentFenceContext(testFenceUser), old, md,
	)

	require.NotEmpty(t, errs)
	assert.Contains(t, errs[0].Detail, "binding")
}

// TestModelDeploymentWebhookScalerFenceOperatorBindingIdentityAndUnbindReplicaMutation pins that
// an operator write must carry a non-empty scaler identity on a binding and cannot mutate replica
// counts while removing the binding in the same request.
func TestModelDeploymentWebhookScalerFenceOperatorBindingIdentityAndUnbindReplicaMutation(t *testing.T) {
	w := modelDeploymentFenceWebhook()
	ctx := modelDeploymentFenceContext(testFenceOperatorUser())

	unbound := modelDeployment(workercore.ModelDeploymentEngineVLLM)
	missingIdentity := modelDeployment(workercore.ModelDeploymentEngineVLLM)
	missingIdentity.Annotations = map[string]string{
		workercore.ModelDeploymentScalerBindingAnnotationKey: `{"scalerName":"","scalerUID":"uid-1","term":1}`,
	}
	errs := w.validateModelDeploymentScalerFence(ctx, unbound, missingIdentity)
	require.NotEmpty(t, errs)
	assert.Equal(t,
		"metadata.annotations["+workercore.ModelDeploymentScalerBindingAnnotationKey+"]",
		errs[0].Field)

	oldBound := boundModelDeployment()
	unbindingWithReplicaChange := boundModelDeployment()
	delete(unbindingWithReplicaChange.Annotations, workercore.ModelDeploymentScalerBindingAnnotationKey)
	unbindingWithReplicaChange.Spec.Roles[0].Replicas++
	errs = w.validateModelDeploymentScalerFence(ctx, oldBound, unbindingWithReplicaChange)
	require.NotEmpty(t, errs)
	assert.Equal(t,
		"metadata.annotations["+workercore.ModelDeploymentScalerBindingAnnotationKey+"]",
		errs[0].Field)
}

// TestModelDeploymentWebhookScalerFenceAllowsOperatorToRepairMalformedBinding pins that a
// corrupted binding annotation on the existing deployment can be repaired or overwritten by the
// operator, while user writes remain refused.
func TestModelDeploymentWebhookScalerFenceAllowsOperatorToRepairMalformedBinding(t *testing.T) {
	oldCorrupt := boundModelDeployment()
	oldCorrupt.Annotations[workercore.ModelDeploymentScalerBindingAnnotationKey] = "corrupt json"

	w := modelDeploymentFenceWebhook()

	// A user request cannot write under a corrupt old binding.
	userCtx := modelDeploymentFenceContext(testFenceUser)
	userEdit := oldCorrupt.DeepCopy()
	errs := w.validateModelDeploymentScalerFence(userCtx, oldCorrupt, userEdit)
	require.NotEmpty(t, errs)
	assert.Equal(t, field.ErrorTypeInvalid, errs[0].Type)

	// An operator request can repair/rebind the deployment.
	opCtx := modelDeploymentFenceContext(testFenceOperatorUser())
	repaired := boundModelDeployment()
	errs = w.validateModelDeploymentScalerFence(opCtx, oldCorrupt, repaired)
	assert.Empty(t, errs)
}

// TestModelDeploymentWebhookScalerFenceOrphanReturnsInternalErrorOnReaderFailure pins that an orphan
// check returns an internal admission error rather than Forbidden when the scaler cannot be read.
func TestModelDeploymentWebhookScalerFenceOrphanReturnsInternalErrorOnReaderFailure(t *testing.T) {
	oldBound := boundModelDeployment()
	unbound := boundModelDeployment()
	delete(unbound.Annotations, workercore.ModelDeploymentScalerBindingAnnotationKey)

	// Webhook with nil APIReader
	wNilReader := &ModelDeploymentWebhook{
		APIReader:      nil,
		Namespace:      testFenceNamespace,
		ServiceAccount: testFenceServiceAccount,
	}
	ctx := modelDeploymentFenceContext(testFenceUser)
	errs := wNilReader.validateModelDeploymentScalerFence(ctx, oldBound, unbound)
	require.NotEmpty(t, errs)
	assert.Equal(t, field.ErrorTypeInternal, errs[0].Type)
}

// TestModelDeploymentExternalDPRequiresARouter refuses a role whose external data parallelism has
// no Router to supervise it, and admits every shape that does not need one.
//
// THE TABLE IS THE PARSER'S VOCABULARY rather than one flag's spelling, so the refusal is pinned to
// the SHAPE the parallelism parser derives: a change in the derivation moves this table instead of
// silently widening or narrowing the refusal.
//
// THE CASES THAT ANOTHER RULE OWNS ARE NAMED AS SUCH. The rule under test must not refuse a
// defect a neighboring rule already refuses, so those cases assert that the RouterRequired reason
// is absent while the other refusal is still there.
func TestModelDeploymentExternalDPRequiresARouter(t *testing.T) {
	tests := []struct {
		name   string
		engine string
		args   []string
		// command replaces the role's whole command line, which is this rule's take-over case.
		command []string
		router  bool
		// wantRefuse is whether the RouterRequired rule refuses this object.
		wantRefuse bool
		// wantOther is the refusal another rule owns, which this rule must not duplicate.
		wantOther string
	}{
		{
			name:       "an external balancer without a router is refused",
			engine:     workercore.ModelDeploymentEngineVLLM,
			args:       []string{"--data-parallel-external-lb"},
			wantRefuse: true,
		},
		{
			name:       "a role assigning itself a data-parallel rank without a router is refused",
			engine:     workercore.ModelDeploymentEngineVLLM,
			args:       []string{"--data-parallel-rank", "0"},
			wantRefuse: true,
		},
		{
			name:       "a hybrid balancer placing one rank locally without a router is refused",
			engine:     workercore.ModelDeploymentEngineVLLM,
			args:       []string{"--data-parallel-size=2", "--data-parallel-size-local=1", "--data-parallel-hybrid-lb"},
			wantRefuse: true,
		},
		{
			name:   "a hybrid balancer holding every rank locally needs no router",
			engine: workercore.ModelDeploymentEngineVLLM,
			args:   []string{"--data-parallel-size=2", "--data-parallel-size-local=2", "--data-parallel-hybrid-lb"},
		},
		{
			name:   "a role declaring no data parallelism needs no router",
			engine: workercore.ModelDeploymentEngineVLLM,
			args:   []string{"--tensor-parallel-size=2"},
		},
		{
			// The engine-internal exemption, proven with the engine's own flag: SGLang declares no
			// wiring row, so its data parallelism is balanced inside the engine and a Router has
			// nothing to supervise.
			name:   "the engine's own data parallelism needs no router",
			engine: workercore.ModelDeploymentEngineSGLang,
			args:   []string{"--dp-size=2"},
		},
		{
			name:   "an external balancer with a router is admitted",
			engine: workercore.ModelDeploymentEngineVLLM,
			args:   []string{"--data-parallel-external-lb"},
			router: true,
		},
		{
			// THE RULE'S OWN TAKE-OVER CASE: a role that replaced its command line has no managed
			// shape, so the external parallelism in its own argv is the operator's business and
			// this rule does not refuse it.
			name:    "a role that took over its command line needs no router",
			engine:  workercore.ModelDeploymentEngineVLLM,
			args:    []string{"--data-parallel-external-lb"},
			command: []string{"vllm", "serve", "--data-parallel-external-lb"},
		},
		{
			// THE RULE'S OWN SOURCE CASE: the reading did not come from the role's extra
			// arguments, so the degrees are not ones this operator rendered and the unreadable
			// stream belongs to the degree parser.
			name:      "a declaration this rule cannot read is the parser's refusal",
			engine:    workercore.ModelDeploymentEngineVLLM,
			args:      []string{"--tensor-parallel-size", "banana"},
			wantOther: `the --tensor-parallel-size value "banana" is not an integer`,
		},
		{
			name:      "a multi-port balancer is the neighbouring rule's refusal",
			engine:    workercore.ModelDeploymentEngineVLLM,
			args:      []string{"--data-parallel-multi-port-external-lb"},
			wantOther: "MultiPort load balancing is unsupported",
		},
		{
			name:      "two shapes in one declaration are the parser's refusal",
			engine:    workercore.ModelDeploymentEngineVLLM,
			args:      []string{"--data-parallel-external-lb", "--data-parallel-hybrid-lb"},
			wantOther: "different shapes",
		},
	}

	w := newModelDeploymentWebhookWith([]ctrlcli.Object{servingInstanceType("h20-8x", 8)})
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			md := modelDeployment(tc.engine, role(func(r *workercore.ModelDeploymentRole) {
				r.ExtraArgs = tc.args
				r.Command = tc.command
			}))
			if tc.router {
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
			}

			_, err := w.ValidateCreate(context.Background(), md)
			message := ""
			if err != nil {
				message = err.Error()
			}

			if tc.wantRefuse {
				require.Error(t, err)
				assert.Contains(t, message, "RouterRequired")
				assert.Contains(t, message, "spec.router")
				assert.Contains(t, message, `the role "server" declares external data parallelism`)

				return
			}

			assert.NotContains(t, message, "RouterRequired",
				"the shape in this case is not external data parallelism, or a Router is configured")
			if tc.wantOther != "" {
				require.Error(t, err)
				assert.Contains(t, message, tc.wantOther)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestModelDeploymentExternalDPRequiresARouterOnCreateAndOnUpdate proves the rule reaches both
// admission entry points, because an object that was admitted before the rule existed must be
// refused on its next write rather than living on.
func TestModelDeploymentExternalDPRequiresARouterOnCreateAndOnUpdate(t *testing.T) {
	w := newModelDeploymentWebhookWith([]ctrlcli.Object{servingInstanceType("h20-8x", 8)})
	md := modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
		r.ExtraArgs = []string{"--data-parallel-external-lb"}
	}))

	_, err := w.ValidateCreate(context.Background(), md)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "RouterRequired")

	old := md.DeepCopy()
	md.Spec.Roles[0].Replicas++
	_, err = w.ValidateUpdate(context.Background(), old, md)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "RouterRequired",
		"an update that changes nothing else still has to be refused, or the rule only holds new objects")
}

// TestModelDeploymentSGLangInternalDPNeedsNoRouter is the exemption on its own, on both paths,
// because it is the case that proves the rule reads the SHAPE rather than the word "data parallel".
func TestModelDeploymentSGLangInternalDPNeedsNoRouter(t *testing.T) {
	w := newModelDeploymentWebhookWith([]ctrlcli.Object{servingInstanceType("h20-8x", 8)})
	md := modelDeployment(workercore.ModelDeploymentEngineSGLang, role(func(r *workercore.ModelDeploymentRole) {
		r.ExtraArgs = []string{"--dp-size=2"}
	}))

	_, err := w.ValidateCreate(context.Background(), md)
	assert.NoError(t, err, "the engine balances its own data parallelism and a Router has nothing to supervise")

	old := md.DeepCopy()
	md.Spec.Roles[0].Replicas++
	_, err = w.ValidateUpdate(context.Background(), old, md)
	assert.NoError(t, err)
}

// TestModelDeploymentWebhook_KVTransferBackendFollowsTheManufacturer pins the backend-vs-vendor
// refusals and the mixed-pair refusal, one row per shape. The AcceleratorTypes are read even for
// roles that request no resources -- a pair's vendor rules are decided per role, and a role that
// names no resources still names the type whose vendor decides them.
func TestModelDeploymentWebhook_KVTransferBackendFollowsTheManufacturer(t *testing.T) {
	pair := func(engine, backend, prefillType, decodeType string) *workercore.ModelDeployment {
		md := modelDeployment(engine,
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "prefill"
				r.Kind = workercore.ModelDeploymentRoleKindPrefill
				r.AcceleratorType = prefillType
			}),
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "decode"
				r.Kind = workercore.ModelDeploymentRoleKindDecode
				r.AcceleratorType = decodeType
			}),
		)
		md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterVLLM}
		if backend != "" {
			md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: backend}
		}
		return md
	}
	ascendType := servingAcceleratorType("a2-8x", 8, func(at *worker.AcceleratorType) {
		at.Status.Detail.Manufacturer = nodefeature.ManufacturerAscend
	})
	intelType := servingAcceleratorType("b60-4x", 4, func(at *worker.AcceleratorType) {
		at.Status.Detail.Manufacturer = nodefeature.ManufacturerIntel
	})
	nvidiaType := servingAcceleratorType("h20-8x", 8)

	for _, tc := range []struct {
		name           string
		md             *workercore.ModelDeployment
		wantFieldErr   bool
		wantErrMessage string
	}{
		{
			name:           "hixl on a non-Ascend pool is refused",
			md:             pair(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentKVTransferBackendHIXL, "h20-8x", "h20-8x"),
			wantFieldErr:   true,
			wantErrMessage: "backend HIXL requires an Ascend AcceleratorType",
		},
		{
			name:           "nixl on an Ascend pool is refused",
			md:             pair(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentKVTransferBackendNIXL, "a2-8x", "a2-8x"),
			wantFieldErr:   true,
			wantErrMessage: "backend NIXL is not supported on an Ascend AcceleratorType; use HIXL or Mooncake",
		},
		{
			name:           "a mixed Ascend and non-Ascend pair is refused",
			md:             pair(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentKVTransferBackendMooncake, "a2-8x", "h20-8x"),
			wantFieldErr:   true,
			wantErrMessage: "cannot mix Ascend and non-Ascend AcceleratorTypes",
		},
		{
			name:           "a mixed Ascend and non-Ascend pair without kvTransfer is refused",
			md:             pair(workercore.ModelDeploymentEngineVLLM, "", "a2-8x", "h20-8x"),
			wantFieldErr:   true,
			wantErrMessage: "cannot mix Ascend and non-Ascend AcceleratorTypes",
		},
		{
			name: "hixl on an Ascend pool is accepted",
			md:   pair(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentKVTransferBackendHIXL, "a2-8x", "a2-8x"),
		},
		{
			// The pair the leg renders under either router now: an unset backend on an Ascend
			// vLLM pair behind the vllm router is accepted, because Auto preserves the existing
			// Ascend rendering and refuses nothing.
			name: "an Ascend vLLM pair under the vllm router is accepted",
			md:   pair(workercore.ModelDeploymentEngineVLLM, "", "a2-8x", "a2-8x"),
		},
		{
			name: "an unobserved manufacturer refuses nothing",
			md:   pair(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentKVTransferBackendHIXL, "syncing-type", "syncing-type"),
		},
		{
			name:           "hixl on a CPU-only role omitting acceleratorType is refused",
			md:             pair(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentKVTransferBackendHIXL, "", ""),
			wantFieldErr:   true,
			wantErrMessage: "backend HIXL requires an Ascend AcceleratorType",
		},
		{
			name:           "a mixed Ascend and CPU-only pair is refused",
			md:             pair(workercore.ModelDeploymentEngineVLLM, "", "a2-8x", ""),
			wantFieldErr:   true,
			wantErrMessage: "cannot mix Ascend and non-Ascend AcceleratorTypes",
		},
		{
			name: "an Intel pair without kvTransfer is accepted",
			md:   pair(workercore.ModelDeploymentEngineVLLM, "", "b60-4x", "b60-4x"),
		},
		{
			name:           "a mixed Intel and NVIDIA pair without kvTransfer is refused",
			md:             pair(workercore.ModelDeploymentEngineVLLM, "", "b60-4x", "h20-8x"),
			wantFieldErr:   true,
			wantErrMessage: "resolves conflicting default kvTransfer backends",
		},
		{
			name:           "a mixed Intel and CPU-only pair without kvTransfer is refused",
			md:             pair(workercore.ModelDeploymentEngineVLLM, "", "b60-4x", ""),
			wantFieldErr:   true,
			wantErrMessage: "resolves conflicting default kvTransfer backends",
		},
		{
			name: "a mixed Intel and NVIDIA pair with explicit NIXL is accepted",
			md:   pair(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentKVTransferBackendNIXL, "b60-4x", "h20-8x"),
		},
		{
			name: "an Intel pair with explicit Mooncake is accepted",
			md:   pair(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentKVTransferBackendMooncake, "b60-4x", "b60-4x"),
		},
		{
			name: "a mixed Intel and NVIDIA pair with explicit Mooncake is accepted",
			md:   pair(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentKVTransferBackendMooncake, "b60-4x", "h20-8x"),
		},
		{
			name: "an Intel decode role omitting kvTransfer cannot declare NIXL side-channel port 8998",
			md: func() *workercore.ModelDeployment {
				md := pair(workercore.ModelDeploymentEngineVLLM, "", "b60-4x", "b60-4x")
				md.Spec.Roles[1].Ports = []workercore.ModelDeploymentPort{{Port: inject.VLLMNIXLSideChannelPort}}
				return md
			}(),
			wantFieldErr:   true,
			wantErrMessage: "reserved for the vLLM NIXL side channel",
		},
		{
			name: "an Intel decode role omitting kvTransfer cannot pass --port=8998",
			md: func() *workercore.ModelDeployment {
				md := pair(workercore.ModelDeploymentEngineVLLM, "", "b60-4x", "b60-4x")
				md.Spec.Roles[1].ExtraArgs = []string{fmt.Sprintf("--port=%d", inject.VLLMNIXLSideChannelPort)}
				return md
			}(),
			wantFieldErr:   true,
			wantErrMessage: "reserved for the vLLM NIXL side channel",
		},
		{
			name: "an Intel take-over decode role omitting kvTransfer may use port 8998",
			md: func() *workercore.ModelDeployment {
				md := pair(workercore.ModelDeploymentEngineVLLM, "", "b60-4x", "b60-4x")
				md.Spec.Roles[1].Command = []string{"custom-serve"}
				md.Spec.Roles[1].Ports = []workercore.ModelDeploymentPort{{Port: inject.VLLMNIXLSideChannelPort}}
				return md
			}(),
		},
		{
			name: "an NVIDIA decode role omitting kvTransfer may use port 8998",
			md: func() *workercore.ModelDeployment {
				md := pair(workercore.ModelDeploymentEngineVLLM, "", "h20-8x", "h20-8x")
				md.Spec.Roles[1].Ports = []workercore.ModelDeploymentPort{{Port: inject.VLLMNIXLSideChannelPort}}
				return md
			}(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objs := []ctrlcli.Object{
				nvidiaType, ascendType, intelType,
				servingAcceleratorType("syncing-type", 8, func(at *worker.AcceleratorType) {
					at.Status.Detail.Manufacturer = ""
				}),
			}
			w := newModelDeploymentWebhookWith(objs)
			errs, err := w.validateRoleResourcesAgainstAcceleratorTypes(context.Background(), nil, tc.md)
			require.NoError(t, err)

			if !tc.wantFieldErr {
				assert.Empty(t, errs, "the accepted shape must refuse nothing: %v", errs)
				return
			}
			require.NotEmpty(t, errs, "the refused shape must carry the refusal")
			for _, fieldErr := range errs {
				assert.Contains(t, fieldErr.Error(), tc.wantErrMessage,
					"every refusal on this shape names the same reason")
			}
		})
	}
}

// TestModelDeploymentWebhook_NIXLSideChannelPortIsReservedOnBothHalves pins the reservation the
// NIXL leg needs: the side channel is a pair of listeners, so 8998 is reserved on prefill AND
// decode, while Mooncake and HIXL reserve 8998 on prefill alone.
func TestModelDeploymentWebhook_NIXLSideChannelPortIsReservedOnBothHalves(t *testing.T) {
	md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		role(func(r *workercore.ModelDeploymentRole) {
			r.Name = "prefill"
			r.Kind = workercore.ModelDeploymentRoleKindPrefill
		}),
		role(func(r *workercore.ModelDeploymentRole) {
			r.Name = "decode"
			r.Kind = workercore.ModelDeploymentRoleKindDecode
		}),
	)
	md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterVLLM}
	md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{
		Backend: workercore.ModelDeploymentKVTransferBackendNIXL,
	}

	for _, i := range []int{0, 1} {
		reserved := modelDeploymentRouterReservedPorts(md, &md.Spec.Roles[i])
		assert.Contains(t, reserved, inject.VLLMNIXLSideChannelPort,
			"role %q arms the side channel the pair announces on", md.Spec.Roles[i].Name)
	}

	// The Mooncake backend keeps the prefill-only bootstrap reservation; decode stays free.
	md.Spec.KVTransfer.Backend = workercore.ModelDeploymentKVTransferBackendMooncake
	assert.Contains(t,
		modelDeploymentRouterReservedPorts(md, &md.Spec.Roles[0]), inject.VLLMMooncakeBootstrapPort)
	assert.NotContains(t,
		modelDeploymentRouterReservedPorts(md, &md.Spec.Roles[1]), inject.VLLMMooncakeBootstrapPort)
	assert.NotContains(t,
		modelDeploymentRouterReservedPorts(md, &md.Spec.Roles[1]), inject.VLLMNIXLSideChannelPort)
}

func TestModelDeploymentWebhook_CPUOnlyRole(t *testing.T) {
	cases := []struct {
		name       string
		role       workercore.ModelDeploymentRole
		wantFields []string
		wantMsg    string
	}{
		{
			name: "admitted without accelerator request",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "",
				Resources: &workercore.ModelDeploymentRoleResources{
					CPU: ptr.To(resource.MustParse("2")),
					RAM: ptr.To(resource.MustParse("4Gi")),
				},
			},
		},
		{
			name: "admitted with nil resources",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "",
			},
		},
		{
			name: "rejected when accelerator count is positive",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "",
				Resources: &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
				},
			},
			wantFields: []string{"spec.roles[0].resources.accelerator"},
			wantMsg:    "accelerator resources cannot be requested when acceleratorType is omitted",
		},
		{
			name: "rejected when accelerator count is zero",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "",
				Resources: &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(0, resource.DecimalSI),
				},
			},
			wantFields: []string{"spec.roles[0].resources.accelerator"},
			wantMsg:    "accelerator resources cannot be requested when acceleratorType is omitted",
		},
		{
			name: "rejected when logical slice memory is set",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "",
				Resources: &workercore.ModelDeploymentRoleResources{
					AcceleratorSlicedMemoryPercentage: 50,
				},
			},
			wantFields: []string{"spec.roles[0].resources.acceleratorSlicedMemoryPercentage"},
			wantMsg:    "logical slicing cannot be requested when acceleratorType is omitted",
		},
		{
			name: "rejected when logical slice cores is set",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "",
				Resources: &workercore.ModelDeploymentRoleResources{
					AcceleratorSlicedCoresPercentage: 50,
				},
			},
			wantFields: []string{"spec.roles[0].resources.acceleratorSlicedCoresPercentage"},
			wantMsg:    "logical slicing cannot be requested when acceleratorType is omitted",
		},
		{
			name: "rejected when partition profile is set",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "",
				Resources: &workercore.ModelDeploymentRoleResources{
					AcceleratorPartitionedProfile: "1g.10gb",
				},
			},
			wantFields: []string{"spec.roles[0].resources.acceleratorPartitionedProfile"},
			wantMsg:    "hardware partitioning cannot be requested when acceleratorType is omitted",
		},
		{
			name: "rejected when elastic.dataParallelWidth is set",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "",
				RuntimeControl: &workercore.ModelDeploymentRoleRuntimeControl{
					Parameters: map[string]string{
						runtimecontrol.ParamElasticDataParallelWidth: "2",
					},
				},
			},
			wantFields: []string{"spec.roles[0].acceleratorType"},
			wantMsg:    "the elastic-EP profile requires an acceleratorType",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newModelDeploymentWebhookWith(nil)
			md := modelDeployment(workercore.ModelDeploymentEngineVLLM, tc.role)

			_, err := w.ValidateCreate(context.Background(), md)
			if len(tc.wantFields) == 0 {
				require.NoError(t, err)
				return
			}

			require.Error(t, err)
			for _, f := range tc.wantFields {
				assert.Contains(t, err.Error(), f)
			}
			if tc.wantMsg != "" {
				assert.Contains(t, err.Error(), tc.wantMsg)
			}
		})
	}
}

func TestModelDeploymentWebhook_AcceleratorType_InactiveAndDefaulting(t *testing.T) {
	activeType := servingAcceleratorType("active-type", 8)
	inactiveType := servingAcceleratorType("inactive-type", 8, func(at *worker.AcceleratorType) {
		at.Spec.Inactive = true
	})

	t.Run("inactive type rejected on create", func(t *testing.T) {
		w := newModelDeploymentWebhookWith([]ctrlcli.Object{activeType, inactiveType})
		md := modelDeployment(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentRole{
			Name:            "server",
			Replicas:        1,
			AcceleratorType: "inactive-type",
			Resources: &workercore.ModelDeploymentRoleResources{
				Accelerator: resource.NewQuantity(1, resource.DecimalSI),
			},
		})

		_, err := w.ValidateCreate(context.Background(), md)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.roles[0].acceleratorType")
		assert.Contains(t, err.Error(), `accelerator type "inactive-type" is inactive`)
	})

	t.Run("inactive type rejected when update switches to it", func(t *testing.T) {
		w := newModelDeploymentWebhookWith([]ctrlcli.Object{activeType, inactiveType})
		old := modelDeployment(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentRole{
			Name:            "server",
			Replicas:        1,
			AcceleratorType: "active-type",
			Resources: &workercore.ModelDeploymentRoleResources{
				Accelerator: resource.NewQuantity(1, resource.DecimalSI),
			},
		})
		md := old.DeepCopy()
		md.Spec.Roles[0].AcceleratorType = "inactive-type"

		_, err := w.ValidateUpdate(context.Background(), old, md)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.roles[0].acceleratorType")
		assert.Contains(t, err.Error(), `accelerator type "inactive-type" is inactive`)
	})

	t.Run("inactive type admitted on update when role already targets it", func(t *testing.T) {
		w := newModelDeploymentWebhookWith([]ctrlcli.Object{activeType, inactiveType})
		old := modelDeployment(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentRole{
			Name:            "server",
			Replicas:        1,
			AcceleratorType: "inactive-type",
			Resources: &workercore.ModelDeploymentRoleResources{
				Accelerator: resource.NewQuantity(1, resource.DecimalSI),
			},
		})
		md := old.DeepCopy()
		md.Spec.Roles[0].Replicas = 2

		_, err := w.ValidateUpdate(context.Background(), old, md)
		assert.NoError(t, err)
	})
}

func TestModelDeploymentWebhook_ExplicitHostResources(t *testing.T) {
	at := servingAcceleratorType("h20-8x", 8)

	cases := []struct {
		name       string
		role       workercore.ModelDeploymentRole
		wantFields []string
		wantMsg    string
	}{
		{
			name: "positive host resources admitted",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "h20-8x",
				ShmSize:         ptr.To(resource.MustParse("2Gi")),
				Resources: &workercore.ModelDeploymentRoleResources{
					Accelerator:  resource.NewQuantity(1, resource.DecimalSI),
					CPU:          ptr.To(resource.MustParse("2000m")),
					RAM:          ptr.To(resource.MustParse("4Gi")),
					LocalStorage: ptr.To(resource.MustParse("20Gi")),
				},
			},
		},
		{
			name: "shmSize set without ram is admitted",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "h20-8x",
				ShmSize:         ptr.To(resource.MustParse("2Gi")),
				Resources: &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
				},
			},
		},
		{
			name: "zero cpu rejected",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "h20-8x",
				Resources: &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
					CPU:         ptr.To(resource.MustParse("0")),
				},
			},
			wantFields: []string{"spec.roles[0].resources.cpu"},
			wantMsg:    "cpu must be greater than zero",
		},
		{
			name: "negative cpu rejected",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "h20-8x",
				Resources: &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
					CPU:         ptr.To(resource.MustParse("-1")),
				},
			},
			wantFields: []string{"spec.roles[0].resources.cpu"},
			wantMsg:    "cpu must be greater than zero",
		},
		{
			name: "zero ram rejected",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "h20-8x",
				Resources: &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
					RAM:         ptr.To(resource.MustParse("0")),
				},
			},
			wantFields: []string{"spec.roles[0].resources.ram"},
			wantMsg:    "ram must be greater than zero",
		},
		{
			name: "negative ram rejected",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "h20-8x",
				Resources: &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
					RAM:         ptr.To(resource.MustParse("-1Gi")),
				},
			},
			wantFields: []string{"spec.roles[0].resources.ram"},
			wantMsg:    "ram must be greater than zero",
		},
		{
			name: "zero localStorage rejected",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "h20-8x",
				Resources: &workercore.ModelDeploymentRoleResources{
					Accelerator:  resource.NewQuantity(1, resource.DecimalSI),
					LocalStorage: ptr.To(resource.MustParse("0")),
				},
			},
			wantFields: []string{"spec.roles[0].resources.localStorage"},
			wantMsg:    "localStorage must be greater than zero",
		},
		{
			name: "negative localStorage rejected",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "h20-8x",
				Resources: &workercore.ModelDeploymentRoleResources{
					Accelerator:  resource.NewQuantity(1, resource.DecimalSI),
					LocalStorage: ptr.To(resource.MustParse("-5Gi")),
				},
			},
			wantFields: []string{"spec.roles[0].resources.localStorage"},
			wantMsg:    "localStorage must be greater than zero",
		},
		{
			name: "zero shmSize rejected",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "h20-8x",
				ShmSize:         ptr.To(resource.MustParse("0")),
				Resources: &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
				},
			},
			wantFields: []string{"spec.roles[0].shmSize"},
			wantMsg:    "shmSize must be greater than zero",
		},
		{
			name: "negative shmSize rejected",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "h20-8x",
				ShmSize:         ptr.To(resource.MustParse("-1Gi")),
				Resources: &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
				},
			},
			wantFields: []string{"spec.roles[0].shmSize"},
			wantMsg:    "shmSize must be greater than zero",
		},
		{
			name: "shmSize exceeding ram rejected",
			role: workercore.ModelDeploymentRole{
				Name:            "server",
				Replicas:        1,
				AcceleratorType: "h20-8x",
				ShmSize:         ptr.To(resource.MustParse("8Gi")),
				Resources: &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
					RAM:         ptr.To(resource.MustParse("4Gi")),
				},
			},
			wantFields: []string{"spec.roles[0].shmSize"},
			wantMsg:    "shmSize cannot exceed ram",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newModelDeploymentWebhookWith([]ctrlcli.Object{at})
			md := modelDeployment(workercore.ModelDeploymentEngineVLLM, tc.role)

			_, err := w.ValidateCreate(context.Background(), md)
			if len(tc.wantFields) == 0 {
				require.NoError(t, err)
				return
			}

			require.Error(t, err)
			for _, f := range tc.wantFields {
				assert.Contains(t, err.Error(), f)
			}
			if tc.wantMsg != "" {
				assert.Contains(t, err.Error(), tc.wantMsg)
			}
		})
	}
}

func TestModelDeploymentWebhook_AscendA5InterfaceCreate(t *testing.T) {
	ascendType := func(name, family string) ctrlcli.Object {
		return servingInstanceType(name, 8, func(it *worker.InstanceType) {
			it.Status.Detail.Manufacturer = nodefeature.ManufacturerAscend
			it.Status.Detail.Family = family
		})
	}
	cannKVCache := func() []ctrlcli.Object {
		objs := kvCacheFixture()
		objs[2].(*workercore.KVCacheBackend).Spec.Transport.Protocol = "CANN"
		return objs
	}
	hubArtifact := func() *workercore.ModelArtifact {
		return &workercore.ModelArtifact{
			ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "weights"},
			Spec: workercore.ModelArtifactSpec{
				Source: workercore.ModelArtifactSource{
					HuggingFace: &workercore.ModelArtifactHubSource{Repository: "Qwen/Qwen2.5-72B-Instruct"},
				},
			},
		}
	}
	modelScopeArtifact := func() *workercore.ModelArtifact {
		return &workercore.ModelArtifact{
			ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "weights"},
			Spec: workercore.ModelArtifactSpec{
				Source: workercore.ModelArtifactSource{
					ModelScope: &workercore.ModelArtifactHubSource{Repository: "Qwen/Qwen2.5-72B-Instruct"},
				},
			},
		}
	}
	pvcArtifact := func() *workercore.ModelArtifact {
		return &workercore.ModelArtifact{
			ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "weights"},
			Spec: workercore.ModelArtifactSpec{
				Source: workercore.ModelArtifactSource{
					PersistentVolumeClaim: &workercore.ModelArtifactPersistentVolumeClaimSource{ClaimName: "model-pvc"},
				},
			},
		}
	}
	imageArtifact := func() *workercore.ModelArtifact {
		return &workercore.ModelArtifact{
			ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "weights"},
			Spec: workercore.ModelArtifactSpec{
				Source: workercore.ModelArtifactSource{
					Image: &workercore.ModelArtifactImageSource{
						Reference: "registry.example.com/models/qwen@sha256:" + strings.Repeat("a", 64),
					},
				},
			},
		}
	}
	qty1 := resource.MustParse("1")
	qty2 := resource.MustParse("2")
	singlePodA5ArtifactServer := func(engine string) func() *workercore.ModelDeployment {
		return func() *workercore.ModelDeployment {
			md := modelDeployment(engine,
				role(func(r *workercore.ModelDeploymentRole) {
					r.Name = "server"
					r.Kind = workercore.ModelDeploymentRoleKindServer
					r.AcceleratorType = "ascend-pool"
					r.Resources = &workercore.ModelDeploymentRoleResources{
						Accelerator: ptr.To(qty1),
						Interface:   ptr.To(qty1),
					}
				}),
			)
			md.Spec.KVCache = nil
			md.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "weights"}
			return md
		}
	}

	cases := []struct {
		name          string
		family        string
		awsEFAEnabled bool
		remotePolicy  string
		withCANNStore bool
		withRDMAStore bool
		artifact      *workercore.ModelArtifact
		md            func() *workercore.ModelDeployment
		wantErrField  string
	}{
		{
			name:   "A5 vLLM routed P/D HIXL Host RoCE accepted without KVCache",
			family: nodefeature.AcceleratorFamilyAscend950,
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.Kind = workercore.ModelDeploymentRoleKindPrefill
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.Kind = workercore.ModelDeploymentRoleKindDecode
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.KVCache = nil
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: workercore.ModelDeploymentKVTransferBackendHIXL}
				return md
			},
		},
		{
			name:          "A5 vLLM routed P/D HIXL with CANN KVCache accepted even when aws-efa-enabled is true",
			family:        nodefeature.AcceleratorFamilyAscend950,
			awsEFAEnabled: true,
			withCANNStore: true,
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.Kind = workercore.ModelDeploymentRoleKindPrefill
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.Kind = workercore.ModelDeploymentRoleKindDecode
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.KVCache.PoolRef.Name = "chat"
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: workercore.ModelDeploymentKVTransferBackendHIXL}
				return md
			},
		},
		{
			name:          "A5 vLLM single-Pod Server with CANN KVCache accepted",
			family:        nodefeature.AcceleratorFamilyAscend950,
			withCANNStore: true,
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "server"
						r.Kind = workercore.ModelDeploymentRoleKindServer
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.KVCache.PoolRef.Name = "chat"
				return md
			},
		},
		{
			name:   "A5 vLLM multi-Pod Server without KVCache accepted",
			family: nodefeature.AcceleratorFamilyAscend950,
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "server"
						r.Kind = workercore.ModelDeploymentRoleKindServer
						r.AcceleratorType = "ascend-pool"
						r.ReplicaSize = 2
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty2),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.KVCache = nil
				return md
			},
		},
		{
			name:   "A5 vLLM elasticEp Server without KVCache accepted",
			family: nodefeature.AcceleratorFamilyAscend950,
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "server"
						r.Kind = workercore.ModelDeploymentRoleKindServer
						r.AcceleratorType = "ascend-pool"
						r.Replicas = 1
						r.ReplicaSize = 1
						runtimecontrol.SetElasticWidth(r, 2)
						r.ExtraArgs = []string{"--tensor-parallel-size", "2"}
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty2),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.KVCache = nil
				return md
			},
		},
		{
			name:         "A5 vLLM asymmetric P/D without KVCache rejected",
			family:       nodefeature.AcceleratorFamilyAscend950,
			wantErrField: "spec.roles[0].resources.interface",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.Kind = workercore.ModelDeploymentRoleKindPrefill
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.Kind = workercore.ModelDeploymentRoleKindDecode
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)}
					}),
				)
				md.Spec.KVCache = nil
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				return md
			},
		},
		{
			name:          "A5 vLLM asymmetric P/D with CANN KVCache still rejected",
			family:        nodefeature.AcceleratorFamilyAscend950,
			withCANNStore: true,
			wantErrField:  "spec.roles[0].resources.interface",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.Kind = workercore.ModelDeploymentRoleKindPrefill
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.Kind = workercore.ModelDeploymentRoleKindDecode
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)}
					}),
				)
				md.Spec.KVCache.PoolRef.Name = "chat"
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				return md
			},
		},
		{
			name:         "A5 SGLang P/D HIXL requesting interface rejected",
			family:       nodefeature.AcceleratorFamilyAscend950,
			wantErrField: "spec.roles[0].resources.interface",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineSGLang,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.Kind = workercore.ModelDeploymentRoleKindPrefill
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.Kind = workercore.ModelDeploymentRoleKindDecode
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.KVCache = nil
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterSGLang}
				md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: workercore.ModelDeploymentKVTransferBackendHIXL}
				return md
			},
		},
		{
			name:          "A2 910B vLLM P/D requesting interface rejected",
			family:        "910B",
			withCANNStore: true,
			wantErrField:  "spec.roles[0].resources.interface",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.Kind = workercore.ModelDeploymentRoleKindPrefill
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.Kind = workercore.ModelDeploymentRoleKindDecode
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.KVCache.PoolRef.Name = "chat"
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				return md
			},
		},
		{
			name:          "A3 910C vLLM single-Pod Server with CANN KVCache requesting interface accepted via standalone RDMA",
			family:        "910C",
			withCANNStore: true,
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "server"
						r.Kind = workercore.ModelDeploymentRoleKindServer
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.KVCache.PoolRef.Name = "chat"
				return md
			},
		},
		{
			name:          "A3 910C vLLM multi-Pod Server with CANN KVCache requesting interface rejected",
			family:        "910C",
			withCANNStore: true,
			wantErrField:  "spec.roles[0].resources.interface",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "server"
						r.Kind = workercore.ModelDeploymentRoleKindServer
						r.ReplicaSize = 2
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.KVCache.PoolRef.Name = "chat"
				return md
			},
		},
		{
			name:          "A5 vLLM Encode role requesting interface rejected",
			family:        nodefeature.AcceleratorFamilyAscend950,
			withCANNStore: true,
			wantErrField:  "spec.roles[0].resources.interface",
			md: func() *workercore.ModelDeployment {
				pvc := &core.PersistentVolumeClaimVolumeSource{ClaimName: "ec-cache"}
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "encode"
						r.Kind = workercore.ModelDeploymentRoleKindEncode
						r.ReplicaSize = 1
						r.AcceleratorType = "ascend-pool"
						r.AdditionalVolumes = []workercore.ModelDeploymentAdditionalVolume{{
							MountPath: "/shared/ec", PersistentVolumeClaim: pvc,
						}}
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.Kind = workercore.ModelDeploymentRoleKindPrefill
						r.AcceleratorType = "ascend-pool"
						r.AdditionalVolumes = []workercore.ModelDeploymentAdditionalVolume{{
							MountPath: "/shared/ec", PersistentVolumeClaim: pvc,
						}}
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.Kind = workercore.ModelDeploymentRoleKindDecode
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.Model.Name = "Qwen/Qwen2.5-VL-7B-Instruct"
				md.Spec.KVCache = nil
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: workercore.ModelDeploymentKVTransferBackendHIXL}
				return md
			},
		},
		{
			name:          "unconverged empty Family Ascend vLLM P/D requesting interface rejected",
			family:        "",
			withCANNStore: true,
			wantErrField:  "spec.roles[0].resources.interface",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.Kind = workercore.ModelDeploymentRoleKindPrefill
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.Kind = workercore.ModelDeploymentRoleKindDecode
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.KVCache.PoolRef.Name = "chat"
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				return md
			},
		},
		{
			name:          "A5 vLLM single-Pod Server without KVCache with Hub ArtifactRef under Prefer accepted even when aws-efa-enabled=true",
			family:        nodefeature.AcceleratorFamilyAscend950,
			awsEFAEnabled: true,
			remotePolicy:  settings.ModelArtifactRemoteDeliveryPrefer,
			artifact:      hubArtifact(),
			md:            singlePodA5ArtifactServer(workercore.ModelDeploymentEngineVLLM),
		},
		{
			name:         "A5 vLLM single-Pod Server without KVCache with Hub ArtifactRef under Require accepted",
			family:       nodefeature.AcceleratorFamilyAscend950,
			remotePolicy: settings.ModelArtifactRemoteDeliveryRequire,
			artifact:     hubArtifact(),
			md:           singlePodA5ArtifactServer(workercore.ModelDeploymentEngineVLLM),
		},
		{
			name:         "A5 vLLM single-Pod Server without KVCache with ModelScope ArtifactRef under Prefer accepted",
			family:       nodefeature.AcceleratorFamilyAscend950,
			remotePolicy: settings.ModelArtifactRemoteDeliveryPrefer,
			artifact:     modelScopeArtifact(),
			md:           singlePodA5ArtifactServer(workercore.ModelDeploymentEngineVLLM),
		},
		{
			name:          "A5 SGLang single-Pod Server with Hub ArtifactRef accepted even when aws-efa-enabled=true",
			family:        nodefeature.AcceleratorFamilyAscend950,
			awsEFAEnabled: true,
			remotePolicy:  settings.ModelArtifactRemoteDeliveryPrefer,
			artifact:      hubArtifact(),
			md:            singlePodA5ArtifactServer(workercore.ModelDeploymentEngineSGLang),
		},
		{
			name:         "A5 vLLM single-Pod Server with PVC ArtifactRef accepted via standalone RDMA",
			family:       nodefeature.AcceleratorFamilyAscend950,
			remotePolicy: settings.ModelArtifactRemoteDeliveryPrefer,
			artifact:     pvcArtifact(),
			md:           singlePodA5ArtifactServer(workercore.ModelDeploymentEngineVLLM),
		},
		{
			name:         "A5 vLLM single-Pod Server with OCI Image ArtifactRef accepted via standalone RDMA",
			family:       nodefeature.AcceleratorFamilyAscend950,
			remotePolicy: settings.ModelArtifactRemoteDeliveryPrefer,
			artifact:     imageArtifact(),
			md:           singlePodA5ArtifactServer(workercore.ModelDeploymentEngineVLLM),
		},
		{
			name:         "A5 vLLM single-Pod Server with missing ArtifactRef accepted via standalone RDMA",
			family:       nodefeature.AcceleratorFamilyAscend950,
			remotePolicy: settings.ModelArtifactRemoteDeliveryPrefer,
			md:           singlePodA5ArtifactServer(workercore.ModelDeploymentEngineVLLM),
		},
		{
			name:         "A5 vLLM single-Pod Server with Hub ArtifactRef when remote delivery policy disabled accepted via standalone RDMA",
			family:       nodefeature.AcceleratorFamilyAscend950,
			remotePolicy: settings.ModelArtifactRemoteDeliveryDisabled,
			artifact:     hubArtifact(),
			md:           singlePodA5ArtifactServer(workercore.ModelDeploymentEngineVLLM),
		},
		{
			name:         "A5 SGLang symmetric P/D with PVC ArtifactRef rejected",
			family:       nodefeature.AcceleratorFamilyAscend950,
			remotePolicy: settings.ModelArtifactRemoteDeliveryPrefer,
			artifact:     pvcArtifact(),
			wantErrField: "spec.roles[0].resources.interface",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineSGLang,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.Kind = workercore.ModelDeploymentRoleKindPrefill
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.Kind = workercore.ModelDeploymentRoleKindDecode
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.KVCache = nil
				md.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "weights"}
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterSGLang}
				md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: workercore.ModelDeploymentKVTransferBackendHIXL}
				return md
			},
		},
		{
			name:         "A5 SGLang symmetric P/D with Hub ArtifactRef when remote delivery policy disabled rejected",
			family:       nodefeature.AcceleratorFamilyAscend950,
			remotePolicy: settings.ModelArtifactRemoteDeliveryDisabled,
			artifact:     hubArtifact(),
			wantErrField: "spec.roles[0].resources.interface",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineSGLang,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.Kind = workercore.ModelDeploymentRoleKindPrefill
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.Kind = workercore.ModelDeploymentRoleKindDecode
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.KVCache = nil
				md.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "weights"}
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterSGLang}
				md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: workercore.ModelDeploymentKVTransferBackendHIXL}
				return md
			},
		},
		{
			name:          "A5 SGLang symmetric P/D with Hub ArtifactRef accepted",
			family:        nodefeature.AcceleratorFamilyAscend950,
			awsEFAEnabled: true,
			remotePolicy:  settings.ModelArtifactRemoteDeliveryPrefer,
			artifact:      hubArtifact(),
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineSGLang,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.Kind = workercore.ModelDeploymentRoleKindPrefill
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.Kind = workercore.ModelDeploymentRoleKindDecode
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.KVCache = nil
				md.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "weights"}
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterSGLang}
				md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: workercore.ModelDeploymentKVTransferBackendHIXL}
				return md
			},
		},
		{
			name:         "A5 vLLM asymmetric P/D with ArtifactRef still rejected",
			family:       nodefeature.AcceleratorFamilyAscend950,
			artifact:     hubArtifact(),
			wantErrField: "spec.roles[0].resources.interface",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.Kind = workercore.ModelDeploymentRoleKindPrefill
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.Kind = workercore.ModelDeploymentRoleKindDecode
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)}
					}),
				)
				md.Spec.KVCache = nil
				md.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "weights"}
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				return md
			},
		},
		{
			name:         "A5 SGLang asymmetric P/D with ArtifactRef rejected",
			family:       nodefeature.AcceleratorFamilyAscend950,
			artifact:     hubArtifact(),
			wantErrField: "spec.roles[0].resources.interface",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineSGLang,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.Kind = workercore.ModelDeploymentRoleKindPrefill
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.Kind = workercore.ModelDeploymentRoleKindDecode
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)}
					}),
				)
				md.Spec.KVCache = nil
				md.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "weights"}
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterSGLang}
				md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: workercore.ModelDeploymentKVTransferBackendHIXL}
				return md
			},
		},
		{
			name:          "A5 SGLang asymmetric P/D with ArtifactRef and RDMA KVCache still rejected",
			family:        nodefeature.AcceleratorFamilyAscend950,
			artifact:      hubArtifact(),
			withRDMAStore: true,
			wantErrField:  "spec.roles[0].resources.interface",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineSGLang,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.Kind = workercore.ModelDeploymentRoleKindPrefill
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.Kind = workercore.ModelDeploymentRoleKindDecode
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)}
					}),
				)
				md.Spec.KVCache.PoolRef.Name = "chat"
				md.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "weights"}
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterSGLang}
				md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: workercore.ModelDeploymentKVTransferBackendHIXL}
				return md
			},
		},
		{
			name:          "A5 unrouted P/D with RDMA KVCache requesting interface on both halves accepted",
			family:        nodefeature.AcceleratorFamilyAscend950,
			withRDMAStore: true,
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineSGLang,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.Kind = workercore.ModelDeploymentRoleKindPrefill
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.Kind = workercore.ModelDeploymentRoleKindDecode
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.KVCache.PoolRef.Name = "chat"
				md.Spec.Router = nil
				return md
			},
		},
		{
			name:         "A5 vLLM Encode role with ArtifactRef requesting interface still rejected",
			family:       nodefeature.AcceleratorFamilyAscend950,
			artifact:     hubArtifact(),
			wantErrField: "spec.roles[0].resources.interface",
			md: func() *workercore.ModelDeployment {
				pvc := &core.PersistentVolumeClaimVolumeSource{ClaimName: "ec-cache"}
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "encode"
						r.Kind = workercore.ModelDeploymentRoleKindEncode
						r.ReplicaSize = 1
						r.AcceleratorType = "ascend-pool"
						r.AdditionalVolumes = []workercore.ModelDeploymentAdditionalVolume{{
							MountPath: "/shared/ec", PersistentVolumeClaim: pvc,
						}}
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.Kind = workercore.ModelDeploymentRoleKindPrefill
						r.AcceleratorType = "ascend-pool"
						r.AdditionalVolumes = []workercore.ModelDeploymentAdditionalVolume{{
							MountPath: "/shared/ec", PersistentVolumeClaim: pvc,
						}}
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.Kind = workercore.ModelDeploymentRoleKindDecode
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.Model.Name = "Qwen/Qwen2.5-VL-7B-Instruct"
				md.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "weights"}
				md.Spec.KVCache = nil
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: workercore.ModelDeploymentKVTransferBackendHIXL}
				return md
			},
		},
		{
			name:     "A5 vLLM single-Pod Server with ArtifactRef and conflicting load-format accepted via standalone RDMA",
			family:   nodefeature.AcceleratorFamilyAscend950,
			artifact: hubArtifact(),
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "server"
						r.Kind = workercore.ModelDeploymentRoleKindServer
						r.AcceleratorType = "ascend-pool"
						r.ExtraArgs = []string{"--load-format=safetensors"}
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.KVCache = nil
				md.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "weights"}
				return md
			},
		},
		{
			name:     "A2 910B single-Pod Server with ArtifactRef requesting interface accepted via standalone RDMA",
			family:   "910B",
			artifact: hubArtifact(),
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "server"
						r.Kind = workercore.ModelDeploymentRoleKindServer
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.KVCache = nil
				md.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "weights"}
				return md
			},
		},
		{
			name:         "A2 910B multi-Pod Server with ArtifactRef requesting interface rejected",
			family:       "910B",
			artifact:     hubArtifact(),
			wantErrField: "spec.roles[0].resources.interface",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "server"
						r.Kind = workercore.ModelDeploymentRoleKindServer
						r.ReplicaSize = 2
						r.AcceleratorType = "ascend-pool"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
				)
				md.Spec.KVCache = nil
				md.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "weights"}
				return md
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			policy := tc.remotePolicy
			if policy == "" {
				policy = settings.ModelArtifactRemoteDeliveryPrefer
			}
			settingtest.MergeDelegatedSettings(t, map[string]string{
				"aws-efa-enabled":                       strconv.FormatBool(tc.awsEFAEnabled),
				"model-artifact-remote-delivery-policy": policy,
			})
			objs := []ctrlcli.Object{ascendType("ascend-pool", tc.family)}
			if tc.withCANNStore {
				objs = append(objs, cannKVCache()...)
			}
			if tc.withRDMAStore {
				rdmaObjs := kvCacheFixture()
				rdmaObjs[2].(*workercore.KVCacheBackend).Spec.Transport.Protocol = "RDMA"
				objs = append(objs, rdmaObjs...)
			}
			if tc.artifact != nil {
				objs = append(objs, tc.artifact.DeepCopy())
			}
			w := newModelDeploymentWebhookWith(objs)
			_, err := w.ValidateCreate(context.Background(), tc.md())
			if tc.wantErrField == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErrField)
			assert.Contains(t, err.Error(), "no effective RDMA or EFA")
		})
	}
}

func TestModelDeploymentWebhook_AscendA5InterfaceUpdateRejudge(t *testing.T) {
	settingtest.MergeDelegatedSettings(t, map[string]string{
		"model-artifact-remote-delivery-policy": settings.ModelArtifactRemoteDeliveryPrefer,
	})
	qty1 := resource.MustParse("1")
	ascendA5 := servingInstanceType("atlas-950", 8, func(it *worker.InstanceType) {
		it.Status.Detail.Manufacturer = nodefeature.ManufacturerAscend
		it.Status.Detail.Family = nodefeature.AcceleratorFamilyAscend950
	})
	hubWeights := &workercore.ModelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "weights"},
		Spec: workercore.ModelArtifactSpec{
			Source: workercore.ModelArtifactSource{
				HuggingFace: &workercore.ModelArtifactHubSource{Repository: "Qwen/Qwen2.5-72B-Instruct"},
			},
		},
	}
	objs := kvCacheFixture()
	objs[2].(*workercore.KVCacheBackend).Spec.Transport.Protocol = "CANN"
	objs = append(objs, ascendA5, hubWeights)

	buildStored := func(t *testing.T) (*ModelDeploymentWebhook, *workercore.ModelDeployment) {
		t.Helper()
		md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "prefill"
				r.Kind = workercore.ModelDeploymentRoleKindPrefill
				r.AcceleratorType = "atlas-950"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: ptr.To(qty1),
					Interface:   ptr.To(qty1),
				}
			}),
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "decode"
				r.Kind = workercore.ModelDeploymentRoleKindDecode
				r.AcceleratorType = "atlas-950"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: ptr.To(qty1),
					Interface:   ptr.To(qty1),
				}
			}),
		)
		md.Spec.KVCache.PoolRef.Name = "chat"
		md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
		md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: workercore.ModelDeploymentKVTransferBackendHIXL}
		w := newModelDeploymentWebhookWith(objs)
		_, err := w.ValidateCreate(context.Background(), md)
		require.NoError(t, err)
		return w, md
	}

	t.Run("sibling dropping interface under HIXL rejudges unchanged prefill role", func(t *testing.T) {
		w, old := buildStored(t)
		newer := old.DeepCopy()
		newer.Spec.Roles[1].Resources.Interface = nil

		_, err := w.ValidateUpdate(context.Background(), old, newer)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.roles[0].resources.interface")
		assert.Contains(t, err.Error(), "no effective RDMA or EFA")
	})

	t.Run("routed A5 SGLang RDMA-store P/D without artifactRef rejudges unchanged prefill when decode drops interface", func(t *testing.T) {
		rdmaObjs := kvCacheFixture()
		rdmaObjs[2].(*workercore.KVCacheBackend).Spec.Transport.Protocol = "RDMA"
		rdmaObjs = append(rdmaObjs, ascendA5)
		md := modelDeployment(workercore.ModelDeploymentEngineSGLang,
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "prefill"
				r.Kind = workercore.ModelDeploymentRoleKindPrefill
				r.AcceleratorType = "atlas-950"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: ptr.To(qty1),
					Interface:   ptr.To(qty1),
				}
			}),
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "decode"
				r.Kind = workercore.ModelDeploymentRoleKindDecode
				r.AcceleratorType = "atlas-950"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: ptr.To(qty1),
					Interface:   ptr.To(qty1),
				}
			}),
		)
		md.Spec.KVCache.PoolRef.Name = "chat"
		md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterSGLang}
		md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: workercore.ModelDeploymentKVTransferBackendHIXL}
		w := newModelDeploymentWebhookWith(rdmaObjs)
		_, err := w.ValidateCreate(context.Background(), md)
		require.NoError(t, err)

		newer := md.DeepCopy()
		newer.Spec.Roles[1].Resources.Interface = nil
		_, err = w.ValidateUpdate(context.Background(), md, newer)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.roles[0].resources.interface")
		assert.Contains(t, err.Error(), "no effective RDMA or EFA")
	})

	t.Run("unrouted asymmetric A5 SGLang RDMA-store P/D rejects adding router on update", func(t *testing.T) {
		rdmaObjs := kvCacheFixture()
		rdmaObjs[2].(*workercore.KVCacheBackend).Spec.Transport.Protocol = "RDMA"
		rdmaObjs = append(rdmaObjs, ascendA5)
		md := modelDeployment(workercore.ModelDeploymentEngineSGLang,
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "prefill"
				r.Kind = workercore.ModelDeploymentRoleKindPrefill
				r.AcceleratorType = "atlas-950"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: ptr.To(qty1),
					Interface:   ptr.To(qty1),
				}
			}),
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "decode"
				r.Kind = workercore.ModelDeploymentRoleKindDecode
				r.AcceleratorType = "atlas-950"
				r.Resources = &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)}
			}),
		)
		md.Spec.KVCache.PoolRef.Name = "chat"
		md.Spec.Router = nil
		w := newModelDeploymentWebhookWith(rdmaObjs)
		_, err := w.ValidateCreate(context.Background(), md)
		require.NoError(t, err)

		newer := md.DeepCopy()
		newer.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterSGLang}
		_, err = w.ValidateUpdate(context.Background(), md, newer)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.roles[0].resources.interface")
		assert.Contains(t, err.Error(), "no effective RDMA or EFA")
	})

	t.Run("removing spec.router under HIXL rejudges both halves even with CANN KVCache", func(t *testing.T) {
		w, old := buildStored(t)
		newer := old.DeepCopy()
		newer.Spec.Router = nil

		_, err := w.ValidateUpdate(context.Background(), old, newer)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.roles[0].resources.interface")
		assert.Contains(t, err.Error(), "spec.roles[1].resources.interface")
	})

	t.Run("scaling replicas does not reject valid A5 Host RoCE pair", func(t *testing.T) {
		w, old := buildStored(t)
		newer := old.DeepCopy()
		newer.Spec.Roles[0].Replicas = 2

		_, err := w.ValidateUpdate(context.Background(), old, newer)
		require.NoError(t, err)
	})

	t.Run("adding conflicting load-format on A5 SGLang remote symmetric P/D rejudges and rejects interface", func(t *testing.T) {
		w := newModelDeploymentWebhookWith(objs)
		old := modelDeployment(workercore.ModelDeploymentEngineSGLang,
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "prefill"
				r.Kind = workercore.ModelDeploymentRoleKindPrefill
				r.AcceleratorType = "atlas-950"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: ptr.To(qty1),
					Interface:   ptr.To(qty1),
				}
			}),
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "decode"
				r.Kind = workercore.ModelDeploymentRoleKindDecode
				r.AcceleratorType = "atlas-950"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: ptr.To(qty1),
					Interface:   ptr.To(qty1),
				}
			}),
		)
		old.Spec.KVCache = nil
		old.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "weights"}
		old.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterSGLang}
		old.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: workercore.ModelDeploymentKVTransferBackendHIXL}
		_, err := w.ValidateCreate(context.Background(), old)
		require.NoError(t, err)

		newer := old.DeepCopy()
		newer.Spec.Roles[0].ExtraArgs = []string{"--load-format=safetensors"}
		_, err = w.ValidateUpdate(context.Background(), old, newer)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.roles[0].resources.interface")
		assert.Contains(t, err.Error(), "no effective RDMA or EFA")
	})

	t.Run("A5 SGLang remote symmetric P/D rejudges when sibling drops interface or router removed", func(t *testing.T) {
		w := newModelDeploymentWebhookWith(objs)
		old := modelDeployment(workercore.ModelDeploymentEngineSGLang,
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "prefill"
				r.Kind = workercore.ModelDeploymentRoleKindPrefill
				r.AcceleratorType = "atlas-950"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: ptr.To(qty1),
					Interface:   ptr.To(qty1),
				}
			}),
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "decode"
				r.Kind = workercore.ModelDeploymentRoleKindDecode
				r.AcceleratorType = "atlas-950"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: ptr.To(qty1),
					Interface:   ptr.To(qty1),
				}
			}),
		)
		old.Spec.KVCache = nil
		old.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "weights"}
		old.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterSGLang}
		old.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: workercore.ModelDeploymentKVTransferBackendHIXL}
		_, err := w.ValidateCreate(context.Background(), old)
		require.NoError(t, err)

		dropped := old.DeepCopy()
		dropped.Spec.Roles[1].Resources.Interface = nil
		_, err = w.ValidateUpdate(context.Background(), old, dropped)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.roles[0].resources.interface")

		unrouted := old.DeepCopy()
		unrouted.Spec.Router = nil
		_, err = w.ValidateUpdate(context.Background(), old, unrouted)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.roles[0].resources.interface")
		assert.Contains(t, err.Error(), "spec.roles[1].resources.interface")
	})

	t.Run("resizing single-Pod SGLang Server from size 1 to 2 with interface=1 rejudges and rejects", func(t *testing.T) {
		w := newModelDeploymentWebhookWith([]ctrlcli.Object{ascendA5})
		old := modelDeployment(workercore.ModelDeploymentEngineSGLang,
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "server"
				r.Kind = workercore.ModelDeploymentRoleKindServer
				r.AcceleratorType = "atlas-950"
				r.ReplicaSize = 1
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: ptr.To(qty1),
					Interface:   ptr.To(qty1),
				}
			}),
		)
		old.Spec.KVCache = nil
		_, err := w.ValidateCreate(context.Background(), old)
		require.NoError(t, err, "single-Pod Server grants standalone RDMA on create")

		newer := old.DeepCopy()
		newer.Spec.Roles[0].ReplicaSize = 2
		_, err = w.ValidateUpdate(context.Background(), old, newer)
		require.Error(t, err, "growing SGLang Server from size 1 to 2 drops standalone RDMA eligibility")
		assert.Contains(t, err.Error(), "spec.roles[0].resources.interface")
		assert.Contains(t, err.Error(), "no effective RDMA or EFA")
	})
}

func TestModelDeploymentWebhook_AscendA5RemotePolicyReadFailClosed(t *testing.T) {
	qty1 := resource.MustParse("1")
	ascendA5 := servingInstanceType("atlas-950", 8, func(it *worker.InstanceType) {
		it.Status.Detail.Manufacturer = nodefeature.ManufacturerAscend
		it.Status.Detail.Family = nodefeature.AcceleratorFamilyAscend950
	})
	hubWeights := &workercore.ModelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "weights"},
		Spec: workercore.ModelArtifactSpec{
			Source: workercore.ModelArtifactSource{
				HuggingFace: &workercore.ModelArtifactHubSource{Repository: "Qwen/Qwen2.5-72B-Instruct"},
			},
		},
	}
	objs := kvCacheFixture()
	objs[2].(*workercore.KVCacheBackend).Spec.Transport.Protocol = "CANN"
	objs = append(objs, ascendA5, hubWeights)
	w := newModelDeploymentWebhookWith(objs)

	origPolicyReader := modelDeploymentRemoteDeliveryPolicyValue
	t.Cleanup(func() { modelDeploymentRemoteDeliveryPolicyValue = origPolicyReader })

	t.Run("missing settings secret or key resolves default Prefer cleanly", func(t *testing.T) {
		settingtest.MergeDelegatedSettings(t, map[string]string{"aws-efa-enabled": "false"})
		val, err := resolveModelDeploymentRemoteDeliveryPolicy(context.Background())
		require.NoError(t, err)
		assert.Equal(t, settings.ModelArtifactRemoteDeliveryPrefer, val)
	})

	var policyReadCalls int
	modelDeploymentRemoteDeliveryPolicyValue = func(context.Context) (string, error) {
		policyReadCalls++
		return settings.ModelArtifactRemoteDeliveryPrefer, fmt.Errorf(
			"get value of setting %s: %w",
			settings.ModelArtifactRemoteDeliveryPolicy.Name(),
			kerrors.NewServiceUnavailable("settings store unavailable"),
		)
	}

	t.Run("weight-only Ascend A5 SGLang symmetric P/D fails closed on transient policy read error", func(t *testing.T) {
		policyReadCalls = 0
		md := modelDeployment(workercore.ModelDeploymentEngineSGLang,
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "prefill"
				r.Kind = workercore.ModelDeploymentRoleKindPrefill
				r.AcceleratorType = "atlas-950"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: ptr.To(qty1),
					Interface:   ptr.To(qty1),
				}
			}),
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "decode"
				r.Kind = workercore.ModelDeploymentRoleKindDecode
				r.AcceleratorType = "atlas-950"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: ptr.To(qty1),
					Interface:   ptr.To(qty1),
				}
			}),
		)
		md.Spec.KVCache = nil
		md.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "weights"}
		md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterSGLang}
		md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: workercore.ModelDeploymentKVTransferBackendHIXL}

		_, err := w.ValidateCreate(context.Background(), md)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read remote delivery policy")
		assert.Equal(t, 1, policyReadCalls)
	})

	t.Run("standalone single-Pod Ascend A5 Hub Server succeeds without reading remote policy", func(t *testing.T) {
		policyReadCalls = 0
		md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "server"
				r.Kind = workercore.ModelDeploymentRoleKindServer
				r.AcceleratorType = "atlas-950"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: ptr.To(qty1),
					Interface:   ptr.To(qty1),
				}
			}),
		)
		md.Spec.KVCache = nil
		md.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "weights"}

		_, err := w.ValidateCreate(context.Background(), md)
		require.NoError(t, err)
		assert.Zero(t, policyReadCalls)
	})

	t.Run("independent Ascend A5 KV leg succeeds without reading remote policy", func(t *testing.T) {
		policyReadCalls = 0
		md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
			role(func(r *workercore.ModelDeploymentRole) {
				r.Name = "server"
				r.Kind = workercore.ModelDeploymentRoleKindServer
				r.AcceleratorType = "atlas-950"
				r.Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: ptr.To(qty1),
					Interface:   ptr.To(qty1),
				}
			}),
		)
		md.Spec.KVCache.PoolRef.Name = "chat"
		md.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "weights"}

		_, err := w.ValidateCreate(context.Background(), md)
		require.NoError(t, err)
		assert.Zero(t, policyReadCalls)
	})
}

// fabricPoolFixture is kvCacheFixture with the backend's transport replaced and, when members are
// given, its managed member groups, for the cases about what a pool's transport asks of the engine
// that writes to it.
func fabricPoolFixture(protocol string, members ...workercore.KVCacheBackendMember) []ctrlcli.Object {
	objs := kvCacheFixture()
	backend := objs[2].(*workercore.KVCacheBackend)
	backend.Spec.Transport.Protocol = protocol
	if members != nil {
		backend.Spec.Connection.Managed = &workercore.KVCacheBackendManaged{Members: members}
	}

	return objs
}

// atFixturePool points a deployment at the Binding kvCacheFixture carries.
func atFixturePool(md *workercore.ModelDeployment) *workercore.ModelDeployment {
	md.Spec.KVCache.PoolRef.Name = "chat"
	return md
}

// storeRole is a role of the given kind requesting the given interface count, or none when the
// count is "unset".
func storeRole(name string, kind workercore.ModelDeploymentRoleKind, iface, acceleratorType string) workercore.ModelDeploymentRole {
	return role(func(r *workercore.ModelDeploymentRole) {
		r.Name, r.Kind, r.AcceleratorType = name, kind, acceleratorType
		if iface != "unset" {
			r.Resources = &workercore.ModelDeploymentRoleResources{Interface: ptr.To(resource.MustParse(iface))}
		}
	})
}

// countingReaderWebhook builds the handler over one API-server view and counts, by kind, every read
// of the Binding, the pool and the backend, so "performs no read" is an observation rather than an
// inference from state that looks unchanged. The view is expanded the way newModelDeploymentWebhookWith
// expands it.
func countingReaderWebhook(live []ctrlcli.Object, reads *map[string]int) *ModelDeploymentWebhook {
	var expanded []ctrlcli.Object
	hasAcc := make(map[string]bool)
	for _, obj := range live {
		if at, ok := obj.(*worker.AcceleratorType); ok {
			hasAcc[at.Name] = true
		}
	}
	for _, obj := range live {
		expanded = append(expanded, obj)
		if it, ok := obj.(*worker.InstanceType); ok && !hasAcc[it.Name] && it.Spec.Acceleratable {
			expanded = append(expanded, acceleratorTypeFromInstanceType(it))
		}
	}

	return &ModelDeploymentWebhook{
		APIReader: ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(expanded...).
			WithInterceptorFuncs(ctrlinterceptor.Funcs{
				Get: func(ctx context.Context, c ctrlcli.WithWatch, key ctrlcli.ObjectKey, obj ctrlcli.Object,
					opts ...ctrlcli.GetOption,
				) error {
					// The object's kind is empty until the client fills it, so the count is keyed
					// on the Go type.
					switch obj.(type) {
					case *workercore.KVCachePoolBinding:
						(*reads)["KVCachePoolBinding"]++
					case *workercore.KVCachePool:
						(*reads)["KVCachePool"]++
					case *workercore.KVCacheBackend:
						(*reads)["KVCacheBackend"]++
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build(),
	}
}

// TestModelDeploymentWebhook_WarnsAStoreRoleWithoutAnInterface covers the admission warning end to
// end: every case admits (err == nil), and the ones that warn say the role, the pool, its transports
// and the field to set.
//
// IT WARNS AND NEVER REFUSES. A pool whose every transport reaches the host's fabric refuses a client
// that holds no fabric interface, and the deployment then serves every request while writing nothing
// to the pool. Nothing in the object says so until traffic, so admission points at the field.
func TestModelDeploymentWebhook_WarnsAStoreRoleWithoutAnInterface(t *testing.T) {
	const nvidia, ascend = "h20-8x", "ascend-pool"
	ascendType := servingInstanceType(ascend, 8, func(it *worker.InstanceType) {
		it.Status.Detail.Manufacturer = nodefeature.ManufacturerAscend
		it.Status.Detail.Family = nodefeature.AcceleratorFamilyAscend950
	})
	nvidiaType := servingInstanceType(nvidia, 8)
	managed := func(count *int32) workercore.KVCacheBackendMember {
		return workercore.KVCacheBackendMember{
			NodeSelector: map[string]string{"cache": "dram"}, Medium: "DRAM",
			CapacityPerMember: resource.MustParse("64Gi"), FabricInterfaceCount: count,
		}
	}
	server := func(iface, acceleratorType string) *workercore.ModelDeployment {
		return atFixturePool(modelDeployment(workercore.ModelDeploymentEngineVLLM,
			storeRole("server", workercore.ModelDeploymentRoleKindServer, iface, acceleratorType)))
	}
	routed := func() *workercore.ModelDeployment {
		return atFixturePool(modelDeployment(workercore.ModelDeploymentEngineVLLM,
			storeRole("prefill", workercore.ModelDeploymentRoleKindPrefill, "1", nvidia),
			storeRole("decode", workercore.ModelDeploymentRoleKindDecode, "0", nvidia)))
	}
	one := int32(1)

	testCases := []struct {
		name        string
		md          *workercore.ModelDeployment
		live        []ctrlcli.Object
		wantWarning string
	}{
		{
			name:        "an rdma pool",
			md:          server("0", nvidia),
			live:        append([]ctrlcli.Object{nvidiaType.DeepCopy()}, fabricPoolFixture("RDMA")...),
			wantWarning: `spec.roles[0].resources.interface: role "server" writes to kv cache pool "shared" over [rdma]`,
		},
		{
			name:        "an efa pool and the interface left unset",
			md:          server("unset", nvidia),
			live:        append([]ctrlcli.Object{nvidiaType.DeepCopy()}, fabricPoolFixture("EFA")...),
			wantWarning: `spec.roles[0].resources.interface: role "server" writes to kv cache pool "shared" over [efa]`,
		},
		{
			name: "a tcp pool never warns",
			md:   server("0", nvidia),
			live: append([]ctrlcli.Object{nvidiaType.DeepCopy()}, fabricPoolFixture("TCP")...),
		},
		{
			name:        "an ascend pool on host roce",
			md:          server("0", ascend),
			live:        append([]ctrlcli.Object{ascendType.DeepCopy()}, fabricPoolFixture("CANN", managed(&one))...),
			wantWarning: `spec.roles[0].resources.interface: role "server" writes to kv cache pool "shared" over [ascend]`,
		},
		{
			name: "an ascend pool that stays off the host fabric never warns",
			md:   server("0", ascend),
			live: append([]ctrlcli.Object{ascendType.DeepCopy()}, fabricPoolFixture("CANN", managed(nil))...),
		},
		{
			name: "an ascend pool mixing host roce and ub never warns",
			md:   server("0", ascend),
			live: append([]ctrlcli.Object{ascendType.DeepCopy()}, fabricPoolFixture("CANN", managed(&one), managed(nil))...),
		},
		{
			// A disaggregated vLLM decoder keeps off the store, and adding an interface to it would
			// move the direct transfer onto the fabric.
			name: "a routed pair whose decoder requests no interface",
			md: func() *workercore.ModelDeployment {
				md := routed()
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				return md
			}(),
			live: append([]ctrlcli.Object{nvidiaType.DeepCopy()}, fabricPoolFixture("RDMA")...),
		},
		{
			// An encoder stage holds no KV cache, and admission refuses a pool on a deployment that
			// carries one; the pair behind it requests its interfaces.
			name: "an encoder stage that requests no interface",
			md: func() *workercore.ModelDeployment {
				md := routed()
				md.Spec.KVCache = nil
				md.Spec.Roles[1].Resources.Interface = ptr.To(resource.MustParse("1"))
				md.Spec.Roles = append([]workercore.ModelDeploymentRole{
					storeRole("encode", workercore.ModelDeploymentRoleKindEncode, "0", nvidia),
				}, md.Spec.Roles...)
				md.Spec.Roles[0].ReplicaSize = 1
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				return md
			}(),
			live: append([]ctrlcli.Object{nvidiaType.DeepCopy()}, fabricPoolFixture("RDMA")...),
		},
		{
			name: "a take-over role renders no store client",
			md: atFixturePool(modelDeployment(workercore.ModelDeploymentEngineVLLM,
				role(func(r *workercore.ModelDeploymentRole) {
					r.Command = []string{"/bin/my-server"}
					r.Resources = &workercore.ModelDeploymentRoleResources{Interface: ptr.To(resource.MustParse("0"))}
				}))),
			live: append([]ctrlcli.Object{nvidiaType.DeepCopy()}, fabricPoolFixture("RDMA")...),
		},
		{
			name: "a role that requests an interface",
			md:   server("1", nvidia),
			live: append([]ctrlcli.Object{nvidiaType.DeepCopy()}, fabricPoolFixture("RDMA")...),
		},
		{
			// A Binding that does not exist yet is admitted today; a warning is not the place to
			// turn that into a refusal.
			name: "a binding that does not exist",
			md:   server("0", nvidia),
			live: append([]ctrlcli.Object{nvidiaType.DeepCopy()}, fabricPoolFixture("RDMA")[:2]...),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			w := newModelDeploymentWebhookWith(tc.live)

			warnings, err := w.ValidateCreate(context.Background(), tc.md)
			require.NoError(t, err, "the warning never refuses")
			if tc.wantWarning == "" {
				assert.Empty(t, warnings)
				return
			}
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0], tc.wantWarning)
			assert.Contains(t, warnings[0], "needs a fabric interface on the engine")
		})
	}
}

// TestModelDeploymentWebhook_StoreInterfaceWarningOnUpdate pins when an update repeats the warning:
// only for a role whose own inputs moved. The reconciler's writes are updates too, and one that
// scales replicas alone must neither repeat a warning nobody reads nor read a single object.
func TestModelDeploymentWebhook_StoreInterfaceWarningOnUpdate(t *testing.T) {
	live := func() []ctrlcli.Object {
		return append([]ctrlcli.Object{servingInstanceType("h20-8x", 8)}, fabricPoolFixture("RDMA")...)
	}
	bound := func(iface string) *workercore.ModelDeployment {
		return atFixturePool(modelDeployment(workercore.ModelDeploymentEngineVLLM,
			storeRole("server", workercore.ModelDeploymentRoleKindServer, iface, "h20-8x")))
	}

	t.Run("a_replicas_only_update_reads_nothing", func(t *testing.T) {
		reads := map[string]int{}
		w := countingReaderWebhook(live(), &reads)
		old := bound("0")
		md := old.DeepCopy()
		md.Spec.Roles[0].Replicas++

		warnings, err := w.ValidateUpdate(context.Background(), old, md)
		require.NoError(t, err)
		assert.Empty(t, warnings)
		assert.Empty(t, reads,
			"neither the Binding, the pool nor the backend is read for an update that moved no input")
	})

	t.Run("a_deleting_object_is_never_warned", func(t *testing.T) {
		w := newModelDeploymentWebhookWith([]ctrlcli.Object{servingInstanceType("h20-8x", 8)})
		old := bound("0")
		now := meta.Now()
		old.DeletionTimestamp, old.DeletionGracePeriodSeconds = &now, ptr.To[int64](30)
		md := old.DeepCopy()
		md.SetFinalizers(append(md.GetFinalizers(), "gpustack.ai/finalizer"))

		warnings, err := w.ValidateUpdate(context.Background(), old, md)
		require.NoError(t, err)
		assert.Empty(t, warnings)
	})

	// THE SAME COUNTER ON AN UPDATE THAT MOVED AN INPUT is what shows the empty count above is a
	// property of the update and not of the counter.
	t.Run("dropping_the_interface_warns_again", func(t *testing.T) {
		reads := map[string]int{}
		w := countingReaderWebhook(live(), &reads)

		warnings, err := w.ValidateUpdate(context.Background(), bound("1"), bound("0"))
		require.NoError(t, err)
		assert.Len(t, warnings, 1)
		assert.Equal(t, map[string]int{
			"KVCachePoolBinding": 1, "KVCachePool": 1, "KVCacheBackend": 1,
		}, reads, "the Binding, the pool and the backend are each read once to judge the transports")
	})

	t.Run("a_take_over_role_turned_managed_warns", func(t *testing.T) {
		w := newModelDeploymentWebhookWith(live())
		old := bound("0")
		old.Spec.Roles[0].Command = []string{"/bin/my-server"}

		warnings, err := w.ValidateUpdate(context.Background(), old, bound("0"))
		require.NoError(t, err)
		assert.Len(t, warnings, 1)
	})
}

func TestValidateModelDeploymentConfigMapKernelMountForbidden(t *testing.T) {
	cases := []struct {
		name        string
		mountPath   string
		configMap   bool
		withModel   bool
		withKernel  bool
		forgerBound bool
		wantReason  string
		wantErr     bool
	}{
		{
			name:       "exact kernel mount path with ConfigMap is forbidden",
			mountPath:  "/var/lib/gpustack/kernels",
			configMap:  true,
			wantReason: modelDeploymentConfigMapKernelMountForbiddenReason,
			wantErr:    true,
		},
		{
			name:       "trailing slash kernel mount path with ConfigMap is forbidden",
			mountPath:  "/var/lib/gpustack/kernels/",
			configMap:  true,
			wantReason: modelDeploymentConfigMapKernelMountForbiddenReason,
			wantErr:    true,
		},
		{
			name:       "unclean parent traversal to kernel mount path with ConfigMap is forbidden",
			mountPath:  "/var/lib/gpustack/other/../kernels",
			configMap:  true,
			wantReason: modelDeploymentConfigMapKernelMountForbiddenReason,
			wantErr:    true,
		},
		{
			name:       "parent mount path with ConfigMap is forbidden",
			mountPath:  "/var/lib/gpustack",
			configMap:  true,
			withModel:  true,
			wantReason: modelDeploymentConfigMapKernelMountForbiddenReason,
			wantErr:    true,
		},
		{
			name:       "root mount path with ConfigMap is forbidden",
			mountPath:  "/",
			configMap:  true,
			wantReason: modelDeploymentConfigMapKernelMountForbiddenReason,
			wantErr:    true,
		},
		{
			name:       "child mount path under kernels with ConfigMap is forbidden",
			mountPath:  "/var/lib/gpustack/kernels/foo",
			configMap:  true,
			wantReason: modelDeploymentConfigMapKernelMountForbiddenReason,
			wantErr:    true,
		},
		{
			name:      "sibling directory name with ConfigMap is allowed",
			mountPath: "/var/lib/gpustack/kernels-other",
			configMap: true,
			wantErr:   false,
		},
		{
			name:      "unrelated ConfigMap mount path is allowed",
			mountPath: "/etc/custom-config",
			configMap: true,
			wantErr:   false,
		},
		{
			name:      "non-ConfigMap secret mount at kernels path allowed when kernelArtifactRef unset",
			mountPath: "/var/lib/gpustack/kernels",
			configMap: false,
			wantErr:   false,
		},
		{
			name:       "non-ConfigMap secret mount overlapping kernels path rejected when kernelArtifactRef set",
			mountPath:  "/var/lib/gpustack/kernels/custom",
			configMap:  false,
			withKernel: true,
			wantReason: "kernelArtifactRef",
			wantErr:    true,
		},
		{
			name:        "non-ConfigMap secret mount overlapping kernels path rejected when forger-binding set",
			mountPath:   "/var/lib/gpustack/kernels",
			configMap:   false,
			forgerBound: true,
			wantReason:  "/var/lib/gpustack/kernels",
			wantErr:     true,
		},
		{
			name:        "non-ConfigMap secret mount at sibling path allowed when forger-binding set",
			mountPath:   "/var/lib/gpustack/kernels-other",
			configMap:   false,
			forgerBound: true,
			wantErr:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			md := modelDeployment(workercore.ModelDeploymentEngineVLLM)
			if tc.withModel {
				md.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "weights-art"}
			}
			if tc.withKernel {
				md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
			}
			if tc.forgerBound {
				md.Annotations = map[string]string{
					workercore.ModelDeploymentForgerBindingAnnotationKey: `{"forgerName":"qwen-forger","forgerUID":"forger-uid-1","term":1}`,
				}
			}
			av := workercore.ModelDeploymentAdditionalVolume{
				MountPath: tc.mountPath,
			}
			if tc.configMap {
				av.ConfigMap = &core.LocalObjectReference{Name: "bad-kernels"}
			} else {
				av.Secret = &core.LocalObjectReference{Name: "some-secret"}
			}
			md.Spec.Roles[0].AdditionalVolumes = []workercore.ModelDeploymentAdditionalVolume{av}

			errs := validateModelDeployment(md, nil)
			if !tc.wantErr {
				assert.Empty(t, errs)
				return
			}
			require.NotEmpty(t, errs)
			assert.Contains(t, errs.ToAggregate().Error(), tc.wantReason)
		})
	}
}

func TestValidateModelDeploymentRoleKernelArtifactRefScope(t *testing.T) {
	cases := []struct {
		name      string
		engine    string
		mutate    func(*workercore.ModelDeployment)
		wantField string
		wantMsg   string
	}{
		{
			name:   "eligible vLLM Server role with kernelArtifactRef",
			engine: workercore.ModelDeploymentEngineVLLM,
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
			},
		},
		{
			name:   "eligible SGLang Server role with kernelArtifactRef",
			engine: workercore.ModelDeploymentEngineSGLang,
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
			},
		},
		{
			name:   "empty kernelArtifactRef name is rejected",
			engine: workercore.ModelDeploymentEngineVLLM,
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: ""}
			},
			wantField: "spec.roles[0].kernelArtifactRef.name",
		},
		{
			name:   "Encode role rejects kernelArtifactRef",
			engine: workercore.ModelDeploymentEngineVLLM,
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindEncode
				md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
			},
			wantField: "spec.roles[0].kernelArtifactRef",
			wantMsg:   "Encode",
		},
		{
			name:   "CPU-only role rejects kernelArtifactRef",
			engine: workercore.ModelDeploymentEngineVLLM,
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].AcceleratorType = ""
				md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
			},
			wantField: "spec.roles[0].kernelArtifactRef",
			wantMsg:   "CPU-only",
		},
		{
			name:   "unmanaged role with command rejects kernelArtifactRef",
			engine: workercore.ModelDeploymentEngineVLLM,
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Command = []string{"python3", "-m", "custom"}
				md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
			},
			wantField: "spec.roles[0].kernelArtifactRef",
			wantMsg:   "unmanaged",
		},
		{
			name:   "Elastic EP role rejects kernelArtifactRef",
			engine: workercore.ModelDeploymentEngineVLLM,
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].RuntimeControl = &workercore.ModelDeploymentRoleRuntimeControl{
					Parameters: map[string]string{
						runtimecontrol.ParamElasticDataParallelWidth: "2",
					},
				}
				md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
			},
			wantField: "spec.roles[0].kernelArtifactRef",
			wantMsg:   "Elastic EP",
		},
		{
			name:   "SGLang-Ray role rejects kernelArtifactRef",
			engine: workercore.ModelDeploymentEngineSGLang,
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].ExtraArgs = []string{"--distributed-executor-backend=ray"}
				md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
			},
			wantField: "spec.roles[0].kernelArtifactRef",
			wantMsg:   "SGLang Ray",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			md := modelDeployment(tc.engine)
			tc.mutate(md)

			errs := validateModelDeploymentRoleKernelArtifactRef(md, &md.Spec.Roles[0], field.NewPath("spec", "roles").Index(0))
			if tc.wantField == "" {
				assert.Empty(t, errs)
				return
			}
			require.NotEmpty(t, errs)
			fields := make([]string, 0, len(errs))
			for _, e := range errs {
				fields = append(fields, e.Field)
			}
			assert.Contains(t, fields, tc.wantField)
			if tc.wantMsg != "" {
				assert.Contains(t, errs.ToAggregate().Error(), tc.wantMsg)
			}
		})
	}
}

func forgerBoundModelDeployment() *workercore.ModelDeployment {
	md := modelDeployment(workercore.ModelDeploymentEngineVLLM)
	md.Annotations = map[string]string{
		workercore.ModelDeploymentForgerBindingAnnotationKey: `{"forgerName":"qwen-forger","forgerUID":"forger-uid-1","term":1}`,
	}
	return md
}

func modelDeploymentFenceWebhookWithObjects(objs ...ctrlcli.Object) *ModelDeploymentWebhook {
	builder := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme)
	if len(objs) > 0 {
		builder = builder.WithObjects(objs...)
	}
	return &ModelDeploymentWebhook{
		APIReader:      builder.Build(),
		Namespace:      testFenceNamespace,
		ServiceAccount: testFenceServiceAccount,
	}
}

func TestValidateModelDeploymentForgerFenceAndScalerCoexistence(t *testing.T) {
	forger := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "qwen-forger", UID: "forger-uid-1"},
	}
	scaler := &workercore.ModelDeploymentScaler{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "qwen-scaler", UID: "uid-1"},
	}

	cases := []struct {
		name      string
		objs      []ctrlcli.Object
		operator  bool
		mutate    func(old, md *workercore.ModelDeployment)
		wantField string
	}{
		{
			name: "user cannot set kernelArtifactRef on a forger-bound deployment",
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
			},
			wantField: "spec.roles",
		},
		{
			name: "user cannot clear kernelArtifactRef on a forger-bound deployment",
			mutate: func(old, md *workercore.ModelDeployment) {
				old.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
				md.Spec.Roles[0].KernelArtifactRef = nil
			},
			wantField: "spec.roles",
		},
		{
			name: "user cannot rename a role on a forger-bound deployment",
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Name = "renamed"
			},
			wantField: "spec.roles",
		},
		{
			name: "user may edit image and replicas on a forger-only-bound deployment",
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Image = "vllm/vllm-openai:v0.9.0"
				md.Spec.Roles[0].Replicas++
			},
		},
		{
			name: "user cannot modify forger-binding annotation",
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey] = `{"forgerName":"other","forgerUID":"uid-2","term":2}`
			},
			wantField: "metadata.annotations[" + workercore.ModelDeploymentForgerBindingAnnotationKey + "]",
		},
		{
			name: "user cannot modify forger-decision annotation",
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Annotations[workercore.ModelDeploymentForgerDecisionAnnotationKey] = `{"decisionID":"d-1","term":1,"kernelArtifacts":{"server":"mk-1"}}`
			},
			wantField: "metadata.annotations[" + workercore.ModelDeploymentForgerDecisionAnnotationKey + "]",
		},
		{
			name: "user may remove orphaned forger-binding when forger is deleted",
			mutate: func(old, md *workercore.ModelDeployment) {
				delete(md.Annotations, workercore.ModelDeploymentForgerBindingAnnotationKey)
			},
		},
		{
			name: "user may remove orphaned forger-binding when forger was recreated with new UID",
			objs: []ctrlcli.Object{
				&workercore.ModelDeploymentForger{
					ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "qwen-forger", UID: "forger-uid-new"},
				},
			},
			mutate: func(old, md *workercore.ModelDeployment) {
				delete(md.Annotations, workercore.ModelDeploymentForgerBindingAnnotationKey)
			},
		},
		{
			name: "user cannot remove forger-binding while forger still exists",
			objs: []ctrlcli.Object{forger},
			mutate: func(old, md *workercore.ModelDeployment) {
				delete(md.Annotations, workercore.ModelDeploymentForgerBindingAnnotationKey)
			},
			wantField: "metadata.annotations[" + workercore.ModelDeploymentForgerBindingAnnotationKey + "]",
		},
		{
			name: "user cannot mutate kernelArtifactRef while removing orphaned forger-binding",
			mutate: func(old, md *workercore.ModelDeployment) {
				delete(md.Annotations, workercore.ModelDeploymentForgerBindingAnnotationKey)
				md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
			},
			wantField: "spec.roles",
		},
		{
			name:     "operator may acquire forger-binding",
			operator: true,
			mutate: func(old, md *workercore.ModelDeployment) {
				old.Annotations = nil
				md.Annotations = map[string]string{
					workercore.ModelDeploymentForgerBindingAnnotationKey: `{"forgerName":"qwen-forger","forgerUID":"forger-uid-1","term":1}`,
				}
			},
		},
		{
			name:     "operator cannot acquire forger-binding with term below 1",
			operator: true,
			mutate: func(old, md *workercore.ModelDeployment) {
				old.Annotations = nil
				md.Annotations = map[string]string{
					workercore.ModelDeploymentForgerBindingAnnotationKey: `{"forgerName":"qwen-forger","forgerUID":"forger-uid-1","term":0}`,
				}
			},
			wantField: "metadata.annotations[" + workercore.ModelDeploymentForgerBindingAnnotationKey + "]",
		},
		{
			name:     "operator cannot regress forger-binding term",
			operator: true,
			mutate: func(old, md *workercore.ModelDeployment) {
				old.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey] = `{"forgerName":"qwen-forger","forgerUID":"forger-uid-1","term":2}`
				md.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey] = `{"forgerName":"qwen-forger","forgerUID":"forger-uid-1","term":1}`
			},
			wantField: "metadata.annotations[" + workercore.ModelDeploymentForgerBindingAnnotationKey + "]",
		},
		{
			name:     "operator cannot acquire forger-binding with missing identity",
			operator: true,
			mutate: func(old, md *workercore.ModelDeployment) {
				old.Annotations = nil
				md.Annotations = map[string]string{
					workercore.ModelDeploymentForgerBindingAnnotationKey: `{"forgerName":"","forgerUID":"forger-uid-1","term":1}`,
				}
			},
			wantField: "metadata.annotations[" + workercore.ModelDeploymentForgerBindingAnnotationKey + "]",
		},
		{
			name:     "operator may mutate kernelArtifactRef with matching forger-decision term",
			operator: true,
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
				md.Annotations[workercore.ModelDeploymentForgerDecisionAnnotationKey] = `{"decisionID":"d-1","term":1,"kernelArtifacts":{"server":"mk-gen-1"}}`
			},
		},
		{
			name:     "operator cannot mutate kernelArtifactRef without forger-decision",
			operator: true,
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
			},
			wantField: "metadata.annotations[" + workercore.ModelDeploymentForgerDecisionAnnotationKey + "]",
		},
		{
			name:     "operator cannot mutate kernelArtifactRef with mismatched decision term",
			operator: true,
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
				md.Annotations[workercore.ModelDeploymentForgerDecisionAnnotationKey] = `{"decisionID":"d-1","term":2,"kernelArtifacts":{"server":"mk-gen-1"}}`
			},
			wantField: "metadata.annotations[" + workercore.ModelDeploymentForgerDecisionAnnotationKey + "]",
		},
		{
			name:     "operator cannot mutate kernelArtifactRef while unbinding in the same write",
			operator: true,
			mutate: func(old, md *workercore.ModelDeployment) {
				delete(md.Annotations, workercore.ModelDeploymentForgerBindingAnnotationKey)
				md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
			},
			wantField: "metadata.annotations[" + workercore.ModelDeploymentForgerBindingAnnotationKey + "]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			old := forgerBoundModelDeployment()
			md := forgerBoundModelDeployment()
			tc.mutate(old, md)

			username := testFenceUser
			if tc.operator {
				username = testFenceOperatorUser()
			}

			w := modelDeploymentFenceWebhookWithObjects(tc.objs...)
			errs := w.validateModelDeploymentForgerFence(modelDeploymentFenceContext(username), old, md)
			if tc.wantField == "" {
				assert.Empty(t, errs)
				return
			}
			require.NotEmpty(t, errs)
			fields := make([]string, 0, len(errs))
			for _, e := range errs {
				fields = append(fields, e.Field)
			}
			assert.Contains(t, fields, tc.wantField)
		})
	}

	t.Run("user cannot add forger-binding on unbound deployment or create", func(t *testing.T) {
		old := modelDeployment(workercore.ModelDeploymentEngineVLLM)
		md := modelDeployment(workercore.ModelDeploymentEngineVLLM)
		md.Annotations = map[string]string{
			workercore.ModelDeploymentForgerBindingAnnotationKey: `{"forgerName":"qwen-forger","forgerUID":"forger-uid-1","term":1}`,
		}
		w := modelDeploymentFenceWebhookWithObjects()
		for _, prior := range []*workercore.ModelDeployment{nil, old} {
			errs := w.validateModelDeploymentForgerFence(modelDeploymentFenceContext(testFenceUser), prior, md)
			require.NotEmpty(t, errs)
			assert.Equal(t,
				"metadata.annotations["+workercore.ModelDeploymentForgerBindingAnnotationKey+"]",
				errs[0].Field)
		}
	})

	t.Run("operator can repair corrupt old forger-binding while user is refused", func(t *testing.T) {
		oldCorrupt := forgerBoundModelDeployment()
		oldCorrupt.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey] = "corrupt-json"
		w := modelDeploymentFenceWebhookWithObjects()

		errs := w.validateModelDeploymentForgerFence(modelDeploymentFenceContext(testFenceUser), oldCorrupt, oldCorrupt.DeepCopy())
		require.NotEmpty(t, errs)
		assert.Equal(t, field.ErrorTypeInvalid, errs[0].Type)

		errs = w.validateModelDeploymentForgerFence(modelDeploymentFenceContext(testFenceOperatorUser()), oldCorrupt, forgerBoundModelDeployment())
		assert.Empty(t, errs)
	})

	t.Run("orphan check with nil APIReader returns internal error", func(t *testing.T) {
		old := forgerBoundModelDeployment()
		md := forgerBoundModelDeployment()
		delete(md.Annotations, workercore.ModelDeploymentForgerBindingAnnotationKey)

		w := &ModelDeploymentWebhook{
			Namespace:      testFenceNamespace,
			ServiceAccount: testFenceServiceAccount,
		}
		errs := w.validateModelDeploymentForgerFence(modelDeploymentFenceContext(testFenceUser), old, md)
		require.NotEmpty(t, errs)
		assert.Equal(t, field.ErrorTypeInternal, errs[0].Type)
	})

	t.Run("orthogonal coexistence with scaler-binding", func(t *testing.T) {
		dualBound := func() *workercore.ModelDeployment {
			md := modelDeployment(workercore.ModelDeploymentEngineVLLM)
			md.Annotations = map[string]string{
				workercore.ModelDeploymentScalerBindingAnnotationKey: `{"scalerName":"qwen-scaler","scalerUID":"uid-1","term":1}`,
				workercore.ModelDeploymentForgerBindingAnnotationKey: `{"forgerName":"qwen-forger","forgerUID":"forger-uid-1","term":1}`,
			}
			return md
		}

		w := modelDeploymentFenceWebhookWithObjects(scaler, forger)
		opCtx := modelDeploymentFenceContext(testFenceOperatorUser())
		userCtx := modelDeploymentFenceContext(testFenceUser)

		// Operator scales replicas with scaler-decision only: both fences pass.
		old := dualBound()
		scaled := dualBound()
		scaled.Spec.Roles[0].Replicas++
		scaled.Annotations[workercore.ModelDeploymentScalerDecisionAnnotationKey] = `{"decisionID":"s-1","term":1,"vector":{"server":2}}`
		assert.Empty(t, w.validateModelDeploymentScalerFence(opCtx, old, scaled))
		assert.Empty(t, w.validateModelDeploymentForgerFence(opCtx, old, scaled))

		// Operator promotes kernelArtifactRef with forger-decision only: both fences pass.
		promoted := dualBound()
		promoted.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
		promoted.Annotations[workercore.ModelDeploymentForgerDecisionAnnotationKey] = `{"decisionID":"f-1","term":1,"kernelArtifacts":{"server":"mk-gen-1"}}`
		assert.Empty(t, w.validateModelDeploymentScalerFence(opCtx, old, promoted))
		assert.Empty(t, w.validateModelDeploymentForgerFence(opCtx, old, promoted))

		// User edits replicas: scaler fence blocks, forger fence stays orthogonal.
		userReplicas := dualBound()
		userReplicas.Spec.Roles[0].Replicas++
		assert.NotEmpty(t, w.validateModelDeploymentScalerFence(userCtx, old, userReplicas))
		assert.Empty(t, w.validateModelDeploymentForgerFence(userCtx, old, userReplicas))

		// User edits kernelArtifactRef: forger fence blocks, scaler fence stays orthogonal.
		userKernel := dualBound()
		userKernel.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
		assert.Empty(t, w.validateModelDeploymentScalerFence(userCtx, old, userKernel))
		assert.NotEmpty(t, w.validateModelDeploymentForgerFence(userCtx, old, userKernel))

		// User edits unrelated field (pause): both fences pass.
		userPause := dualBound()
		userPause.Spec.Roles[0].Pause = true
		assert.Empty(t, w.validateModelDeploymentScalerFence(userCtx, old, userPause))
		assert.Empty(t, w.validateModelDeploymentForgerFence(userCtx, old, userPause))
	})
}

func TestValidateModelDeploymentKernelArtifactDirEnvOwned(t *testing.T) {
	cases := []struct {
		name      string
		engine    string
		mutate    func(*workercore.ModelDeployment)
		wantField string
		wantEnv   string
	}{
		{
			name:   "rejects GPUSTACK_KERNEL_ARTIFACT_DIR on sentinel-supported vLLM role mounting ConfigMap elsewhere",
			engine: workercore.ModelDeploymentEngineVLLM,
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].AdditionalVolumes = []workercore.ModelDeploymentAdditionalVolume{
					{
						MountPath: "/opt/custom-kernels",
						ConfigMap: &core.LocalObjectReference{Name: "unverified-kernels"},
					},
				}
				md.Spec.Roles[0].Env = []workercore.ModelDeploymentEnvVar{
					{Name: "GPUSTACK_KERNEL_ARTIFACT_DIR", Value: "/opt/custom-kernels"},
				}
			},
			wantField: "spec.roles[0].env[0]",
			wantEnv:   "GPUSTACK_KERNEL_ARTIFACT_DIR",
		},
		{
			name:   "rejects GPUSTACK_KERNEL_ARTIFACT_DIR on SGLang role with runtimeControl",
			engine: workercore.ModelDeploymentEngineSGLang,
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].RuntimeControl = &workercore.ModelDeploymentRoleRuntimeControl{}
				md.Spec.Roles[0].Env = []workercore.ModelDeploymentEnvVar{
					{Name: "GPUSTACK_KERNEL_ARTIFACT_DIR", Value: "/tmp/kernels"},
				}
			},
			wantField: "spec.roles[0].env[0]",
			wantEnv:   "GPUSTACK_KERNEL_ARTIFACT_DIR",
		},
		{
			name:   "rejects GPUSTACK_KERNEL_MAX_WORKSPACE_BYTES on sentinel-supported vLLM role",
			engine: workercore.ModelDeploymentEngineVLLM,
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Env = []workercore.ModelDeploymentEnvVar{
					{Name: "GPUSTACK_KERNEL_MAX_WORKSPACE_BYTES", Value: "10737418240"},
				}
			},
			wantField: "spec.roles[0].env[0]",
			wantEnv:   "GPUSTACK_KERNEL_MAX_WORKSPACE_BYTES",
		},
		{
			name:   "rejects GPUSTACK_KERNEL_ENABLE_DEVICE_AOT on SGLang role with runtimeControl",
			engine: workercore.ModelDeploymentEngineSGLang,
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].RuntimeControl = &workercore.ModelDeploymentRoleRuntimeControl{}
				md.Spec.Roles[0].Env = []workercore.ModelDeploymentEnvVar{
					{Name: "GPUSTACK_KERNEL_ENABLE_DEVICE_AOT", Value: "1"},
				}
			},
			wantField: "spec.roles[0].env[0]",
			wantEnv:   "GPUSTACK_KERNEL_ENABLE_DEVICE_AOT",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			md := modelDeployment(tc.engine)
			tc.mutate(md)

			errs := validateModelDeploymentRoleRuntimeControl(md, &md.Spec.Roles[0], field.NewPath("spec", "roles").Index(0))
			require.NotEmpty(t, errs)
			assert.Equal(t, tc.wantField, errs[0].Field)
			assert.Contains(t, errs[0].ErrorBody(), tc.wantEnv)
		})
	}
}

func TestValidateModelDeploymentForgerBoundReservedMountScope(t *testing.T) {
	decodeOnlyForger := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "qwen-forger", UID: "forger-uid-1"},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: "qwen-72b"},
			Mode:      workercore.ModelDeploymentForgerModeActive,
			Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "decode"}},
		},
	}

	newMultiRoleMD := func() *workercore.ModelDeployment {
		md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
			workercore.ModelDeploymentRole{
				Name:            "prefill",
				Kind:            workercore.ModelDeploymentRoleKindPrefill,
				Replicas:        1,
				AcceleratorType: "h20-8x",
				Resources: &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
				},
			},
			workercore.ModelDeploymentRole{
				Name:            "decode",
				Kind:            workercore.ModelDeploymentRoleKindDecode,
				Replicas:        1,
				AcceleratorType: "h20-8x",
				Resources: &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
				},
			},
		)
		md.Spec.KVCache = nil
		md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
		return md
	}

	t.Run("untargeted prefill secret mount at /var/lib/gpustack/kernels admits forger-binding acquisition", func(t *testing.T) {
		old := newMultiRoleMD()
		old.Spec.Roles[0].AdditionalVolumes = []workercore.ModelDeploymentAdditionalVolume{{
			MountPath: "/var/lib/gpustack/kernels",
			Secret:    &core.LocalObjectReference{Name: "prefill-custom-data"},
		}}

		bound := old.DeepCopy()
		bound.Annotations = map[string]string{
			workercore.ModelDeploymentForgerBindingAnnotationKey: `{"forgerName":"qwen-forger","forgerUID":"forger-uid-1","term":1}`,
		}

		w := modelDeploymentFenceWebhookWithObjects(servingAcceleratorType("h20-8x", 8), decodeOnlyForger)
		_, err := w.ValidateUpdate(modelDeploymentFenceContext(testFenceOperatorUser()), old, bound)
		require.NoError(t, err)
	})

	t.Run("ineligible command role secret mount at /var/lib/gpustack/kernels admits forger-binding acquisition", func(t *testing.T) {
		old := modelDeployment(workercore.ModelDeploymentEngineVLLM,
			workercore.ModelDeploymentRole{
				Name:            "custom-side",
				Kind:            workercore.ModelDeploymentRoleKindServer,
				Replicas:        1,
				AcceleratorType: "h20-8x",
				Command:         []string{"python3", "-m", "custom_worker"},
				Resources: &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
				},
				AdditionalVolumes: []workercore.ModelDeploymentAdditionalVolume{{
					MountPath: "/var/lib/gpustack/kernels",
					Secret:    &core.LocalObjectReference{Name: "custom-secret"},
				}},
			},
			workercore.ModelDeploymentRole{
				Name:            "decode",
				Kind:            workercore.ModelDeploymentRoleKindServer,
				Replicas:        1,
				AcceleratorType: "h20-8x",
				Resources: &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
				},
			},
		)
		old.Spec.KVCache = nil

		bound := old.DeepCopy()
		bound.Annotations = map[string]string{
			workercore.ModelDeploymentForgerBindingAnnotationKey: `{"forgerName":"qwen-forger","forgerUID":"forger-uid-1","term":1}`,
		}

		w := modelDeploymentFenceWebhookWithObjects(servingAcceleratorType("h20-8x", 8), decodeOnlyForger)
		_, err := w.ValidateUpdate(modelDeploymentFenceContext(testFenceOperatorUser()), old, bound)
		require.NoError(t, err)
	})

	t.Run("targeted decode role secret mount at /var/lib/gpustack/kernels is rejected when bound", func(t *testing.T) {
		old := newMultiRoleMD()
		old.Spec.Roles[1].AdditionalVolumes = []workercore.ModelDeploymentAdditionalVolume{{
			MountPath: "/var/lib/gpustack/kernels",
			Secret:    &core.LocalObjectReference{Name: "decode-secret"},
		}}

		bound := old.DeepCopy()
		bound.Annotations = map[string]string{
			workercore.ModelDeploymentForgerBindingAnnotationKey: `{"forgerName":"qwen-forger","forgerUID":"forger-uid-1","term":1}`,
		}

		w := modelDeploymentFenceWebhookWithObjects(servingAcceleratorType("h20-8x", 8), decodeOnlyForger)
		_, err := w.ValidateUpdate(modelDeploymentFenceContext(testFenceOperatorUser()), old, bound)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.roles[1].additionalVolumes[0].mountPath")
		assert.Contains(t, err.Error(), "/var/lib/gpustack/kernels")
	})

	t.Run("ConfigMap mount overlapping /var/lib/gpustack/kernels remains forbidden on untargeted role", func(t *testing.T) {
		old := newMultiRoleMD()
		bound := old.DeepCopy()
		bound.Spec.Roles[0].AdditionalVolumes = []workercore.ModelDeploymentAdditionalVolume{{
			MountPath: "/var/lib/gpustack/kernels",
			ConfigMap: &core.LocalObjectReference{Name: "unverified-cm"},
		}}
		bound.Annotations = map[string]string{
			workercore.ModelDeploymentForgerBindingAnnotationKey: `{"forgerName":"qwen-forger","forgerUID":"forger-uid-1","term":1}`,
		}

		w := modelDeploymentFenceWebhookWithObjects(servingAcceleratorType("h20-8x", 8), decodeOnlyForger)
		_, err := w.ValidateUpdate(modelDeploymentFenceContext(testFenceOperatorUser()), old, bound)
		require.Error(t, err)
		assert.Contains(t, err.Error(), modelDeploymentConfigMapKernelMountForbiddenReason)
	})

	t.Run("orphaned forger binding does not reserve /var/lib/gpustack/kernels on unrelated roles", func(t *testing.T) {
		old := newMultiRoleMD()
		old.Annotations = map[string]string{
			workercore.ModelDeploymentForgerBindingAnnotationKey: `{"forgerName":"deleted-forger","forgerUID":"old-uid","term":1}`,
		}
		updated := old.DeepCopy()
		updated.Spec.Roles[0].AdditionalVolumes = []workercore.ModelDeploymentAdditionalVolume{{
			MountPath: "/var/lib/gpustack/kernels",
			Secret:    &core.LocalObjectReference{Name: "prefill-custom-data"},
		}}

		w := modelDeploymentFenceWebhookWithObjects(servingAcceleratorType("h20-8x", 8))
		_, err := w.ValidateUpdate(modelDeploymentFenceContext("alice"), old, updated)
		require.NoError(t, err)
	})
}

func TestModelDeploymentWebhook_RelaxedInterfacesAndAscendTakeOver(t *testing.T) {
	qty1 := resource.MustParse("1")
	qty2 := resource.MustParse("2")
	nvidiaType := servingInstanceType("h20-8x", 8)
	ascendA5 := servingInstanceType("atlas-950", 8, func(it *worker.InstanceType) {
		it.Status.Detail.Manufacturer = nodefeature.ManufacturerAscend
		it.Status.Detail.Family = nodefeature.AcceleratorFamilyAscend950
	})

	cases := []struct {
		name          string
		awsEFAEnabled bool
		md            *workercore.ModelDeployment
		wantErr       string
		wantField     string
	}{
		{
			name: "single-Pod vLLM Server on NVIDIA accepts interface=2",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
					r.Name = "server"
					r.AcceleratorType = "h20-8x"
					r.Resources = &workercore.ModelDeploymentRoleResources{
						Accelerator: ptr.To(qty1),
						Interface:   ptr.To(qty2),
					}
				}))
				md.Spec.KVCache = nil
				return md
			}(),
		},
		{
			name: "single-Pod CPU-only Server accepts interface=2",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
					r.Name = "server"
					r.AcceleratorType = ""
					r.Resources = &workercore.ModelDeploymentRoleResources{
						Interface: ptr.To(qty2),
					}
				}))
				md.Spec.KVCache = nil
				return md
			}(),
		},
		{
			name:          "single-Pod Ascend A5 SGLang Server accepts interface=2 when awsEFAEnabled is true",
			awsEFAEnabled: true,
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineSGLang, role(func(r *workercore.ModelDeploymentRole) {
					r.Name = "server"
					r.AcceleratorType = "atlas-950"
					r.Resources = &workercore.ModelDeploymentRoleResources{
						Accelerator: ptr.To(qty1),
						Interface:   ptr.To(qty2),
					}
				}))
				md.Spec.KVCache = nil
				return md
			}(),
		},
		{
			name:          "command take-over Ascend A5 custom engine accepts interface=2 when awsEFAEnabled is true",
			awsEFAEnabled: true,
			md: func() *workercore.ModelDeployment {
				md := modelDeployment("Custom", role(func(r *workercore.ModelDeploymentRole) {
					r.Name = "worker"
					r.AcceleratorType = "atlas-950"
					r.Command = []string{"/bin/custom-serve"}
					r.Resources = &workercore.ModelDeploymentRoleResources{
						Accelerator: ptr.To(qty1),
						Interface:   ptr.To(qty2),
					}
				}))
				md.Spec.KVCache = nil
				return md
			}(),
		},
		{
			name: "command take-over CPU-only role accepts interface=2",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment("Custom", role(func(r *workercore.ModelDeploymentRole) {
					r.Name = "worker"
					r.AcceleratorType = ""
					r.Command = []string{"/bin/custom-serve"}
					r.Resources = &workercore.ModelDeploymentRoleResources{
						Interface: ptr.To(qty2),
					}
				}))
				md.Spec.KVCache = nil
				return md
			}(),
		},
		{
			name:      "Encode role with command take-over still rejects interface",
			wantErr:   "no effective RDMA or EFA",
			wantField: "spec.roles[0].resources.interface",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
					r.Name = "encode"
					r.Kind = workercore.ModelDeploymentRoleKindEncode
					r.AcceleratorType = "h20-8x"
					r.Command = []string{"/bin/custom-encode"}
					r.Resources = &workercore.ModelDeploymentRoleResources{
						Accelerator: ptr.To(qty1),
						Interface:   ptr.To(qty1),
					}
				}))
				md.Spec.KVCache = nil
				return md
			}(),
		},
		{
			name:      "Ascend A5 asymmetric P/D still rejects interface",
			wantErr:   "no effective RDMA or EFA",
			wantField: "spec.roles[0].resources.interface",
			md: func() *workercore.ModelDeployment {
				md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "prefill"
						r.Kind = workercore.ModelDeploymentRoleKindPrefill
						r.AcceleratorType = "atlas-950"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
							Interface:   ptr.To(qty1),
						}
					}),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name = "decode"
						r.Kind = workercore.ModelDeploymentRoleKindDecode
						r.AcceleratorType = "atlas-950"
						r.Resources = &workercore.ModelDeploymentRoleResources{
							Accelerator: ptr.To(qty1),
						}
					}),
				)
				md.Spec.KVCache = nil
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				return md
			}(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			settingtest.MergeDelegatedSettings(t, map[string]string{
				"aws-efa-enabled": strconv.FormatBool(tc.awsEFAEnabled),
			})
			w := newModelDeploymentWebhookWith([]ctrlcli.Object{nvidiaType, ascendA5})
			errs, err := w.validateModelDeploymentInterfaceRequests(context.Background(), nil, tc.md)
			require.NoError(t, err)
			if tc.wantErr == "" {
				assert.Empty(t, errs)
				return
			}
			require.NotEmpty(t, errs)
			assert.Equal(t, tc.wantField, errs[0].Field)
			assert.Contains(t, errs[0].Error(), tc.wantErr)
		})
	}

	t.Run("custom-engine Ascend take-over looks up AcceleratorType and fails if missing", func(t *testing.T) {
		settingtest.MergeDelegatedSettings(t, map[string]string{
			"aws-efa-enabled": "true",
		})
		md := modelDeployment("Custom", role(func(r *workercore.ModelDeploymentRole) {
			r.Name = "worker"
			r.AcceleratorType = "missing-ascend"
			r.Command = []string{"/bin/custom-serve"}
			r.Resources = &workercore.ModelDeploymentRoleResources{
				Accelerator: ptr.To(qty1),
				Interface:   ptr.To(qty1),
			}
		}))
		md.Spec.KVCache = nil
		w := newModelDeploymentWebhookWith([]ctrlcli.Object{nvidiaType})
		_, err := w.validateModelDeploymentInterfaceRequests(context.Background(), nil, md)
		require.Error(t, err, "AcceleratorType must be looked up for custom-engine take-over roles")
		assert.Contains(t, err.Error(), "missing-ascend")
	})
}

func TestModelDeploymentWebhook_HostPID(t *testing.T) {
	qty1 := resource.MustParse("1")
	accType := servingAcceleratorType("atlas-950", 8, func(at *worker.AcceleratorType) {
		at.Status.Detail.Manufacturer = nodefeature.ManufacturerAscend
		at.Status.Detail.Family = nodefeature.AcceleratorFamilyAscend950
	})

	newMD := func(hostPID *bool) *workercore.ModelDeployment {
		md := modelDeployment(workercore.ModelDeploymentEngineVLLM, role(func(r *workercore.ModelDeploymentRole) {
			r.Name = "server"
			r.AcceleratorType = "atlas-950"
			r.HostPID = hostPID
			r.Resources = &workercore.ModelDeploymentRoleResources{
				Accelerator: ptr.To(qty1),
			}
		}))
		md.Spec.KVCache = nil
		return md
	}

	t.Run("create admits nil, true, and false regardless of instance-privileged-allowed", func(t *testing.T) {
		cases := []struct {
			name              string
			hostPID           *bool
			privilegedAllowed bool
		}{
			{name: "nil with privileged gate closed", hostPID: nil, privilegedAllowed: false},
			{name: "true with privileged gate closed", hostPID: ptr.To(true), privilegedAllowed: false},
			{name: "false with privileged gate closed", hostPID: ptr.To(false), privilegedAllowed: false},
			{name: "true with privileged gate open", hostPID: ptr.To(true), privilegedAllowed: true},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				settingtest.MergeDelegatedSettings(t, map[string]string{
					settings.InstancePrivilegedAllowed.Name(): strconv.FormatBool(tc.privilegedAllowed),
				})
				w := newModelDeploymentWebhookWith([]ctrlcli.Object{accType})
				_, err := w.ValidateCreate(context.Background(), newMD(tc.hostPID))
				require.NoError(t, err)
			})
		}
	})

	t.Run("update allows mutating hostPID with privileged gate closed", func(t *testing.T) {
		cases := []struct {
			name   string
			oldVal *bool
			newVal *bool
		}{
			{name: "nil to true", oldVal: nil, newVal: ptr.To(true)},
			{name: "nil to false", oldVal: nil, newVal: ptr.To(false)},
			{name: "true to false", oldVal: ptr.To(true), newVal: ptr.To(false)},
			{name: "false to true", oldVal: ptr.To(false), newVal: ptr.To(true)},
			{name: "true to nil", oldVal: ptr.To(true), newVal: nil},
			{name: "false to nil", oldVal: ptr.To(false), newVal: nil},
		}

		settingtest.MergeDelegatedSettings(t, map[string]string{
			settings.InstancePrivilegedAllowed.Name(): "false",
		})
		w := newModelDeploymentWebhookWith([]ctrlcli.Object{accType})
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := w.ValidateUpdate(context.Background(), newMD(tc.oldVal), newMD(tc.newVal))
				require.NoError(t, err)
			})
		}
	})

	t.Run("host access check ignores role.HostPID when privileged gate is closed", func(t *testing.T) {
		md := newMD(ptr.To(true))
		errs := validateModelDeploymentHostAccess(nil, md, false, false)
		assert.Empty(t, errs)
	})
}

func TestModelDeploymentWebhook_ExternalAllocatorMode(t *testing.T) {
	extPool := &worker.AcceleratorType{
		ObjectMeta: meta.ObjectMeta{Name: "h20-ext"},
		Spec: workercore.AcceleratorTypeSpec{
			AcceleratorGroup: "nvidia-h20",
			OS:               "linux",
			Arch:             "amd64",
		},
		Status: workercore.AcceleratorTypeStatus{
			Detail: workercore.InstanceTypeDetail{
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				InstanceTypeAcceleratorDetail: workercore.InstanceTypeAcceleratorDetail{
					AllocatorMode: workercore.DeviceAllocatorModeExternal,
				},
			},
			Accelerator: workercore.InstanceTypeResource{
				Capacity: resource.MustParse("8"),
			},
		},
	}
	extSharedOnlyPool := &worker.AcceleratorType{
		ObjectMeta: meta.ObjectMeta{Name: "h20-ext-shared-only"},
		Spec: workercore.AcceleratorTypeSpec{
			AcceleratorGroup: "nvidia-h20",
			OS:               "linux",
			Arch:             "amd64",
		},
		Status: workercore.AcceleratorTypeStatus{
			Detail: workercore.InstanceTypeDetail{
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				InstanceTypeAcceleratorDetail: workercore.InstanceTypeAcceleratorDetail{
					AllocatorMode: workercore.DeviceAllocatorModeExternal,
				},
			},
			AcceleratorShared: workercore.InstanceTypeResource{
				Capacity: resource.MustParse("80"),
			},
		},
	}
	notReadyPool := &worker.AcceleratorType{
		ObjectMeta: meta.ObjectMeta{Name: "h20-notready"},
		Spec: workercore.AcceleratorTypeSpec{
			AcceleratorGroup: "nvidia-h20",
			OS:               "linux",
			Arch:             "amd64",
		},
	}

	mkMD := func(accType string, ress *workercore.ModelDeploymentRoleResources) *workercore.ModelDeployment {
		md := modelDeployment(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentRole{
			Name:            "server",
			Replicas:        1,
			AcceleratorType: accType,
			Resources:       ress,
		})
		md.Spec.KVCache = nil
		return md
	}

	cases := []struct {
		name          string
		md            *workercore.ModelDeployment
		wantErr       bool
		wantRetryable bool
		wantSubstr    string
	}{
		{
			name: "whole-card ModelDeployment allowed on External pool",
			md: mkMD("h20-ext", &workercore.ModelDeploymentRoleResources{
				Accelerator: ptr.To(resource.MustParse("2")),
			}),
		},
		{
			name: "whole-card ModelDeployment rejected on External Shared-only pool (EX=0, SH>0)",
			md: mkMD("h20-ext-shared-only", &workercore.ModelDeploymentRoleResources{
				Accelerator: ptr.To(resource.MustParse("1")),
			}),
			wantErr:    true,
			wantSubstr: "in shared-only mode",
		},
		{
			name:       "whole-card ModelDeployment with nil resources rejected on External Shared-only pool (EX=0, SH>0)",
			md:         mkMD("h20-ext-shared-only", nil),
			wantErr:    true,
			wantSubstr: "in shared-only mode",
		},
		{
			name:       "whole-card ModelDeployment with nil accelerator rejected on External Shared-only pool (EX=0, SH>0)",
			md:         mkMD("h20-ext-shared-only", &workercore.ModelDeploymentRoleResources{}),
			wantErr:    true,
			wantSubstr: "in shared-only mode",
		},
		{
			name: "logical slicing (memory percentage) rejected with actionable error on External pool",
			md: mkMD("h20-ext", &workercore.ModelDeploymentRoleResources{
				Accelerator:                       ptr.To(resource.MustParse("1")),
				AcceleratorSlicedMemoryPercentage: 50,
			}),
			wantErr:    true,
			wantSubstr: "global.manufacturers.<mfr>.allocator.enabled=true",
		},
		{
			name: "logical slicing (cores percentage) rejected with actionable error on External pool",
			md: mkMD("h20-ext", &workercore.ModelDeploymentRoleResources{
				Accelerator:                      ptr.To(resource.MustParse("1")),
				AcceleratorSlicedCoresPercentage: 50,
			}),
			wantErr:    true,
			wantSubstr: "allocatorMode=External",
		},
		{
			name: "hardware partitioning rejected with actionable error on External pool",
			md: mkMD("h20-ext", &workercore.ModelDeploymentRoleResources{
				Accelerator:                   ptr.To(resource.MustParse("1")),
				AcceleratorPartitionedProfile: "3g.40gb",
			}),
			wantErr:    true,
			wantSubstr: "global.manufacturers.<mfr>.allocator.enabled=true",
		},
		{
			name: "slicing against not-ready pool returns retryable error",
			md: mkMD("h20-notready", &workercore.ModelDeploymentRoleResources{
				Accelerator:                       ptr.To(resource.MustParse("1")),
				AcceleratorSlicedMemoryPercentage: 50,
			}),
			wantErr:       true,
			wantRetryable: true,
			wantSubstr:    "not ready yet",
		},
		{
			name: "partitioning against not-ready pool returns retryable error",
			md: mkMD("h20-notready", &workercore.ModelDeploymentRoleResources{
				Accelerator:                   ptr.To(resource.MustParse("1")),
				AcceleratorPartitionedProfile: "3g.40gb",
			}),
			wantErr:       true,
			wantRetryable: true,
			wantSubstr:    "not ready yet",
		},
	}

	w := newModelDeploymentWebhookWith([]ctrlcli.Object{extPool, extSharedOnlyPool, notReadyPool})
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := w.ValidateCreate(context.Background(), c.md)
			if !c.wantErr {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			if c.wantRetryable {
				assert.True(t, kerrors.IsInternalError(err), "expected retryable InternalError, got %v", err)
			}
			if c.wantSubstr != "" {
				assert.Contains(t, err.Error(), c.wantSubstr)
			}
		})
	}
}
