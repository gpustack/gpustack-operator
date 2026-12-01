package registryexport

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/base64"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelartifact"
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

func TestUploadBlobPatchesWithTheBlobsKnownLength(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, false)
	res := env.attempt(t, context.Background(), env.rec)
	require.Nil(t, res.AttemptError, "%v", res.AttemptError)

	// A blob's size is on record before it is streamed, so each PATCH carries it as
	// Content-Length instead of chunking a body of unknown length.
	_, body, ok := env.double.manifestByTag(store.HexOf(env.rec.Digest))
	require.True(t, ok)
	var mfst manifest
	require.NoError(t, stdjson.Unmarshal(body, &mfst))
	env.double.mu.Lock()
	lengths := append([]int64(nil), env.double.patchLengths...)
	chunked := env.double.chunkedPatches
	env.double.mu.Unlock()
	require.Len(t, lengths, 2, "the layer and the config are each patched once")
	assert.Equal(t, mfst.Layers[0].Size, lengths[0])
	assert.Equal(t, mfst.Config.Size, lengths[1])
	assert.Zero(t, chunked, "a PATCH that names its length is not chunked")
}

func TestManifestRequestsOfferBothMediaTypes(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, false)
	first := env.attempt(t, context.Background(), env.rec)
	require.Nil(t, first.AttemptError, "%v", first.AttemptError)

	// A retry that reconciles by digest asks for the manifest with a HEAD: both it and the put
	// that stored the manifest offer the OCI media type this client pushes and the Docker
	// schema 2 one, the way a registry that only stores the second expects.
	rec := env.rec
	rec.ImageDigest = first.ImageDigest
	second := env.attempt(t, context.Background(), rec)
	require.Nil(t, second.AttemptError, "%v", second.AttemptError)

	env.double.mu.Lock()
	accepts := append([]string(nil), env.double.manifestAccepts...)
	env.double.mu.Unlock()
	require.Len(t, accepts, 2, "one manifest put and one manifest head")
	for _, accept := range accepts {
		assert.Equal(t, manifestAccept, accept)
	}
}

func TestPusherWaitsOutADigestTheRegistryRefusesOnTheClosingPut(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, false)
	// The registry refuses the digest of the bytes it received, whatever they hash to.
	env.double.digestRefused.Store(true)

	res := env.attempt(t, context.Background(), env.rec)
	require.NotNil(t, res.AttemptError)
	assert.False(t, res.Pushed)
	assert.Equal(t, ReasonSourceUnavailable, res.AttemptError.Reason)
	assert.False(t, res.AttemptError.Terminal, "the next attempt re-hashes the tree and pushes it again")
}

func TestPusherRefusesAManifestDigestTheRegistryMisreports(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, false)
	wrong := "sha256:" + hexOf('z')
	env.double.mu.Lock()
	env.double.manifestDigestWrong = wrong
	env.double.mu.Unlock()

	res := env.attempt(t, context.Background(), env.rec)
	require.NotNil(t, res.AttemptError)
	assert.False(t, res.Pushed, "a digest the bytes do not address is not recorded as pushed")
	assert.Equal(t, ReasonInvalidRequest, res.AttemptError.Reason)
	assert.True(t, res.AttemptError.Terminal)
	assert.Contains(t, res.AttemptError.Err.Error(), wrong, "the digest the registry answered")
	assert.Contains(t, res.AttemptError.Err.Error(), res.ImageDigest, "the manifest's own digest")
}

func TestPusherRecordsTheManifestsOwnDigestWhenTheRegistryIsSilent(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, false)
	env.double.mu.Lock()
	env.double.manifestDigestOmitted = true
	env.double.mu.Unlock()

	res := env.attempt(t, context.Background(), env.rec)
	require.Nil(t, res.AttemptError, "%v", res.AttemptError)
	assert.True(t, res.Pushed)
	digest, body, ok := env.double.manifestByTag(store.HexOf(env.rec.Digest))
	require.True(t, ok)
	assert.Equal(t, blobDigest(body), digest)
	assert.Equal(t, digest, res.ImageDigest, "an absent header falls back to the manifest's own digest")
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
		{
			// The tree under published/ is read-only, so a digest the registry refuses on the
			// PUT that closes a blob is waited out, not read as the request's shape.
			err:        opError("close the blob upload", &httpError{Status: http.StatusBadRequest, Code: codeDigestInvalid}),
			wantReason: ReasonSourceUnavailable, wantTerminal: false,
		},
		{
			err:        opError("send the blob", &httpError{Status: http.StatusBadRequest, Code: codeDigestInvalid}),
			wantReason: ReasonInvalidRequest, wantTerminal: true,
		},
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

// TestPushRequestTimeoutScalesWithTheBody pins the per-request deadline: a fixed base plus one
// second per MiB of body, so a slow uplink is never cut off mid-upload.
func TestPushRequestTimeoutScalesWithTheBody(t *testing.T) {
	cases := []struct {
		name string
		size int64
		want time.Duration
	}{
		{name: "no body", size: 0, want: modelartifact.DefaultRequestTimeout},
		{name: "under a MiB", size: 1<<20 - 1, want: modelartifact.DefaultRequestTimeout},
		{name: "a 512 MiB layer", size: 512 << 20, want: modelartifact.DefaultRequestTimeout + 512*time.Second},
		{name: "a 1 GiB layer", size: 1 << 30, want: modelartifact.DefaultRequestTimeout + 1024*time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, pushRequestTimeout(tc.size))
		})
	}
}

// TestFetchTokenSendsTheCredentialOnlyToTheRegistrysOwnHost pins where the credential may
// travel: to the configured endpoint's host over https, and nowhere a challenge names otherwise.
func TestFetchTokenSendsTheCredentialOnlyToTheRegistrysOwnHost(t *testing.T) {
	cases := []struct {
		name    string
		realm   string
		wantMsg string
	}{
		{
			name:  "another host",
			realm: "https://idp.example/token",
			// The refusal names the topology the profile cannot take, not a credential it
			// refused: the registry authenticates somewhere else.
			wantMsg: `the registry on "registry.example:8443" authenticates on the separate host "idp.example", which this profile does not support`,
		},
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
			if c.wantMsg != "" {
				assert.Contains(t, err.Error(), c.wantMsg)
			}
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

func TestPusherReplaysTheManifestBodyWhenAChallengeAnswersItsPut(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, false)
	// The registry takes basic auth for the blobs and challenges the first manifest put into a
	// handshake: the repeated put must carry the manifest, not the body the first put consumed.
	env.double.manifestChallenges.Store(1)

	res := env.attempt(t, context.Background(), env.rec)
	require.Nil(t, res.AttemptError, "%v", res.AttemptError)
	assert.True(t, res.Pushed)

	env.double.mu.Lock()
	puts := append([][]byte(nil), env.double.manifestPuts...)
	env.double.mu.Unlock()
	require.Len(t, puts, 2, "the challenged put is repeated with the token")
	assert.NotEmpty(t, puts[0])
	assert.Equal(t, puts[0], puts[1], "the repeated put carries the same manifest bytes as the first")
	assert.Equal(t, int32(1), env.double.tokenHits.Load(), "the challenge was answered with one handshake")
}

func TestSendDoesNotRepeatABodyItCannotReplay(t *testing.T) {
	var sent atomic.Int32
	challenge := `Bearer realm="https://registry.example:8443/token",service="registry.example:8443",scope="repository:gpustack/x:pull,push"`
	httpClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sent.Add(1)
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{"Www-Authenticate": []string{challenge}},
			Body:       io.NopCloser(bytes.NewReader([]byte(`{"errors":[{"code":"UNAUTHORIZED"}]}`))),
			Request:    r,
		}, nil
	})}
	cl := newClient(httpClient, "registry.example:8443", "gpustack/x", testUser, testPassword)
	u := cl.apiURL("manifests/latest")
	// A stream the client cannot rewind, the shape of a layer read from disk.
	body := struct{ io.Reader }{strings.NewReader("manifest bytes")}

	_, err := cl.send(context.Background(), http.MethodPut, u, body, MediaTypeManifest, "", -1, nil)
	require.Error(t, err)
	var he *httpError
	require.True(t, errors.As(err, &he), "%v", err)
	assert.Equal(t, http.StatusUnauthorized, he.Status, "a stream that was sent once is not sent again")
	assert.Equal(t, int32(1), sent.Load(), "the body is not offered twice")
	assert.Empty(t, cl.token, "no handshake answers a request that cannot be repeated")
}

func TestUploadBlobClosesTheResponseWhenTheLocationDoesNotParse(t *testing.T) {
	cases := []struct {
		name     string
		location func(r *http.Request) string
		wantOp   string
	}{
		{
			name: "the upload the POST opens",
			location: func(*http.Request) string {
				return "://not-a-location"
			},
			wantOp: "open the blob upload",
		},
		{
			name: "the upload the PATCH continues",
			location: func(r *http.Request) string {
				if r.Method == http.MethodPost {
					return "/v2/gpustack/x/blobs/uploads/u1"
				}
				return "://not-a-location"
			},
			wantOp: "send the blob",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", tc.location(r))
				w.WriteHeader(http.StatusAccepted)
				// A body, so closing the response is what frees the connection for reuse.
				_, _ = w.Write([]byte(`{"errors":[{"code":"UNSUPPORTED"}]}`))
			}))
			srv.StartTLS()
			t.Cleanup(srv.Close)

			var got, reused atomic.Int32
			httpClient := &http.Client{Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			}}
			cl := newClient(httpClient, srv.Listener.Addr().String(), "gpustack/x", "", "")
			ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
				GotConn: func(info httptrace.GotConnInfo) {
					got.Add(1)
					if info.Reused {
						reused.Add(1)
					}
				},
			})

			err := cl.uploadBlob(ctx, Descriptor{Digest: "sha256:" + strings.Repeat("a", 64)}, strings.NewReader("blob"), nil)
			require.Error(t, err)
			var oe *operationError
			require.True(t, errors.As(err, &oe), "%v", err)
			assert.Equal(t, tc.wantOp, oe.op)

			// The answer the client could not use is closed, so its connection is free for the
			// next request instead of left dangling until the process ends.
			resp, err := cl.send(ctx, http.MethodHead, cl.apiURL("manifests/latest"), nil, "", "", -1, nil)
			require.NoError(t, err)
			require.NoError(t, discard(resp))
			assert.GreaterOrEqual(t, got.Load(), int32(2))
			assert.GreaterOrEqual(t, reused.Load(), int32(1), "the closed connection is reused, not leaked")
		})
	}
}

func TestPusherRefusesAnAnswerThatPointsAtPlainHTTP(t *testing.T) {
	// A decoy on plain http answers whatever reaches it and records every Authorization it saw.
	newDecoy := func(t *testing.T) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
		t.Helper()
		var hits, authed atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.Header.Get("Authorization") != "" {
				authed.Add(1)
			}
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)
		return srv, &hits, &authed
	}
	// A registry that answers the first upload request by pointing at the decoy: once as a
	// redirect to follow, once as an upload location to use.
	newRedirecting := func(t *testing.T, status int, location string) *httptest.Server {
		t.Helper()
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", location)
			w.WriteHeader(status)
		}))
		srv.StartTLS()
		t.Cleanup(srv.Close)
		return srv
	}
	cases := []struct {
		name   string
		status int
	}{
		{name: "a redirect to plain http on the registry's host", status: http.StatusFound},
		{name: "an upload location on plain http", status: http.StatusAccepted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newPusherEnv(t, testUser+":"+testPassword, false)
			decoy, hits, authed := newDecoy(t)
			registry := newRedirecting(t, tc.status, decoy.URL+"/v2/gpustack/x/blobs/uploads/u1")

			nms := &workercore.NodeModelStore{}
			require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: "node-1"}, nms))
			nms.Spec.RegistryExport.Profiles[0].Endpoint = registry.URL
			require.NoError(t, env.cli.Update(context.Background(), nms))
			cm := &core.ConfigMap{}
			require.NoError(t, env.cli.Get(context.Background(),
				ctrlcli.ObjectKey{Namespace: "gpustack-system", Name: "registry-ca"}, cm))
			cm.Data["ca.crt"] = string(pemEncode(t, registry.TLS.Certificates[0].Certificate[0]))
			require.NoError(t, env.cli.Update(context.Background(), cm))

			res := env.attempt(t, context.Background(), env.rec)
			require.NotNil(t, res.AttemptError, "the export refuses to follow the answer")
			assert.False(t, res.Pushed)
			assert.Equal(t, ReasonAccessDenied, res.AttemptError.Reason)
			assert.True(t, res.AttemptError.Terminal, "a registry that points at plain http is one to fix, not to wait out")
			assert.Contains(t, res.AttemptError.Err.Error(), "RedirectInsecure")
			assert.Equal(t, int32(0), hits.Load(), "nothing is sent to the plain http endpoint")
			assert.Equal(t, int32(0), authed.Load(), "the credential never travels in the clear")
		})
	}
}

func TestPusherFollowsHTTPSRedirectsSafely(t *testing.T) {
	// trust both the registry and the offload host
	pointEnvAt := func(t *testing.T, env *pusherEnv, endpoint string, cas ...string) {
		t.Helper()
		nms := &workercore.NodeModelStore{}
		require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: "node-1"}, nms))
		nms.Spec.RegistryExport.Profiles[0].Endpoint = endpoint
		require.NoError(t, env.cli.Update(context.Background(), nms))
		cm := &core.ConfigMap{}
		require.NoError(t, env.cli.Get(context.Background(),
			ctrlcli.ObjectKey{Namespace: "gpustack-system", Name: "registry-ca"}, cm))
		cm.Data["ca.crt"] = strings.Join(cas, "")
		require.NoError(t, env.cli.Update(context.Background(), cm))
	}

	t.Run("a 307 to the registry's own https endpoint keeps the credential", func(t *testing.T) {
		env := newPusherEnv(t, testUser+":"+testPassword, false)
		env.double.mu.Lock()
		env.double.manifestRedirect = env.double.URL + "/v2/" + env.rec.Repository + "/manifests/" + store.HexOf(env.rec.Digest)
		env.double.mu.Unlock()

		res := env.attempt(t, context.Background(), env.rec)
		require.Nil(t, res.AttemptError, "%v", res.AttemptError)
		assert.True(t, res.Pushed)

		env.double.mu.Lock()
		auths := append([]string(nil), env.double.manifestAuths...)
		env.double.mu.Unlock()
		require.Len(t, auths, 2, "the redirected manifest put is repeated to the same host")
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte(testUser+":"+testPassword))
		assert.Equal(t, []string{want, want}, auths, "the same-host redirect keeps the credential on both puts")
	})

	t.Run("a 307 to another https host sends no credential and keeps its query", func(t *testing.T) {
		env := newPusherEnv(t, testUser+":"+testPassword, false)
		var hits, authed atomic.Int32
		var query atomic.Value
		foreign := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.Header.Get("Authorization") != "" {
				authed.Add(1)
			}
			query.Store(r.URL.Query().Get("sig"))
			w.WriteHeader(http.StatusCreated)
		}))
		foreign.StartTLS()
		t.Cleanup(foreign.Close)
		pointEnvAt(t, env, env.double.URL,
			string(pemEncode(t, env.double.TLS.Certificates[0].Certificate[0])),
			string(pemEncode(t, foreign.TLS.Certificates[0].Certificate[0])))
		env.double.mu.Lock()
		env.double.manifestRedirect = foreign.URL + "/v2/" + env.rec.Repository + "/manifests/offloaded?sig=presigned-token"
		env.double.mu.Unlock()

		res := env.attempt(t, context.Background(), env.rec)
		require.Nil(t, res.AttemptError, "%v", res.AttemptError)
		assert.True(t, res.Pushed)
		assert.Equal(t, int32(1), hits.Load(), "the offloaded manifest put is followed")
		assert.Equal(t, int32(0), authed.Load(), "the credential never reaches another host")
		assert.Equal(t, "presigned-token", query.Load(), "the pre-signed query is preserved")
	})

	t.Run("a chain of six redirects is refused past five", func(t *testing.T) {
		env := newPusherEnv(t, testUser+":"+testPassword, false)
		var hops atomic.Int32
		registry := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hops.Add(1)
			w.Header().Set("Location", fmt.Sprintf("%s/v2/hop/%d", "https://"+r.Host, n))
			w.WriteHeader(http.StatusTemporaryRedirect)
		}))
		registry.StartTLS()
		t.Cleanup(registry.Close)
		pointEnvAt(t, env, registry.URL, string(pemEncode(t, registry.TLS.Certificates[0].Certificate[0])))

		res := env.attempt(t, context.Background(), env.rec)
		require.NotNil(t, res.AttemptError, "a chain that never lands is not followed forever")
		assert.False(t, res.Pushed)
		assert.Equal(t, ReasonRegistryUnavailable, res.AttemptError.Reason)
		assert.False(t, res.AttemptError.Terminal, "the cap reads as an outage, retried on the next attempt")
		assert.Contains(t, res.AttemptError.Err.Error(), "past five redirects")
		assert.Equal(t, int32(6), hops.Load(), "the original request and five follows, and no more")
	})

	t.Run("a 307 under the streamed layer replays the bytes", func(t *testing.T) {
		env := newPusherEnv(t, testUser+":"+testPassword, false)
		env.double.uploadRedirect.Store(1)

		res := env.attempt(t, context.Background(), env.rec)
		require.Nil(t, res.AttemptError, "%v", res.AttemptError)
		assert.True(t, res.Pushed, "the registry's digest check on the closed upload saw the replayed bytes")

		patches := env.double.countRequests(http.MethodPatch, "/v2/"+env.rec.Repository+"/blobs/uploads/upload-1")
		assert.Equal(t, 2, patches, "the layer is patched once into the redirect and once into its location")
	})
}

func TestLocationFollowsOnlyHTTPS(t *testing.T) {
	cl := newClient(nil, "registry.example:8443", "gpustack/x", "", "")
	resp := func(loc string) *http.Response {
		return &http.Response{Header: http.Header{"Location": []string{loc}}}
	}

	ref, err := cl.location(resp("https://object.example/v2/x/blobs/uploads/u?sig=1"))
	require.NoError(t, err)
	assert.Equal(t, "https://object.example/v2/x/blobs/uploads/u?sig=1", ref.String(),
		"a foreign https location is an object store the registry named")

	ref, err = cl.location(resp("/v2/gpustack/x/blobs/uploads/u"))
	require.NoError(t, err)
	assert.Equal(t, "https://registry.example:8443/v2/gpustack/x/blobs/uploads/u", ref.String(),
		"a relative location resolves against the registry")

	_, err = cl.location(resp("http://registry.example:8443/v2/x"))
	assert.ErrorIs(t, err, errRedirectInsecure)
}
