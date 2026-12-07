package modelforger

import (
	"testing"

	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
)

func TestBuildSandboxIsolationNetworkPolicy(t *testing.T) {
	t.Parallel()

	forger := sampleForger()
	np, err := BuildSandboxIsolationNetworkPolicy(forger.Namespace, "", []string{"10.42.1.0/24", "10.42.0.0/24", "10.42.0.0/24"})
	require.NoError(t, err)

	require.Equal(t, SandboxIsolationPolicyName, np.Name)
	require.Equal(t, forger.Namespace, np.Namespace)
	require.Empty(t, np.OwnerReferences, "namespace-shared policy must not be owned by a single forger")

	// Selector must match sandbox pod labels built by BuildSandboxPod across all forgers in the namespace.
	podLabels := sandboxCommonLabels(forger.Name, "decode", 1)
	for k, v := range np.Spec.PodSelector.MatchLabels {
		require.Equal(t, v, podLabels[k], "podSelector label %q must match ForgeSandbox Pod labels", k)
	}
	require.Equal(t, sandboxLabelValueManagedBy, np.Spec.PodSelector.MatchLabels[SandboxLabelManagedBy])
	require.NotContains(t, np.Spec.PodSelector.MatchLabels, SandboxLabelInstance)

	require.Equal(t, []networking.PolicyType{
		networking.PolicyTypeIngress,
		networking.PolicyTypeEgress,
	}, np.Spec.PolicyTypes)

	// Ingress: ONLY TCP 9095 from gpustack-system.
	require.Len(t, np.Spec.Ingress, 1)
	ing := np.Spec.Ingress[0]
	require.Len(t, ing.From, 1)
	require.NotNil(t, ing.From[0].NamespaceSelector)
	require.Equal(t, "gpustack-system", ing.From[0].NamespaceSelector.MatchLabels[namespaceNameLabelKey])
	require.Len(t, ing.Ports, 1)
	require.Equal(t, core.ProtocolTCP, *ing.Ports[0].Protocol)
	require.Equal(t, ForgeSandboxMetricsPort, ing.Ports[0].Port.IntVal)

	// Egress: operator broker ports, external 0.0.0.0/0 excluding sorted podCIDRs, and port-scoped DNS.
	require.Len(t, np.Spec.Egress, 3)
	require.Equal(t, "gpustack-system", np.Spec.Egress[0].To[0].NamespaceSelector.MatchLabels[namespaceNameLabelKey])
	externalBlock := np.Spec.Egress[1].To[0].IPBlock
	require.NotNil(t, externalBlock)
	require.Equal(t, "0.0.0.0/0", externalBlock.CIDR)
	require.Equal(t, []string{"10.42.0.0/24", "10.42.1.0/24"}, externalBlock.Except)
	require.Empty(t, np.Spec.Egress[1].Ports)
	require.Empty(t, np.Spec.Egress[2].To)
	require.Len(t, np.Spec.Egress[2].Ports, 2)

	// Custom operator namespace is respected.
	customNP, err := BuildSandboxIsolationNetworkPolicy(forger.Namespace, "custom-operator-ns", []string{"10.42.0.0/16"})
	require.NoError(t, err)
	require.Equal(t, "custom-operator-ns", customNP.Spec.Ingress[0].From[0].NamespaceSelector.MatchLabels[namespaceNameLabelKey])
	require.Equal(t, "custom-operator-ns", customNP.Spec.Egress[0].To[0].NamespaceSelector.MatchLabels[namespaceNameLabelKey])

	// Empty namespace or podCIDRs is rejected.
	_, err = BuildSandboxIsolationNetworkPolicy("", "", []string{"10.42.0.0/16"})
	require.Error(t, err)
	_, err = BuildSandboxIsolationNetworkPolicy("team-a", "", nil)
	require.Error(t, err)
}
