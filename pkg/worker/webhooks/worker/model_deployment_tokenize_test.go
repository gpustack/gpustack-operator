package worker

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
)

// tokenizeRole builds one CPU-only Tokenize role: no acceleratorType, no accelerator or interface
// request, one Pod per replica. Replicas is two because that is the role's ordinary horizontal
// scale, and every case below makes the role invalid in exactly one other way.
func tokenizeRole(mutate func(*workercore.ModelDeploymentRole)) workercore.ModelDeploymentRole {
	r := workercore.ModelDeploymentRole{
		Name:     "tokenize",
		Kind:     workercore.ModelDeploymentRoleKindTokenize,
		Replicas: 2,
	}
	if mutate != nil {
		mutate(&r)
	}

	return r
}

// tokenizeDeployment builds a routed Tokenize/Server deployment behind llm-d-router, which every
// full-path case starts from: one accelerated Server role and one CPU-only Tokenize role.
func tokenizeDeployment(mutate func(*workercore.ModelDeployment)) *workercore.ModelDeployment {
	md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		role(func(r *workercore.ModelDeploymentRole) { r.Name = "server" }),
		tokenizeRole(nil),
	)
	md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
	if mutate != nil {
		mutate(md)
	}

	return md
}

// tokenizePlatformTypes is the accelerator type the accelerated roles of the fixtures name.
func tokenizePlatformTypes() []ctrlcli.Object {
	return []ctrlcli.Object{servingAcceleratorType("h20-8x", 8)}
}

// tokenizePrefillDecode returns a routed Tokenize/Prefill/Decode role set, so a case can build the
// TPD shape without restating the pair.
func tokenizePrefillDecode() []workercore.ModelDeploymentRole {
	return []workercore.ModelDeploymentRole{
		role(func(r *workercore.ModelDeploymentRole) {
			r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
		}),
		role(func(r *workercore.ModelDeploymentRole) {
			r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
		}),
		tokenizeRole(nil),
	}
}

// TestValidateModelDeployment_TokenizeTopology covers the deployment-level Tokenize rules: which
// shapes are admitted, which stand-alone arrangements are refused, and that the Server exclusivity
// rule still refuses every mix it refused before the Tokenize kind existed.
func TestValidateModelDeployment_TokenizeTopology(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		md          *workercore.ModelDeployment
		wantMessage string
	}{
		{
			name: "the TS shape is admitted",
			md:   tokenizeDeployment(nil),
		},
		{
			// Admission does not refuse a Tokenize role for the router it sits behind: the router
			// set is this API's own enum, and a router gaining a token producer is a router change,
			// not an admission change.
			name: "the TS shape is admitted behind vllm-router",
			md: tokenizeDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Router.Name = workercore.ModelDeploymentRouterVLLM
			}),
		},
		{
			name: "the TS shape is admitted with the Tokenize role first",
			md: tokenizeDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Roles = append(
					[]workercore.ModelDeploymentRole{tokenizeRole(nil)}, md.Spec.Roles[0],
				)
			}),
		},
		{
			name: "the TPD shape is admitted",
			md: tokenizeDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Roles = tokenizePrefillDecode()
			}),
		},
		{
			name: "the TEPD shape is admitted",
			md: tokenizeDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Roles = append([]workercore.ModelDeploymentRole{
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "encode", workercore.ModelDeploymentRoleKindEncode
					}),
				}, tokenizePrefillDecode()...)
			}),
		},
		{
			name: "a Tokenize role alone is refused",
			md: tokenizeDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Roles = []workercore.ModelDeploymentRole{tokenizeRole(nil)}
			}),
			wantMessage: `a "Tokenize" role cannot stand alone`,
		},
		{
			name: "a Tokenize role beside a lone Prefill is refused",
			md: tokenizeDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Roles = []workercore.ModelDeploymentRole{
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
					}),
					tokenizeRole(nil),
				}
			}),
			wantMessage: `a "Tokenize" role cannot stand alone`,
		},
		{
			name: "a Tokenize role beside a lone Decode is refused",
			md: tokenizeDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Roles = []workercore.ModelDeploymentRole{
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
					}),
					tokenizeRole(nil),
				}
			}),
			wantMessage: `a "Tokenize" role cannot stand alone`,
		},
		{
			name: "a Tokenize role beside a lone Encode is refused",
			md: tokenizeDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Roles = []workercore.ModelDeploymentRole{
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "encode", workercore.ModelDeploymentRoleKindEncode
					}),
					tokenizeRole(nil),
				}
			}),
			wantMessage: `a "Tokenize" role cannot stand alone`,
		},
		{
			name: "a Tokenize deployment without a router is refused",
			md: tokenizeDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Router = nil
			}),
			wantMessage: `a "Tokenize" role requires a router`,
		},
		{
			// The multiplicity rule the other non-Server kinds already answer: nothing consuming
			// these roles expresses a second Tokenize role, so the extra one would render into a
			// configuration nothing downstream can reach.
			name: "a second Tokenize role is refused",
			md: tokenizeDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Roles = append(md.Spec.Roles, tokenizeRole(func(r *workercore.ModelDeploymentRole) {
					r.Name = "tokenize-2"
				}))
			}),
			wantMessage: `kind "Tokenize" is already declared by role "tokenize"`,
		},
		{
			// The exclusivity rule must keep refusing every mix it refused before: excluding the
			// Tokenize kind from its "other" term widens nothing else.
			name: "a Server role beside a Prefill stays refused",
			md: tokenizeDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Roles = []workercore.ModelDeploymentRole{
					role(func(r *workercore.ModelDeploymentRole) { r.Name = "server" }),
					role(func(r *workercore.ModelDeploymentRole) {
						r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
					}),
				}
			}),
			wantMessage: "cannot be combined with another kind",
		},
		{
			name: "a Server role beside Prefill and Decode and Tokenize stays refused",
			md: tokenizeDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Roles = append([]workercore.ModelDeploymentRole{
					role(func(r *workercore.ModelDeploymentRole) { r.Name = "server" }),
				}, tokenizePrefillDecode()...)
			}),
			wantMessage: "cannot be combined with another kind",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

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

// TestValidateModelDeployment_TokenizeManagedEngine covers the engine support the kind rules read
// for a Tokenize role: managed vLLM is the admitted managed engine, a managed SGLang role is
// refused with the message that names the take-over tier as the way out, and a take-over role is
// not judged by the engine's managed table at all.
func TestValidateModelDeployment_TokenizeManagedEngine(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		md          *workercore.ModelDeployment
		wantMessage string
	}{
		{
			name: "a managed vLLM Tokenize role is admitted",
			md:   tokenizeDeployment(nil),
		},
		{
			name: "a managed SGLang Tokenize role is refused with the take-over message",
			md: tokenizeDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Engine.Name = workercore.ModelDeploymentEngineSGLang
				md.Spec.Engine.Image = "lmsysorg/sglang:v0.5.18"
				md.Spec.Engine.Version = "0.5.18"
			}),
			wantMessage: `engine "SGLang" has no managed render command for kind "Tokenize"`,
		},
		{
			name: "the refusal names the command field to take over",
			md: tokenizeDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Engine.Name = workercore.ModelDeploymentEngineSGLang
				md.Spec.Engine.Image = "lmsysorg/sglang:v0.5.18"
				md.Spec.Engine.Version = "0.5.18"
			}),
			wantMessage: `requires spec.roles[1].command`,
		},
		{
			name: "a take-over SGLang Tokenize role is admitted",
			md: tokenizeDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Engine.Name = workercore.ModelDeploymentEngineSGLang
				md.Spec.Engine.Image = "lmsysorg/sglang:v0.5.18"
				md.Spec.Engine.Version = "0.5.18"
				md.Spec.Roles[1].Command = []string{"/bin/render-server", "--model", "qwen"}
			}),
		},
		{
			name: "a take-over vLLM Tokenize role is admitted",
			md: tokenizeDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Roles[1].Command = []string{"/bin/render-server", "--model", "qwen"}
			}),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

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

// TestValidateModelDeploymentTokenizeRole covers the per-role Tokenize invariants, judged by the
// Tokenize rule alone so a case's field is the rule's own and not a second rule's echo: CPU-only
// resources, single-Pod replicas, pause, and the external data-parallel wiring flags.
func TestValidateModelDeploymentTokenizeRole(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		mutate    func(*workercore.ModelDeployment)
		wantField string
		wantMsg   string
	}{
		{
			name:   "a CPU-only Tokenize role is admitted",
			mutate: nil,
		},
		{
			name: "an acceleratorType on a Tokenize role is refused",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[1].AcceleratorType = "h20-8x"
			},
			wantField: "spec.roles[1].acceleratorType",
			wantMsg:   "a Tokenize role is CPU-only",
		},
		{
			name: "a positive accelerator request on a Tokenize role is refused",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[1].Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(1, resource.DecimalSI),
				}
			},
			wantField: "spec.roles[1].resources.accelerator",
			wantMsg:   "must not request accelerators",
		},
		{
			// The boundary the rule states: a request of zero is not a positive request. On a role
			// naming no acceleratorType the generic resources rule refuses it anyway, so this rule
			// keeps to the positive request the Tokenize contract names.
			name: "a zero accelerator request is not this rule's to refuse",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[1].Resources = &workercore.ModelDeploymentRoleResources{
					Accelerator: resource.NewQuantity(0, resource.DecimalSI),
				}
			},
		},
		{
			name: "a positive interface request on a Tokenize role is refused",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[1].Resources = &workercore.ModelDeploymentRoleResources{
					Interface: resource.NewQuantity(1, resource.DecimalSI),
				}
			},
			wantField: "spec.roles[1].resources.interface",
			wantMsg:   "must not request fabric interfaces",
		},
		{
			name: "a Tokenize replica size of one is admitted",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[1].ReplicaSize = 1
			},
		},
		{
			name: "a Tokenize replica size above one is refused on size",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[1].ReplicaSize = 2
			},
			wantField: "spec.roles[1].size",
			wantMsg:   "a Tokenize replica is exactly one Pod",
		},
		{
			name: "a paused Tokenize role is refused",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[1].Pause = true
			},
			wantField: "spec.roles[1].pause",
			wantMsg:   "a Tokenize role cannot be paused",
		},
		{
			name: "external data-parallel wiring on a Tokenize role is refused",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[1].ExtraArgs = []string{"--data-parallel-external-lb"}
			},
			wantField: "spec.roles[1].extraArgs",
			wantMsg:   "a Tokenize role is one render server",
		},
		{
			name: "hybrid data-parallel wiring on a Tokenize role is refused",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[1].ExtraArgs = []string{"--data-parallel-hybrid-lb"}
			},
			wantField: "spec.roles[1].extraArgs",
			wantMsg:   "a Tokenize role is one render server",
		},
		{
			name: "a data-parallel rank on a Tokenize role is refused",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[1].ExtraArgs = []string{"--data-parallel-rank=1"}
			},
			wantField: "spec.roles[1].extraArgs",
			wantMsg:   "a Tokenize role is one render server",
		},
		{
			// The refusal is about the balance the flags derive, not about parallelism degrees in
			// general: an internal degree is the engine's own business on any managed role, and the
			// router already load-balances across the role's replicas.
			name: "an internal data-parallel degree on a Tokenize role stays admitted",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[1].ExtraArgs = []string{"--data-parallel-size=2"}
			},
		},
		{
			// A take-over role's command line is the author's: the operator renders none of it and
			// reads no managed shape from it, so this rule has nothing to judge.
			name: "a take-over Tokenize role carrying external wiring is not judged",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[1].Command = []string{"/bin/render-server", "--data-parallel-external-lb"}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			md := tokenizeDeployment(tc.mutate)
			errs := validateModelDeploymentTokenize(md)

			if tc.wantMsg == "" {
				assert.Empty(t, errs, "expected acceptance")

				return
			}

			require.NotEmpty(t, errs, "expected a refusal")
			assert.Equal(t, tc.wantField, errs[0].Field,
				"the refusal must land on the field the user edits")
			assert.Contains(t, errs[0].Error(), tc.wantMsg)
		})
	}
}

// TestValidateModelDeployment_TokenizeParallelismExemption pins that the KV transfer document's
// parallelism parse does not read a Tokenize role: the role renders no document, so an unreadable
// degree on it is the engine's own refusal at start rather than an admission refusal about a
// document nothing renders.
func TestValidateModelDeployment_TokenizeParallelismExemption(t *testing.T) {
	t.Parallel()

	t.Run("an unreadable degree on a Tokenize role is not refused", func(t *testing.T) {
		t.Parallel()

		md := tokenizeDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.Roles[1].ExtraArgs = []string{"--tensor-parallel-size=x"}
		})

		assert.Empty(t, validateModelDeployment(md, nil), "expected acceptance")
	})

	t.Run("the same degree on the Server role is still refused", func(t *testing.T) {
		t.Parallel()

		md := tokenizeDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].ExtraArgs = []string{"--tensor-parallel-size=x"}
		})
		errs := validateModelDeployment(md, nil)

		require.NotEmpty(t, errs, "expected a refusal")
		assert.True(t, errsContain(errs.ToAggregate().Error(),
			"declares parallelism the KV transfer document must follow but cannot read"),
			"refusal must name the unreadable declaration, got: %s", errs.ToAggregate().Error())
	})
}

// TestValidateModelDeployment_TokenizeLLMDRouterKVEventsModelName confirms the `@` refusal reaches
// a single-Pod DP TEPD deployment automatically: declaring Tokenize is what lets the prefiller
// publish under llm-d-router, and the publisher the Tokenize KV-events plumbing enables is what this rule reads.
func TestValidateModelDeployment_TokenizeLLMDRouterKVEventsModelName(t *testing.T) {
	t.Parallel()

	tepd := func(model string) *workercore.ModelDeployment {
		return tokenizeDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.Roles = append([]workercore.ModelDeploymentRole{
				role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "encode", workercore.ModelDeploymentRoleKindEncode
				}),
			}, tokenizePrefillDecode()...)
			md.Spec.Model.Name = model
		})
	}

	t.Run("an at-sign in the model name of a TEPD deployment is refused", func(t *testing.T) {
		t.Parallel()

		errs := validateModelDeployment(tepd("org/model@revision"), nil)

		require.NotEmpty(t, errs, "expected a refusal")
		assert.True(t, errsContain(errs.ToAggregate().Error(), `must not contain "@"`),
			"refusal must name the at-sign, got: %s", errs.ToAggregate().Error())
	})

	t.Run("a plain model name in the same shape is admitted", func(t *testing.T) {
		t.Parallel()

		assert.Empty(t, validateModelDeployment(tepd("org/model-revision"), nil), "expected acceptance")
	})
}

// TestValidateModelDeployment_TokenizeElasticEP pins both halves of the elastic exclusion: the
// profile never lands on a Tokenize role, and a Tokenize role beside an elastic Server is refused
// by the profile's own single-role rule.
func TestValidateModelDeployment_TokenizeElasticEP(t *testing.T) {
	t.Parallel()

	t.Run("the elastic profile on the Tokenize role is refused", func(t *testing.T) {
		t.Parallel()

		md := tokenizeDeployment(func(md *workercore.ModelDeployment) {
			runtimecontrol.SetElasticWidth(&md.Spec.Roles[1], 2)
		})
		errs := (&ModelDeploymentWebhook{}).ValidateModelDeploymentElasticEP(context.Background(), md, nil)

		require.NotEmpty(t, errs, "expected a refusal")
		assert.True(t, errsContain(errs.ToAggregate().Error(),
			"is the deployment's ONLY role"),
			"refusal must name the profile's single-role rule, got: %s", errs.ToAggregate().Error())
	})

	t.Run("the elastic profile beside a Tokenize role is refused", func(t *testing.T) {
		t.Parallel()

		md := tokenizeDeployment(func(md *workercore.ModelDeployment) {
			runtimecontrol.SetElasticWidth(&md.Spec.Roles[0], 2)
		})
		errs := (&ModelDeploymentWebhook{}).ValidateModelDeploymentElasticEP(context.Background(), md, nil)

		require.NotEmpty(t, errs, "expected a refusal")
		assert.True(t, errsContain(errs.ToAggregate().Error(),
			"is the deployment's ONLY role"),
			"refusal must name the profile's single-role rule, got: %s", errs.ToAggregate().Error())
	})
}

// TestModelDeploymentWebhook_TokenizeAdmission runs the Tokenize shapes through both admission
// entry points, so the rules are judged on the create path and on the update path an edit of a
// stored deployment takes.
func TestModelDeploymentWebhook_TokenizeAdmission(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name       string
		mutate     func(*workercore.ModelDeployment)
		selfStored bool
		wantRefuse string
		wantField  string
	}{
		{
			name: "the TS shape is admitted",
		},
		{
			name: "the TS shape is admitted behind vllm-router",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Router.Name = workercore.ModelDeploymentRouterVLLM
			},
			selfStored: true,
		},
		{
			name: "the TPD shape is admitted",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles = tokenizePrefillDecode()
			},
			selfStored: true,
		},
		{
			// The take-over tier the EPD command rule refuses for its own three roles: a Tokenize
			// role is not one of the roles the operator pairs, and take-over is the one way to run
			// the role under an engine with no managed render command.
			name: "a take-over Tokenize role is admitted inside TEPD",
			mutate: func(md *workercore.ModelDeployment) {
				encode := role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "encode", workercore.ModelDeploymentRoleKindEncode
					r.ReplicaSize = 1
					r.AcceleratorType = "ascend-8x"
					r.AdditionalVolumes = epdClaimMount("ec-shared", "qwen3-vl", "/var/ec", false)
				})
				prefill := role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
					r.ReplicaSize = 1
					r.AcceleratorType = "ascend-8x"
					r.AdditionalVolumes = epdClaimMount("ec-shared", "qwen3-vl", "/var/ec", true)
				})
				decode := role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
					r.ReplicaSize = 1
					r.AcceleratorType = "ascend-8x"
				})
				md.Spec.Roles = []workercore.ModelDeploymentRole{
					tokenizeRole(func(r *workercore.ModelDeploymentRole) {
						r.Command = []string{"/bin/render-server", "--model", "qwen"}
					}),
					encode, prefill, decode,
				}
			},
			selfStored: true,
		},
		{
			// The same refusal the EPD command rule always made, on a role it still owns: exempting
			// the Tokenize role widened nothing.
			name: "a command on the Prefill of a TEPD deployment stays refused",
			mutate: func(md *workercore.ModelDeployment) {
				encode := role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "encode", workercore.ModelDeploymentRoleKindEncode
					r.ReplicaSize = 1
					r.AcceleratorType = "ascend-8x"
					r.AdditionalVolumes = epdClaimMount("ec-shared", "qwen3-vl", "/var/ec", false)
				})
				prefill := role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
					r.ReplicaSize = 1
					r.AcceleratorType = "ascend-8x"
					r.AdditionalVolumes = epdClaimMount("ec-shared", "qwen3-vl", "/var/ec", true)
					r.Command = []string{"/bin/serve"}
				})
				decode := role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
					r.ReplicaSize = 1
					r.AcceleratorType = "ascend-8x"
				})
				md.Spec.Roles = []workercore.ModelDeploymentRole{tokenizeRole(nil), encode, prefill, decode}
			},
			wantRefuse: `role "prefill" is one of three roles the operator pairs through a router`,
			selfStored: true,
		},
		{
			// A Tokenize role omitting acceleratorType is the ordinary shape, and the platform the
			// encoder admission needs is read from the roles that carry one: the CPU-only role must
			// not break that read, on the platform itself or on the count the summary compares.
			name: "a TEPD deployment whose encoder roles omit acceleratorType names the summary",
			mutate: func(md *workercore.ModelDeployment) {
				encode := role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "encode", workercore.ModelDeploymentRoleKindEncode
					r.ReplicaSize = 1
					r.AcceleratorType = ""
					r.Resources = nil
				})
				prefill := role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
					r.ReplicaSize = 1
					r.AcceleratorType = ""
					r.Resources = nil
				})
				decode := role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
					r.ReplicaSize = 1
					r.AcceleratorType = ""
					r.Resources = nil
				})
				md.Spec.Roles = []workercore.ModelDeploymentRole{tokenizeRole(nil), encode, prefill, decode}
			},
			wantRefuse: "no role names an accelerator type",
			wantField:  "spec.roles",
			selfStored: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mutated := tokenizeDeployment(tc.mutate)
			old := tokenizeDeployment(nil)
			if tc.selfStored {
				old = tokenizeDeployment(tc.mutate)
			}

			// The TEPD cases need the types the accelerated roles name; the TS and TPD cases need
			// the one their Server role names.
			live := append(tokenizePlatformTypes(), epdPlatformTypes()...)
			w := newModelDeploymentWebhookWith(live)

			_, createErr := w.ValidateCreate(context.Background(), mutated)
			_, updateErr := w.ValidateUpdate(context.Background(), old, mutated)

			if tc.wantRefuse == "" {
				assert.NoError(t, createErr)
				assert.NoError(t, updateErr)

				return
			}

			require.Error(t, createErr, "the create path must refuse")
			require.Error(t, updateErr, "the update path must refuse")
			assert.Contains(t, createErr.Error(), tc.wantRefuse)
			assert.Contains(t, updateErr.Error(), tc.wantRefuse)
			if tc.wantField != "" {
				assertInvalidField(t, createErr, tc.wantField)
				assertInvalidField(t, updateErr, tc.wantField)
			}
		})
	}
}

// TestModelDeploymentWebhook_TokenizeEngineVersions pins the version resolution a managed
// Tokenize role keeps: a runner tag auto-parses, and a non-runner image override carries an
// explicit engineVersion, exactly as every other managed role does.
func TestModelDeploymentWebhook_TokenizeEngineVersions(t *testing.T) {
	t.Parallel()

	t.Run("a runner image tag on the Tokenize role auto-parses without an explicit engineVersion",
		func(t *testing.T) {
			t.Parallel()

			w := newModelDeploymentWebhookWith(tokenizePlatformTypes())
			md := tokenizeDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Engine.Image = "gpustack/runner:cuda13.0-vllm0.30.0"
				md.Spec.Engine.Version = "0.30.0"
				md.Spec.Roles[1].Image = "gpustack/runner:rocm7.0-vllm0.30.0"
			})

			require.NoError(t, w.Default(context.Background(), md))
			assert.Equal(t, "0.30.0", md.Spec.Roles[1].EngineVersion,
				"the mutating half backfills the runner tag's version")
			_, err := w.ValidateCreate(context.Background(), md)

			assert.NoError(t, err)
		})

	t.Run("a non-runner image override without an engineVersion is refused", func(t *testing.T) {
		t.Parallel()

		w := newModelDeploymentWebhookWith(tokenizePlatformTypes())
		md := tokenizeDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.Engine.Image = "gpustack/runner:cuda13.0-vllm0.30.0"
			md.Spec.Engine.Version = "0.30.0"
			md.Spec.Roles[1].Image = "vllm/vllm-openai-cpu:v0.30.0"
		})

		require.NoError(t, w.Default(context.Background(), md))
		_, err := w.ValidateCreate(context.Background(), md)

		require.Error(t, err, "the resolved-version rule must refuse the unresolvable override")
		assert.Contains(t, err.Error(), `cannot determine vLLM engine version from image "vllm/vllm-openai-cpu:v0.30.0"`)
		assertInvalidField(t, err, "spec.roles[1].engineVersion")
	})

	t.Run("the same override with an explicit engineVersion on the same line is admitted",
		func(t *testing.T) {
			t.Parallel()

			w := newModelDeploymentWebhookWith(tokenizePlatformTypes())
			md := tokenizeDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Engine.Image = "gpustack/runner:cuda13.0-vllm0.30.0"
				md.Spec.Engine.Version = "0.30.0"
				md.Spec.Roles[1].Image = "vllm/vllm-openai-cpu:v0.30.0"
				md.Spec.Roles[1].EngineVersion = "0.30.0"
			})

			require.NoError(t, w.Default(context.Background(), md))
			_, err := w.ValidateCreate(context.Background(), md)

			assert.NoError(t, err)
		})
}

// TestModelDeploymentWebhook_TokenizeVersionLine covers the release-line parity a managed
// Tokenize role is held to: the (major, minor, patch) line it runs must be the line every managed
// serving and encoding role runs, pre-release suffixes on one line agree, and take-over roles on
// either side are not judged.
func TestModelDeploymentWebhook_TokenizeVersionLine(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		mutate    func(*workercore.ModelDeployment)
		wantField string
		wantMsg   string
	}{
		{
			name: "one release line across the deployment is admitted",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[1].EngineVersion = "0.30.0rc1"
				md.Spec.Engine.Version = "0.30.0"
			},
		},
		{
			name: "a pre-release suffix on the serving side agrees",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[1].EngineVersion = "0.30.0"
				md.Spec.Engine.Version = "0.30.0rc1"
			},
		},
		{
			name: "a Tokenize role on another release line is refused",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[1].EngineVersion = "0.34.0"
				md.Spec.Engine.Version = "0.30.0"
			},
			wantField: "spec.roles[1].engineVersion",
			wantMsg:   `role "tokenize" runs engine version "0.34.0" while role "server" runs "0.30.0"`,
		},
		{
			name: "a serving role on another release line is refused",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].EngineVersion = "0.34.0"
				md.Spec.Engine.Version = "0.30.0"
			},
			wantField: "spec.roles[1].engineVersion",
			wantMsg:   `role "tokenize" runs engine version "0.30.0" while role "server" runs "0.34.0"`,
		},
		{
			name: "a take-over Tokenize role is not judged",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[1].Command = []string{"/bin/render-server", "--model", "qwen"}
				md.Spec.Roles[1].EngineVersion = "0.34.0"
				md.Spec.Engine.Version = "0.30.0"
			},
		},
		{
			name: "a take-over serving role is not compared",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Command = []string{"/bin/serve", "--model", "qwen"}
				md.Spec.Roles[0].EngineVersion = "0.34.0"
				md.Spec.Engine.Version = "0.30.0"
			},
		},
		{
			// A version that has not resolved is the resolved-version rule's refusal, with its own
			// message naming the field to set; a rule about release lines has no line to compare
			// until one resolves.
			name: "an unresolvable Tokenize version is left to the resolved-version rule",
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[1].EngineVersion = ""
				md.Spec.Engine.Version = ""
			},
		},
		{
			name: "a TEPD deployment compares every managed serving role",
			mutate: func(md *workercore.ModelDeployment) {
				encode := role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "encode", workercore.ModelDeploymentRoleKindEncode
				})
				prefill := role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
					r.EngineVersion = "0.34.0"
				})
				decode := role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
				})
				md.Spec.Roles = []workercore.ModelDeploymentRole{tokenizeRole(nil), encode, prefill, decode}
				md.Spec.Engine.Version = "0.30.0"
			},
			wantField: "spec.roles[0].engineVersion",
			wantMsg:   `role "tokenize" runs engine version "0.30.0" while role "prefill" runs "0.34.0"`,
		},
		{
			name: "a TEPD deployment on one line is admitted",
			mutate: func(md *workercore.ModelDeployment) {
				encode := role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "encode", workercore.ModelDeploymentRoleKindEncode
				})
				prefill := role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "prefill", workercore.ModelDeploymentRoleKindPrefill
				})
				decode := role(func(r *workercore.ModelDeploymentRole) {
					r.Name, r.Kind = "decode", workercore.ModelDeploymentRoleKindDecode
				})
				md.Spec.Roles = []workercore.ModelDeploymentRole{tokenizeRole(nil), encode, prefill, decode}
				md.Spec.Engine.Version = "0.30.0"
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			md := tokenizeDeployment(tc.mutate)
			errs := validateModelDeploymentTokenizeVersionLine(md)

			if tc.wantMsg == "" {
				assert.Empty(t, errs, "expected acceptance")

				return
			}

			require.NotEmpty(t, errs, "expected a refusal")
			assert.Equal(t, tc.wantField, errs[0].Field,
				"the refusal must land on the Tokenize role's engineVersion")
			assert.Contains(t, errs[0].Error(), tc.wantMsg)
		})
	}
}

// TestModelDeploymentWebhook_TokenizeVersionLineRunsOnBothPaths pins that the parity rule answers
// on the create path and on the update path alike, through the entry points a request takes.
func TestModelDeploymentWebhook_TokenizeVersionLineRunsOnBothPaths(t *testing.T) {
	t.Parallel()

	w := newModelDeploymentWebhookWith(tokenizePlatformTypes())

	md := tokenizeDeployment(func(md *workercore.ModelDeployment) {
		md.Spec.Roles[1].EngineVersion = "0.34.0"
		md.Spec.Engine.Version = "0.30.0"
	})
	old := tokenizeDeployment(nil)

	_, createErr := w.ValidateCreate(context.Background(), md)
	_, updateErr := w.ValidateUpdate(context.Background(), old, md)

	require.Error(t, createErr, "the create path must refuse the mismatched line")
	require.Error(t, updateErr, "the update path must refuse the mismatched line")
	assert.Contains(t, createErr.Error(), `while role "server" runs "0.30.0"`)
	assert.Contains(t, updateErr.Error(), `while role "server" runs "0.30.0"`)
}

// TestValidateModelDeploymentKVCacheDtype_TokenizeIsExempt pins the dtype exemption: the
// operator renders the Binding's dtype onto the roles that carry a KV cache, and a Tokenize role
// carries none, so the flag on it is inert rather than a collision.
func TestValidateModelDeploymentKVCacheDtype_TokenizeIsExempt(t *testing.T) {
	t.Parallel()

	t.Run("a kv-cache-dtype flag on a Tokenize role is not refused", func(t *testing.T) {
		t.Parallel()

		md := tokenizeDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.Roles[1].ExtraArgs = []string{"--kv-cache-dtype", "fp8"}
		})

		assert.Empty(t, validateModelDeploymentKVCacheDtype(md, true), "expected acceptance")
	})

	t.Run("the same flag on the Server role is still refused", func(t *testing.T) {
		t.Parallel()

		md := tokenizeDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].ExtraArgs = []string{"--kv-cache-dtype", "fp8"}
		})
		errs := validateModelDeploymentKVCacheDtype(md, true)

		require.NotEmpty(t, errs, "expected a refusal")
		assert.Equal(t, "spec.roles[0].extraArgs[0]", errs[0].Field)
	})
}

// TestModelDeploymentWebhook_PoolTransportIgnoresTokenize pins the pool transport exemption: a
// Tokenize role renders no store client, so a pool whose transports the accelerated roles accept
// is not re-judged against the CPU-only role's empty manufacturer.
func TestModelDeploymentWebhook_PoolTransportIgnoresTokenize(t *testing.T) {
	t.Parallel()

	// The Ascend-constrained mixed pool: an Ascend role accepts it through its own engine, and a
	// plain vLLM engine -- which is what a CPU-only role's empty manufacturer resolves to -- does
	// not, so the exemption is the only thing keeping the deployment admitted.
	objs := kvCacheFixture()
	backend := objs[2].(*workercore.KVCacheBackend)
	backend.Spec.Connection.Managed = &workercore.KVCacheBackendManaged{Members: []workercore.KVCacheBackendMember{
		{NodeSelector: map[string]string{"cache": "dram"}, Medium: "DRAM", CapacityPerMember: resource.MustParse("64Gi")},
		{
			NodeSelector: map[string]string{"cache": "vram"}, Medium: "VRAM", CapacityPerMember: resource.MustParse("16Gi"),
			Transport: &workercore.KVCacheBackendMemberTransport{Protocol: "CANN"},
		},
	}}
	objs = append(objs, servingAcceleratorType("ascend-8x", 8, func(at *worker.AcceleratorType) {
		at.Status.Detail.Manufacturer = nodefeature.ManufacturerAscend
	}))

	md := tokenizeDeployment(func(md *workercore.ModelDeployment) {
		md.Spec.KVCache.PoolRef.Name = "chat"
		md.Spec.Roles[0].AcceleratorType = "ascend-8x"
	})
	w := newModelDeploymentWebhookWith(objs)
	_, err := w.ValidateCreate(context.Background(), md)

	assert.NoError(t, err, "a CPU-only Tokenize role must not re-judge the pool's transports")
}

// TestModelDeploymentWebhookScalerFenceLeavesTokenizeReplicasToTheUser pins the replica-fence
// exemption: the scaler that owns a bound deployment plans its GPU roles, and a Tokenize role's
// replicas stay the user's to move, on the user side and on the operator side alike.
func TestModelDeploymentWebhookScalerFenceLeavesTokenizeReplicasToTheUser(t *testing.T) {
	t.Parallel()

	bound := func() *workercore.ModelDeployment {
		md := boundModelDeployment()
		md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
		md.Spec.Roles = append(md.Spec.Roles, tokenizeRole(nil))

		return md
	}

	cases := []struct {
		name      string
		operator  bool
		mutate    func(old, md *workercore.ModelDeployment)
		wantField string
	}{
		{
			name: "a user may move the Tokenize replicas of a bound deployment",
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Spec.Roles[1].Replicas++
			},
		},
		{
			name: "the operator may move the Tokenize replicas without a decision",
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Spec.Roles[1].Replicas++
			},
			operator: true,
		},
		{
			// The fence the exemption must not widen: a count the scaler does plan is still
			// refused on the same edit the Tokenize count moved on.
			name: "a user may not move the Server replicas beside them",
			mutate: func(old, md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Replicas++
				md.Spec.Roles[1].Replicas++
			},
			wantField: "spec.roles",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			old, md := bound(), bound()
			tc.mutate(old, md)

			username := testFenceUser
			if tc.operator {
				username = testFenceOperatorUser()
			}

			w := modelDeploymentFenceWebhook()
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

// TestModelDeploymentWebhook_TokenizeBesideASlicedPair pins the accelerator-sharing exclusion: a
// Tokenize role takes part in no pair the sharing rule compares, so the heterogeneous sliced pair
// the rule exists to allow stays allowed with a Tokenize role declared beside it.
func TestModelDeploymentWebhook_TokenizeBesideASlicedPair(t *testing.T) {
	t.Parallel()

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

	md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		pdRole("prefill", workercore.ModelDeploymentRoleKindPrefill, "h20-8x", sliced()),
		pdRole("decode", workercore.ModelDeploymentRoleKindDecode, "a100-8x", sliced()),
		tokenizeRole(nil),
	)
	md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}

	w := newModelDeploymentWebhookWith(live)
	_, err := w.ValidateCreate(context.Background(), md)

	assert.NoError(t, err, "a CPU-only Tokenize role joins no accelerator-sharing comparison")
}

func TestValidateModelDeploymentRouter_TokenizeOwnPortAdmitted(t *testing.T) {
	t.Parallel()

	md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		tokenizeRole(func(r *workercore.ModelDeploymentRole) {
			r.Ports = []workercore.ModelDeploymentPort{{Port: 8081, Protocol: core.ProtocolTCP}}
		}),
		role(func(r *workercore.ModelDeploymentRole) {
			r.Name, r.Kind = "server", workercore.ModelDeploymentRoleKindServer
		}),
	)
	md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}

	errs := validateModelDeploymentRouter(md)
	assert.Empty(t, errs, "a Tokenize role may use its own serving port without failing router admission")

	httpsMD := md.DeepCopy()
	httpsMD.Spec.Roles[0].ExtraArgs = []string{"--ssl-keyfile", "/tls/key.pem", "--ssl-certfile", "/tls/cert.pem"}
	httpsErrs := validateModelDeploymentRouter(httpsMD)
	require.NotEmpty(t, httpsErrs, "a Tokenize role with HTTPS must still be refused under a managed router")
	assert.Contains(t, httpsErrs.ToAggregate().Error(), "plaintext engine endpoints only")
}

func TestModelDeploymentScalerWebhook_RefusesTokenizeTarget(t *testing.T) {
	t.Parallel()

	md := modelDeployment(workercore.ModelDeploymentEngineVLLM,
		tokenizeRole(nil),
		role(func(r *workercore.ModelDeploymentRole) {
			r.Name, r.Kind = "server", workercore.ModelDeploymentRoleKindServer
		}),
	)
	md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}

	qty := resource.MustParse("100")
	cases := []struct {
		name   string
		scaler *workercore.ModelDeploymentScaler
		want   string
	}{
		{
			name: "token throughput bounds naming tokenize",
			scaler: &workercore.ModelDeploymentScaler{
				Spec: workercore.ModelDeploymentScalerSpec{
					Roles: []workercore.ModelDeploymentScalerRoleBounds{
						{Name: "tokenize", MinReplicas: 1, MaxReplicas: 4},
						{Name: "server", MinReplicas: 1, MaxReplicas: 4},
					},
					Algorithm: workercore.ModelDeploymentScalerAlgorithmSpec{
						Type: workercore.ModelDeploymentScalerAlgorithmTypeTokenThroughput,
						TokenThroughput: &workercore.ModelDeploymentScalerTokenThroughputSpec{
							ServerTargetTokensPerSecond: &qty,
						},
					},
				},
			},
			want: "Tokenize role and cannot be autoscaled",
		},
		{
			name: "predictive bounds naming tokenize",
			scaler: &workercore.ModelDeploymentScaler{
				Spec: workercore.ModelDeploymentScalerSpec{
					Roles: []workercore.ModelDeploymentScalerRoleBounds{
						{Name: "tokenize", MinReplicas: 1, MaxReplicas: 4},
						{Name: "server", MinReplicas: 1, MaxReplicas: 4},
					},
					Algorithm: workercore.ModelDeploymentScalerAlgorithmSpec{
						Type: workercore.ModelDeploymentScalerAlgorithmTypePredictive,
						Predictive: &workercore.ModelDeploymentScalerPredictiveSpec{
							ServerTokenCapacityPerReplica: &qty,
							TokenThroughput: workercore.ModelDeploymentScalerTokenThroughputSpec{
								ServerTargetTokensPerSecond: &qty,
							},
						},
					},
				},
			},
			want: "Tokenize role and cannot be autoscaled",
		},
		{
			name: "ratio referencing tokenize",
			scaler: &workercore.ModelDeploymentScaler{
				Spec: workercore.ModelDeploymentScalerSpec{
					Roles: []workercore.ModelDeploymentScalerRoleBounds{
						{Name: "server", MinReplicas: 1, MaxReplicas: 4},
					},
					Ratios: []workercore.ModelDeploymentScalerRoleRatio{
						{NumeratorRole: "tokenize", DenominatorRole: "server"},
					},
					Algorithm: workercore.ModelDeploymentScalerAlgorithmSpec{
						Type: workercore.ModelDeploymentScalerAlgorithmTypeTokenThroughput,
						TokenThroughput: &workercore.ModelDeploymentScalerTokenThroughputSpec{
							ServerTargetTokensPerSecond: &qty,
						},
					},
				},
			},
			want: "cannot participate in scaler ratios",
		},
	}

	w := &ModelDeploymentScalerWebhook{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, errs := w.validateModelDeploymentScalerAgainstTarget(context.Background(), tc.scaler, md, false)
			require.NotEmpty(t, errs)
			assert.Contains(t, errs.ToAggregate().Error(), tc.want)
		})
	}
}
