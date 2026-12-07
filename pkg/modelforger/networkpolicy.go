package modelforger

import (
	"errors"
	"maps"
	"slices"
	"strings"

	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	// SandboxIsolationPolicyName is the fixed per-namespace NetworkPolicy name reconciled by
	// NetworkIsolationReconciler for ForgeSandbox Pods whenever network-isolation-pod-cidrs is set.
	SandboxIsolationPolicyName = "gpustack-forger-sandbox-isolation"

	defaultOperatorNamespace = "gpustack-system"
	namespaceNameLabelKey    = "kubernetes.io/metadata.name"
)

// BuildSandboxIsolationNetworkPolicy builds the namespace-shared NetworkPolicy confining all
// ForgeSandbox Pods in namespace when tenant network isolation is enabled via
// network-isolation-pod-cidrs:
//   - Ingress: allow TCP port 9095 (metrics) ONLY from operatorNamespace (default gpustack-system).
//   - Egress: allow in-cluster LLM broker ports (8080/443/8443) to operatorNamespace, external
//     IPv4 egress (0.0.0.0/0 excluding podCIDRs), and port-scoped DNS (UDP/TCP 53).
func BuildSandboxIsolationNetworkPolicy(
	namespace, operatorNamespace string,
	podCIDRs []string,
) (*networking.NetworkPolicy, error) {
	ns := strings.TrimSpace(namespace)
	if ns == "" {
		return nil, errors.New("namespace must not be empty")
	}
	except := normalizeIsolationCIDRs(podCIDRs)
	if len(except) == 0 {
		return nil, errors.New("podCIDRs must not be empty")
	}
	opNS := strings.TrimSpace(operatorNamespace)
	if opNS == "" {
		opNS = defaultOperatorNamespace
	}

	protoTCP := core.ProtocolTCP
	protoUDP := core.ProtocolUDP
	portMetrics := intstr.FromInt32(ForgeSandboxMetricsPort)
	portDNS := intstr.FromInt32(53)
	portHTTPS := intstr.FromInt32(443)
	portBrokerHTTP := intstr.FromInt32(8080)
	portBrokerHTTPS := intstr.FromInt32(8443)

	selectorLabels := map[string]string{
		SandboxLabelName:      sandboxLabelValueName,
		SandboxLabelComponent: sandboxLabelValueComponent,
		SandboxLabelManagedBy: sandboxLabelValueManagedBy,
	}

	return &networking.NetworkPolicy{
		ObjectMeta: meta.ObjectMeta{
			Name:      SandboxIsolationPolicyName,
			Namespace: ns,
		},
		Spec: networking.NetworkPolicySpec{
			PodSelector: meta.LabelSelector{
				MatchLabels: selectorLabels,
			},
			PolicyTypes: []networking.PolicyType{
				networking.PolicyTypeIngress,
				networking.PolicyTypeEgress,
			},
			Ingress: []networking.NetworkPolicyIngressRule{
				{
					From: []networking.NetworkPolicyPeer{
						{
							NamespaceSelector: &meta.LabelSelector{
								MatchLabels: map[string]string{
									namespaceNameLabelKey: opNS,
								},
							},
						},
					},
					Ports: []networking.NetworkPolicyPort{
						{
							Protocol: &protoTCP,
							Port:     &portMetrics,
						},
					},
				},
			},
			Egress: []networking.NetworkPolicyEgressRule{
				// Allow in-cluster LLM credential broker endpoints in the operator namespace.
				{
					To: []networking.NetworkPolicyPeer{
						{
							NamespaceSelector: &meta.LabelSelector{
								MatchLabels: map[string]string{
									namespaceNameLabelKey: opNS,
								},
							},
						},
					},
					Ports: []networking.NetworkPolicyPort{
						{Protocol: &protoTCP, Port: &portBrokerHTTP},
						{Protocol: &protoTCP, Port: &portHTTPS},
						{Protocol: &protoTCP, Port: &portBrokerHTTPS},
					},
				},
				// Allow external egress outside the cluster pod CIDRs configured in
				// network-isolation-pod-cidrs.
				{
					To: []networking.NetworkPolicyPeer{
						{
							IPBlock: &networking.IPBlock{
								CIDR:   "0.0.0.0/0",
								Except: except,
							},
						},
					},
				},
				// Allow DNS port-scoped to survive ClusterIP DNAT ordering across CNIs.
				{
					Ports: []networking.NetworkPolicyPort{
						{Protocol: &protoUDP, Port: &portDNS},
						{Protocol: &protoTCP, Port: &portDNS},
					},
				},
			},
		},
	}, nil
}

func normalizeIsolationCIDRs(cidrs []string) []string {
	set := make(map[string]struct{}, len(cidrs))
	for _, raw := range cidrs {
		c := strings.TrimSpace(raw)
		if c == "" {
			continue
		}
		set[c] = struct{}{}
	}
	return slices.Sorted(maps.Keys(set))
}
