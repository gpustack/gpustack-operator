package worker

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlreconcile "sigs.k8s.io/controller-runtime/pkg/reconcile"

	"gpustack.ai/gpustack/pkg/modelforger"
	"gpustack.ai/gpustack/pkg/setting"
	"gpustack.ai/gpustack/pkg/systemmeta"
	"gpustack.ai/gpustack/pkg/worker/kuberess"
	"gpustack.ai/gpustack/pkg/worker/settings"
)

// TestNetworkIsolationReconciler_EnsuresNamespacePolicies pins the isolation contracts every
// non-reserved namespace gets once the administrator sets network-isolation-pod-cidrs:
//   - gpustack-instance-isolation isolates Instance Pods across namespaces.
//   - gpustack-forger-sandbox-isolation confines ForgeSandbox Pods to operator-namespace metrics
//     ingress (:9095), operator-namespace broker egress, DNS, and external addresses outside
//     podCIDRs.
func TestNetworkIsolationReconciler_EnsuresNamespacePolicies(t *testing.T) {
	ctx := context.Background()
	cli := buildInstanceClient(
		&core.Namespace{ObjectMeta: meta.ObjectMeta{Name: "default"}},
		delegatedSettingsSecret("10.42.1.0/24,10.42.0.0/24"),
	)
	r := &NetworkIsolationReconciler{Client: cli}

	_, err := r.Reconcile(ctx, ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: "default"}})
	require.NoError(t, err)

	wantExcept := []string{"10.42.0.0/24", "10.42.1.0/24"}

	// 1. Verify Instance isolation NetworkPolicy.
	np := new(networking.NetworkPolicy)
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{
		Namespace: "default", Name: instanceIsolationPolicyName,
	}, np),
		"reconciling a namespace ensures the Instance isolation policy in it")

	assert.Equal(t, map[string]string{
		systemmeta.ResourceTypeLabel: instanceIsolationResourceType,
	}, np.Spec.PodSelector.MatchLabels, "the policy selects Instance Pods by their stable label")
	assert.ElementsMatch(t,
		[]networking.PolicyType{networking.PolicyTypeIngress, networking.PolicyTypeEgress},
		np.Spec.PolicyTypes, "isolation holds in both directions")

	require.Len(t, np.Spec.Ingress, 1)
	ingressPeers := np.Spec.Ingress[0].From
	require.Len(t, ingressPeers, 2)
	assert.NotNil(t, ingressPeers[0].PodSelector)
	assert.Empty(t, ingressPeers[0].PodSelector.MatchLabels)
	assert.Empty(t, ingressPeers[0].PodSelector.MatchExpressions)
	require.NotNil(t, ingressPeers[1].IPBlock)
	assert.Equal(t, "0.0.0.0/0", ingressPeers[1].IPBlock.CIDR)
	assert.Equal(t, wantExcept, ingressPeers[1].IPBlock.Except)

	require.Len(t, np.Spec.Egress, 3)
	assert.NotNil(t, np.Spec.Egress[0].To[0].PodSelector)
	require.NotNil(t, np.Spec.Egress[1].To[0].IPBlock)
	assert.Equal(t, "0.0.0.0/0", np.Spec.Egress[1].To[0].IPBlock.CIDR)
	assert.Equal(t, wantExcept, np.Spec.Egress[1].To[0].IPBlock.Except)
	assert.Empty(t, np.Spec.Egress[2].To)
	assert.ElementsMatch(t, []networking.NetworkPolicyPort{
		{Protocol: ptr.To(core.ProtocolUDP), Port: ptr.To(intstr.FromInt32(53))},
		{Protocol: ptr.To(core.ProtocolTCP), Port: ptr.To(intstr.FromInt32(53))},
	}, np.Spec.Egress[2].Ports)
	assert.Empty(t, np.OwnerReferences)

	// 2. Verify ForgeSandbox isolation NetworkPolicy.
	sbNP := new(networking.NetworkPolicy)
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{
		Namespace: "default", Name: modelforger.SandboxIsolationPolicyName,
	}, sbNP),
		"reconciling a namespace ensures the ForgeSandbox isolation policy in it")

	assert.Equal(t, forgerSandboxIsolationResourceType, systemmeta.DescribeResourceType(sbNP))
	assert.Empty(t, sbNP.OwnerReferences)
	require.Len(t, sbNP.Spec.Ingress, 1)
	assert.Equal(t, modelforger.ForgeSandboxMetricsPort, sbNP.Spec.Ingress[0].Ports[0].Port.IntVal)
	require.Len(t, sbNP.Spec.Egress, 3)
	require.NotNil(t, sbNP.Spec.Egress[1].To[0].IPBlock)
	assert.Equal(t, "0.0.0.0/0", sbNP.Spec.Egress[1].To[0].IPBlock.CIDR)
	assert.Equal(t, wantExcept, sbNP.Spec.Egress[1].To[0].IPBlock.Except)

	// A second pass renders identical objects: both aligns are no-ops.
	firstInstRV := np.ResourceVersion
	firstSBRV := sbNP.ResourceVersion
	_, err = r.Reconcile(ctx, ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: "default"}})
	require.NoError(t, err)
	againInst := new(networking.NetworkPolicy)
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{
		Namespace: "default", Name: instanceIsolationPolicyName,
	}, againInst))
	assert.Equal(t, firstInstRV, againInst.ResourceVersion)
	againSB := new(networking.NetworkPolicy)
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{
		Namespace: "default", Name: modelforger.SandboxIsolationPolicyName,
	}, againSB))
	assert.Equal(t, firstSBRV, againSB.ResourceVersion)
}

// TestNetworkIsolationReconciler_NamespacePoliciesFollowTheSetting pins the opt-in contract across
// both gpustack-instance-isolation and gpustack-forger-sandbox-isolation: blank renders neither
// and collects only operator-rendered policies, leaving hand-authored same-named policies untouched.
func TestNetworkIsolationReconciler_NamespacePoliciesFollowTheSetting(t *testing.T) {
	ownedInstancePolicy := func() *networking.NetworkPolicy {
		return &networking.NetworkPolicy{
			ObjectMeta: meta.ObjectMeta{
				Namespace: "default",
				Name:      instanceIsolationPolicyName,
				Labels: map[string]string{
					systemmeta.ResourceTypeLabel: instanceIsolationResourceType,
				},
			},
			Spec: convertInstanceIsolationPolicy([]string{"10.42.0.0/16"}).Spec,
		}
	}
	ownedSandboxPolicy := func() *networking.NetworkPolicy {
		np, err := modelforger.BuildSandboxIsolationNetworkPolicy(
			"default", kuberess.SystemNamespaceName, []string{"10.42.0.0/16"},
		)
		require.NoError(t, err)
		systemmeta.NoteResource(np, forgerSandboxIsolationResourceType, nil)
		return np
	}
	wantSandboxSpec := func(cidrs []string) networking.NetworkPolicySpec {
		np, err := modelforger.BuildSandboxIsolationNetworkPolicy(
			"default", kuberess.SystemNamespaceName, cidrs,
		)
		require.NoError(t, err)
		return np.Spec
	}

	cases := []struct {
		name        string
		setting     string
		seeds       []*networking.NetworkPolicy
		wantPresent bool
		wantInst    func(t *testing.T, np *networking.NetworkPolicy)
		wantSB      func(t *testing.T, np *networking.NetworkPolicy)
	}{
		{
			name:    "blank setting, nothing seeded — nothing appears",
			setting: "",
		},
		{
			name:        "configured setting renders both policies with configured CIDRs",
			setting:     "10.42.0.0/16",
			wantPresent: true,
			wantInst: func(t *testing.T, np *networking.NetworkPolicy) {
				assert.Equal(t, convertInstanceIsolationPolicy([]string{"10.42.0.0/16"}).Spec, np.Spec)
			},
			wantSB: func(t *testing.T, np *networking.NetworkPolicy) {
				assert.Equal(t, wantSandboxSpec([]string{"10.42.0.0/16"}), np.Spec)
			},
		},
		{
			name:    "blank setting collects both operator-rendered policies",
			setting: "",
			seeds:   []*networking.NetworkPolicy{ownedInstancePolicy(), ownedSandboxPolicy()},
		},
		{
			name:    "blank setting leaves same-named strangers untouched",
			setting: "",
			seeds: []*networking.NetworkPolicy{
				{
					ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: instanceIsolationPolicyName},
					Spec: networking.NetworkPolicySpec{
						PodSelector: meta.LabelSelector{MatchLabels: map[string]string{"hand-written": "true"}},
						PolicyTypes: []networking.PolicyType{networking.PolicyTypeIngress},
					},
				},
				{
					ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: modelforger.SandboxIsolationPolicyName},
					Spec: networking.NetworkPolicySpec{
						PodSelector: meta.LabelSelector{MatchLabels: map[string]string{"hand-written": "sandbox"}},
						PolicyTypes: []networking.PolicyType{networking.PolicyTypeEgress},
					},
				},
			},
			wantPresent: true,
			wantInst: func(t *testing.T, np *networking.NetworkPolicy) {
				assert.Equal(t, map[string]string{"hand-written": "true"}, np.Spec.PodSelector.MatchLabels)
				assert.Equal(t, []networking.PolicyType{networking.PolicyTypeIngress}, np.Spec.PolicyTypes)
			},
			wantSB: func(t *testing.T, np *networking.NetworkPolicy) {
				assert.Equal(t, map[string]string{"hand-written": "sandbox"}, np.Spec.PodSelector.MatchLabels)
				assert.Equal(t, []networking.PolicyType{networking.PolicyTypeEgress}, np.Spec.PolicyTypes)
			},
		},
		{
			name:    "configured setting leaves same-named strangers untouched",
			setting: "10.42.0.0/16",
			seeds: []*networking.NetworkPolicy{
				{
					ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: instanceIsolationPolicyName},
					Spec: networking.NetworkPolicySpec{
						PodSelector: meta.LabelSelector{MatchLabels: map[string]string{"hand-written": "true"}},
						PolicyTypes: []networking.PolicyType{networking.PolicyTypeIngress},
					},
				},
				{
					ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: modelforger.SandboxIsolationPolicyName},
					Spec: networking.NetworkPolicySpec{
						PodSelector: meta.LabelSelector{MatchLabels: map[string]string{"hand-written": "sandbox"}},
						PolicyTypes: []networking.PolicyType{networking.PolicyTypeEgress},
					},
				},
			},
			wantPresent: true,
			wantInst: func(t *testing.T, np *networking.NetworkPolicy) {
				assert.Equal(t, map[string]string{"hand-written": "true"}, np.Spec.PodSelector.MatchLabels)
			},
			wantSB: func(t *testing.T, np *networking.NetworkPolicy) {
				assert.Equal(t, map[string]string{"hand-written": "sandbox"}, np.Spec.PodSelector.MatchLabels)
			},
		},
		{
			name:    "hand-widened policies converge back to the configured render",
			setting: "10.42.0.0/16",
			seeds: func() []*networking.NetworkPolicy {
				inst := ownedInstancePolicy()
				inst.Spec.Ingress[0].From[1].IPBlock.Except = nil
				sb := ownedSandboxPolicy()
				sb.Spec.Ingress = nil
				return []*networking.NetworkPolicy{inst, sb}
			}(),
			wantPresent: true,
			wantInst: func(t *testing.T, np *networking.NetworkPolicy) {
				assert.Equal(t, []string{"10.42.0.0/16"}, np.Spec.Ingress[0].From[1].IPBlock.Except)
			},
			wantSB: func(t *testing.T, np *networking.NetworkPolicy) {
				require.Len(t, np.Spec.Ingress, 1)
				assert.Equal(t, modelforger.ForgeSandboxMetricsPort, np.Spec.Ingress[0].Ports[0].Port.IntVal)
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			objs := []ctrlcli.Object{
				&core.Namespace{ObjectMeta: meta.ObjectMeta{Name: "default"}},
				delegatedSettingsSecret(c.setting),
			}
			for _, seed := range c.seeds {
				objs = append(objs, seed)
			}
			cli := buildInstanceClient(objs...)
			r := &NetworkIsolationReconciler{Client: cli}

			_, err := r.Reconcile(context.Background(), ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: "default"}})
			require.NoError(t, err)

			instNP := new(networking.NetworkPolicy)
			instErr := cli.Get(context.Background(), ctrlcli.ObjectKey{
				Namespace: "default", Name: instanceIsolationPolicyName,
			}, instNP)
			sbNP := new(networking.NetworkPolicy)
			sbErr := cli.Get(context.Background(), ctrlcli.ObjectKey{
				Namespace: "default", Name: modelforger.SandboxIsolationPolicyName,
			}, sbNP)
			if !c.wantPresent {
				require.True(t, kerrors.IsNotFound(instErr))
				require.True(t, kerrors.IsNotFound(sbErr))
				return
			}
			require.NoError(t, instErr)
			require.NoError(t, sbErr)
			c.wantInst(t, instNP)
			c.wantSB(t, sbNP)
		})
	}
}

// delegatedSettingsSecret builds the delegated settings Secret carrying network-isolation-pod-cidrs.
func delegatedSettingsSecret(podCIDRs string) *core.Secret {
	data := map[string][]byte{}
	if podCIDRs != "" {
		data[settings.NetworkIsolationPodCIDRs.Name()] = []byte(podCIDRs)
	}
	return &core.Secret{
		ObjectMeta: meta.ObjectMeta{
			Namespace: setting.DelegatedSecretNamespace,
			Name:      setting.DelegatedSecretName,
		},
		Data: data,
	}
}
