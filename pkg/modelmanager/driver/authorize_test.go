package driver

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	gpustack "gpustack.ai/gpustack/api/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
	"gpustack.ai/gpustack/pkg/modelstore"
)

func testStateArtifact(namespace, name, uid, digest string, resolved bool) *workercore.ModelDeploymentForgerStateArtifact {
	condStatus := meta.ConditionTrue
	if !resolved {
		condStatus = meta.ConditionFalse
	}
	return &workercore.ModelDeploymentForgerStateArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID(uid)},
		Spec: workercore.ModelDeploymentForgerStateArtifactSpec{
			Source: workercore.ModelDeploymentForgerStateArtifactSource{
				NodeStore: &workercore.ModelDeploymentForgerStateArtifactNodeStoreSource{
					ManifestDigest: digest,
					SeedNode:       "node-1",
				},
			},
			ForgerRef:     workercore.ModelDeploymentForgerStateArtifactForgerReference{Name: "forger", UID: "uid-forger"},
			Role:          "decode",
			Generation:    3,
			Compatibility: workercore.ModelDeploymentForgerStateArtifactCompatibility{},
		},
		Status: workercore.ModelDeploymentForgerStateArtifactStatus{
			Resolved:   &workercore.ModelArtifactResolved{ManifestDigest: digest},
			Conditions: []gpustack.Condition{{Type: "Resolved", Status: condStatus}},
		},
	}
}

func stateHints(artifact, uid, digest string) map[string]string {
	return map[string]string{
		AttrArtifactKind:   modelstore.ArtifactKindForgeState,
		AttrArtifact:       artifact,
		AttrArtifactUID:    uid,
		AttrManifestDigest: digest,
	}
}

// markerKinds is every class a published marker can carry, the legacy empty one included.
var markerKinds = []string{"", store.MarkerKindModel, store.MarkerKindKernel, store.MarkerKindForgeState}

func TestAuthorizeMarkerKindMatrix(t *testing.T) {
	cases := []struct {
		artifactKind string
		allows       []string
		rule         string
	}{
		// A model tree's marker may predate kinds and carry none, so a model artifact allows both.
		{artifactKind: modelstore.ArtifactKindModel, allows: []string{"", store.MarkerKindModel}, rule: ruleModelClassMismatch},
		{artifactKind: modelstore.ArtifactKindKernel, allows: []string{store.MarkerKindKernel}, rule: ruleKernelClassMismatch},
		{artifactKind: modelstore.ArtifactKindForgeState, allows: []string{store.MarkerKindForgeState}, rule: ruleStateClassMismatch},
	}
	for _, c := range cases {
		for _, marker := range markerKinds {
			allowed := slices.Contains(c.allows, marker)
			name := c.artifactKind + " artifact against a " + marker + " marker"
			if allowed {
				name += " (allowed)"
			}
			t.Run(name, func(t *testing.T) {
				rule, msg := authorizeMarkerKind(c.artifactKind, "team-a",
					mountAttributes{Artifact: "a", ArtifactUID: "u", Digest: testDigest}, store.Marker{Kind: marker})
				if allowed {
					assert.Empty(t, rule)
					assert.Empty(t, msg)
					return
				}
				assert.Equal(t, c.rule, rule)
				assert.Contains(t, msg, c.rule)
				assert.Contains(t, msg, " team-a/a: ")
				assert.Contains(t, msg, fmt.Sprintf("published marker kind is %q", marker))
			})
		}
	}
}

func TestNodePublishStateArtifactAuthorization(t *testing.T) {
	cases := []struct {
		name      string
		objs      []ctrlcli.Object
		attrs     map[string]string
		namespace string
		wantRule  string
	}{
		{
			name:      "the Pod's own resolved nodeStore state artifact",
			objs:      []ctrlcli.Object{testStateArtifact("team-a", "qwen-gen-1-state", "uid-s1", testDigest, true)},
			attrs:     stateHints("qwen-gen-1-state", "uid-s1", testDigest),
			namespace: "team-a",
		},
		{
			name:      "state artifact in another namespace",
			objs:      []ctrlcli.Object{testStateArtifact("team-a", "qwen-gen-1-state", "uid-s1", testDigest, true)},
			attrs:     stateHints("qwen-gen-1-state", "uid-s1", testDigest),
			namespace: "team-b",
			wantRule:  ruleStateArtifactMissing,
		},
		{
			name:      "state artifact with wrong UID",
			objs:      []ctrlcli.Object{testStateArtifact("team-a", "qwen-gen-1-state", "uid-new", testDigest, true)},
			attrs:     stateHints("qwen-gen-1-state", "uid-old", testDigest),
			namespace: "team-a",
			wantRule:  ruleStateUIDMismatch,
		},
		{
			name: "state artifact without a nodeStore source",
			objs: []ctrlcli.Object{func() *workercore.ModelDeploymentForgerStateArtifact {
				sa := testStateArtifact("team-a", "qwen-gen-1-state", "uid-s1", testDigest, true)
				sa.Spec.Source.NodeStore = nil
				return sa
			}()},
			attrs:     stateHints("qwen-gen-1-state", "uid-s1", testDigest),
			namespace: "team-a",
			wantRule:  ruleStateUnsupportedSource,
		},
		{
			name:      "unresolved state artifact",
			objs:      []ctrlcli.Object{testStateArtifact("team-a", "qwen-gen-1-state", "uid-s1", testDigest, false)},
			attrs:     stateHints("qwen-gen-1-state", "uid-s1", testDigest),
			namespace: "team-a",
			wantRule:  ruleStateNotResolved,
		},
		{
			name: "state artifact with no resolution",
			objs: []ctrlcli.Object{func() *workercore.ModelDeploymentForgerStateArtifact {
				sa := testStateArtifact("team-a", "qwen-gen-1-state", "uid-s1", testDigest, true)
				sa.Status.Resolved = nil
				return sa
			}()},
			attrs:     stateHints("qwen-gen-1-state", "uid-s1", testDigest),
			namespace: "team-a",
			wantRule:  ruleStateNotResolved,
		},
		{
			name:      "mismatched state manifest digest",
			objs:      []ctrlcli.Object{testStateArtifact("team-a", "qwen-gen-1-state", "uid-s1", "sha256:"+otherHex, true)},
			attrs:     stateHints("qwen-gen-1-state", "uid-s1", testDigest),
			namespace: "team-a",
			wantRule:  ruleStateDigestMismatch,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := newTestEnv(t, c.objs...)
			env.publishWithKind(t, testHex, store.MarkerKindForgeState)
			target := env.target("uid-p")

			_, err := env.d.NodePublishVolume(context.Background(),
				publishRequest(target, kubeletVolumeContext(c.attrs, c.namespace)))
			if c.wantRule == "" {
				require.NoError(t, err)
				assert.Equal(t, env.d.Store.PublishedTree(testHex), env.mounter.mounted[target])
				return
			}
			require.Error(t, err)
			assert.Equal(t, codes.PermissionDenied, status.Code(err))
			assert.Contains(t, err.Error(), c.wantRule)
			assert.Empty(t, env.mounter.mounted)
		})
	}
}

func TestNodePublishStateContentClassIsolation(t *testing.T) {
	cases := []struct {
		name     string
		objs     []ctrlcli.Object
		attrs    map[string]string
		marker   string
		wantRule string
	}{
		{
			name:     "state artifact mount refuses a published Kernel tree",
			objs:     []ctrlcli.Object{testStateArtifact("team-a", "qwen-gen-1-state", "uid-s1", testDigest, true)},
			attrs:    stateHints("qwen-gen-1-state", "uid-s1", testDigest),
			marker:   store.MarkerKindKernel,
			wantRule: ruleStateClassMismatch,
		},
		{
			name:     "state artifact mount refuses a published Model tree",
			objs:     []ctrlcli.Object{testStateArtifact("team-a", "qwen-gen-1-state", "uid-s1", testDigest, true)},
			attrs:    stateHints("qwen-gen-1-state", "uid-s1", testDigest),
			marker:   store.MarkerKindModel,
			wantRule: ruleStateClassMismatch,
		},
		{
			name:     "kernel artifact mount refuses a published ForgeState tree",
			objs:     []ctrlcli.Object{testKernelArtifact("team-a", "qwen-gen-1", "uid-k1", testDigest, true, false)},
			attrs:    kernelHints("qwen-gen-1", "uid-k1", testDigest),
			marker:   store.MarkerKindForgeState,
			wantRule: ruleKernelClassMismatch,
		},
		{
			name:   "model artifact mount refuses a published ForgeState tree",
			objs:   []ctrlcli.Object{testArtifact("team-a", "qwen-expected", "uid-exp", testDigest, true)},
			attrs:  hints("qwen-expected", "uid-exp", testDigest),
			marker: store.MarkerKindForgeState, wantRule: ruleModelClassMismatch,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := newTestEnv(t, c.objs...)
			env.publishWithKind(t, testHex, c.marker)
			target := env.target("uid-p")

			_, err := env.d.NodePublishVolume(context.Background(),
				publishRequest(target, kubeletVolumeContext(c.attrs, "team-a")))
			require.Error(t, err)
			assert.Equal(t, codes.PermissionDenied, status.Code(err))
			assert.Contains(t, err.Error(), c.wantRule)
			assert.Empty(t, env.mounter.mounted)

			_, found, rerr := env.d.Store.ReadRef("csi-vol-1")
			require.NoError(t, rerr)
			assert.False(t, found, "denied cross-class mount must drop its claimed reference")
		})
	}
}

func TestNodePublishForwardsTheTypedStateSource(t *testing.T) {
	env := newTestEnv(t, testStateArtifact("team-a", "qwen-gen-1-state", "uid-s1", testDigest, true))
	env.materializer.progress = Progress{Published: true}
	env.materializer.publish = func(hex string) { env.publishWithKind(t, hex, store.MarkerKindForgeState) }

	target := env.target("uid-1")
	_, err := env.d.NodePublishVolume(context.Background(),
		publishRequest(target, kubeletVolumeContext(stateHints("qwen-gen-1-state", "uid-s1", testDigest), "team-a")))
	require.NoError(t, err)
	require.Len(t, env.materializer.requests, 1)
	assert.Equal(t, Source{
		Kind:        store.MarkerKindForgeState,
		ArtifactUID: "uid-s1",
		PeersOnly:   true,
	}, env.materializer.requests[0].Source)
}

func TestNodePublishKnowledgePackHubModelArtifactAuthorization(t *testing.T) {
	modelScopeArtifact := func(namespace, name, uid, digest string, resolved bool) *workercore.ModelArtifact {
		condStatus := meta.ConditionTrue
		if !resolved {
			condStatus = meta.ConditionFalse
		}
		return &workercore.ModelArtifact{
			ObjectMeta: meta.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID(uid)},
			Spec: workercore.ModelArtifactSpec{
				Source: workercore.ModelArtifactSource{
					ModelScope: &workercore.ModelArtifactHubSource{
						Repository: "org/kb-pack",
						Revision:   "master",
					},
				},
			},
			Status: workercore.ModelArtifactStatus{
				Resolved:   &workercore.ModelArtifactResolved{ManifestDigest: digest},
				Conditions: []gpustack.Condition{{Type: "Resolved", Status: condStatus}},
			},
		}
	}
	imageModelArtifact := func(namespace, name, uid, digest string) *workercore.ModelArtifact {
		return &workercore.ModelArtifact{
			ObjectMeta: meta.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID(uid)},
			Spec: workercore.ModelArtifactSpec{
				Source: workercore.ModelArtifactSource{
					Image: &workercore.ModelArtifactImageSource{
						Reference: "registry.example.com/kb/pack@" + digest,
					},
				},
			},
			Status: workercore.ModelArtifactStatus{
				Resolved:   &workercore.ModelArtifactResolved{ManifestDigest: digest},
				Conditions: []gpustack.Condition{{Type: "Resolved", Status: meta.ConditionTrue}},
			},
		}
	}

	cases := []struct {
		name      string
		objs      []ctrlcli.Object
		attrs     map[string]string
		namespace string
		wantRule  string
	}{
		{
			name:      "resolved HuggingFace ModelArtifact in same namespace mounts cleanly",
			objs:      []ctrlcli.Object{testArtifact("team-a", "hopper-kb", "uid-kb1", testDigest, true)},
			attrs:     hints("hopper-kb", "uid-kb1", testDigest),
			namespace: "team-a",
		},
		{
			name:      "resolved ModelScope ModelArtifact in same namespace mounts cleanly",
			objs:      []ctrlcli.Object{modelScopeArtifact("team-a", "ms-kb", "uid-kb2", testDigest, true)},
			attrs:     hints("ms-kb", "uid-kb2", testDigest),
			namespace: "team-a",
		},
		{
			name:      "cross-namespace ModelArtifact is denied",
			objs:      []ctrlcli.Object{testArtifact("team-a", "hopper-kb", "uid-kb1", testDigest, true)},
			attrs:     hints("hopper-kb", "uid-kb1", testDigest),
			namespace: "team-b",
			wantRule:  ruleArtifactMissing,
		},
		{
			name:      "mismatched UID is denied",
			objs:      []ctrlcli.Object{testArtifact("team-a", "hopper-kb", "uid-new", testDigest, true)},
			attrs:     hints("hopper-kb", "uid-old", testDigest),
			namespace: "team-a",
			wantRule:  ruleUIDMismatch,
		},
		{
			name:      "non-hub Image ModelArtifact is denied on CSI mount",
			objs:      []ctrlcli.Object{imageModelArtifact("team-a", "img-kb", "uid-img", testDigest)},
			attrs:     hints("img-kb", "uid-img", testDigest),
			namespace: "team-a",
			wantRule:  ruleNotHub,
		},
		{
			name:      "unresolved hub ModelArtifact is denied",
			objs:      []ctrlcli.Object{testArtifact("team-a", "hopper-kb", "uid-kb1", testDigest, false)},
			attrs:     hints("hopper-kb", "uid-kb1", testDigest),
			namespace: "team-a",
			wantRule:  ruleNotResolved,
		},
		{
			name:      "mismatched ManifestDigest is denied",
			objs:      []ctrlcli.Object{testArtifact("team-a", "hopper-kb", "uid-kb1", "sha256:"+otherHex, true)},
			attrs:     hints("hopper-kb", "uid-kb1", testDigest),
			namespace: "team-a",
			wantRule:  ruleDigestMismatch,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := newTestEnv(t, c.objs...)
			env.publishWithKind(t, testHex, store.MarkerKindModel)
			target := env.target("uid-sandbox")

			_, err := env.d.NodePublishVolume(context.Background(),
				publishRequest(target, kubeletVolumeContext(c.attrs, c.namespace)))
			if c.wantRule == "" {
				require.NoError(t, err)
				assert.Equal(t, env.d.Store.PublishedTree(testHex), env.mounter.mounted[target])
				return
			}
			require.Error(t, err)
			assert.Equal(t, codes.PermissionDenied, status.Code(err))
			assert.Contains(t, err.Error(), c.wantRule)
			assert.Empty(t, env.mounter.mounted)
		})
	}
}
