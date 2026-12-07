package modelforger

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	kvalidation "k8s.io/apimachinery/pkg/util/validation"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
)

const (
	defaultOperatorNamespace = "gpustack-system"
	kubeSystemNamespace      = "kube-system"
	namespaceNameLabelKey    = "kubernetes.io/metadata.name"

	sandboxNetworkPolicySuffix = "-sandbox"
)

// SandboxNetworkPolicyName returns the deterministic DNS-1123 name of the NetworkPolicy
// reconciled for a ModelDeploymentForger's ForgeSandbox Pods.
func SandboxNetworkPolicyName(forgerName string) string {
	base := strings.TrimSpace(forgerName)
	candidate := base + sandboxNetworkPolicySuffix
	if len(candidate) <= kvalidation.DNS1123SubdomainMaxLength &&
		len(kvalidation.IsDNS1123Subdomain(candidate)) == 0 {
		return candidate
	}
	sum := sha256.Sum256([]byte(base))
	suffix := "-" + hex.EncodeToString(sum[:])[:8] + sandboxNetworkPolicySuffix
	maxPrefix := kvalidation.DNS1123LabelMaxLength - len(suffix)
	prefix := strings.ToLower(safeConfigMapKeyCharRe.ReplaceAllString(base, "-"))
	prefix = strings.TrimLeft(prefix, "._-")
	if len(prefix) > maxPrefix {
		prefix = prefix[:maxPrefix]
	}
	prefix = strings.TrimRight(prefix, "._-")
	if prefix == "" {
		return "forger" + suffix
	}
	return prefix + suffix
}

// BuildSandboxNetworkPolicy builds the owner-referenced NetworkPolicy confining all ForgeSandbox
// Pods created by forger:
//   - Ingress: allow TCP port 9095 (metrics) ONLY from operatorNamespace (default gpustack-system).
//   - Egress: allow DNS (UDP/TCP 53) to kube-system, in-cluster LLM broker ports (8080/443/8443)
//     to operatorNamespace, and outbound IPv4 HTTPS (TCP 443) traffic (0.0.0.0/0 excluding
//     link-local 169.254.0.0/16, CGNAT 100.64.0.0/10, and RFC1918 private CIDRs).
//     IPv6 egress behavior is CNI-dependent; dual-stack clusters should add a companion policy.
func BuildSandboxNetworkPolicy(
	forger *workercore.ModelDeploymentForger,
	operatorNamespace string,
) (*networking.NetworkPolicy, error) {
	if forger == nil {
		return nil, errors.New("forger must not be nil")
	}
	if strings.TrimSpace(forger.Namespace) == "" || strings.TrimSpace(forger.Name) == "" {
		return nil, errors.New("forger namespace and name must not be empty")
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
		SandboxLabelInstance:  SafeLabelValue(forger.Name),
		SandboxLabelComponent: sandboxLabelValueComponent,
		SandboxLabelManagedBy: sandboxLabelValueManagedBy,
	}

	return &networking.NetworkPolicy{
		ObjectMeta: meta.ObjectMeta{
			Name:            SandboxNetworkPolicyName(forger.Name),
			Namespace:       forger.Namespace,
			Labels:          selectorLabels,
			OwnerReferences: []meta.OwnerReference{forgerControllerOwnerRef(forger)},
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
				// Allow cluster DNS (UDP/TCP 53) to kube-system.
				{
					To: []networking.NetworkPolicyPeer{
						{
							NamespaceSelector: &meta.LabelSelector{
								MatchLabels: map[string]string{
									namespaceNameLabelKey: kubeSystemNamespace,
								},
							},
						},
					},
					Ports: []networking.NetworkPolicyPort{
						{Protocol: &protoUDP, Port: &portDNS},
						{Protocol: &protoTCP, Port: &portDNS},
					},
				},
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
				// Allow public internet IPv4 HTTPS (TCP 443) LLM API egress while excluding
				// link-local (including cloud metadata), CGNAT, and RFC1918 private ranges.
				{
					To: []networking.NetworkPolicyPeer{
						{
							IPBlock: &networking.IPBlock{
								CIDR: "0.0.0.0/0",
								Except: []string{
									"169.254.0.0/16",
									"100.64.0.0/10",
									"10.0.0.0/8",
									"172.16.0.0/12",
									"192.168.0.0/16",
								},
							},
						},
					},
					Ports: []networking.NetworkPolicyPort{
						{Protocol: &protoTCP, Port: &portHTTPS},
					},
				},
			},
		},
	}, nil
}
