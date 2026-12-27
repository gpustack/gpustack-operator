package worker

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/kubediscovery"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/setting"
	"gpustack.ai/gpustack/pkg/webhook"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
)

func newTestModelDeploymentForger(mutate ...func(*workercore.ModelDeploymentForger)) *workercore.ModelDeploymentForger {
	mdf := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "qwen-forger"},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: "qwen-pd"},
			Mode:      workercore.ModelDeploymentForgerModeActive,
			Roles: []workercore.ModelDeploymentForgerRoleSpec{
				{
					Name:                    "decode",
					MaxKernelsPerGeneration: 4,
					MinSpeedupRatio:         "1.05",
				},
			},
			Probe: workercore.ModelDeploymentForgerProbeSpec{
				Steps:             4,
				CooldownSeconds:   600,
				MinActiveRequests: ptr.To[int32](1),
			},
			Sandbox: workercore.ModelDeploymentForgerSandboxSpec{
				RunnerMode: workercore.ModelDeploymentForgerRunnerModeExternal,
				Runner: &workercore.ModelDeploymentForgerSandboxRunner{
					Image: "gpustack/forge-runner:v0.1.0",
				},
				ActiveDeadlineSeconds: 1800,
				OutputSizeLimit:       ptr.To(resource.MustParse("2Gi")),
			},
			Rollout: workercore.ModelDeploymentForgerRolloutSpec{
				MaxRetainedGenerations: 3,
				FailureTimeoutSeconds:  600,
			},
		},
	}
	for _, m := range mutate {
		m(mdf)
	}
	return mdf
}

func newTestForgerTargetDeployment(engine string, roles ...workercore.ModelDeploymentRole) *workercore.ModelDeployment {
	if len(roles) == 0 {
		roles = []workercore.ModelDeploymentRole{{
			Name:            "decode",
			Kind:            workercore.ModelDeploymentRoleKindDecode,
			Replicas:        2,
			AcceleratorType: "h20-8x",
		}}
	}
	return &workercore.ModelDeployment{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "qwen-pd"},
		Spec: workercore.ModelDeploymentSpec{
			Model: workercore.ModelDeploymentModel{Name: "Qwen/Qwen2.5-72B-Instruct"},
			Engine: workercore.ModelDeploymentEngine{
				Name:  engine,
				Image: "vllm/vllm-openai:v0.8.5",
			},
			Roles: roles,
		},
	}
}

func newTestForgerWebhook(objs ...ctrlcli.Object) *ModelDeploymentForgerWebhook {
	builder := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme)
	if len(objs) > 0 {
		builder = builder.WithObjects(objs...)
	}
	return &ModelDeploymentForgerWebhook{
		APIReader: builder.Build(),
		worker:    testWorkerUsername,
	}
}

func TestModelDeploymentForgerWebhookValidateCreate(t *testing.T) {
	cases := []struct {
		name      string
		objs      []ctrlcli.Object
		in        *workercore.ModelDeploymentForger
		wantField string
	}{
		{
			name: "valid Active External forger",
			in:   newTestModelDeploymentForger(),
		},
		{
			name: "valid defaults with omitted optional structs and Mock runnerMode",
			in: &workercore.ModelDeploymentForger{
				ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "qwen-mock"},
				Spec: workercore.ModelDeploymentForgerSpec{
					TargetRef: core.LocalObjectReference{Name: "qwen-pd"},
					Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "decode"}},
					Sandbox: workercore.ModelDeploymentForgerSandboxSpec{
						RunnerMode: workercore.ModelDeploymentForgerRunnerModeMock,
					},
				},
			},
		},
		{
			name: "valid ObserveOnly mode with boundary values",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Mode = workercore.ModelDeploymentForgerModeObserveOnly
				m.Spec.Roles[0].MaxKernelsPerGeneration = 1
				m.Spec.Roles[0].MinSpeedupRatio = "1.01"
				m.Spec.Probe.Steps = 3
				m.Spec.Probe.CooldownSeconds = 60
				m.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
				m.Spec.Sandbox.ActiveDeadlineSeconds = 60
				m.Spec.Sandbox.OutputSizeLimit = ptr.To(resource.MustParse("64Mi"))
				m.Spec.Sandbox.ImagePullSecrets = []core.LocalObjectReference{{Name: "regcred"}}
				m.Spec.Sandbox.Runner.ImagePullPolicy = core.PullIfNotPresent
				m.Spec.Sandbox.Runner.Command = []string{"loopwright-forger"}
				m.Spec.Sandbox.Runner.Args = []string{"--budget", "4"}
				m.Spec.Sandbox.Runner.Env = []workercore.ModelDeploymentForgerSandboxEnvVar{
					{Name: "LOOPWRIGHT_MODEL", Value: "gpt-5"},
					{
						Name: "LOOPWRIGHT_TOKEN",
						ValueFrom: &workercore.ModelDeploymentForgerSandboxEnvVarSource{
							SecretKeyRef: &core.SecretKeySelector{
								LocalObjectReference: core.LocalObjectReference{Name: "llm-sec"},
								Key:                  "api-key",
							},
						},
					},
					{
						Name: "LOOPWRIGHT_ENDPOINT",
						ValueFrom: &workercore.ModelDeploymentForgerSandboxEnvVarSource{
							ConfigMapKeyRef: &core.ConfigMapKeySelector{
								LocalObjectReference: core.LocalObjectReference{Name: "llm-cm"},
								Key:                  "endpoint",
							},
						},
					},
				}
				m.Spec.Sandbox.Runner.EnvFrom = []core.EnvFromSource{
					{
						Prefix: "RUNNER_",
						ConfigMapRef: &core.ConfigMapEnvSource{
							LocalObjectReference: core.LocalObjectReference{Name: "runner-cm"},
						},
					},
					{
						SecretRef: &core.SecretEnvSource{
							LocalObjectReference: core.LocalObjectReference{Name: "runner-sec"},
						},
					},
				}
				m.Spec.Sandbox.Resources = &workercore.ModelDeploymentForgerSandboxResources{
					CPU:                               ptr.To(resource.MustParse("4")),
					RAM:                               ptr.To(resource.MustParse("16Gi")),
					LocalStorage:                      ptr.To(resource.MustParse("20Gi")),
					AcceleratorSlicedMemoryPercentage: 50,
					AcceleratorSlicedCoresPercentage:  50,
				}
				m.Spec.Rollout.MaxRetainedGenerations = 1
				m.Spec.Rollout.FailureTimeoutSeconds = 1
			}),
		},
		{
			name: "valid ObserveOnly mode with omitted sandbox runner under default External runnerMode",
			in: &workercore.ModelDeploymentForger{
				ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "qwen-observe"},
				Spec: workercore.ModelDeploymentForgerSpec{
					TargetRef: core.LocalObjectReference{Name: "qwen-pd"},
					Mode:      workercore.ModelDeploymentForgerModeObserveOnly,
					Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "decode"}},
				},
			},
		},
		{
			name: "rejects ObserveOnly mode with invalid sandbox runner when provided",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Mode = workercore.ModelDeploymentForgerModeObserveOnly
				m.Spec.Sandbox.Runner.Image = ""
			}),
			wantField: "spec.sandbox.runner.image",
		},
		{
			name: "valid Shadow mode with upper boundary values and partitioned profile",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
				m.Spec.Roles[0].MaxKernelsPerGeneration = 16
				m.Spec.Probe.Steps = 5
				m.Spec.Sandbox.ActiveDeadlineSeconds = 14400
				m.Spec.Sandbox.OutputSizeLimit = ptr.To(resource.MustParse("16Gi"))
				m.Spec.Sandbox.Resources = &workercore.ModelDeploymentForgerSandboxResources{
					AcceleratorPartitionedProfile: "3g.40gb",
				}
				m.Spec.Rollout.MaxRetainedGenerations = 16
			}),
		},
		{
			name: "valid stateOutput enabled with in-bounds sizeLimit and registryExport profile",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Command = []string{"forge-runner"}
				m.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{
					Enabled:   true,
					SizeLimit: ptr.To(resource.MustParse("1Gi")),
				}
				m.Spec.Sandbox.RegistryExport = &workercore.ModelDeploymentForgerSandboxRegistryExport{
					Profile: "harbor",
				}
			}),
		},
		{
			name: "valid stateOutput enabled with the default sizeLimit applied",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Command = []string{"forge-runner"}
				m.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{
					Enabled: true,
				}
			}),
		},
		{
			name: "valid Mock runnerMode with stateOutput enabled needs no runner command",
			in: &workercore.ModelDeploymentForger{
				ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "qwen-mock-state"},
				Spec: workercore.ModelDeploymentForgerSpec{
					TargetRef: core.LocalObjectReference{Name: "qwen-pd"},
					Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "decode"}},
					Sandbox: workercore.ModelDeploymentForgerSandboxSpec{
						RunnerMode:  workercore.ModelDeploymentForgerRunnerModeMock,
						StateOutput: &workercore.ModelDeploymentForgerSandboxStateOutput{Enabled: true},
					},
				},
			},
		},
		{
			name: "valid stateOutput present but disabled with no sizeLimit",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{}
			}),
		},
		{
			name: "rejects External stateOutput enabled without runner.command",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{
					Enabled: true,
				}
			}),
			wantField: "spec.sandbox.runner.command",
		},
		{
			name: "rejects stateOutput sizeLimit below 64Mi",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Command = []string{"forge-runner"}
				m.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{
					Enabled:   true,
					SizeLimit: ptr.To(resource.MustParse("63Mi")),
				}
			}),
			wantField: "spec.sandbox.stateOutput.sizeLimit",
		},
		{
			name: "rejects stateOutput sizeLimit above 1Gi",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Command = []string{"forge-runner"}
				m.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{
					Enabled:   true,
					SizeLimit: ptr.To(resource.MustParse("2Gi")),
				}
			}),
			wantField: "spec.sandbox.stateOutput.sizeLimit",
		},
		{
			name: "rejects registryExport profile that is not a DNS-1123 label",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.RegistryExport = &workercore.ModelDeploymentForgerSandboxRegistryExport{
					Profile: "Not A Label!",
				}
			}),
			wantField: "spec.sandbox.registryExport.profile",
		},
		{
			name: "rejects registryExport profile with uppercase letters",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.RegistryExport = &workercore.ModelDeploymentForgerSandboxRegistryExport{
					Profile: "Harbor",
				}
			}),
			wantField: "spec.sandbox.registryExport.profile",
		},
		{
			name: "rejects empty targetRef name",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.TargetRef.Name = ""
			}),
			wantField: "spec.targetRef.name",
		},
		{
			name: "rejects whitespace-padded targetRef name",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.TargetRef.Name = " qwen-pd "
			}),
			wantField: "spec.targetRef.name",
		},
		{
			name: "rejects invalid mode",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Mode = "AutoPilot"
			}),
			wantField: "spec.mode",
		},
		{
			name: "rejects empty roles",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles = nil
			}),
			wantField: "spec.roles",
		},
		{
			name: "rejects empty role name",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].Name = ""
			}),
			wantField: "spec.roles[0].name",
		},
		{
			name: "rejects duplicate role names",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles = append(m.Spec.Roles, workercore.ModelDeploymentForgerRoleSpec{Name: "decode"})
			}),
			wantField: "spec.roles[1].name",
		},
		{
			name: "rejects maxKernelsPerGeneration above 16",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].MaxKernelsPerGeneration = 17
			}),
			wantField: "spec.roles[0].maxKernelsPerGeneration",
		},
		{
			name: "rejects negative maxKernelsPerGeneration",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].MaxKernelsPerGeneration = -1
			}),
			wantField: "spec.roles[0].maxKernelsPerGeneration",
		},
		{
			name: "rejects minSpeedupRatio below 1.01",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].MinSpeedupRatio = "1.009"
			}),
			wantField: "spec.roles[0].minSpeedupRatio",
		},
		{
			name: "rejects non-decimal minSpeedupRatio",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].MinSpeedupRatio = "105/100"
			}),
			wantField: "spec.roles[0].minSpeedupRatio",
		},
		{
			name: "rejects probe steps below 3",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Probe.Steps = 2
			}),
			wantField: "spec.probe.steps",
		},
		{
			name: "rejects probe steps above 5",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Probe.Steps = 6
			}),
			wantField: "spec.probe.steps",
		},
		{
			name: "rejects probe cooldownSeconds below 60",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Probe.CooldownSeconds = 59
			}),
			wantField: "spec.probe.cooldownSeconds",
		},
		{
			name: "rejects negative probe minActiveRequests",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Probe.MinActiveRequests = ptr.To[int32](-1)
			}),
			wantField: "spec.probe.minActiveRequests",
		},
		{
			name: "rejects invalid sandbox runnerMode",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.RunnerMode = "Local"
			}),
			wantField: "spec.sandbox.runnerMode",
		},
		{
			name: "rejects External mode with nil runner",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner = nil
			}),
			wantField: "spec.sandbox.runner",
		},
		{
			name: "rejects External mode without runner.image",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Image = ""
			}),
			wantField: "spec.sandbox.runner.image",
		},
		{
			name: "rejects External runner.image with whitespace",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Image = "gpustack/forge runner:v1"
			}),
			wantField: "spec.sandbox.runner.image",
		},
		{
			name: "rejects Mock mode with non-nil runner",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.RunnerMode = workercore.ModelDeploymentForgerRunnerModeMock
			}),
			wantField: "spec.sandbox.runner",
		},
		{
			name: "rejects invalid runner.imagePullPolicy",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.ImagePullPolicy = "Sometimes"
			}),
			wantField: "spec.sandbox.runner.imagePullPolicy",
		},
		{
			name: "rejects runner.command exceeding 64 entries",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Command = make([]string, 65)
			}),
			wantField: "spec.sandbox.runner.command",
		},
		{
			name: "rejects runner.args entry exceeding 4096 bytes",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Args = []string{strings.Repeat("a", 4097)}
			}),
			wantField: "spec.sandbox.runner.args[0]",
		},
		{
			name: "rejects runner.args entry containing NUL byte",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Args = []string{"--flag\x00bad"}
			}),
			wantField: "spec.sandbox.runner.args[0]",
		},
		{
			name: "rejects runner.env exceeding 64 entries",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Env = make([]workercore.ModelDeploymentForgerSandboxEnvVar, 65)
				for i := range m.Spec.Sandbox.Runner.Env {
					m.Spec.Sandbox.Runner.Env[i] = workercore.ModelDeploymentForgerSandboxEnvVar{
						Name:  "VAR_" + strings.Repeat("A", 1) + string(rune('A'+(i%26))) + string(rune('0'+(i/26))),
						Value: "1",
					}
				}
			}),
			wantField: "spec.sandbox.runner.env",
		},
		{
			name: "rejects runner.env reserved GPUSTACK_FORGE_ name",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Env = []workercore.ModelDeploymentForgerSandboxEnvVar{
					{Name: "GPUSTACK_FORGE_INPUT_DIR", Value: "/tmp/evil"},
				}
			}),
			wantField: "spec.sandbox.runner.env[0].name",
		},
		{
			name: "rejects runner.env lowercase gpustack_forge_ name",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Env = []workercore.ModelDeploymentForgerSandboxEnvVar{
					{Name: "gpustack_forge_override", Value: "1"},
				}
			}),
			wantField: "spec.sandbox.runner.env[0].name",
		},
		{
			name: "rejects runner.env duplicate variable name",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Env = []workercore.ModelDeploymentForgerSandboxEnvVar{
					{Name: "MY_VAR", Value: "a"},
					{Name: "MY_VAR", Value: "b"},
				}
			}),
			wantField: "spec.sandbox.runner.env[1].name",
		},
		{
			name: "rejects runner.env invalid identifier",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Env = []workercore.ModelDeploymentForgerSandboxEnvVar{
					{Name: "123_BAD", Value: "a"},
				}
			}),
			wantField: "spec.sandbox.runner.env[0].name",
		},
		{
			name: "rejects runner.env setting both value and valueFrom",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Env = []workercore.ModelDeploymentForgerSandboxEnvVar{
					{
						Name:  "MY_SECRET",
						Value: "literal",
						ValueFrom: &workercore.ModelDeploymentForgerSandboxEnvVarSource{
							SecretKeyRef: &core.SecretKeySelector{
								LocalObjectReference: core.LocalObjectReference{Name: "sec"},
								Key:                  "k",
							},
						},
					},
				}
			}),
			wantField: "spec.sandbox.runner.env[0].valueFrom",
		},
		{
			name: "rejects runner.env valueFrom with neither configMapKeyRef nor secretKeyRef",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Env = []workercore.ModelDeploymentForgerSandboxEnvVar{
					{
						Name:      "MY_SECRET",
						ValueFrom: &workercore.ModelDeploymentForgerSandboxEnvVarSource{},
					},
				}
			}),
			wantField: "spec.sandbox.runner.env[0].valueFrom",
		},
		{
			name: "rejects runner.env valueFrom with both configMapKeyRef and secretKeyRef",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Env = []workercore.ModelDeploymentForgerSandboxEnvVar{
					{
						Name: "MY_SECRET",
						ValueFrom: &workercore.ModelDeploymentForgerSandboxEnvVarSource{
							ConfigMapKeyRef: &core.ConfigMapKeySelector{
								LocalObjectReference: core.LocalObjectReference{Name: "cm"},
								Key:                  "k",
							},
							SecretKeyRef: &core.SecretKeySelector{
								LocalObjectReference: core.LocalObjectReference{Name: "sec"},
								Key:                  "k",
							},
						},
					},
				}
			}),
			wantField: "spec.sandbox.runner.env[0].valueFrom",
		},
		{
			name: "rejects runner.env secretKeyRef with invalid secret name",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Env = []workercore.ModelDeploymentForgerSandboxEnvVar{
					{
						Name: "MY_SECRET",
						ValueFrom: &workercore.ModelDeploymentForgerSandboxEnvVarSource{
							SecretKeyRef: &core.SecretKeySelector{
								LocalObjectReference: core.LocalObjectReference{Name: "Bad_Secret"},
								Key:                  "k",
							},
						},
					},
				}
			}),
			wantField: "spec.sandbox.runner.env[0].valueFrom.secretKeyRef.name",
		},
		{
			name: "rejects runner.envFrom with neither configMapRef nor secretRef",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.EnvFrom = []core.EnvFromSource{{Prefix: "P_"}}
			}),
			wantField: "spec.sandbox.runner.envFrom[0]",
		},
		{
			name: "rejects runner.envFrom with both configMapRef and secretRef",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.EnvFrom = []core.EnvFromSource{
					{
						ConfigMapRef: &core.ConfigMapEnvSource{LocalObjectReference: core.LocalObjectReference{Name: "cm"}},
						SecretRef:    &core.SecretEnvSource{LocalObjectReference: core.LocalObjectReference{Name: "sec"}},
					},
				}
			}),
			wantField: "spec.sandbox.runner.envFrom[0]",
		},
		{
			name: "rejects runner.envFrom reserved GPUSTACK_FORGE_ prefix",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.EnvFrom = []core.EnvFromSource{
					{
						Prefix:       "gpustack_forge_",
						ConfigMapRef: &core.ConfigMapEnvSource{LocalObjectReference: core.LocalObjectReference{Name: "cm"}},
					},
				}
			}),
			wantField: "spec.sandbox.runner.envFrom[0].prefix",
		},
		{
			name: "rejects runner.envFrom partial GPUSTACK_ prefix that can assemble GPUSTACK_FORGE_*",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.EnvFrom = []core.EnvFromSource{
					{
						Prefix:       "GPUSTACK_",
						ConfigMapRef: &core.ConfigMapEnvSource{LocalObjectReference: core.LocalObjectReference{Name: "cm"}},
					},
				}
			}),
			wantField: "spec.sandbox.runner.envFrom[0].prefix",
		},
		{
			name: "rejects runner.envFrom lowercase partial gpustack_forge prefix",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.EnvFrom = []core.EnvFromSource{
					{
						Prefix:    "gpustack_forge",
						SecretRef: &core.SecretEnvSource{LocalObjectReference: core.LocalObjectReference{Name: "sec"}},
					},
				}
			}),
			wantField: "spec.sandbox.runner.envFrom[0].prefix",
		},
		{
			name: "rejects runner.envFrom single-character G prefix of GPUSTACK_FORGE_",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.EnvFrom = []core.EnvFromSource{
					{
						Prefix:       "G",
						ConfigMapRef: &core.ConfigMapEnvSource{LocalObjectReference: core.LocalObjectReference{Name: "cm"}},
					},
				}
			}),
			wantField: "spec.sandbox.runner.envFrom[0].prefix",
		},
		{
			name: "rejects sandbox activeDeadlineSeconds below 60",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.ActiveDeadlineSeconds = 59
			}),
			wantField: "spec.sandbox.activeDeadlineSeconds",
		},
		{
			name: "rejects negative sandbox activeDeadlineSeconds",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.ActiveDeadlineSeconds = -1
			}),
			wantField: "spec.sandbox.activeDeadlineSeconds",
		},
		{
			name: "rejects sandbox activeDeadlineSeconds above 14400",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.ActiveDeadlineSeconds = 14401
			}),
			wantField: "spec.sandbox.activeDeadlineSeconds",
		},
		{
			name: "rejects sandbox imagePullSecrets with empty name",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.ImagePullSecrets = []core.LocalObjectReference{{}}
			}),
			wantField: "spec.sandbox.imagePullSecrets[0].name",
		},
		{
			name: "rejects sandbox imagePullSecrets with invalid DNS-1123 subdomain",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.ImagePullSecrets = []core.LocalObjectReference{{Name: "Bad_Creds"}}
			}),
			wantField: "spec.sandbox.imagePullSecrets[0].name",
		},
		{
			name: "rejects duplicate sandbox imagePullSecrets",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.ImagePullSecrets = []core.LocalObjectReference{
					{Name: "regcred"},
					{Name: "regcred"},
				}
			}),
			wantField: "spec.sandbox.imagePullSecrets[1].name",
		},
		{
			name: "rejects sandbox outputSizeLimit below 64Mi",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.OutputSizeLimit = ptr.To(resource.MustParse("32Mi"))
			}),
			wantField: "spec.sandbox.outputSizeLimit",
		},
		{
			name: "rejects sandbox outputSizeLimit above 16Gi",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.OutputSizeLimit = ptr.To(resource.MustParse("32Gi"))
			}),
			wantField: "spec.sandbox.outputSizeLimit",
		},
		{
			name: "accepts sandbox tmpSizeLimit at lower bound 2Gi",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.TmpSizeLimit = ptr.To(resource.MustParse("2Gi"))
			}),
		},
		{
			name: "accepts sandbox tmpSizeLimit at upper bound 32Gi",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.TmpSizeLimit = ptr.To(resource.MustParse("32Gi"))
			}),
		},
		{
			name: "rejects sandbox tmpSizeLimit below 2Gi",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.TmpSizeLimit = ptr.To(resource.MustParse("1Gi"))
			}),
			wantField: "spec.sandbox.tmpSizeLimit",
		},
		{
			name: "rejects sandbox tmpSizeLimit above 32Gi",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.TmpSizeLimit = ptr.To(resource.MustParse("64Gi"))
			}),
			wantField: "spec.sandbox.tmpSizeLimit",
		},
		{
			name: "rejects non-positive sandbox cpu resource",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Resources = &workercore.ModelDeploymentForgerSandboxResources{
					CPU: ptr.To(resource.MustParse("0")),
				}
			}),
			wantField: "spec.sandbox.resources.cpu",
		},
		{
			name: "rejects non-positive sandbox ram resource",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Resources = &workercore.ModelDeploymentForgerSandboxResources{
					RAM: ptr.To(resource.MustParse("-1Gi")),
				}
			}),
			wantField: "spec.sandbox.resources.ram",
		},
		{
			name: "rejects non-positive sandbox localStorage resource",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Resources = &workercore.ModelDeploymentForgerSandboxResources{
					LocalStorage: ptr.To(resource.MustParse("0")),
				}
			}),
			wantField: "spec.sandbox.resources.localStorage",
		},
		{
			name: "rejects acceleratorSlicedMemoryPercentage above 100",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Resources = &workercore.ModelDeploymentForgerSandboxResources{
					AcceleratorSlicedMemoryPercentage: 101,
				}
			}),
			wantField: "spec.sandbox.resources.acceleratorSlicedMemoryPercentage",
		},
		{
			name: "rejects acceleratorSlicedCoresPercentage > 0 without acceleratorSlicedMemoryPercentage > 0",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Resources = &workercore.ModelDeploymentForgerSandboxResources{
					AcceleratorSlicedCoresPercentage: 50,
				}
			}),
			wantField: "spec.sandbox.resources.acceleratorSlicedCoresPercentage",
		},
		{
			name: "rejects combining acceleratorPartitionedProfile and acceleratorSlicedMemoryPercentage",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Resources = &workercore.ModelDeploymentForgerSandboxResources{
					AcceleratorPartitionedProfile:     "3g.40gb",
					AcceleratorSlicedMemoryPercentage: 50,
				}
			}),
			wantField: "spec.sandbox.resources.acceleratorPartitionedProfile",
		},
		{
			name: "rejects acceleratorPartitionedProfile with whitespace",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Resources = &workercore.ModelDeploymentForgerSandboxResources{
					AcceleratorPartitionedProfile: "3g 40gb",
				}
			}),
			wantField: "spec.sandbox.resources.acceleratorPartitionedProfile",
		},
		{
			name: "rejects rollout maxRetainedGenerations above 16",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Rollout.MaxRetainedGenerations = 17
			}),
			wantField: "spec.rollout.maxRetainedGenerations",
		},
		{
			name: "rejects negative rollout failureTimeoutSeconds",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Rollout.FailureTimeoutSeconds = -1
			}),
			wantField: "spec.rollout.failureTimeoutSeconds",
		},
		{
			name: "allowed runner image prefix permits matching image",
			objs: []ctrlcli.Object{
				&core.Secret{
					ObjectMeta: meta.ObjectMeta{
						Namespace: setting.DelegatedSecretNamespace,
						Name:      setting.DelegatedSecretName,
					},
					Data: map[string][]byte{
						forgerAllowedRunnerImagePrefixesSettingName: []byte("registry.corp.io/forge/, gpustack/"),
					},
				},
			},
			in: newTestModelDeploymentForger(),
		},
		{
			name: "allowed runner image prefix forbids non-matching image",
			objs: []ctrlcli.Object{
				&core.Secret{
					ObjectMeta: meta.ObjectMeta{
						Namespace: setting.DelegatedSecretNamespace,
						Name:      setting.DelegatedSecretName,
					},
					Data: map[string][]byte{
						forgerAllowedRunnerImagePrefixesSettingName: []byte("registry.corp.io/forge/"),
					},
				},
			},
			in:        newTestModelDeploymentForger(),
			wantField: "spec.sandbox.runner.image",
		},
		{
			name: "boundary-aware prefix docker.io/gpustack accepts slash separator",
			objs: []ctrlcli.Object{
				&core.Secret{
					ObjectMeta: meta.ObjectMeta{
						Namespace: setting.DelegatedSecretNamespace,
						Name:      setting.DelegatedSecretName,
					},
					Data: map[string][]byte{
						forgerAllowedRunnerImagePrefixesSettingName: []byte("docker.io/gpustack"),
					},
				},
			},
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Image = "docker.io/gpustack/runner:v1"
			}),
		},
		{
			name: "boundary-aware prefix docker.io/gpustack accepts tag separator",
			objs: []ctrlcli.Object{
				&core.Secret{
					ObjectMeta: meta.ObjectMeta{
						Namespace: setting.DelegatedSecretNamespace,
						Name:      setting.DelegatedSecretName,
					},
					Data: map[string][]byte{
						forgerAllowedRunnerImagePrefixesSettingName: []byte("docker.io/gpustack"),
					},
				},
			},
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Image = "docker.io/gpustack:v1"
			}),
		},
		{
			name: "boundary-aware prefix docker.io/gpustack accepts digest separator",
			objs: []ctrlcli.Object{
				&core.Secret{
					ObjectMeta: meta.ObjectMeta{
						Namespace: setting.DelegatedSecretNamespace,
						Name:      setting.DelegatedSecretName,
					},
					Data: map[string][]byte{
						forgerAllowedRunnerImagePrefixesSettingName: []byte("docker.io/gpustack"),
					},
				},
			},
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Image = "docker.io/gpustack@sha256:" + strings.Repeat("a", 64)
			}),
		},
		{
			name: "boundary-aware prefix docker.io/gpustack rejects docker.io/gpustack-evil/runner:v1",
			objs: []ctrlcli.Object{
				&core.Secret{
					ObjectMeta: meta.ObjectMeta{
						Namespace: setting.DelegatedSecretNamespace,
						Name:      setting.DelegatedSecretName,
					},
					Data: map[string][]byte{
						forgerAllowedRunnerImagePrefixesSettingName: []byte("docker.io/gpustack"),
					},
				},
			},
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Image = "docker.io/gpustack-evil/runner:v1"
			}),
			wantField: "spec.sandbox.runner.image",
		},
		{
			name: "prefix gpustack rejects host:port/repo registry reinterpretation",
			objs: []ctrlcli.Object{
				&core.Secret{
					ObjectMeta: meta.ObjectMeta{
						Namespace: setting.DelegatedSecretNamespace,
						Name:      setting.DelegatedSecretName,
					},
					Data: map[string][]byte{
						forgerAllowedRunnerImagePrefixesSettingName: []byte("gpustack"),
					},
				},
			},
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Image = "gpustack:5000/attacker/evil:v1"
			}),
			wantField: "spec.sandbox.runner.image",
		},
		{
			name: "prefix registry.corp.internal rejects :port/repo registry reinterpretation",
			objs: []ctrlcli.Object{
				&core.Secret{
					ObjectMeta: meta.ObjectMeta{
						Namespace: setting.DelegatedSecretNamespace,
						Name:      setting.DelegatedSecretName,
					},
					Data: map[string][]byte{
						forgerAllowedRunnerImagePrefixesSettingName: []byte("registry.corp.internal"),
					},
				},
			},
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Image = "registry.corp.internal:8080/attacker/evil:v1"
			}),
			wantField: "spec.sandbox.runner.image",
		},
		{
			name: "prefix gpustack allows gpustack:v1 tag",
			objs: []ctrlcli.Object{
				&core.Secret{
					ObjectMeta: meta.ObjectMeta{
						Namespace: setting.DelegatedSecretNamespace,
						Name:      setting.DelegatedSecretName,
					},
					Data: map[string][]byte{
						forgerAllowedRunnerImagePrefixesSettingName: []byte("gpustack"),
					},
				},
			},
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Image = "gpustack:v1"
			}),
		},
		{
			name: "prefix gpustack allows gpustack/runner:v1 repository path",
			objs: []ctrlcli.Object{
				&core.Secret{
					ObjectMeta: meta.ObjectMeta{
						Namespace: setting.DelegatedSecretNamespace,
						Name:      setting.DelegatedSecretName,
					},
					Data: map[string][]byte{
						forgerAllowedRunnerImagePrefixesSettingName: []byte("gpustack"),
					},
				},
			},
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Image = "gpustack/runner:v1"
			}),
		},
		{
			name: "prefix gpustack allows gpustack@sha256 digest",
			objs: []ctrlcli.Object{
				&core.Secret{
					ObjectMeta: meta.ObjectMeta{
						Namespace: setting.DelegatedSecretNamespace,
						Name:      setting.DelegatedSecretName,
					},
					Data: map[string][]byte{
						forgerAllowedRunnerImagePrefixesSettingName: []byte("gpustack"),
					},
				},
			},
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.Image = "gpustack@sha256:" + strings.Repeat("a", 64)
			}),
		},
		{
			name: "accepts 63-character forger metadata.name and role name",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Name = strings.Repeat("f", 63)
				m.Spec.Roles[0].Name = strings.Repeat("r", 63)
			}),
		},
		{
			name: "rejects forger metadata.name longer than 63 characters",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Name = strings.Repeat("f", 64)
			}),
			wantField: "metadata.name",
		},
		{
			name: "rejects forger metadata.name with invalid label syntax",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Name = "-qwen-forger-"
			}),
			wantField: "metadata.name",
		},
		{
			name: "rejects forger metadata.name containing slash",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Name = "qwen/forger"
			}),
			wantField: "metadata.name",
		},
		{
			name: "rejects role name longer than 63 characters",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].Name = strings.Repeat("r", 64)
			}),
			wantField: "spec.roles[0].name",
		},
		{
			name: "rejects role name with slash when target does not exist yet",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].Name = "prefill/v1"
			}),
			wantField: "spec.roles[0].name",
		},
		{
			name: "rejects role name with leading or trailing hyphen when target does not exist yet",
			in: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].Name = "-decode-"
			}),
			wantField: "spec.roles[0].name",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			wh := newTestForgerWebhook(c.objs...)
			_, err := wh.ValidateCreate(context.Background(), c.in)
			if c.wantField == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assertInvalidField(t, err, c.wantField)
		})
	}

	t.Run("runner image prefix lookup failure returns internal error", func(t *testing.T) {
		orig := forgerAllowedRunnerImagePrefixesValue
		t.Cleanup(func() { forgerAllowedRunnerImagePrefixesValue = orig })
		forgerAllowedRunnerImagePrefixesValue = func(context.Context, ctrlcli.Reader) (string, error) {
			return "", errors.New("api unreachable")
		}

		wh := newTestForgerWebhook()
		_, err := wh.ValidateCreate(context.Background(), newTestModelDeploymentForger())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "api unreachable")
	})
	t.Run("Default populates ActiveDeadlineSeconds when <= 0", func(t *testing.T) {
		wh := newTestForgerWebhook()
		mdfZero := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
			m.Spec.Sandbox.ActiveDeadlineSeconds = 0
		})
		require.NoError(t, wh.Default(context.Background(), mdfZero))
		assert.Equal(t, int64(4500), mdfZero.Spec.Sandbox.ActiveDeadlineSeconds)

		mdfNeg := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
			m.Spec.Sandbox.ActiveDeadlineSeconds = -5
		})
		require.NoError(t, wh.Default(context.Background(), mdfNeg))
		assert.Equal(t, int64(4500), mdfNeg.Spec.Sandbox.ActiveDeadlineSeconds)
	})
}

func TestModelDeploymentForgerWebhookValidateAgainstTarget(t *testing.T) {
	plainPool := &worker.AcceleratorType{
		ObjectMeta: meta.ObjectMeta{Name: "h20-8x"},
		Status: workercore.AcceleratorTypeStatus{
			Detail: workercore.InstanceTypeDetail{
				Manufacturer: nodefeature.ManufacturerNVIDIA,
			},
		},
	}
	sliceablePool := &worker.AcceleratorType{
		ObjectMeta: meta.ObjectMeta{Name: "h20-8x"},
		Status: workercore.AcceleratorTypeStatus{
			Detail: workercore.InstanceTypeDetail{
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				InstanceTypeAcceleratorDetail: workercore.InstanceTypeAcceleratorDetail{
					SlicedDetail: workercore.AcceleratorSlicedDetail{
						Logical: workercore.AcceleratorSlicedLogicalDetail{Count: 4},
					},
				},
			},
		},
	}
	partitionablePool := &worker.AcceleratorType{
		ObjectMeta: meta.ObjectMeta{Name: "h20-8x"},
		Status: workercore.AcceleratorTypeStatus{
			Detail: workercore.InstanceTypeDetail{
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				InstanceTypeAcceleratorDetail: workercore.InstanceTypeAcceleratorDetail{
					SlicedDetail: workercore.AcceleratorSlicedDetail{
						Physical: workercore.AcceleratorSlicedPhysicalDetail{
							Count: 2,
							Profiles: []workercore.AcceleratorSlicedPhysicalDetailProfile{
								{Name: "1g.10gb"},
								{Name: "3g.40gb"},
							},
						},
					},
				},
			},
		},
	}
	amdPool := &workercore.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: "h20-8x"},
		Status: workercore.InstanceTypeStatus{
			Detail: workercore.InstanceTypeDetail{
				Manufacturer: nodefeature.ManufacturerAMD,
			},
		},
	}

	cases := []struct {
		name      string
		target    *workercore.ModelDeployment
		extraObjs []ctrlcli.Object
		forger    *workercore.ModelDeploymentForger
		wantField string
		wantMsg   string
	}{
		{
			name:   "admits when target does not exist yet",
			forger: newTestModelDeploymentForger(),
		},
		{
			name:   "admits eligible vLLM Decode role",
			target: newTestForgerTargetDeployment(workercore.ModelDeploymentEngineVLLM),
			forger: newTestModelDeploymentForger(),
		},
		{
			name: "admits eligible SGLang Server role",
			target: newTestForgerTargetDeployment(workercore.ModelDeploymentEngineSGLang, workercore.ModelDeploymentRole{
				Name:            "server",
				Kind:            workercore.ModelDeploymentRoleKindServer,
				Replicas:        2,
				AcceleratorType: "h20-8x",
			}),
			forger: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].Name = "server"
			}),
		},
		{
			name:   "rejects missing target role",
			target: newTestForgerTargetDeployment(workercore.ModelDeploymentEngineVLLM),
			forger: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].Name = "prefill"
			}),
			wantField: "spec.roles[0].name",
			wantMsg:   "does not declare a role",
		},
		{
			name: "rejects Encode role",
			target: newTestForgerTargetDeployment(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentRole{
				Name:            "encode",
				Kind:            workercore.ModelDeploymentRoleKindEncode,
				Replicas:        1,
				AcceleratorType: "h20-8x",
			}),
			forger: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].Name = "encode"
			}),
			wantField: "spec.roles[0].name",
			wantMsg:   "Encode",
		},
		{
			name: "rejects CPU-only role",
			target: newTestForgerTargetDeployment(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentRole{
				Name:     "decode",
				Kind:     workercore.ModelDeploymentRoleKindDecode,
				Replicas: 1,
			}),
			forger:    newTestModelDeploymentForger(),
			wantField: "spec.roles[0].name",
			wantMsg:   "CPU-only",
		},
		{
			name: "rejects unmanaged role with command",
			target: newTestForgerTargetDeployment(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentRole{
				Name:            "decode",
				Kind:            workercore.ModelDeploymentRoleKindDecode,
				Replicas:        1,
				AcceleratorType: "h20-8x",
				Command:         []string{"python3", "-m", "my_server"},
			}),
			forger:    newTestModelDeploymentForger(),
			wantField: "spec.roles[0].name",
			wantMsg:   "unmanaged",
		},
		{
			name: "rejects Elastic EP role",
			target: newTestForgerTargetDeployment(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentRole{
				Name:            "decode",
				Kind:            workercore.ModelDeploymentRoleKindDecode,
				Replicas:        1,
				AcceleratorType: "h20-8x",
				RuntimeControl: &workercore.ModelDeploymentRoleRuntimeControl{
					Parameters: map[string]string{
						runtimecontrol.ParamElasticDataParallelWidth: "2",
					},
				},
			}),
			forger:    newTestModelDeploymentForger(),
			wantField: "spec.roles[0].name",
			wantMsg:   "Elastic EP",
		},
		{
			name: "rejects SGLang-Ray role",
			target: newTestForgerTargetDeployment(workercore.ModelDeploymentEngineSGLang, workercore.ModelDeploymentRole{
				Name:            "decode",
				Kind:            workercore.ModelDeploymentRoleKindDecode,
				Replicas:        1,
				AcceleratorType: "h20-8x",
				ExtraArgs:       []string{"--distributed-executor-backend=ray"},
			}),
			forger:    newTestModelDeploymentForger(),
			wantField: "spec.roles[0].name",
			wantMsg:   "SGLang Ray",
		},
		{
			name: "rejects unsupported engine",
			target: newTestForgerTargetDeployment("MindIE", workercore.ModelDeploymentRole{
				Name:            "decode",
				Kind:            workercore.ModelDeploymentRoleKindDecode,
				Replicas:        1,
				AcceleratorType: "ascend-910b",
			}),
			forger:    newTestModelDeploymentForger(),
			wantField: "spec.roles[0].name",
			wantMsg:   "supported engines are vLLM and SGLang",
		},
		{
			name: "rejects Active mode targeting role with non-ConfigMap mount overlapping /var/lib/gpustack/kernels",
			target: newTestForgerTargetDeployment(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentRole{
				Name:            "decode",
				Kind:            workercore.ModelDeploymentRoleKindDecode,
				Replicas:        1,
				AcceleratorType: "h20-8x",
				AdditionalVolumes: []workercore.ModelDeploymentAdditionalVolume{
					{
						MountPath: "/var/lib/gpustack/kernels",
						Secret:    &core.LocalObjectReference{Name: "custom-secret"},
					},
				},
			}),
			forger:    newTestModelDeploymentForger(),
			wantField: "spec.roles[0].name",
			wantMsg:   "/var/lib/gpustack/kernels",
		},
		{
			name: "admits Shadow mode targeting role with non-ConfigMap mount overlapping /var/lib/gpustack/kernels",
			target: newTestForgerTargetDeployment(workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentRole{
				Name:            "decode",
				Kind:            workercore.ModelDeploymentRoleKindDecode,
				Replicas:        1,
				AcceleratorType: "h20-8x",
				AdditionalVolumes: []workercore.ModelDeploymentAdditionalVolume{
					{
						MountPath: "/var/lib/gpustack/kernels",
						Secret:    &core.LocalObjectReference{Name: "custom-secret"},
					},
				},
			}),
			forger: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
			}),
		},
		{
			name:      "admits Sliced sandbox resources when target AcceleratorType offers logical slicing",
			target:    newTestForgerTargetDeployment(workercore.ModelDeploymentEngineVLLM),
			extraObjs: []ctrlcli.Object{sliceablePool},
			forger: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Resources = &workercore.ModelDeploymentForgerSandboxResources{
					AcceleratorSlicedMemoryPercentage: 50,
				}
			}),
		},
		{
			name:      "rejects Sliced sandbox resources when target AcceleratorType does not offer logical slicing",
			target:    newTestForgerTargetDeployment(workercore.ModelDeploymentEngineVLLM),
			extraObjs: []ctrlcli.Object{plainPool},
			forger: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Resources = &workercore.ModelDeploymentForgerSandboxResources{
					AcceleratorSlicedMemoryPercentage: 50,
				}
			}),
			wantField: "spec.sandbox.resources.acceleratorSlicedMemoryPercentage",
			wantMsg:   "does not offer logical slicing",
		},
		{
			name:      "admits Partitioned sandbox resources when target AcceleratorType offers profile",
			target:    newTestForgerTargetDeployment(workercore.ModelDeploymentEngineVLLM),
			extraObjs: []ctrlcli.Object{partitionablePool},
			forger: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Resources = &workercore.ModelDeploymentForgerSandboxResources{
					AcceleratorPartitionedProfile: "3g.40gb",
				}
			}),
		},
		{
			name:      "rejects Partitioned sandbox resources when target AcceleratorType does not offer hardware partitioning",
			target:    newTestForgerTargetDeployment(workercore.ModelDeploymentEngineVLLM),
			extraObjs: []ctrlcli.Object{plainPool},
			forger: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Resources = &workercore.ModelDeploymentForgerSandboxResources{
					AcceleratorPartitionedProfile: "3g.40gb",
				}
			}),
			wantField: "spec.sandbox.resources.acceleratorPartitionedProfile",
			wantMsg:   "does not offer hardware partitioning",
		},
		{
			name:      "rejects Partitioned sandbox resources when profile is not in offered inventory",
			target:    newTestForgerTargetDeployment(workercore.ModelDeploymentEngineVLLM),
			extraObjs: []ctrlcli.Object{partitionablePool},
			forger: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Resources = &workercore.ModelDeploymentForgerSandboxResources{
					AcceleratorPartitionedProfile: "7g.80gb",
				}
			}),
			wantField: "spec.sandbox.resources.acceleratorPartitionedProfile",
			wantMsg:   "does not offer this partition profile",
		},
		{
			name:      "rejects Partitioned sandbox resources when target InstanceType manufacturer does not support partitioning",
			target:    newTestForgerTargetDeployment(workercore.ModelDeploymentEngineVLLM),
			extraObjs: []ctrlcli.Object{amdPool},
			forger: newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Resources = &workercore.ModelDeploymentForgerSandboxResources{
					AcceleratorPartitionedProfile: "3g.40gb",
				}
			}),
			wantField: "spec.sandbox.resources.acceleratorPartitionedProfile",
			wantMsg:   "does not support partition profile",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var objs []ctrlcli.Object
			if c.target != nil {
				objs = append(objs, c.target)
			}
			objs = append(objs, c.extraObjs...)
			wh := newTestForgerWebhook(objs...)
			_, err := wh.ValidateCreate(context.Background(), c.forger)
			if c.wantField == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assertInvalidField(t, err, c.wantField)
			if c.wantMsg != "" {
				assert.Contains(t, err.Error(), c.wantMsg)
			}
		})
	}

	t.Run("nil APIReader fails closed", func(t *testing.T) {
		wh := &ModelDeploymentForgerWebhook{worker: testWorkerUsername}
		_, err := wh.ValidateCreate(context.Background(), newTestModelDeploymentForger())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no reader")
	})
}

func TestModelDeploymentForgerWebhookValidateUpdate(t *testing.T) {
	target := newTestForgerTargetDeployment(workercore.ModelDeploymentEngineVLLM)
	wh := newTestForgerWebhook(target)

	t.Run("mutable fields update cleanly", func(t *testing.T) {
		old := newTestModelDeploymentForger()
		updated := old.DeepCopy()
		updated.Spec.Suspend = true
		updated.Spec.Mode = workercore.ModelDeploymentForgerModeShadow

		_, err := wh.ValidateUpdate(admissionContext(testKernelTenantUsername, ""), old, updated)
		require.NoError(t, err)
	})

	t.Run("immutable targetRef rejects change", func(t *testing.T) {
		old := newTestModelDeploymentForger()
		updated := old.DeepCopy()
		updated.Spec.TargetRef.Name = "other-deployment"

		_, err := wh.ValidateUpdate(admissionContext(testKernelTenantUsername, ""), old, updated)
		require.Error(t, err)
		assertInvalidField(t, err, "spec.targetRef.name")
		assert.Contains(t, strings.ToLower(err.Error()), "immutable")
	})

	t.Run("terminating forger skips spec validation so finalizers can clear", func(t *testing.T) {
		old := newTestModelDeploymentForger()
		now := meta.Now()
		updated := old.DeepCopy()
		updated.DeletionTimestamp = &now
		updated.Spec.TargetRef.Name = "other-deployment"

		_, err := wh.ValidateUpdate(admissionContext(testKernelTenantUsername, ""), old, updated)
		require.NoError(t, err)
	})

	t.Run("delete is allowed", func(t *testing.T) {
		_, err := wh.ValidateDelete(context.Background(), newTestModelDeploymentForger())
		require.NoError(t, err)
	})
}

func TestModelDeploymentForgerStatusGuard(t *testing.T) {
	cases := []struct {
		name        string
		worker      string
		ctx         context.Context
		terminating bool
		wantRule    string
	}{
		{
			name:   "worker writes status",
			worker: testWorkerUsername,
			ctx:    admissionContext(testWorkerUsername, "status"),
		},
		{
			name:     "tenant cannot spoof activeSandbox podUID via status",
			worker:   testWorkerUsername,
			ctx:      admissionContext(testKernelTenantUsername, "status"),
			wantRule: modelDeploymentForgerStatusRuleWriter,
		},
		{
			name:     "admin cannot write status",
			worker:   testWorkerUsername,
			ctx:      admissionContext("kubernetes-admin", "status"),
			wantRule: modelDeploymentForgerStatusRuleWriter,
		},
		{
			name:        "tenant cannot write status of Terminating forger",
			worker:      testWorkerUsername,
			ctx:         admissionContext(testKernelTenantUsername, "status"),
			terminating: true,
			wantRule:    modelDeploymentForgerStatusRuleWriter,
		},
		{
			name:     "empty worker identity refuses status writes",
			worker:   "",
			ctx:      admissionContext(testWorkerUsername, "status"),
			wantRule: modelDeploymentForgerStatusRuleWriter,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			old := newTestModelDeploymentForger()
			if c.terminating {
				now := meta.Now()
				old.DeletionTimestamp = &now
				old.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			}
			updated := old.DeepCopy()
			updated.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{
				{
					Name:  "decode",
					Phase: workercore.ModelDeploymentForgerRolePhaseForging,
					ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
						PodName: "spoofed-pod",
						PodUID:  "spoofed-uid",
					},
				},
			}

			_, err := (&ModelDeploymentForgerWebhook{worker: c.worker}).ValidateUpdate(c.ctx, old, updated)
			if c.wantRule == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.wantRule)
		})
	}

	t.Run("missing admission request returns internal error", func(t *testing.T) {
		wh := &ModelDeploymentForgerWebhook{worker: testWorkerUsername}
		err := wh.validateModelDeploymentForgerStatus(context.Background(), newTestModelDeploymentForger())
		require.Error(t, err)
		assert.True(t, kerrors.IsInternalError(err))
	})

	t.Run("implements ReceiveDeletionUpdate", func(t *testing.T) {
		_, ok := any(new(ModelDeploymentForgerWebhook)).(webhook.ReceiveDeletionUpdate)
		assert.True(t, ok)
	})
}

func TestModelDeploymentForgerRunnerImageSecurity(t *testing.T) {
	digestA := "sha256:" + strings.Repeat("a", 64)
	digestB := "sha256:" + strings.Repeat("b", 64)

	t.Run("webhook rejects malformed OCI references and dot segments", func(t *testing.T) {
		badRefs := []string{
			"gpustack/forge-runner:v1:v2",
			"gpustack/forge-runner@sha256:short",
			"UPPERCASE/Runner:v1",
			"ghcr.io/trusted-org/../attacker-org/evil:v1",
			"ghcr.io/trusted-org/./evil:v1",
			"ghcr.io/trusted-org//evil:v1",
			"/leading/slash:v1",
			"trailing/slash/:v1",
			"gpustack:",
			"ghcr.io/org/forge-runner@",
		}
		wh := newTestForgerWebhook()
		for _, img := range badRefs {
			t.Run(img, func(t *testing.T) {
				mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
					m.Spec.Sandbox.Runner.Image = img
				})
				_, err := wh.ValidateCreate(context.Background(), mdf)
				require.Error(t, err)
				assertInvalidField(t, err, "spec.sandbox.runner.image")
			})
		}
	})

	t.Run("webhook enforces boundary-hardened runnerImage prefix allowlist", func(t *testing.T) {
		cases := []struct {
			name    string
			prefix  string
			image   string
			wantErr bool
		}{
			{
				name:    "prefix gpustack: rejects host:port reinterpretation",
				prefix:  "gpustack:",
				image:   "gpustack:5000/attacker/evil:v1",
				wantErr: true,
			},
			{
				name:    "prefix gpustack: rejects tag plus unpinned digest override",
				prefix:  "gpustack:",
				image:   "gpustack:v1@" + digestA,
				wantErr: true,
			},
			{
				name:   "prefix gpustack: allows plain tag",
				prefix: "gpustack:",
				image:  "gpustack:v1",
			},
			{
				name:    "prefix runner:2026 rejects host:port reinterpretation",
				prefix:  "runner:2026",
				image:   "runner:2026/attacker/evil:v1",
				wantErr: true,
			},
			{
				name:    "prefix runner:2026 rejects digest override",
				prefix:  "runner:2026",
				image:   "runner:2026@" + digestA,
				wantErr: true,
			},
			{
				name:   "prefix runner:2026 allows exact match",
				prefix: "runner:2026",
				image:  "runner:2026",
			},
			{
				name:    "prefix ghcr.io/org/forge-runner:v1.0.0 rejects tag@digest override",
				prefix:  "ghcr.io/org/forge-runner:v1.0.0",
				image:   "ghcr.io/org/forge-runner:v1.0.0@" + digestA,
				wantErr: true,
			},
			{
				name:   "prefix ghcr.io/org/forge-runner:v1.0.0 allows exact pinned tag",
				prefix: "ghcr.io/org/forge-runner:v1.0.0",
				image:  "ghcr.io/org/forge-runner:v1.0.0",
			},
			{
				name:   "prefix ghcr.io/org/forge-runner@digest allows exact digest",
				prefix: "ghcr.io/org/forge-runner@" + digestA,
				image:  "ghcr.io/org/forge-runner@" + digestA,
			},
			{
				name:    "prefix ghcr.io/org/forge-runner@digest rejects different digest",
				prefix:  "ghcr.io/org/forge-runner@" + digestA,
				image:   "ghcr.io/org/forge-runner@" + digestB,
				wantErr: true,
			},
			{
				name:    "prefix ghcr.io/trusted-org/ rejects parent directory traversal",
				prefix:  "ghcr.io/trusted-org/",
				image:   "ghcr.io/trusted-org/../attacker-org/evil:v1",
				wantErr: true,
			},
			{
				name:   "prefix ghcr.io/trusted-org/ allows clean child image",
				prefix: "ghcr.io/trusted-org/",
				image:  "ghcr.io/trusted-org/forge-runner:v1",
			},
			{
				name:   "untagged repo prefix allows repo:tag@digest on same repo",
				prefix: "ghcr.io/org/forge-runner",
				image:  "ghcr.io/org/forge-runner:v1.0.0@" + digestA,
			},
			{
				name:   "slashless host:port prefix registry.corp.internal:5000 allows private registry image",
				prefix: "registry.corp.internal:5000",
				image:  "registry.corp.internal:5000/forge/runner:v1",
			},
			{
				name:    "slashless host:port prefix registry.corp.internal:5000 rejects bare Docker Hub pull",
				prefix:  "registry.corp.internal:5000",
				image:   "registry.corp.internal:5000",
				wantErr: true,
			},
			{
				name:    "slashless host:port prefix registry.corp.internal:5000 rejects longer port prefix",
				prefix:  "registry.corp.internal:5000",
				image:   "registry.corp.internal:50000/evil:v1",
				wantErr: true,
			},
			{
				name:   "slashless localhost:5000 prefix allows localhost registry image",
				prefix: "localhost:5000",
				image:  "localhost:5000/forge/runner:v1",
			},
			{
				name:    "slashless localhost:5000 prefix rejects bare Docker Hub localhost:5000",
				prefix:  "localhost:5000",
				image:   "localhost:5000",
				wantErr: true,
			},
			{
				name:   "slashless host prefix registry.corp.internal allows private registry image",
				prefix: "registry.corp.internal",
				image:  "registry.corp.internal/forge/runner:v1",
			},
			{
				name:    "slashless host prefix registry.corp.internal rejects Docker Hub tag reinterpretation",
				prefix:  "registry.corp.internal",
				image:   "registry.corp.internal:v1",
				wantErr: true,
			},
			{
				name:    "slashless host prefix registry.corp.internal rejects bare Docker Hub latest reinterpretation",
				prefix:  "registry.corp.internal",
				image:   "registry.corp.internal",
				wantErr: true,
			},
			{
				name:    "slashless host prefix registry.corp.internal rejects arbitrary port reinterpretation",
				prefix:  "registry.corp.internal",
				image:   "registry.corp.internal:8080/evil:v1",
				wantErr: true,
			},
		}

		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				sec := &core.Secret{
					ObjectMeta: meta.ObjectMeta{
						Namespace: setting.DelegatedSecretNamespace,
						Name:      setting.DelegatedSecretName,
					},
					Data: map[string][]byte{
						forgerAllowedRunnerImagePrefixesSettingName: []byte(c.prefix),
					},
				}
				wh := newTestForgerWebhook(sec)
				mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
					m.Spec.Sandbox.Runner.Image = c.image
				})
				_, err := wh.ValidateCreate(context.Background(), mdf)
				if !c.wantErr {
					require.NoError(t, err)
					return
				}
				require.Error(t, err)
				assertInvalidField(t, err, "spec.sandbox.runner.image")
			})
		}
	})

	t.Run("runnerImageMatchesPrefix enforces direct delimiter and segment invariants", func(t *testing.T) {
		cases := []struct {
			prefix string
			image  string
			want   bool
		}{
			{prefix: "gpustack:", image: "gpustack:5000/attacker/evil:v1", want: false},
			{prefix: "gpustack:", image: "gpustack:v1@" + digestA, want: false},
			{prefix: "gpustack:", image: "gpustack:", want: false},
			{prefix: "gpustack:", image: "gpustack:v1", want: true},
			{prefix: "ghcr.io/org/forge-runner@", image: "ghcr.io/org/forge-runner@" + digestA, want: true},
			{prefix: "ghcr.io/org/forge-runner@", image: "ghcr.io/org/forge-runner@sha256:bad/evil", want: false},
			{prefix: "ghcr.io/org/forge-runner@", image: "ghcr.io/org/forge-runner@", want: false},
			{prefix: "runner:2026", image: "runner:2026/attacker/evil:v1", want: false},
			{prefix: "runner:2026", image: "runner:2026@" + digestA, want: false},
			{prefix: "runner:2026", image: "runner:2026", want: true},
			{prefix: "ghcr.io/org/forge-runner:v1.0.0", image: "ghcr.io/org/forge-runner:v1.0.0@" + digestA, want: false},
			{prefix: "ghcr.io/org/forge-runner:v1.0.0", image: "ghcr.io/org/forge-runner:v1.0.0", want: true},
			{prefix: "ghcr.io/trusted-org/", image: "ghcr.io/trusted-org/../attacker-org/evil:v1", want: false},
			{prefix: "ghcr.io/trusted-org/", image: "ghcr.io/trusted-org/./evil:v1", want: false},
			{prefix: "ghcr.io/trusted-org/", image: "ghcr.io/trusted-org//evil:v1", want: false},
			{prefix: "ghcr.io/trusted-org/", image: "ghcr.io/trusted-org/forge-runner:v1", want: true},
			{prefix: "ghcr.io/org/forge-runner", image: "ghcr.io/org/forge-runner:v1@" + digestA, want: true},
			{prefix: "registry.corp.internal:5000", image: "registry.corp.internal:5000/forge/runner:v1", want: true},
			{prefix: "registry.corp.internal:5000", image: "registry.corp.internal:5000", want: false},
			{prefix: "registry.corp.internal:5000", image: "registry.corp.internal:50000/evil:v1", want: false},
			{prefix: "localhost:5000", image: "localhost:5000/forge/runner:v1", want: true},
			{prefix: "localhost:5000", image: "localhost:5000", want: false},
			{prefix: "localhost:", image: "localhost:5000", want: false},
			{prefix: "registry.corp.internal", image: "registry.corp.internal/forge/runner:v1", want: true},
			{prefix: "registry.corp.internal", image: "registry.corp.internal:v1", want: false},
			{prefix: "registry.corp.internal", image: "registry.corp.internal", want: false},
			{prefix: "registry.corp.internal", image: "registry.corp.internal:8080/evil:v1", want: false},
			{prefix: "127.0.0.1:5000", image: "127.0.0.1:5000/forge/runner:v1", want: true},
			{prefix: "127.0.0.1:5000", image: "127.0.0.1:5000", want: false},
			{prefix: "docker.io", image: "docker.io/gpustack/runner:v1", want: true},
			{prefix: "docker.io", image: "docker.io:v1", want: false},
			{prefix: "runner:v1.0.0", image: "runner:v1.0.0", want: true},
			{prefix: "runner:v1.0.0", image: "runner:v1.0.0/evil:v1", want: false},
		}
		for _, c := range cases {
			assert.Equal(t, c.want, runnerImageMatchesPrefix(c.image, c.prefix), "prefix=%q image=%q", c.prefix, c.image)
		}
	})
}

func TestModelDeploymentForgerWebhookDefaultAndObserveOnlyTransition(t *testing.T) {
	wh := newTestForgerWebhook()

	// Omitted minActiveRequests defaults to 1; explicit 0 is preserved.
	omitted := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "qwen-default"},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: "qwen-pd"},
			Mode:      workercore.ModelDeploymentForgerModeObserveOnly,
			Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "decode"}},
		},
	}
	require.NoError(t, wh.Default(context.Background(), omitted))
	require.NotNil(t, omitted.Spec.Probe.MinActiveRequests)
	assert.Equal(t, int32(1), *omitted.Spec.Probe.MinActiveRequests)

	explicitZero := omitted.DeepCopy()
	explicitZero.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
	require.NoError(t, wh.Default(context.Background(), explicitZero))
	require.NotNil(t, explicitZero.Spec.Probe.MinActiveRequests)
	assert.Equal(t, int32(0), *explicitZero.Spec.Probe.MinActiveRequests)

	// Enabled stateOutput with no sizeLimit defaults to 256Mi; disabled leaves it empty.
	withState := omitted.DeepCopy()
	withState.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{Enabled: true}
	require.NoError(t, wh.Default(context.Background(), withState))
	require.NotNil(t, withState.Spec.Sandbox.StateOutput.SizeLimit)
	wantStateLimit := resource.MustParse("256Mi")
	assert.Equal(t, wantStateLimit.Value(), withState.Spec.Sandbox.StateOutput.SizeLimit.Value())

	disabledState := omitted.DeepCopy()
	disabledState.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{}
	require.NoError(t, wh.Default(context.Background(), disabledState))
	assert.Nil(t, disabledState.Spec.Sandbox.StateOutput.SizeLimit)
	assert.Nil(t, disabledState.Spec.Sandbox.RegistryExport, "registryExport has no default")

	// Transitioning ObserveOnly (without runner) to Shadow under External runnerMode must require runner.
	promoted := omitted.DeepCopy()
	promoted.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
	_, err := wh.ValidateUpdate(context.Background(), omitted, promoted)
	require.Error(t, err)
	assertInvalidField(t, err, "spec.sandbox.runner")
}

func TestModelDeploymentForgerWebhookKnowledgePacksAndSLO(t *testing.T) {
	defaultVersion := modelArtifactClusterVersion
	t.Cleanup(func() { modelArtifactClusterVersion = defaultVersion })
	supported := func() kubediscovery.Version { return kubediscovery.Version{GitVersion: "v1.35.2"} }
	unsupported := func() kubediscovery.Version { return kubediscovery.Version{GitVersion: "v1.32.9"} }

	digest := "sha256:" + strings.Repeat("c", 64)
	hfPack := &workercore.ModelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "hopper-kb"},
		Spec: workercore.ModelArtifactSpec{
			Source: workercore.ModelArtifactSource{
				HuggingFace: &workercore.ModelArtifactHubSource{
					Repository: "org/hopper-kb",
					Revision:   "main",
				},
			},
		},
	}
	msPack := &workercore.ModelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "ms-kb"},
		Spec: workercore.ModelArtifactSpec{
			Source: workercore.ModelArtifactSource{
				ModelScope: &workercore.ModelArtifactHubSource{
					Repository: "org/ms-kb",
					Revision:   "v1.0.0",
				},
			},
		},
	}
	pvcPack := &workercore.ModelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "pvc-kb"},
		Spec: workercore.ModelArtifactSpec{
			Source: workercore.ModelArtifactSource{
				PersistentVolumeClaim: &workercore.ModelArtifactPersistentVolumeClaimSource{
					ClaimName: "shared-pvc",
				},
			},
		},
	}
	imageArtifactPack := &workercore.ModelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "image-ma-kb"},
		Spec: workercore.ModelArtifactSpec{
			Source: workercore.ModelArtifactSource{
				Image: &workercore.ModelArtifactImageSource{
					Reference: "ghcr.io/org/kb@" + digest,
				},
			},
		},
	}

	t.Run("defaults role.slo and rollout.sloGate while preserving explicit zero values", func(t *testing.T) {
		wh := newTestForgerWebhook()
		mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
			m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
				TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("1200")),
			}
			m.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
				Enabled: true,
			}
		})
		require.NoError(t, wh.Default(context.Background(), mdf))
		assert.Equal(t, workercore.ModelDeploymentForgerSLOScopeRole, mdf.Spec.Roles[0].SLO.Scope)
		assert.Equal(t, int32(60), mdf.Spec.Roles[0].SLO.WindowSeconds)
		assert.Equal(t, workercore.ModelDeploymentForgerSLOMetricGoodput, mdf.Spec.Roles[0].SLO.Metric)

		gate := mdf.Spec.Rollout.SLOGate
		require.NotNil(t, gate)
		assert.Equal(t, int32(60), gate.ObservationWindowSeconds)
		assert.Equal(t, int32(30), gate.MinSamples)
		require.NotNil(t, gate.MaxGoodputRegressionPercent)
		assert.Equal(t, "2", gate.MaxGoodputRegressionPercent.String())
		require.NotNil(t, gate.RequireKernelDispatchHits)
		assert.True(t, *gate.RequireKernelDispatchHits)
		assert.Equal(t, int32(3), gate.MaxInconclusiveWindows)
		require.NotNil(t, gate.MaxReopenAttempts)
		assert.Equal(t, int32(3), *gate.MaxReopenAttempts)
		assert.Equal(t, int32(86400), gate.ReopenWindowSeconds)

		explicitZeroReopen := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
			m.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
				Enabled:                   true,
				RequireKernelDispatchHits: ptr.To(false),
				MaxReopenAttempts:         ptr.To[int32](0),
			}
		})
		require.NoError(t, wh.Default(context.Background(), explicitZeroReopen))
		assert.False(t, *explicitZeroReopen.Spec.Rollout.SLOGate.RequireKernelDispatchHits)
		assert.Equal(t, int32(0), *explicitZeroReopen.Spec.Rollout.SLOGate.MaxReopenAttempts)
	})

	cases := []struct {
		name      string
		version   func() kubediscovery.Version
		objs      []ctrlcli.Object
		mutate    func(*workercore.ModelDeploymentForger)
		wantField string
		wantMsg   string
	}{
		{
			name:    "accepts hub HuggingFace and ModelScope knowledgePacks plus declarative missing artifact",
			version: unsupported,
			objs:    []ctrlcli.Object{hfPack, msPack},
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.ExecutionMode = workercore.ModelDeploymentForgerExecutionModeBrokeredIsolatedWorker
				m.Spec.Sandbox.KnowledgePacks = []workercore.ModelDeploymentForgerKnowledgePack{
					{
						Name: "hopper",
						Source: workercore.ModelDeploymentForgerKnowledgePackSource{
							ArtifactRef: &workercore.ModelDeploymentForgerKnowledgePackArtifactRef{Name: "hopper-kb"},
						},
					},
					{
						Name: "ms",
						Source: workercore.ModelDeploymentForgerKnowledgePackSource{
							ArtifactRef: &workercore.ModelDeploymentForgerKnowledgePackArtifactRef{Name: "ms-kb"},
						},
					},
					{
						Name: "declarative-later",
						Source: workercore.ModelDeploymentForgerKnowledgePackSource{
							ArtifactRef: &workercore.ModelDeploymentForgerKnowledgePackArtifactRef{Name: "future-hub-kb"},
						},
					},
				}
				m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
					Scope:                           workercore.ModelDeploymentForgerSLOScopeRole,
					WindowSeconds:                   120,
					Metric:                          workercore.ModelDeploymentForgerSLOMetricGoodput,
					TargetRequestsPerSecond:         ptr.To(resource.MustParse("12.5")),
					TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("1500")),
					TTFTTargetMilliseconds:          ptr.To(resource.MustParse("250")),
					ITLTargetMilliseconds:           ptr.To(resource.MustParse("25")),
					LatencyQuantile:                 ptr.To(resource.MustParse("0.95")),
					MaxErrorRate:                    ptr.To(resource.MustParse("0.01")),
				}
				m.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
					Enabled:                     true,
					ObservationWindowSeconds:    120,
					MinSamples:                  50,
					MaxGoodputRegressionPercent: ptr.To(resource.MustParse("2.5")),
					RequireKernelDispatchHits:   ptr.To(true),
					MaxInconclusiveWindows:      3,
					MaxReopenAttempts:           ptr.To[int32](3),
					ReopenWindowSeconds:         86400,
				}
			},
		},
		{
			name:    "rejects PersistentVolumeClaim ModelArtifact inside knowledgePacks artifactRef",
			version: supported,
			objs:    []ctrlcli.Object{pvcPack},
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.KnowledgePacks = []workercore.ModelDeploymentForgerKnowledgePack{{
					Name: "pvc-pack",
					Source: workercore.ModelDeploymentForgerKnowledgePackSource{
						ArtifactRef: &workercore.ModelDeploymentForgerKnowledgePackArtifactRef{Name: "pvc-kb"},
					},
				}}
			},
			wantField: "spec.sandbox.knowledgePacks[0].source.artifactRef.name",
			wantMsg:   "hub-backed",
		},
		{
			name:    "rejects Image ModelArtifact inside knowledgePacks artifactRef",
			version: supported,
			objs:    []ctrlcli.Object{imageArtifactPack},
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.KnowledgePacks = []workercore.ModelDeploymentForgerKnowledgePack{{
					Name: "img-ma-pack",
					Source: workercore.ModelDeploymentForgerKnowledgePackSource{
						ArtifactRef: &workercore.ModelDeploymentForgerKnowledgePackArtifactRef{Name: "image-ma-kb"},
					},
				}}
			},
			wantField: "spec.sandbox.knowledgePacks[0].source.artifactRef.name",
			wantMsg:   "hub-backed",
		},
		{
			name:    "accepts digest-pinned image knowledgePack on K8s >= 1.35 with matching prefix",
			version: supported,
			objs: []ctrlcli.Object{
				&core.Secret{
					ObjectMeta: meta.ObjectMeta{
						Namespace: setting.DelegatedSecretNamespace,
						Name:      setting.DelegatedSecretName,
					},
					Data: map[string][]byte{
						forgerAllowedKnowledgePackImagePrefixesSettingName: []byte("ghcr.io/trusted-kb/"),
					},
				},
			},
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.KnowledgePacks = []workercore.ModelDeploymentForgerKnowledgePack{{
					Name: "oci-kb",
					Source: workercore.ModelDeploymentForgerKnowledgePackSource{
						Image: &workercore.ModelArtifactImageSource{
							Reference: "ghcr.io/trusted-kb/hopper@" + digest,
						},
					},
				}}
			},
		},
		{
			name:    "rejects image knowledgePack on K8s < 1.35 with UnsupportedKnowledgePackSource",
			version: unsupported,
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.KnowledgePacks = []workercore.ModelDeploymentForgerKnowledgePack{{
					Name: "oci-kb",
					Source: workercore.ModelDeploymentForgerKnowledgePackSource{
						Image: &workercore.ModelArtifactImageSource{
							Reference: "ghcr.io/trusted-kb/hopper@" + digest,
						},
					},
				}}
			},
			wantField: "spec.sandbox.knowledgePacks[0].source.image",
			wantMsg:   workercore.ModelDeploymentForgerReasonUnsupportedKnowledgePackSource,
		},
		{
			name:    "rejects mutable tag on image knowledgePack",
			version: supported,
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.KnowledgePacks = []workercore.ModelDeploymentForgerKnowledgePack{{
					Name: "oci-kb",
					Source: workercore.ModelDeploymentForgerKnowledgePackSource{
						Image: &workercore.ModelArtifactImageSource{
							Reference: "ghcr.io/trusted-kb/hopper:v1",
						},
					},
				}}
			},
			wantField: "spec.sandbox.knowledgePacks[0].source.image.reference",
		},
		{
			name:    "rejects image knowledgePack outside allowed prefix setting",
			version: supported,
			objs: []ctrlcli.Object{
				&core.Secret{
					ObjectMeta: meta.ObjectMeta{
						Namespace: setting.DelegatedSecretNamespace,
						Name:      setting.DelegatedSecretName,
					},
					Data: map[string][]byte{
						forgerAllowedKnowledgePackImagePrefixesSettingName: []byte("ghcr.io/trusted-kb/"),
					},
				},
			},
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.KnowledgePacks = []workercore.ModelDeploymentForgerKnowledgePack{{
					Name: "oci-kb",
					Source: workercore.ModelDeploymentForgerKnowledgePackSource{
						Image: &workercore.ModelArtifactImageSource{
							Reference: "ghcr.io/untrusted/hopper@" + digest,
						},
					},
				}}
			},
			wantField: "spec.sandbox.knowledgePacks[0].source.image.reference",
			wantMsg:   forgerAllowedKnowledgePackImagePrefixesSettingName,
		},
		{
			name:    "rejects duplicate knowledgePack names",
			version: supported,
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.KnowledgePacks = []workercore.ModelDeploymentForgerKnowledgePack{
					{
						Name: "dup",
						Source: workercore.ModelDeploymentForgerKnowledgePackSource{
							ArtifactRef: &workercore.ModelDeploymentForgerKnowledgePackArtifactRef{Name: "a"},
						},
					},
					{
						Name: "dup",
						Source: workercore.ModelDeploymentForgerKnowledgePackSource{
							ArtifactRef: &workercore.ModelDeploymentForgerKnowledgePackArtifactRef{Name: "b"},
						},
					},
				}
			},
			wantField: "spec.sandbox.knowledgePacks[1].name",
		},
		{
			name:    "rejects knowledgePack with both artifactRef and image set",
			version: supported,
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.KnowledgePacks = []workercore.ModelDeploymentForgerKnowledgePack{{
					Name: "both",
					Source: workercore.ModelDeploymentForgerKnowledgePackSource{
						ArtifactRef: &workercore.ModelDeploymentForgerKnowledgePackArtifactRef{Name: "a"},
						Image:       &workercore.ModelArtifactImageSource{Reference: "ghcr.io/org/kb@" + digest},
					},
				}}
			},
			wantField: "spec.sandbox.knowledgePacks[0].source",
		},
		{
			name:    "rejects invalid runner.executionMode",
			version: supported,
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Runner.ExecutionMode = "unrestricted-root"
			},
			wantField: "spec.sandbox.runner.executionMode",
		},
		{
			name:    "rejects role.slo latencyQuantile == 0",
			version: supported,
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
					LatencyQuantile: ptr.To(resource.MustParse("0")),
				}
			},
			wantField: "spec.roles[0].slo.latencyQuantile",
		},
		{
			name:    "rejects role.slo maxErrorRate > 1",
			version: supported,
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
					MaxErrorRate: ptr.To(resource.MustParse("1.1")),
				}
			},
			wantField: "spec.roles[0].slo.maxErrorRate",
		},
		{
			name:    "accepts role.slo targetImprovementPercent within (0, 100]",
			version: supported,
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
					WindowSeconds:            300,
					TargetImprovementPercent: ptr.To(resource.MustParse("6")),
				}
			},
		},
		{
			name:    "accepts role.slo targetImprovementPercent at upper bound 100",
			version: supported,
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
					TargetImprovementPercent: ptr.To(resource.MustParse("100")),
				}
			},
		},
		{
			name:    "rejects role.slo targetImprovementPercent == 0",
			version: supported,
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
					TargetImprovementPercent: ptr.To(resource.MustParse("0")),
				}
			},
			wantField: "spec.roles[0].slo.targetImprovementPercent",
			wantMsg:   "greater than 0 and at most 100",
		},
		{
			name:    "rejects negative role.slo targetImprovementPercent",
			version: supported,
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
					TargetImprovementPercent: ptr.To(resource.MustParse("-5")),
				}
			},
			wantField: "spec.roles[0].slo.targetImprovementPercent",
			wantMsg:   "greater than 0 and at most 100",
		},
		{
			name:    "rejects role.slo targetImprovementPercent > 100",
			version: supported,
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
					TargetImprovementPercent: ptr.To(resource.MustParse("100.1")),
				}
			},
			wantField: "spec.roles[0].slo.targetImprovementPercent",
			wantMsg:   "greater than 0 and at most 100",
		},
		{
			name:    "rejects role.slo targetImprovementPercent with PromptTokensPerSecond metric",
			version: supported,
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
					Metric:                   workercore.ModelDeploymentForgerSLOMetricPromptTokensPerSecond,
					TargetImprovementPercent: ptr.To(resource.MustParse("6")),
				}
			},
			wantField: "spec.roles[0].slo.targetImprovementPercent",
			wantMsg:   "only supported with Goodput, GenerationTokensPerSecond, or RequestsPerSecond",
		},
		{
			name:    "rejects role.slo targetImprovementPercent with TotalTokensPerSecond metric",
			version: supported,
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
					Metric:                   workercore.ModelDeploymentForgerSLOMetricTotalTokensPerSecond,
					TargetImprovementPercent: ptr.To(resource.MustParse("6")),
				}
			},
			wantField: "spec.roles[0].slo.targetImprovementPercent",
			wantMsg:   "only supported with Goodput, GenerationTokensPerSecond, or RequestsPerSecond",
		},
		{
			name:    "rejects rollout.sloGate maxGoodputRegressionPercent > 100",
			version: supported,
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
					Enabled:                     true,
					MaxGoodputRegressionPercent: ptr.To(resource.MustParse("105")),
				}
			},
			wantField: "spec.rollout.sloGate.maxGoodputRegressionPercent",
		},
		{
			name:    "rejects rollout.sloGate reopenWindowSeconds < 60",
			version: supported,
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
					Enabled:             true,
					ReopenWindowSeconds: 30,
				}
			},
			wantField: "spec.rollout.sloGate.reopenWindowSeconds",
		},
		{
			name:    "rejects knowledgePacks name exceeding 54 characters",
			version: supported,
			objs:    []ctrlcli.Object{hfPack},
			mutate: func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.KnowledgePacks = []workercore.ModelDeploymentForgerKnowledgePack{{
					Name: strings.Repeat("a", 55),
					Source: workercore.ModelDeploymentForgerKnowledgePackSource{
						ArtifactRef: &workercore.ModelDeploymentForgerKnowledgePackArtifactRef{Name: "hopper-kb"},
					},
				}}
			},
			wantField: "spec.sandbox.knowledgePacks[0].name",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			modelArtifactClusterVersion = c.version
			wh := newTestForgerWebhook(c.objs...)
			in := newTestModelDeploymentForger(c.mutate)
			_, err := wh.ValidateCreate(context.Background(), in)
			if c.wantField == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assertInvalidField(t, err, c.wantField)
			if c.wantMsg != "" {
				assert.Contains(t, err.Error(), c.wantMsg)
			}
		})
	}
}

func TestModelDeploymentForgerWebhookDefaultTmpSizeLimit(t *testing.T) {
	wh := newTestForgerWebhook()
	mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Spec.Sandbox.TmpSizeLimit = nil
	})
	require.NoError(t, wh.Default(context.Background(), mdf))
	require.NotNil(t, mdf.Spec.Sandbox.TmpSizeLimit)
	assert.True(t, resource.MustParse("4Gi").Equal(*mdf.Spec.Sandbox.TmpSizeLimit))

	custom := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Spec.Sandbox.TmpSizeLimit = ptr.To(resource.MustParse("8Gi"))
	})
	require.NoError(t, wh.Default(context.Background(), custom))
	require.NotNil(t, custom.Spec.Sandbox.TmpSizeLimit)
	assert.True(t, resource.MustParse("8Gi").Equal(*custom.Spec.Sandbox.TmpSizeLimit))
}

func TestModelDeploymentForgerTargetImprovementPercentRejectsNonNumeric(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		raw  string
	}{
		{name: "alphabetic", raw: "fast"},
		{name: "percent suffix", raw: "6%"},
		{name: "NaN", raw: "NaN"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			doc := "spec:\n  roles:\n    - name: decode\n      slo:\n        targetImprovementPercent: " + tc.raw + "\n"
			var mdf workercore.ModelDeploymentForger
			err := yaml.UnmarshalStrict([]byte(doc), &mdf)
			require.Error(t, err)
		})
	}
}

func TestModelDeploymentForgerWebhookPromoteArtifact(t *testing.T) {
	t.Parallel()

	newMKA := func(name string, quarantined bool, sev workercore.ModelKernelArtifactQuarantineSeverity, reason string) *workercore.ModelKernelArtifact {
		return &workercore.ModelKernelArtifact{
			ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: name},
			Status: workercore.ModelKernelArtifactStatus{
				Quarantined:        quarantined,
				QuarantineSeverity: sev,
				QuarantineReason:   reason,
			},
		}
	}

	t.Run("create validation", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name      string
			objs      []ctrlcli.Object
			promote   *workercore.ModelDeploymentForgerPromoteArtifactSpec
			wantField string
		}{
			{
				name:    "valid unquarantined artifact with requestID",
				objs:    []ctrlcli.Object{newMKA("mk-gen-1", false, "", "")},
				promote: &workercore.ModelDeploymentForgerPromoteArtifactSpec{Name: "mk-gen-1", RequestID: "retry-1"},
			},
			{
				name: "valid Soft-quarantined artifact without requestID",
				objs: []ctrlcli.Object{newMKA(
					"mk-soft-1", true,
					workercore.ModelKernelArtifactQuarantineSeveritySoft,
					workercore.ModelDeploymentForgerReasonCanarySLORegression,
				)},
				promote: &workercore.ModelDeploymentForgerPromoteArtifactSpec{Name: "mk-soft-1"},
			},
			{
				name: "valid legacy Soft-quarantined CanarySLORegression artifact",
				objs: []ctrlcli.Object{newMKA(
					"mk-legacy-soft", true, "",
					workercore.ModelDeploymentForgerReasonCanarySLORegression,
				)},
				promote: &workercore.ModelDeploymentForgerPromoteArtifactSpec{Name: "mk-legacy-soft"},
			},
			{
				name:    "missing artifact passes syntax-only admission",
				promote: &workercore.ModelDeploymentForgerPromoteArtifactSpec{Name: "mk-not-yet-created"},
			},
			{
				name:      "empty name rejected",
				promote:   &workercore.ModelDeploymentForgerPromoteArtifactSpec{Name: "   "},
				wantField: "spec.roles[0].promoteArtifact.name",
			},
			{
				name:      "invalid DNS-1123 name rejected",
				promote:   &workercore.ModelDeploymentForgerPromoteArtifactSpec{Name: "INVALID_NAME"},
				wantField: "spec.roles[0].promoteArtifact.name",
			},
			{
				name:      "whitespace in requestID rejected",
				promote:   &workercore.ModelDeploymentForgerPromoteArtifactSpec{Name: "mk-gen-1", RequestID: "retry 1"},
				wantField: "spec.roles[0].promoteArtifact.requestID",
			},
			{
				name:      "oversized requestID rejected",
				promote:   &workercore.ModelDeploymentForgerPromoteArtifactSpec{Name: "mk-gen-1", RequestID: strings.Repeat("a", 65)},
				wantField: "spec.roles[0].promoteArtifact.requestID",
			},
			{
				name: "Hard-quarantined artifact rejected",
				objs: []ctrlcli.Object{newMKA(
					"mk-hard-1", true,
					workercore.ModelKernelArtifactQuarantineSeverityHard,
					"KernelLoadError",
				)},
				promote:   &workercore.ModelDeploymentForgerPromoteArtifactSpec{Name: "mk-hard-1", RequestID: "r1"},
				wantField: "spec.roles[0].promoteArtifact.name",
			},
			{
				name: "legacy KernelNotDispatched artifact rejected as Hard",
				objs: []ctrlcli.Object{newMKA(
					"mk-legacy-hard", true, "",
					workercore.ModelDeploymentForgerReasonKernelNotDispatched,
				)},
				promote:   &workercore.ModelDeploymentForgerPromoteArtifactSpec{Name: "mk-legacy-hard"},
				wantField: "spec.roles[0].promoteArtifact.name",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				wh := newTestForgerWebhook(tc.objs...)
				in := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
					m.Spec.Roles[0].PromoteArtifact = tc.promote
				})
				_, err := wh.ValidateCreate(context.Background(), in)
				if tc.wantField == "" {
					require.NoError(t, err)
					return
				}
				require.Error(t, err)
				assertInvalidField(t, err, tc.wantField)
			})
		}
	})

	t.Run("unchanged promoteArtifact does not block suspend or mode change even if artifact later becomes Hard-quarantined", func(t *testing.T) {
		t.Parallel()
		hardMKA := newMKA(
			"mk-gen-1", true,
			workercore.ModelKernelArtifactQuarantineSeverityHard,
			workercore.ModelDeploymentForgerReasonCanaryPodCrash,
		)
		wh := newTestForgerWebhook(hardMKA)

		oldObj := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
			m.Spec.Roles[0].PromoteArtifact = &workercore.ModelDeploymentForgerPromoteArtifactSpec{
				Name:      "mk-gen-1",
				RequestID: "r1",
			}
		})
		suspended := oldObj.DeepCopy()
		suspended.Spec.Suspend = true
		_, err := wh.ValidateUpdate(context.Background(), oldObj, suspended)
		require.NoError(t, err, "suspending with unchanged promoteArtifact must succeed")

		retried := oldObj.DeepCopy()
		retried.Spec.Roles[0].PromoteArtifact.RequestID = "r2"
		_, err = wh.ValidateUpdate(context.Background(), oldObj, retried)
		require.Error(t, err, "bumping requestID against a Hard-quarantined artifact must be rejected")
		assertInvalidField(t, err, "spec.roles[0].promoteArtifact.name")
	})
}

func TestModelDeploymentForgerSLOGateMaxRegimeGoodputRegressionPercent(t *testing.T) {
	t.Parallel()

	wh := newTestForgerWebhook()

	t.Run("omitted stays nil after defaulting and passes", func(t *testing.T) {
		t.Parallel()
		obj := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
			m.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{Enabled: true}
		})
		require.NoError(t, wh.Default(context.Background(), obj))
		require.Nil(t, obj.Spec.Rollout.SLOGate.MaxRegimeGoodputRegressionPercent)
		_, err := wh.ValidateCreate(context.Background(), obj)
		require.NoError(t, err)
	})

	t.Run("valid value in [0, 100] passes", func(t *testing.T) {
		t.Parallel()
		q := resource.MustParse("8.5")
		obj := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
			m.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
				Enabled:                           true,
				MaxRegimeGoodputRegressionPercent: &q,
			}
		})
		_, err := wh.ValidateCreate(context.Background(), obj)
		require.NoError(t, err)
	})

	t.Run("negative and above 100 rejected", func(t *testing.T) {
		t.Parallel()
		for _, raw := range []string{"-1", "101"} {
			q := resource.MustParse(raw)
			obj := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
					Enabled:                           true,
					MaxRegimeGoodputRegressionPercent: &q,
				}
			})
			_, err := wh.ValidateCreate(context.Background(), obj)
			require.Error(t, err)
			assertInvalidField(t, err, "spec.rollout.sloGate.maxRegimeGoodputRegressionPercent")
		}
	})
}

func TestModelDeploymentForgerSLOGateWarmupAndStabilizationValidation(t *testing.T) {
	t.Parallel()

	wh := newTestForgerWebhook()

	t.Run("omitted stays nil after defaulting and passes", func(t *testing.T) {
		t.Parallel()
		obj := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
			m.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{Enabled: true}
		})
		require.NoError(t, wh.Default(context.Background(), obj))
		require.Nil(t, obj.Spec.Rollout.SLOGate.WarmupSeconds)
		require.Nil(t, obj.Spec.Rollout.SLOGate.MaxStabilizationWindows)
		_, err := wh.ValidateCreate(context.Background(), obj)
		require.NoError(t, err)
	})

	t.Run("valid warmupSeconds values pass", func(t *testing.T) {
		t.Parallel()
		for _, val := range []int32{0, 120, 3600} {
			obj := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
					Enabled:       true,
					WarmupSeconds: ptr.To(val),
				}
			})
			_, err := wh.ValidateCreate(context.Background(), obj)
			require.NoError(t, err, "warmupSeconds=%d should be valid", val)
		}
	})

	t.Run("invalid warmupSeconds values rejected", func(t *testing.T) {
		t.Parallel()
		for _, val := range []int32{-1, 3601} {
			obj := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
					Enabled:       true,
					WarmupSeconds: ptr.To(val),
				}
			})
			_, err := wh.ValidateCreate(context.Background(), obj)
			require.Error(t, err, "warmupSeconds=%d should be rejected", val)
			assertInvalidField(t, err, "spec.rollout.sloGate.warmupSeconds")
		}
	})

	t.Run("valid maxStabilizationWindows values pass", func(t *testing.T) {
		t.Parallel()
		for _, val := range []int32{0, 2, 16} {
			obj := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
					Enabled:                 true,
					MaxStabilizationWindows: ptr.To(val),
				}
			})
			_, err := wh.ValidateCreate(context.Background(), obj)
			require.NoError(t, err, "maxStabilizationWindows=%d should be valid", val)
		}
	})

	t.Run("invalid maxStabilizationWindows values rejected", func(t *testing.T) {
		t.Parallel()
		for _, val := range []int32{-1, 17} {
			obj := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
					Enabled:                 true,
					MaxStabilizationWindows: ptr.To(val),
				}
			})
			_, err := wh.ValidateCreate(context.Background(), obj)
			require.Error(t, err, "maxStabilizationWindows=%d should be rejected", val)
			assertInvalidField(t, err, "spec.rollout.sloGate.maxStabilizationWindows")
		}
	})
}

func TestModelDeploymentForgerWebhook_ExternalAllocatorMode(t *testing.T) {
	extPool := &worker.AcceleratorType{
		ObjectMeta: meta.ObjectMeta{Name: "h20-8x"},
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
		ObjectMeta: meta.ObjectMeta{Name: "h20-8x"},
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
		ObjectMeta: meta.ObjectMeta{Name: "h20-8x"},
	}

	cases := []struct {
		name          string
		pool          ctrlcli.Object
		resources     *workercore.ModelDeploymentForgerSandboxResources
		wantErr       bool
		wantRetryable bool
		wantSubstr    string
	}{
		{
			name: "whole-card sandbox allowed on External pool",
			pool: extPool,
		},
		{
			name:       "whole-card sandbox with nil resources rejected on External Shared-only pool (EX=0, SH>0)",
			pool:       extSharedOnlyPool,
			wantErr:    true,
			wantSubstr: "in shared-only mode",
		},
		{
			name:       "whole-card sandbox with explicit empty resources rejected on External Shared-only pool (EX=0, SH>0)",
			pool:       extSharedOnlyPool,
			resources:  &workercore.ModelDeploymentForgerSandboxResources{},
			wantErr:    true,
			wantSubstr: "in shared-only mode",
		},
		{
			name: "logical slicing rejected with actionable error on External pool",
			pool: extPool,
			resources: &workercore.ModelDeploymentForgerSandboxResources{
				AcceleratorSlicedMemoryPercentage: 50,
			},
			wantErr:    true,
			wantSubstr: "global.manufacturers.<mfr>.allocator.enabled=true",
		},
		{
			name: "hardware partitioning rejected with actionable error on External pool",
			pool: extPool,
			resources: &workercore.ModelDeploymentForgerSandboxResources{
				AcceleratorPartitionedProfile: "3g.40gb",
			},
			wantErr:    true,
			wantSubstr: "allocatorMode=External",
		},
		{
			name: "logical slicing returns retryable error when pool detail not ready",
			pool: notReadyPool,
			resources: &workercore.ModelDeploymentForgerSandboxResources{
				AcceleratorSlicedMemoryPercentage: 50,
			},
			wantErr:       true,
			wantRetryable: true,
			wantSubstr:    "not ready yet",
		},
		{
			name: "hardware partitioning returns retryable error when pool detail not ready",
			pool: notReadyPool,
			resources: &workercore.ModelDeploymentForgerSandboxResources{
				AcceleratorPartitionedProfile: "3g.40gb",
			},
			wantErr:       true,
			wantRetryable: true,
			wantSubstr:    "not ready yet",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			target := newTestForgerTargetDeployment(workercore.ModelDeploymentEngineVLLM)
			forger := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Sandbox.Resources = c.resources
			})
			wh := newTestForgerWebhook(target, c.pool)
			_, err := wh.ValidateCreate(context.Background(), forger)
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
