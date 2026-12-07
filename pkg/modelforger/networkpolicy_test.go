package modelforger

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	kvalidation "k8s.io/apimachinery/pkg/util/validation"
)

func TestBuildSandboxNetworkPolicy(t *testing.T) {
	t.Parallel()

	forger := sampleForger()
	np, err := BuildSandboxNetworkPolicy(forger, "")
	require.NoError(t, err)

	require.Equal(t, SandboxNetworkPolicyName(forger.Name), np.Name)
	require.Equal(t, forger.Namespace, np.Namespace)
	require.Len(t, np.OwnerReferences, 1)
	require.Equal(t, forger.UID, np.OwnerReferences[0].UID)
	require.True(t, *np.OwnerReferences[0].Controller)

	// Selector must match sandbox pod labels built by BuildSandboxPod.
	podLabels := sandboxCommonLabels(forger.Name, "decode", 1)
	for k, v := range np.Spec.PodSelector.MatchLabels {
		require.Equal(t, v, podLabels[k], "podSelector label %q must match ForgeSandbox Pod labels", k)
	}
	require.Equal(t, sandboxLabelValueManagedBy, np.Spec.PodSelector.MatchLabels[SandboxLabelManagedBy])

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

	// Egress: DNS to kube-system, broker ports to gpustack-system, public internet IPv4 HTTPS (443) only.
	require.Len(t, np.Spec.Egress, 3)
	require.Equal(t, "kube-system", np.Spec.Egress[0].To[0].NamespaceSelector.MatchLabels[namespaceNameLabelKey])
	require.Equal(t, "gpustack-system", np.Spec.Egress[1].To[0].NamespaceSelector.MatchLabels[namespaceNameLabelKey])
	publicBlock := np.Spec.Egress[2].To[0].IPBlock
	require.NotNil(t, publicBlock)
	require.Equal(t, "0.0.0.0/0", publicBlock.CIDR)
	require.ElementsMatch(t, []string{
		"169.254.0.0/16",
		"100.64.0.0/10",
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
	}, publicBlock.Except)
	require.Len(t, np.Spec.Egress[2].Ports, 1, "public internet egress must allow HTTPS (443) only")
	require.Equal(t, core.ProtocolTCP, *np.Spec.Egress[2].Ports[0].Protocol)
	require.Equal(t, int32(443), np.Spec.Egress[2].Ports[0].Port.IntVal)

	// Custom operator namespace is respected.
	customNP, err := BuildSandboxNetworkPolicy(forger, "custom-operator-ns")
	require.NoError(t, err)
	require.Equal(t, "custom-operator-ns", customNP.Spec.Ingress[0].From[0].NamespaceSelector.MatchLabels[namespaceNameLabelKey])
	require.Equal(t, "custom-operator-ns", customNP.Spec.Egress[1].To[0].NamespaceSelector.MatchLabels[namespaceNameLabelKey])

	// Long forger name produces a deterministic valid DNS-1123 name.
	longName := strings.Repeat("a", 260)
	gotName := SandboxNetworkPolicyName(longName)
	require.LessOrEqual(t, len(gotName), kvalidation.DNS1123LabelMaxLength)
	require.Empty(t, kvalidation.IsDNS1123Subdomain(gotName))
	require.Equal(t, gotName, SandboxNetworkPolicyName(longName))
}
