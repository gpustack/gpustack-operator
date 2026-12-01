package registryexport

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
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

	// Both blobs were uploaded and verified by digest.
	assert.Equal(t, 1, env.double.countRequests(http.MethodPut, "/v2/"+env.rec.Repository+"/manifests/"))
	assert.Equal(t, 2, env.double.countRequests(http.MethodPost, "/v2/"+env.rec.Repository+"/blobs/uploads/"))
	env.double.mu.Lock()
	held := map[string][]byte{}
	for d, b := range env.double.blobs {
		held[d] = b
	}
	env.double.mu.Unlock()
	require.Len(t, held, 2)

	var mfst v1.Manifest
	require.NoError(t, stdjson.Unmarshal(body, &mfst))
	require.Len(t, mfst.Layers, 1)
	assert.Equal(t, mfst.Layers[0].Digest.String(), blobDigest(held[mfst.Layers[0].Digest.String()]))
	assert.Equal(t, mfst.Config.Digest.String(), blobDigest(held[mfst.Config.Digest.String()]))
	assert.Equal(t, env.rec.Digest, mfst.Annotations[AnnotationManifestDigest])
	assert.Equal(t, store.MarkerKindForgeState, mfst.Annotations[AnnotationManifestKind])
	assert.Equal(t, env.rec.Namespace, mfst.Annotations[AnnotationNamespace])
	assert.Equal(t, "qwen-decode-forger", mfst.Annotations[AnnotationForger])
	assert.Equal(t, "decode", mfst.Annotations[AnnotationRole])
	assert.Equal(t, "3", mfst.Annotations[AnnotationGeneration])
	assert.NotEmpty(t, mfst.Annotations[AnnotationImageCreated])
}

func TestPusherAuthenticatesWithABearerHandshake(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, true)

	res := env.attempt(t, context.Background(), env.rec)
	require.Nil(t, res.AttemptError, "%v", res.AttemptError)
	assert.True(t, res.Pushed)
	assert.Equal(t, int32(1), env.double.tokenHits.Load(), "one push-scoped token served the whole push")
	_, _, ok := env.double.manifestByTag(store.HexOf(env.rec.Digest))
	assert.True(t, ok)
}

func TestPusherStrictScopedBearerRetryUpgradesPullToPullPush(t *testing.T) {
	// Regression test: when rec.ImageDigest is already recorded from a previous attempt that
	// never reached the registry (HEAD returns 404), HEAD obtains a pull-only Bearer token and
	// Write obtains a pull,push Bearer token so strict registries never reject the push.
	env := newPusherEnv(t, testUser+":"+testPassword, true)
	rec := env.rec
	rec.ImageDigest = "sha256:" + hexOf('e')

	res := env.attempt(t, context.Background(), rec)
	require.Nil(t, res.AttemptError, "%v", res.AttemptError)
	assert.True(t, res.Pushed)
	assert.Equal(t, 1, env.double.countRequests(http.MethodHead, "/v2/"+env.rec.Repository+"/manifests/"+rec.ImageDigest))
	assert.Equal(t, 1, env.double.countRequests(http.MethodPut, "/v2/"+env.rec.Repository+"/manifests/"))
	assert.Equal(t, int32(2), env.double.tokenHits.Load(), "HEAD gets pull scope and Write gets pull,push scope")

	env.double.mu.Lock()
	scopes := append([][]string(nil), env.double.tokenScopes...)
	env.double.mu.Unlock()
	require.Len(t, scopes, 2)
	assert.Equal(t, []string{"repository:" + env.rec.Repository + ":pull"}, scopes[0])
	assert.Equal(t, []string{"repository:" + env.rec.Repository + ":push,pull"}, scopes[1])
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

func TestPusherTrimsCredentialNewlines(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, false)
	s := &core.Secret{}
	require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: "gpustack-system", Name: "push-secret"}, s))
	s.Data["password"] = []byte(testUser + ":" + testPassword + "\r\n")
	require.NoError(t, env.cli.Update(context.Background(), s))

	res := env.attempt(t, context.Background(), env.rec)
	require.Nil(t, res.AttemptError, "%v", res.AttemptError)
	assert.True(t, res.Pushed)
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
			name: "a registry that refuses the repository on manifest put", wantReason: ReasonInvalidRequest, wantTerminal: true,
			arrange: func(t *testing.T, env *pusherEnv) Record {
				env.double.mu.Lock()
				env.double.manifestStatus = http.StatusNotFound
				env.double.mu.Unlock()
				return env.rec
			},
		},
		{
			name: "a registry returning 404 NAME_UNKNOWN on POST blobs/uploads", wantReason: ReasonInvalidRequest, wantTerminal: true,
			arrange: func(t *testing.T, env *pusherEnv) Record {
				env.double.mu.Lock()
				env.double.uploadPostStatus = http.StatusNotFound
				env.double.uploadPostCode = "NAME_UNKNOWN"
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

func TestPusherNilCABundleUsesSystemPoolOnly(t *testing.T) {
	// With CABundleConfigMap nil, the client trusts the system root pool only and never skips
	// TLS verification, so a self-signed test registry still fails TLS verification.
	env := newPusherEnv(t, testUser+":"+testPassword, false)
	nms := &workercore.NodeModelStore{}
	require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: "node-1"}, nms))
	nms.Spec.RegistryExport.Profiles[0].CABundleConfigMap = nil
	require.NoError(t, env.cli.Update(context.Background(), nms))

	res := env.attempt(t, context.Background(), env.rec)
	require.NotNil(t, res.AttemptError)
	assert.Equal(t, ReasonRegistryUnavailable, res.AttemptError.Reason)
	assert.False(t, res.AttemptError.Terminal)
	assert.Contains(t, res.AttemptError.Err.Error(), "certificate")
	assert.Empty(t, env.double.requestLog())
}

func TestPusherRefusesARegistryItsCABundleDoesNotName(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, false)
	other := newRegistryDoubleWithCert(t, testUser+":"+testPassword, false, ptr.To(selfSignedCert(t)))
	nms := &workercore.NodeModelStore{}
	require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: "node-1"}, nms))
	nms.Spec.RegistryExport.Profiles[0].Endpoint = other.URL
	require.NoError(t, env.cli.Update(context.Background(), nms))

	res := env.attempt(t, context.Background(), env.rec)
	require.NotNil(t, res.AttemptError, "verification is never turned off, so an untrusted certificate fails the push")
	assert.False(t, res.AttemptError.Terminal)
	var te *transport.Error
	assert.False(t, errors.As(res.AttemptError.Err, &te), "the failure is the TLS handshake, not an answer")
	assert.Equal(t, 0, len(other.requestLog()), "no request reached the untrusted registry")
}

func TestPusherStreamsThePublishedTreeBytes(t *testing.T) {
	env := newPusherEnv(t, "", false)
	res := env.attempt(t, context.Background(), env.rec)
	require.Nil(t, res.AttemptError, "%v", res.AttemptError)

	_, body, ok := env.double.manifestByTag(store.HexOf(env.rec.Digest))
	require.True(t, ok)
	var mfst v1.Manifest
	require.NoError(t, stdjson.Unmarshal(body, &mfst))
	env.double.mu.Lock()
	layer := append([]byte(nil), env.double.blobs[mfst.Layers[0].Digest.String()]...)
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

	_, body, ok := env.double.manifestByTag(store.HexOf(env.rec.Digest))
	require.True(t, ok)
	var mfst v1.Manifest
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

func TestPusherWaitsOutADigestTheRegistryRefusesOnTheClosingPut(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, false)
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
	reqFor := func(method, path string) *http.Request {
		return &http.Request{Method: method, URL: &url.URL{Scheme: "https", Host: "registry.example", Path: path}}
	}
	cases := []struct {
		name         string
		err          error
		manifest     bool
		wantReason   string
		wantTerminal bool
	}{
		{name: "401 unauthorized", err: &transport.Error{StatusCode: http.StatusUnauthorized}, wantReason: ReasonAccessDenied, wantTerminal: true},
		{name: "403 forbidden", err: &transport.Error{StatusCode: http.StatusForbidden}, wantReason: ReasonAccessDenied, wantTerminal: true},
		{name: "400 bad request", err: &transport.Error{StatusCode: http.StatusBadRequest}, manifest: true, wantReason: ReasonInvalidRequest, wantTerminal: true},
		{name: "404 manifest put", err: &transport.Error{StatusCode: http.StatusNotFound, Request: reqFor(http.MethodPut, "/v2/r/manifests/t")}, wantReason: ReasonInvalidRequest, wantTerminal: true},
		{name: "404 POST blobs/uploads", err: &transport.Error{StatusCode: http.StatusNotFound, Request: reqFor(http.MethodPost, "/v2/r/blobs/uploads/")}, wantReason: ReasonInvalidRequest, wantTerminal: true},
		{name: "404 NAME_UNKNOWN", err: &transport.Error{StatusCode: http.StatusNotFound, Errors: []transport.Diagnostic{{Code: transport.NameUnknownErrorCode}}}, wantReason: ReasonInvalidRequest, wantTerminal: true},
		{name: "404 dropped upload session", err: &transport.Error{StatusCode: http.StatusNotFound, Request: reqFor(http.MethodPatch, "/v2/r/blobs/uploads/u1")}, wantReason: ReasonRegistryUnavailable, wantTerminal: false},
		{name: "503 unavailable", err: &transport.Error{StatusCode: http.StatusServiceUnavailable}, wantReason: ReasonRegistryUnavailable, wantTerminal: false},
		{
			name: "DIGEST_INVALID on blob close PUT",
			err: &transport.Error{
				StatusCode: http.StatusBadRequest,
				Request:    reqFor(http.MethodPut, "/v2/r/blobs/uploads/u1"),
				Errors:     []transport.Diagnostic{{Code: transport.DigestInvalidErrorCode}},
			},
			wantReason: ReasonSourceUnavailable, wantTerminal: false,
		},
		{
			name: "DIGEST_INVALID on PATCH",
			err: &transport.Error{
				StatusCode: http.StatusBadRequest,
				Request:    reqFor(http.MethodPatch, "/v2/r/blobs/uploads/u1"),
				Errors:     []transport.Diagnostic{{Code: transport.DigestInvalidErrorCode}},
			},
			wantReason: ReasonInvalidRequest, wantTerminal: true,
		},
		{name: "errRedirectInsecure", err: errRedirectInsecure, wantReason: ReasonAccessDenied, wantTerminal: true},
		{name: "errCredentialRefused", err: errCredentialRefused, wantReason: ReasonAccessDenied, wantTerminal: true},
		{name: "errForeignAuthChallenge", err: errForeignAuthChallenge, wantReason: ReasonRegistryUnavailable, wantTerminal: false},
		{name: "network dial error", err: errors.New("dial tcp: connection refused"), wantReason: ReasonRegistryUnavailable, wantTerminal: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := classify(c.err, c.manifest)
			assert.Equal(t, c.wantReason, f.Reason, "%v", c.err)
			assert.Equal(t, c.wantTerminal, f.Terminal, "%v", c.err)
		})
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

// TestPushRequestTimeoutScalesWithUncompressedAndCompressedSize verifies that high-compression
// trees still get a generous attempt timeout.
func TestPushRequestTimeoutScalesWithUncompressedAndCompressedSize(t *testing.T) {
	cases := []struct {
		name         string
		uncompressed int64
		compressed   int64
		want         time.Duration
	}{
		{name: "empty", uncompressed: 0, compressed: 0, want: modelartifact.DefaultRequestTimeout},
		{name: "under a MiB", uncompressed: 512 << 10, compressed: 256 << 10, want: modelartifact.DefaultRequestTimeout},
		{name: "1 GiB high-compression tree (10 MiB gz)", uncompressed: 1 << 30, compressed: 10 << 20, want: modelartifact.DefaultRequestTimeout + 1034*time.Second},
		{name: "512 MiB incompressible", uncompressed: 512 << 20, compressed: 512 << 20, want: modelartifact.DefaultRequestTimeout + 1024*time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, pushRequestTimeout(tc.uncompressed, tc.compressed))
		})
	}
}

func TestSameHTTPSHostNormalization(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"registry.example", "registry.example:443", true},
		{"REGISTRY.EXAMPLE:443", "registry.example", true},
		{"registry.example:8443", "registry.example", false},
		{"[::1]", "[::1]:443", true},
		{"[::1]:8443", "[::1]:443", false},
		{"127.0.0.1:5000", "127.0.0.1:5000", true},
		{"", "", false},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, sameHTTPSHost(c.a, c.b), "%q vs %q", c.a, c.b)
	}
}

func TestPolicyTransportCredentialScoping(t *testing.T) {
	cases := []struct {
		name             string
		rawURL           string
		allowedAuthHosts []string
		wantErr          error
		wantMsg          string
	}{
		{
			name:    "unlisted separate host refused with allowedAuthHosts hint",
			rawURL:  "https://idp.example/token",
			wantErr: errCredentialRefused,
			wantMsg: `allowedAuthHosts`,
		},
		{
			name:             "listed separate host allowed with case and :443 normalization",
			rawURL:           "https://IDP.EXAMPLE:443/token",
			allowedAuthHosts: []string{"idp.example"},
		},
		{
			name:    "plain http on registry host with auth refused",
			rawURL:  "http://registry.example:8443/token",
			wantErr: errCredentialRefused,
		},
		{
			name:    "userinfo in URL refused",
			rawURL:  "https://user:pw@registry.example:8443/token",
			wantErr: errCredentialRefused,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sent := 0
			base := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				sent++
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
			})
			pt := newPolicyTransport(base, "registry.example:8443", c.allowedAuthHosts, "")
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, c.rawURL, nil)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Basic dXNlcjpwdw==")

			resp, err := pt.RoundTrip(req)
			if c.wantErr != nil {
				require.Error(t, err)
				assert.ErrorIs(t, err, c.wantErr)
				if c.wantMsg != "" {
					assert.Contains(t, err.Error(), c.wantMsg)
				}
				assert.Equal(t, 0, sent, "nothing is sent when policy refuses")
				return
			}
			require.NoError(t, err)
			_ = resp.Body.Close()
			assert.Equal(t, 1, sent)
		})
	}
}

func TestPusherAllowedAuthHosts(t *testing.T) {
	t.Run("foreign bearer realm refused when unlisted in allowedAuthHosts", func(t *testing.T) {
		env := newPusherEnv(t, testUser+":"+testPassword, true)
		var foreignHits atomic.Int32
		foreign := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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
		assert.Contains(t, res.AttemptError.Err.Error(), "allowedAuthHosts")
		assert.Equal(t, int32(0), foreignHits.Load(), "the credential never reaches an unapproved realm host")
		assert.Equal(t, int32(0), env.double.tokenHits.Load())
		_, _, held := env.double.manifestByTag(store.HexOf(env.rec.Digest))
		assert.False(t, held)
	})

	t.Run("separate HTTPS token host succeeds when listed in allowedAuthHosts", func(t *testing.T) {
		env := newPusherEnv(t, testUser+":"+testPassword, true)
		var authHits atomic.Int32
		authSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHits.Add(1)
			env.double.serveToken(w, r)
		}))
		t.Cleanup(authSrv.Close)

		authHost := authSrv.Listener.Addr().String()
		nms := &workercore.NodeModelStore{}
		require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: "node-1"}, nms))
		nms.Spec.RegistryExport.Profiles[0].AllowedAuthHosts = []string{authHost}
		require.NoError(t, env.cli.Update(context.Background(), nms))

		cm := &core.ConfigMap{}
		require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: "gpustack-system", Name: "registry-ca"}, cm))
		cm.Data["ca.crt"] = env.double.pem(t) + string(pemEncode(t, authSrv.TLS.Certificates[0].Certificate[0]))
		require.NoError(t, env.cli.Update(context.Background(), cm))

		env.double.mu.Lock()
		env.double.realmOverride = authSrv.URL + "/token"
		env.double.mu.Unlock()

		res := env.attempt(t, context.Background(), env.rec)
		require.Nil(t, res.AttemptError, "%v", res.AttemptError)
		assert.True(t, res.Pushed)
		assert.Equal(t, int32(1), authHits.Load())
	})
}

func TestPusherRefreshesExpiredBearerTokenMidUpload(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, true)
	env.double.mu.Lock()
	env.double.tokenTTLs = []int32{3, 1 << 20}
	env.double.mu.Unlock()

	res := env.attempt(t, context.Background(), env.rec)
	require.Nil(t, res.AttemptError, "%v", res.AttemptError)
	assert.True(t, res.Pushed)
	assert.GreaterOrEqual(t, env.double.tokenHits.Load(), int32(2), "expired token refreshed transparently")
}

func TestPusherRereadsSecretOnceOnRotationAndStopsOnRepeatedFailure(t *testing.T) {
	t.Run("rotated Secret succeeds on the single retry", func(t *testing.T) {
		env := newPusherEnv(t, testUser+":new-rotated-secret", false)
		// First read returns the stale password; update Secret to the rotated password on the first read.
		s := &core.Secret{}
		require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: "gpustack-system", Name: "push-secret"}, s))
		s.Data["password"] = []byte(testUser + ":stale-password")
		require.NoError(t, env.cli.Update(context.Background(), s))
		env.secretReads.Store(0)

		// Intercept: before the second Secret read (retry), update the Secret to the rotated password.
		origReader := env.pusher.Reader
		counter := &atomic.Int32{}
		env.pusher.Reader = rotatingSecretReader{
			Reader: origReader,
			onRead: func(n int32) {
				if n == 2 {
					s.Data["password"] = []byte(testUser + ":new-rotated-secret")
					_ = env.cli.Update(context.Background(), s)
				}
			},
			counter: counter,
		}

		res := env.attempt(t, context.Background(), env.rec)
		require.Nil(t, res.AttemptError, "%v", res.AttemptError)
		assert.True(t, res.Pushed)
		assert.Equal(t, int32(2), counter.Load(), "Secret re-read once for rotation retry")
		assert.Equal(t, int32(2), env.secretReads.Load(), "Secret re-read once for rotation retry")
	})

	t.Run("persistently refused credential stops after one retry", func(t *testing.T) {
		env := newPusherEnv(t, testUser+":"+testPassword, true)
		env.double.mu.Lock()
		env.double.refuseCredential = true
		env.double.mu.Unlock()

		res := env.attempt(t, context.Background(), env.rec)
		require.NotNil(t, res.AttemptError)
		assert.Equal(t, ReasonAccessDenied, res.AttemptError.Reason)
		assert.True(t, res.AttemptError.Terminal)
		assert.Equal(t, int32(2), env.secretReads.Load(), "Secret read once initially and once on retry")
	})
}

type rotatingSecretReader struct {
	ctrlcli.Reader
	onRead  func(int32)
	counter *atomic.Int32
}

func (r rotatingSecretReader) Get(ctx context.Context, key ctrlcli.ObjectKey, obj ctrlcli.Object, opts ...ctrlcli.GetOption) error {
	if _, ok := obj.(*core.Secret); ok {
		r.onRead(r.counter.Add(1))
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func TestPusherReplaysTheManifestBodyWhenAChallengeAnswersItsPut(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, true)
	env.double.manifestChallenges.Store(1)

	res := env.attempt(t, context.Background(), env.rec)
	require.Nil(t, res.AttemptError, "%v", res.AttemptError)
	assert.True(t, res.Pushed)

	env.double.mu.Lock()
	puts := append([][]byte(nil), env.double.manifestPuts...)
	env.double.mu.Unlock()
	require.Len(t, puts, 2, "the challenged put is repeated with the refreshed token")
	assert.NotEmpty(t, puts[0])
	assert.Equal(t, puts[0], puts[1], "the repeated put carries the same manifest bytes as the first")
}

func TestPusherRefusesAnAnswerThatPointsAtPlainHTTP(t *testing.T) {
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
	newRedirecting := func(t *testing.T, status int, location string) *httptest.Server {
		t.Helper()
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/" {
				w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.Method == http.MethodHead && (strings.Contains(r.URL.Path, "/blobs/") || strings.Contains(r.URL.Path, "/manifests/")) {
				w.WriteHeader(http.StatusNotFound)
				return
			}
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
			registry := newRedirecting(t, tc.status, decoy.URL+"/v2/gpustack/x/blobs/uploads/u1?sig=secret-presign")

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
			assert.True(t, res.AttemptError.Terminal)
			assert.Contains(t, res.AttemptError.Err.Error(), "RedirectInsecure")
			assert.NotContains(t, res.AttemptError.Err.Error(), "secret-presign", "query params must be scrubbed from errors")
			assert.Equal(t, int32(0), hits.Load(), "nothing is sent to the plain http endpoint")
			assert.Equal(t, int32(0), authed.Load(), "the credential never travels in the clear")
		})
	}
}

func TestPusherFollowsHTTPSRedirectsSafely(t *testing.T) {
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

	t.Run("a 401 from another https host is an expired pre-sign, retried and scrubbed", func(t *testing.T) {
		env := newPusherEnv(t, testUser+":"+testPassword, false)
		var hits, authed atomic.Int32
		foreign := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.Header.Get("Authorization") != "" {
				authed.Add(1)
			}
			w.WriteHeader(http.StatusUnauthorized)
		}))
		foreign.StartTLS()
		t.Cleanup(foreign.Close)
		pointEnvAt(t, env, env.double.URL,
			string(pemEncode(t, env.double.TLS.Certificates[0].Certificate[0])),
			string(pemEncode(t, foreign.TLS.Certificates[0].Certificate[0])))
		env.double.mu.Lock()
		env.double.manifestRedirect = foreign.URL + "/v2/" + env.rec.Repository + "/manifests/offloaded?X-Amz-Signature=deadbeef"
		env.double.mu.Unlock()

		res := env.attempt(t, context.Background(), env.rec)
		require.NotNil(t, res.AttemptError, "the offloaded put was refused")
		assert.Equal(t, ReasonRegistryUnavailable, res.AttemptError.Reason)
		assert.False(t, res.AttemptError.Terminal, "an expired pre-signed URL is waited out, not a credential fault")
		assert.NotContains(t, res.AttemptError.Err.Error(), "deadbeef", "pre-signed signature must not leak in errors")
		assert.Equal(t, int32(1), hits.Load())
		assert.Equal(t, int32(0), authed.Load(), "the credential never reaches another host")
	})

	t.Run("a 403 from a foreign upload location is retried without re-reading credentials", func(t *testing.T) {
		env := newPusherEnv(t, testUser+":"+testPassword, false)
		var hits, authed atomic.Int32
		foreign := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.Header.Get("Authorization") != "" {
				authed.Add(1)
			}
			w.WriteHeader(http.StatusForbidden)
		}))
		foreign.StartTLS()
		t.Cleanup(foreign.Close)
		registry := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/" {
				w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.Method == http.MethodHead && (strings.Contains(r.URL.Path, "/blobs/") || strings.Contains(r.URL.Path, "/manifests/")) {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Location", foreign.URL+"/uploads/blob-1?sig=expired-secret")
			w.WriteHeader(http.StatusAccepted)
		}))
		registry.StartTLS()
		t.Cleanup(registry.Close)
		pointEnvAt(t, env, registry.URL,
			string(pemEncode(t, registry.TLS.Certificates[0].Certificate[0])),
			string(pemEncode(t, foreign.TLS.Certificates[0].Certificate[0])))

		res := env.attempt(t, context.Background(), env.rec)
		require.NotNil(t, res.AttemptError, "the foreign upload location refused the patch")
		assert.Equal(t, ReasonRegistryUnavailable, res.AttemptError.Reason)
		assert.False(t, res.AttemptError.Terminal, "an expired pre-signed upload location is waited out")
		assert.NotContains(t, res.AttemptError.Err.Error(), "expired-secret")
		assert.Equal(t, int32(1), hits.Load(), "attempt does not spend its credential-rotation retry on a foreign refusal")
		assert.Equal(t, int32(0), authed.Load(), "the credential never reaches another host")
		assert.Equal(t, int32(1), env.secretReads.Load())
	})

	t.Run("a chain of six redirects is refused past five", func(t *testing.T) {
		env := newPusherEnv(t, testUser+":"+testPassword, false)
		var hops atomic.Int32
		registry := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/" {
				w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.Method == http.MethodHead && strings.Contains(r.URL.Path, "/blobs/") {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			n := hops.Add(1)
			w.Header().Set("Location", fmt.Sprintf("%s/v2/hop/%d?sig=secret-hop", "https://"+r.Host, n))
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
		assert.NotContains(t, res.AttemptError.Err.Error(), "secret-hop", "query params must be scrubbed from redirect errors")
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

func TestPusherTempLayerStaysOutsideStorePartials(t *testing.T) {
	env := newPusherEnv(t, testUser+":"+testPassword, false)

	// Plant a stale temp file from a prior crash under exports/ to verify it gets swept.
	exportDir := filepath.Join(env.pusher.Store.Root(), "exports")
	require.NoError(t, os.MkdirAll(exportDir, 0o700))
	stale := filepath.Join(exportDir, ".registryexport-layer-stale.tar.gz")
	require.NoError(t, os.WriteFile(stale, []byte("stale"), 0o600))

	// Check Store.Partials() succeeds during onDigest (while the layer temp file is live on disk)
	// and after the push ends.
	var partialsErr error
	res := env.pusher.Attempt(context.Background(), &env.rec, func(string) error {
		_, partialsErr = env.pusher.Store.Partials()
		return nil
	})
	require.Nil(t, res.AttemptError, "%v", res.AttemptError)
	assert.True(t, res.Pushed)
	assert.NoError(t, partialsErr, "Store.Partials() must not fail with ENOTDIR during an export push")

	_, statErr := os.Stat(stale)
	assert.ErrorIs(t, statErr, os.ErrNotExist, "stale layer temp file should be swept")
	remaining, err := filepath.Glob(filepath.Join(exportDir, ".registryexport-layer-*.tar.gz"))
	require.NoError(t, err)
	assert.Empty(t, remaining, "active layer temp file is removed after push completes")
}
