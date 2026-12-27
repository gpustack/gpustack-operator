package settings

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	kubefake "gpustack.ai/gpustack/pkg/kubeclients/kubernetes/fake"
	"gpustack.ai/gpustack/pkg/setting"
)

func TestApplyImageModeDefaults(t *testing.T) {
	const envName = "GPUSTACK_MODEL_ARTIFACT_REMOTE_DELIVERY_POLICY"
	policyName := ModelArtifactRemoteDeliveryPolicy.Name()

	origVar := ModelArtifactRemoteDeliveryPolicy
	origEntry, ok := settings.Index(policyName)
	require.True(t, ok)

	restore := func() {
		settings[policyName] = origEntry
		ModelArtifactRemoteDeliveryPolicy = origVar
	}
	t.Cleanup(restore)

	declaredRequire := ModelArtifactRemoteDeliveryRequire
	declaredEmpty := ""
	cases := []struct {
		name              string
		envValue          *string
		initialSecretVal  string
		disable           sets.Set[string]
		enable            sets.Set[string]
		wantDefault       string
		wantSecretVal     string
		wantValidateError bool
	}{
		{
			name:             "image mode without model-transfer defaults to Disabled on fresh Secret",
			disable:          sets.New[string](),
			enable:           sets.New[string](),
			wantDefault:      ModelArtifactRemoteDeliveryDisabled,
			wantSecretVal:    ModelArtifactRemoteDeliveryDisabled,
			initialSecretVal: "",
		},
		{
			name:             "image mode disabling model-transfer updates existing Prefer Secret to Disabled",
			disable:          sets.New[string](),
			enable:           sets.New[string](),
			initialSecretVal: ModelArtifactRemoteDeliveryPrefer,
			wantDefault:      ModelArtifactRemoteDeliveryDisabled,
			wantSecretVal:    ModelArtifactRemoteDeliveryDisabled,
		},
		{
			name:             "image mode enabling model-transfer transitions existing Disabled Secret to Prefer",
			disable:          sets.New[string](),
			enable:           sets.New("model-transfer"),
			initialSecretVal: ModelArtifactRemoteDeliveryDisabled,
			wantDefault:      ModelArtifactRemoteDeliveryPrefer,
			wantSecretVal:    ModelArtifactRemoteDeliveryPrefer,
		},
		{
			name:             "chart mode wildcard preserves existing Secret value when env is undeclared",
			disable:          sets.New("*"),
			enable:           sets.New[string](),
			initialSecretVal: ModelArtifactRemoteDeliveryDisabled,
			wantDefault:      ModelArtifactRemoteDeliveryPrefer,
			wantSecretVal:    ModelArtifactRemoteDeliveryDisabled,
		},
		{
			name:             "explicit non-empty env declaration is never overridden",
			envValue:         &declaredRequire,
			disable:          sets.New[string](),
			enable:           sets.New[string](),
			initialSecretVal: ModelArtifactRemoteDeliveryDisabled,
			wantDefault:      ModelArtifactRemoteDeliveryRequire,
			wantSecretVal:    ModelArtifactRemoteDeliveryRequire,
		},
		{
			name:             "explicit empty env declaration releases ownership and passes startup validation",
			envValue:         &declaredEmpty,
			disable:          sets.New[string](),
			enable:           sets.New[string](),
			initialSecretVal: ModelArtifactRemoteDeliveryRequire,
			wantDefault:      "",
			wantSecretVal:    ModelArtifactRemoteDeliveryRequire,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(restore)
			if tc.envValue == nil {
				require.NoError(t, os.Unsetenv(envName))
			} else {
				t.Setenv(envName, *tc.envValue)
			}

			fresh := settings.NewEditable(
				policyName,
				origVar.Description(),
				setting.InitializeFromEnv(ModelArtifactRemoteDeliveryPrefer),
			)
			ModelArtifactRemoteDeliveryPolicy = fresh

			ApplyImageModeDefaults(tc.disable, tc.enable)

			assert.Equal(t, tc.wantDefault, ModelArtifactRemoteDeliveryPolicy.DefaultValue())
			stored, found := settings.Index(policyName)
			require.True(t, found)
			assert.Equal(t, tc.wantDefault, stored.DefaultValue())
			if tc.wantValidateError {
				assert.Error(t, ValidateModelStoreDefaults())
			} else {
				assert.NoError(t, ValidateModelStoreDefaults())
			}

			var cli *kubefake.Clientset
			if tc.initialSecretVal != "" {
				cli = kubefake.NewSimpleClientset(&core.Secret{
					ObjectMeta: meta.ObjectMeta{
						Namespace: setting.DelegatedSecretNamespace,
						Name:      setting.DelegatedSecretName,
					},
					Data: map[string][]byte{
						policyName: []byte(tc.initialSecretVal),
					},
				})
			} else {
				cli = kubefake.NewSimpleClientset()
			}
			allowSelfSubjectAccessReviews(cli)

			require.NoError(t, settings.Initialize(context.Background(), cli))

			sec, err := cli.CoreV1().Secrets(setting.DelegatedSecretNamespace).
				Get(context.Background(), setting.DelegatedSecretName, meta.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tc.wantSecretVal, string(sec.Data[policyName]))
		})
	}

	t.Run("repeated ApplyImageModeDefaults calls in one process are symmetric", func(t *testing.T) {
		t.Cleanup(restore)
		require.NoError(t, os.Unsetenv(envName))
		fresh := settings.NewEditable(
			policyName,
			origVar.Description(),
			setting.InitializeFromEnv(ModelArtifactRemoteDeliveryPrefer),
		)
		ModelArtifactRemoteDeliveryPolicy = fresh

		ApplyImageModeDefaults(sets.New[string](), sets.New[string]())
		assert.Equal(t, ModelArtifactRemoteDeliveryDisabled, ModelArtifactRemoteDeliveryPolicy.DefaultValue())

		ApplyImageModeDefaults(sets.New[string](), sets.New("model-transfer"))
		assert.Equal(t, ModelArtifactRemoteDeliveryPrefer, ModelArtifactRemoteDeliveryPolicy.DefaultValue())

		ApplyImageModeDefaults(sets.New[string](), sets.New[string]())
		assert.Equal(t, ModelArtifactRemoteDeliveryDisabled, ModelArtifactRemoteDeliveryPolicy.DefaultValue())

		ApplyImageModeDefaults(sets.New("*"), sets.New[string]())
		assert.Equal(t, ModelArtifactRemoteDeliveryPrefer, ModelArtifactRemoteDeliveryPolicy.DefaultValue())
	})
}
