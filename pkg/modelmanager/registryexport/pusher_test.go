package registryexport

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
)

func TestPusherPushesTheImage(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, false)

	res := env.attempt(t, context.Background(), env.rec)
	require.Nil(t, res.AttemptError, "%v", res.AttemptError)
	assert.True(t, res.Pushed)

	// The manifest is held by tag, the tree's digest hex, and by its own digest.
	digest, body, ok := env.double.manifestByTag(store.HexOf(env.rec.Digest))
	require.True(t, ok, "the manifest is tagged with the tree's digest hex")
	assert.Equal(t, res.ImageDigest, digest)
	assert.Equal(t, blobDigest(body), digest)

	// The image digest was announced before the first byte left the node.
	require.Len(t, env.onDigest, 1)
	assert.Equal(t, digest, env.onDigest[0])
	assert.Empty(t, env.requestsWhenDigested, "nothing reached the registry before the digest was on record")

	// Both blobs were uploaded and verified by digest; the registry asked for the credential.
	assert.Equal(t, 1, env.double.countRequests(http.MethodPut, "/v2/"+env.rec.Repository+"/manifests/"))
	assert.Equal(t, 2, env.double.countRequests(http.MethodPost, "/v2/"+env.rec.Repository+"/blobs/uploads/"))
	var held map[string][]byte
	env.double.mu.Lock()
	held = map[string][]byte{}
	for d, b := range env.double.blobs {
		held[d] = b
	}
	env.double.mu.Unlock()
	require.Len(t, held, 2)
	var mfst manifest
	require.NoError(t, stdjson.Unmarshal(body, &mfst))
	require.Len(t, mfst.Layers, 1)
	assert.Equal(t, mfst.Layers[0].Digest, blobDigest(held[mfst.Layers[0].Digest]))
	assert.Equal(t, mfst.Config.Digest, blobDigest(held[mfst.Config.Digest]))
	assert.Equal(t, env.rec.Digest, mfst.Annotations[AnnotationManifestDigest])
	assert.Equal(t, store.MarkerKindForgeState, mfst.Annotations[AnnotationManifestKind])
	assert.Equal(t, "qwen-decode-forger", mfst.Annotations[AnnotationForger])
	assert.Equal(t, "decode", mfst.Annotations[AnnotationRole])
	assert.Equal(t, "3", mfst.Annotations[AnnotationGeneration])
}

func TestPusherAuthenticatesWithABearerHandshake(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, true)
	env.double.mu.Lock()
	env.double.bearer = true
	env.double.mu.Unlock()

	res := env.attempt(t, context.Background(), env.rec)
	require.Nil(t, res.AttemptError, "%v", res.AttemptError)
	assert.True(t, res.Pushed)
	assert.Equal(t, int32(1), env.double.tokenHits.Load(), "one token served the whole push")
	_, _, ok := env.double.manifestByTag(store.HexOf(env.rec.Digest))
	assert.True(t, ok)
}

func TestPusherReconcilesByDigestBeforeARetry(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, false)

	// The first attempt's manifest put is stored but its response is dropped: the client cannot know.
	env.double.dropped.Store(1)
	first := env.attempt(t, context.Background(), env.rec)
	require.NotNil(t, first.AttemptError)
	assert.False(t, first.AttemptError.Terminal, "an uncertain outcome waits for a reconciliation")
	assert.Equal(t, ReasonRegistryUnavailable, first.AttemptError.Reason)
	assert.NotEmpty(t, first.ImageDigest, "the image digest was announced before the push")
	puts := env.double.countRequests(http.MethodPut, "/v2/"+env.rec.Repository+"/manifests/")
	require.Equal(t, 1, puts)

	// The retry asks for the manifest by digest first and finds it: no byte is pushed again.
	rec := env.rec
	rec.ImageDigest = first.ImageDigest
	second := env.attempt(t, context.Background(), rec)
	require.Nil(t, second.AttemptError, "%v", second.AttemptError)
	assert.True(t, second.Pushed)
	assert.Equal(t, first.ImageDigest, second.ImageDigest)
	assert.Equal(t, 1, env.double.countRequests(http.MethodHead, "/v2/"+env.rec.Repository+"/manifests/"+first.ImageDigest))
	assert.Equal(t, puts, env.double.countRequests(http.MethodPut, "/v2/"+env.rec.Repository+"/manifests/"),
		"a push that landed is not pushed again")
	assert.Equal(t, 2, env.double.countRequests(http.MethodPost, "/v2/"+env.rec.Repository+"/blobs/uploads/"),
		"and no blob is uploaded again")
}

func TestPusherFailures(t *testing.T) {
	cases := []struct {
		name         string
		wantReason   string
		wantTerminal bool
		arrange      func(t *testing.T, env *pusherEnv) Record
	}{
		{
			name: "a credential the registry refuses", wantReason: ReasonAccessDenied, wantTerminal: true,
			arrange: func(t *testing.T, env *pusherEnv) Record {
				env.double.mu.Lock()
				env.double.refuseCredential = true
				env.double.mu.Unlock()
				return env.rec
			},
		},
		{
			name: "a missing credential Secret", wantReason: ReasonAccessDenied, wantTerminal: true,
			arrange: func(t *testing.T, env *pusherEnv) Record {
				require.NoError(t, env.cli.Delete(context.Background(), &core.Secret{ObjectMeta: meta.ObjectMeta{Namespace: "gpustack-system", Name: "push-secret"}}))
				return env.rec
			},
		},
		{
			name: "an empty credential key", wantReason: ReasonAccessDenied, wantTerminal: true,
			arrange: func(t *testing.T, env *pusherEnv) Record {
				s := &core.Secret{}
				require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: "gpustack-system", Name: "push-secret"}, s))
				s.Data["password"] = []byte(":")
				require.NoError(t, env.cli.Update(context.Background(), s))
				return env.rec
			},
		},
		{
			name: "a credential that is not username:password", wantReason: ReasonInvalidRequest, wantTerminal: true,
			arrange: func(t *testing.T, env *pusherEnv) Record {
				s := &core.Secret{}
				require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: "gpustack-system", Name: "push-secret"}, s))
				s.Data["password"] = []byte("just-a-token")
				require.NoError(t, env.cli.Update(context.Background(), s))
				return env.rec
			},
		},
		{
			name: "a CA bundle ConfigMap without the key", wantReason: ReasonInvalidRequest, wantTerminal: true,
			arrange: func(t *testing.T, env *pusherEnv) Record {
				cm := &core.ConfigMap{}
				require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: "gpustack-system", Name: "registry-ca"}, cm))
				delete(cm.Data, "ca.crt")
				require.NoError(t, env.cli.Update(context.Background(), cm))
				return env.rec
			},
		},
		{
			name: "a missing CA bundle ConfigMap", wantReason: ReasonInvalidRequest, wantTerminal: true,
			arrange: func(t *testing.T, env *pusherEnv) Record {
				require.NoError(t, env.cli.Delete(context.Background(), &core.ConfigMap{ObjectMeta: meta.ObjectMeta{Namespace: "gpustack-system", Name: "registry-ca"}}))
				return env.rec
			},
		},
		{
			name: "a profile that is no longer on the node", wantReason: ReasonRegistryExportUnavailable, wantTerminal: true,
			arrange: func(t *testing.T, env *pusherEnv) Record {
				rec := env.rec
				rec.Profile = "gone"
				return rec
			},
		},
		{
			name: "a registry that refuses the repository", wantReason: ReasonInvalidRequest, wantTerminal: true,
			arrange: func(t *testing.T, env *pusherEnv) Record {
				env.double.mu.Lock()
				env.double.manifestStatus = http.StatusNotFound
				env.double.mu.Unlock()
				return env.rec
			},
		},
		{
			name: "a registry that is down", wantReason: ReasonRegistryUnavailable, wantTerminal: false,
			arrange: func(t *testing.T, env *pusherEnv) Record {
				env.double.mu.Lock()
				env.double.manifestStatus = http.StatusServiceUnavailable
				env.double.mu.Unlock()
				return env.rec
			},
		},
		{
			name: "a tree the node no longer holds", wantReason: ReasonSourceUnavailable, wantTerminal: true,
			arrange: func(t *testing.T, env *pusherEnv) Record {
				require.NoError(t, env.st.RemovePublished(store.HexOf(env.rec.Digest)))
				return env.rec
			},
		},
		{
			name: "an endpoint with a path", wantReason: ReasonInvalidRequest, wantTerminal: true,
			arrange: func(t *testing.T, env *pusherEnv) Record {
				nms := &workercore.NodeModelStore{}
				require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: "node-1"}, nms))
				nms.Spec.RegistryExport.Profiles[0].Endpoint += "/v2"
				require.NoError(t, env.cli.Update(context.Background(), nms))
				return env.rec
			},
		},
		{
			name: "an image digest that is not one", wantReason: ReasonInvalidRequest, wantTerminal: true,
			arrange: func(t *testing.T, env *pusherEnv) Record {
				rec := env.rec
				rec.ImageDigest = "sha256:short"
				return rec
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := newPusherEnv(t, testUser+":"+testPassword, false)
			rec := c.arrange(t, env)

			res := env.attempt(t, context.Background(), rec)
			require.NotNil(t, res.AttemptError)
			assert.False(t, res.Pushed)
			assert.Equal(t, c.wantReason, res.AttemptError.Reason)
			assert.Equal(t, c.wantTerminal, res.AttemptError.Terminal)
		})
	}
}

func TestPusherRefusesARegistryItsCABundleDoesNotName(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, false)
	// A second registry with a certificate the bundle does not carry, under the profile's name.
	other := newRegistryDoubleWithCert(t, testUser+":"+testPassword, false, ptr.To(selfSignedCert(t)))
	nms := &workercore.NodeModelStore{}
	require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: "node-1"}, nms))
	nms.Spec.RegistryExport.Profiles[0].Endpoint = other.URL
	require.NoError(t, env.cli.Update(context.Background(), nms))

	res := env.attempt(t, context.Background(), env.rec)
	require.NotNil(t, res.AttemptError, "verification is never turned off, so an untrusted certificate fails the push")
	assert.False(t, res.AttemptError.Terminal)
	var he *httpError
	assert.False(t, errors.As(res.AttemptError.Err, &he), "the failure is the TLS handshake, not an answer")
	assert.Equal(t, 0, len(other.requestLog()), "no request reached the untrusted registry")
}

func TestPusherStreamsThePublishedTreeBytes(t *testing.T) {
	env := newPusherEnv(t, "", false)
	res := env.attempt(t, context.Background(), env.rec)
	require.Nil(t, res.AttemptError, "%v", res.AttemptError)

	// The layer blob, once decompressed, holds the tree's files as the store holds them.
	_, body, ok := env.double.manifestByTag(store.HexOf(env.rec.Digest))
	require.True(t, ok)
	var mfst manifest
	require.NoError(t, stdjson.Unmarshal(body, &mfst))
	env.double.mu.Lock()
	layer := append([]byte(nil), env.double.blobs[mfst.Layers[0].Digest]...)
	env.double.mu.Unlock()
	require.NotEmpty(t, layer)
	names, err := untarNames(layer)
	require.NoError(t, err)
	assert.Equal(t, []string{"campaign/", "campaign/db.sqlite", "snapshot-manifest.json"}, names)
}

func TestClassifyFailures(t *testing.T) {
	cases := []struct {
		err          error
		manifest     bool
		wantReason   string
		wantTerminal bool
	}{
		{err: &httpError{Status: http.StatusUnauthorized}, wantReason: ReasonAccessDenied, wantTerminal: true},
		{err: &httpError{Status: http.StatusForbidden}, wantReason: ReasonAccessDenied, wantTerminal: true},
		{err: &httpError{Status: http.StatusBadRequest}, manifest: true, wantReason: ReasonInvalidRequest, wantTerminal: true},
		{err: &httpError{Status: http.StatusNotFound}, manifest: true, wantReason: ReasonInvalidRequest, wantTerminal: true},
		{err: &httpError{Status: http.StatusNotFound}, wantReason: ReasonRegistryUnavailable, wantTerminal: false},
		{err: &httpError{Status: http.StatusServiceUnavailable}, wantReason: ReasonRegistryUnavailable, wantTerminal: false},
		{err: opError("send the blob", &httpError{Status: http.StatusForbidden}), wantReason: ReasonAccessDenied, wantTerminal: true},
		{err: errors.New("dial tcp: connection refused"), wantReason: ReasonRegistryUnavailable, wantTerminal: false},
	}
	for _, c := range cases {
		f := classify(c.err, c.manifest)
		assert.Equal(t, c.wantReason, f.Reason, "%v", c.err)
		assert.Equal(t, c.wantTerminal, f.Terminal, "%v", c.err)
	}
}

// untarNames lists the entries of a gzip-compressed tar.
func untarNames(gz []byte) ([]string, error) {
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(zr)
	var names []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		names = append(names, hdr.Name)
	}

	return names, nil
}

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestFetchTokenSendsTheCredentialOnlyToTheRegistrysOwnHost pins where the credential may
// travel: to the configured endpoint's host over https, and nowhere a challenge names otherwise.
func TestFetchTokenSendsTheCredentialOnlyToTheRegistrysOwnHost(t *testing.T) {
	cases := []struct {
		name  string
		realm string
	}{
		{name: "another host", realm: "https://idp.example/token"},
		{name: "plain http on the registry's host", realm: "http://registry.example:8443/token"},
		{name: "userinfo in the realm", realm: "https://user:pw@registry.example:8443/token"},
		{name: "no realm at all", realm: ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sent := 0
			httpClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				sent++
				return nil, errors.New("nothing may be sent")
			})}
			cl := newClient(httpClient, "registry.example:8443", "gpustack/x", testUser, testPassword)

			err := cl.fetchToken(context.Background(),
				fmt.Sprintf(`Bearer realm=%q,service="registry.example:8443",scope="repository:gpustack/x:pull,push"`, c.realm))
			require.Error(t, err)
			assert.True(t, errors.Is(err, errCredentialRefused), "%v", err)
			assert.Equal(t, 0, sent, "nothing is sent to a realm the credential may not reach")
			assert.Empty(t, cl.token)

			failure := classify(err, false)
			assert.Equal(t, ReasonAccessDenied, failure.Reason)
			assert.True(t, failure.Terminal)
		})
	}
}

func TestPusherRefusesACredentialForAForeignRealm(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, true)
	var foreignHits atomic.Int32
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		foreignHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"stolen"}`))
	}))
	t.Cleanup(foreign.Close)
	env.double.mu.Lock()
	env.double.realmOverride = foreign.URL + "/token"
	env.double.mu.Unlock()

	res := env.attempt(t, context.Background(), env.rec)
	require.NotNil(t, res.AttemptError)
	assert.False(t, res.Pushed)
	assert.Equal(t, ReasonAccessDenied, res.AttemptError.Reason)
	assert.True(t, res.AttemptError.Terminal)
	assert.Equal(t, int32(0), foreignHits.Load(), "the credential never reaches a realm on another host")
	assert.Equal(t, int32(0), env.double.tokenHits.Load())
	_, _, held := env.double.manifestByTag(store.HexOf(env.rec.Digest))
	assert.False(t, held)
}

func TestPusherRereadsTheSecretOnceWhenTheTokenExpires(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, true)
	// The first token admits three requests and expires under the upload; the next one lives.
	env.double.mu.Lock()
	env.double.tokenTTLs = []int32{3, 1 << 20}
	env.double.mu.Unlock()

	res := env.attempt(t, context.Background(), env.rec)
	require.Nil(t, res.AttemptError, "%v", res.AttemptError)
	assert.True(t, res.Pushed)
	assert.Equal(t, int32(2), env.double.tokenHits.Load(), "one fresh handshake for the retried attempt")
	assert.Equal(t, int32(2), env.secretReads.Load(), "the Secret is read once more, and only once")
}

func TestPusherRetriesAnExpiredTokenOnlyOnce(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, true)
	// Every token expires under the upload: the retry ends the export, and nothing loops.
	env.double.mu.Lock()
	env.double.tokenTTLs = []int32{3}
	env.double.mu.Unlock()

	res := env.attempt(t, context.Background(), env.rec)
	require.NotNil(t, res.AttemptError)
	assert.Equal(t, ReasonAccessDenied, res.AttemptError.Reason)
	assert.True(t, res.AttemptError.Terminal)
	assert.Equal(t, int32(2), env.double.tokenHits.Load(), "exactly one more handshake")
	assert.Equal(t, int32(2), env.secretReads.Load())
	assert.Equal(t, 6, env.double.countRequests(http.MethodPost, "/v2/"+env.rec.Repository+"/blobs/uploads/"),
		"two attempts, three uploads each at most")
}
