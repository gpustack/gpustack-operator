package worker

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/client-go/rest"

	"gpustack.ai/gpustack/pkg/devicemanager"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes"
	"gpustack.ai/gpustack/pkg/manager"
	"gpustack.ai/gpustack/pkg/modelmanager/ingest"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/utils/httpx"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/worker/kuberess"
)

const integrationDefaultAPIAudience = "https://kubernetes.default.svc.cluster.local"

type integrationTokenEntry struct {
	user      authenticationv1.UserInfo
	audiences []string
}

// fakeNodeAuthAPIServer implements Kubernetes TokenReview, SubjectAccessReview, and
// ServiceAccount TokenRequest endpoints for end-to-end loopback HTTPS integration tests.
type fakeNodeAuthAPIServer struct {
	server *httptest.Server

	mu            sync.Mutex
	tokens        map[string]integrationTokenEntry
	allowedRules  map[string]map[string]bool
	mintCounter   int
	createTokReqs []authenticationv1.TokenRequestSpec
}

func newFakeNodeAuthAPIServer(t *testing.T) *fakeNodeAuthAPIServer {
	t.Helper()

	workerUser := fmt.Sprintf("system:serviceaccount:%s:%s", kuberess.SystemNamespaceName, _defaultWorkerServiceAccount)
	f := &fakeNodeAuthAPIServer{
		tokens: map[string]integrationTokenEntry{
			"metrics-default-token": {
				user: authenticationv1.UserInfo{
					Username: "system:serviceaccount:monitoring:prometheus",
					UID:      "uid-prom",
					Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:monitoring"},
				},
				audiences: []string{integrationDefaultAPIAudience},
			},
			"cluster-admin-api-token": {
				user: authenticationv1.UserInfo{
					Username: workerUser,
					UID:      "uid-worker-admin",
					Groups:   []string{"system:serviceaccounts", "system:masters"},
				},
				audiences: []string{integrationDefaultAPIAudience},
			},
			"dm-projected-v1": {
				user: authenticationv1.UserInfo{
					Username: workerUser,
					UID:      "uid-worker",
					Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + kuberess.SystemNamespaceName},
				},
				audiences: []string{devicemanager.SnapshotAudience},
			},
			"dm-projected-v2": {
				user: authenticationv1.UserInfo{
					Username: workerUser,
					UID:      "uid-worker",
					Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + kuberess.SystemNamespaceName},
				},
				audiences: []string{devicemanager.SnapshotAudience},
			},
			"ingest-projected-v1": {
				user: authenticationv1.UserInfo{
					Username: workerUser,
					UID:      "uid-worker",
					Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + kuberess.SystemNamespaceName},
				},
				audiences: []string{modelstore.IngestAudience},
			},
			"ingest-projected-v2": {
				user: authenticationv1.UserInfo{
					Username: workerUser,
					UID:      "uid-worker",
					Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + kuberess.SystemNamespaceName},
				},
				audiences: []string{modelstore.IngestAudience},
			},
		},
		allowedRules: map[string]map[string]bool{
			"system:serviceaccount:monitoring:prometheus": {
				"get:/metrics": true,
			},
			workerUser: {
				"get:/metrics": true,
				"get:" + devicemanager.MonitorSnapshotPath:  true,
				"get:" + devicemanager.TopologySnapshotPath: true,
				"get:" + modelstore.DownloadsPath:           true,
			},
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/apis/authentication.k8s.io/v1/tokenreviews", f.handleTokenReview)
	mux.HandleFunc("/apis/authorization.k8s.io/v1/subjectaccessreviews", f.handleSAR)
	mux.HandleFunc("/api/v1/namespaces/", f.handleCreateToken)

	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeNodeAuthAPIServer) revokeToken(token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.tokens, token)
}

func (f *fakeNodeAuthAPIServer) review(spec authenticationv1.TokenReviewSpec) authenticationv1.TokenReviewStatus {
	f.mu.Lock()
	entry, ok := f.tokens[spec.Token]
	f.mu.Unlock()
	if !ok {
		return authenticationv1.TokenReviewStatus{Authenticated: false}
	}

	requested := spec.Audiences
	if len(requested) == 0 {
		requested = []string{integrationDefaultAPIAudience}
	}
	matched := authenticator.Audiences(requested).Intersect(authenticator.Audiences(entry.audiences))
	if len(matched) == 0 {
		return authenticationv1.TokenReviewStatus{Authenticated: false}
	}

	return authenticationv1.TokenReviewStatus{
		Authenticated: true,
		User:          entry.user,
		Audiences:     matched,
	}
}

func (f *fakeNodeAuthAPIServer) handleTokenReview(w http.ResponseWriter, r *http.Request) {
	var tr authenticationv1.TokenReview
	if err := json.NewDecoder(r.Body).Decode(&tr); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	tr.TypeMeta = metav1.TypeMeta{
		APIVersion: authenticationv1.SchemeGroupVersion.String(),
		Kind:       "TokenReview",
	}
	tr.Status = f.review(tr.Spec)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(&tr)
}

func (f *fakeNodeAuthAPIServer) handleSAR(w http.ResponseWriter, r *http.Request) {
	var sar authorizationv1.SubjectAccessReview
	if err := json.NewDecoder(r.Body).Decode(&sar); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	allowed := false
	if sar.Spec.NonResourceAttributes != nil {
		key := sar.Spec.NonResourceAttributes.Verb + ":" + sar.Spec.NonResourceAttributes.Path
		if rules, ok := f.allowedRules[sar.Spec.User]; ok {
			allowed = rules[key]
		}
	}
	f.mu.Unlock()

	sar.TypeMeta = metav1.TypeMeta{
		APIVersion: authorizationv1.SchemeGroupVersion.String(),
		Kind:       "SubjectAccessReview",
	}
	sar.Status = authorizationv1.SubjectAccessReviewStatus{Allowed: allowed}
	if !allowed {
		sar.Status.Reason = "forbidden by test RBAC"
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(&sar)
}

func (f *fakeNodeAuthAPIServer) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	// Expected path: /api/v1/namespaces/{ns}/serviceaccounts/{sa}/token
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/")
	parts := strings.Split(trimmed, "/")
	if len(parts) != 4 || parts[1] != "serviceaccounts" || parts[3] != "token" {
		http.NotFound(w, r)
		return
	}
	ns, sa := parts[0], parts[2]

	var tr authenticationv1.TokenRequest
	if err := json.NewDecoder(r.Body).Decode(&tr); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	f.mintCounter++
	auds := slices.Clone(tr.Spec.Audiences)
	if len(auds) == 0 {
		auds = []string{integrationDefaultAPIAudience}
	}
	tok := fmt.Sprintf("minted-%s-%d", strings.Join(auds, ","), f.mintCounter)
	f.createTokReqs = append(f.createTokReqs, tr.Spec)
	f.tokens[tok] = integrationTokenEntry{
		user: authenticationv1.UserInfo{
			Username: fmt.Sprintf("system:serviceaccount:%s:%s", ns, sa),
			UID:      fmt.Sprintf("uid-minted-%d", f.mintCounter),
			Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + ns},
		},
		audiences: auds,
	}
	f.mu.Unlock()

	tr.TypeMeta = metav1.TypeMeta{
		APIVersion: authenticationv1.SchemeGroupVersion.String(),
		Kind:       "TokenRequest",
	}
	tr.Status = authenticationv1.TokenRequestStatus{
		Token:               tok,
		ExpirationTimestamp: metav1.NewTime(time.Now().Add(time.Hour)),
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(&tr)
}

func (f *fakeNodeAuthAPIServer) restConfig() *rest.Config {
	return &rest.Config{
		Host: f.server.URL,
		ContentConfig: rest.ContentConfig{
			ContentType: "application/json",
		},
	}
}

func (f *fakeNodeAuthAPIServer) kubeClient(t *testing.T) kubernetes.Interface {
	t.Helper()
	cli, err := kubernetes.NewForConfig(f.restConfig())
	require.NoError(t, err)
	return cli
}

func (f *fakeNodeAuthAPIServer) tokenReviewer() ingest.TokenReviewer {
	return fakeIntegrationTokenReviewer{api: f}
}

func (f *fakeNodeAuthAPIServer) snapshotCreateTokenRequests() []authenticationv1.TokenRequestSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]authenticationv1.TokenRequestSpec, len(f.createTokReqs))
	copy(out, f.createTokReqs)
	return out
}

type fakeIntegrationTokenReviewer struct {
	api *fakeNodeAuthAPIServer
}

func (r fakeIntegrationTokenReviewer) Create(
	_ context.Context, review *authenticationv1.TokenReview, _ metav1.CreateOptions,
) (*authenticationv1.TokenReview, error) {
	out := review.DeepCopy()
	out.Status = r.api.review(review.Spec)
	return out, nil
}

func TestNodeAuth_LoopbackHTTPSIntegration(t *testing.T) {
	fakeAPI := newFakeNodeAuthAPIServer(t)

	defaultFilter, err := manager.NewAuthFilter(fakeAPI.restConfig(), fakeAPI.server.Client())
	require.NoError(t, err)
	snapshotFilter, err := manager.NewAuthFilterForAudiences(
		fakeAPI.restConfig(), fakeAPI.server.Client(), []string{devicemanager.SnapshotAudience},
	)
	require.NoError(t, err)
	ingestAdmit, err := ingest.NewTokenAdmit(
		kuberess.SystemNamespaceName,
		_defaultWorkerServiceAccount,
		fakeAPI.tokenReviewer(),
	)
	require.NoError(t, err)

	// 1. Real loopback HTTPS device-manager server.
	dmMux := http.NewServeMux()
	dmMux.Handle(devicemanager.MonitorSnapshotPath, snapshotFilter.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		httpx.PureJSON(w, http.StatusOK, devicemanager.MonitorSnapshot{})
	})))
	dmMux.Handle(devicemanager.TopologySnapshotPath, snapshotFilter.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		httpx.PureJSON(w, http.StatusOK, devicemanager.TopologySnapshot{})
	})))
	dmMux.Handle("/metrics", defaultFilter.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("# HELP up 1\n"))
	})))
	dmSrv := httptest.NewTLSServer(dmMux)
	t.Cleanup(dmSrv.Close)

	// 2. Real loopback HTTPS model-manager server with self-signed CA and cluster service SAN.
	mmServerName := fmt.Sprintf("%s.%s.svc.cluster.local", _defaultModelManagerServiceAccount, kuberess.SystemNamespaceName)
	mmCert := newTestCAAndServerCert(t, mmServerName)
	var mmDownloadsHits atomic.Int32
	mmMux := http.NewServeMux()
	mmMux.Handle(modelstore.DownloadsPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mmDownloadsHits.Add(1)
		if ingestAdmit(r) != nil {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
		httpx.PureJSON(w, http.StatusOK, modelstore.Downloads{
			Downloads: []modelstore.Download{{Digest: "sha256:abc", DownloadedBytes: 42, SizeBytes: 100}},
		})
	}))
	mmMux.Handle("/metrics", defaultFilter.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("# HELP up 1\n"))
	})))
	mmSrv := startCAVerifiedTLSServer(t, mmCert.serverCert, mmMux)

	rawClient := &http.Client{
		Transport: httpx.Transport(httpx.TransportOptions().WithoutProxy().WithTLSClientConfig(
			&tls.Config{InsecureSkipVerify: true}, // nolint: gosec
		)),
		CheckRedirect: noRedirect,
	}
	doRawGET := func(t *testing.T, url, bearer string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
		require.NoError(t, err)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := rawClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode
	}

	t.Run("worker with projected audience tokens succeeds and supports live rotation", func(t *testing.T) {
		dir := t.TempDir()
		dmTokFile := filepath.Join(dir, "dm-token")
		mmTokFile := filepath.Join(dir, "mm-token")
		writeTokenFile(t, dmTokFile, "dm-projected-v1\n")
		writeTokenFile(t, mmTokFile, "ingest-projected-v1\n")

		withNodeAuthHooks(t, dmTokFile, mmTokFile, mmCert.caFile, "")
		withLoopbackKubeClient(t, nil)

		_, err := fetchMonitorSnapshot(context.Background(), dmSrv.URL+devicemanager.MonitorSnapshotPath)
		require.NoError(t, err)
		_, err = fetchTopologySnapshot(context.Background(), dmSrv.URL+devicemanager.TopologySnapshotPath)
		require.NoError(t, err)
		ds, err := fetchPluginDownloads(context.Background(), mmSrv.URL+modelstore.DownloadsPath)
		require.NoError(t, err)
		require.Len(t, ds.Downloads, 1)
		assert.Equal(t, int64(42), ds.Downloads[0].DownloadedBytes)

		// Rotate projected tokens on disk and revoke v1 tokens on the fake API server.
		fakeAPI.revokeToken("dm-projected-v1")
		fakeAPI.revokeToken("ingest-projected-v1")
		writeTokenFile(t, dmTokFile, "dm-projected-v2\n")
		writeTokenFile(t, mmTokFile, "ingest-projected-v2\n")

		_, err = fetchMonitorSnapshot(context.Background(), dmSrv.URL+devicemanager.MonitorSnapshotPath)
		require.NoError(t, err)
		_, err = fetchTopologySnapshot(context.Background(), dmSrv.URL+devicemanager.TopologySnapshotPath)
		require.NoError(t, err)
		_, err = fetchPluginDownloads(context.Background(), mmSrv.URL+modelstore.DownloadsPath)
		require.NoError(t, err)
	})

	t.Run("model-manager client fails closed on missing or wrong CA", func(t *testing.T) {
		dir := t.TempDir()
		mmTokFile := filepath.Join(dir, "mm-token")
		writeTokenFile(t, mmTokFile, "ingest-projected-v2\n")

		// Missing CA file refuses unverified TLS before dialing the server.
		before := mmDownloadsHits.Load()
		withNodeAuthHooks(t, filepath.Join(dir, "missing-dm"), mmTokFile, filepath.Join(dir, "missing-ca.crt"), "")
		withLoopbackKubeClient(t, nil)

		_, err := fetchPluginDownloads(context.Background(), mmSrv.URL+modelstore.DownloadsPath)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "refusing unverified TLS")
		assert.Equal(t, before, mmDownloadsHits.Load(), "must not transmit bearer token when CA is missing")

		// Wrong CA rejects server certificate during TLS handshake before sending HTTP headers.
		wrongCA := newTestCAAndServerCert(t, mmServerName)
		withNodeAuthHooks(t, filepath.Join(dir, "missing-dm"), mmTokFile, wrongCA.caFile, "")
		_, err = fetchPluginDownloads(context.Background(), mmSrv.URL+modelstore.DownloadsPath)
		require.Error(t, err)
		assert.Equal(t, before, mmDownloadsHits.Load(), "must not transmit bearer token over untrusted server cert")
	})

	t.Run("redirect trap never receives bearer tokens", func(t *testing.T) {
		dir := t.TempDir()
		dmTokFile := filepath.Join(dir, "dm-token")
		mmTokFile := filepath.Join(dir, "mm-token")
		writeTokenFile(t, dmTokFile, "dm-projected-v2\n")
		writeTokenFile(t, mmTokFile, "ingest-projected-v2\n")
		withNodeAuthHooks(t, dmTokFile, mmTokFile, mmCert.caFile, "")
		withLoopbackKubeClient(t, nil)

		var dmTrapHits atomic.Int32
		dmTrap := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			dmTrapHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(dmTrap.Close)
		dmRedirector := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, dmTrap.URL+r.URL.Path, http.StatusFound)
		}))
		t.Cleanup(dmRedirector.Close)

		_, err := fetchMonitorSnapshot(context.Background(), dmRedirector.URL+devicemanager.MonitorSnapshotPath)
		require.Error(t, err)
		_, err = fetchTopologySnapshot(context.Background(), dmRedirector.URL+devicemanager.TopologySnapshotPath)
		require.Error(t, err)
		assert.Zero(t, dmTrapHits.Load())

		var mmTrapHits atomic.Int32
		mmTrap := startCAVerifiedTLSServer(t, mmCert.serverCert, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mmTrapHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		mmRedirector := startCAVerifiedTLSServer(t, mmCert.serverCert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, mmTrap.URL+r.URL.Path, http.StatusFound)
		}))

		_, err = fetchPluginDownloads(context.Background(), mmRedirector.URL+modelstore.DownloadsPath)
		require.Error(t, err)
		assert.Zero(t, mmTrapHits.Load())
	})

	t.Run("unauthenticated, metrics-only, and default-audience cluster-admin callers are enforced", func(t *testing.T) {
		cases := []struct {
			name       string
			url        string
			bearer     string
			wantStatus int
		}{
			{
				name:       "unauthenticated device-manager /monitor/snapshot",
				url:        dmSrv.URL + devicemanager.MonitorSnapshotPath,
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "unauthenticated device-manager /topology/snapshot",
				url:        dmSrv.URL + devicemanager.TopologySnapshotPath,
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "unauthenticated device-manager /metrics",
				url:        dmSrv.URL + "/metrics",
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "unauthenticated model-manager /model/downloads",
				url:        mmSrv.URL + modelstore.DownloadsPath,
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "unauthenticated model-manager /metrics",
				url:        mmSrv.URL + "/metrics",
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "metrics-only token allowed on device-manager /metrics",
				url:        dmSrv.URL + "/metrics",
				bearer:     "metrics-default-token",
				wantStatus: http.StatusOK,
			},
			{
				name:       "metrics-only token allowed on model-manager /metrics",
				url:        mmSrv.URL + "/metrics",
				bearer:     "metrics-default-token",
				wantStatus: http.StatusOK,
			},
			{
				name:       "metrics-only token rejected on /monitor/snapshot",
				url:        dmSrv.URL + devicemanager.MonitorSnapshotPath,
				bearer:     "metrics-default-token",
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "metrics-only token rejected on /topology/snapshot",
				url:        dmSrv.URL + devicemanager.TopologySnapshotPath,
				bearer:     "metrics-default-token",
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "metrics-only token rejected on /model/downloads",
				url:        mmSrv.URL + modelstore.DownloadsPath,
				bearer:     "metrics-default-token",
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "default-audience cluster-admin API token rejected on /monitor/snapshot",
				url:        dmSrv.URL + devicemanager.MonitorSnapshotPath,
				bearer:     "cluster-admin-api-token",
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "default-audience cluster-admin API token rejected on /topology/snapshot",
				url:        dmSrv.URL + devicemanager.TopologySnapshotPath,
				bearer:     "cluster-admin-api-token",
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "default-audience cluster-admin API token rejected on /model/downloads",
				url:        mmSrv.URL + modelstore.DownloadsPath,
				bearer:     "cluster-admin-api-token",
				wantStatus: http.StatusUnauthorized,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				assert.Equal(t, tc.wantStatus, doRawGET(t, tc.url, tc.bearer))
			})
		}
	})

	t.Run("TokenRequest fallback mints audience-bound tokens without using LoopbackKubeRestConfig", func(t *testing.T) {
		dir := t.TempDir()
		withNodeAuthHooks(t,
			filepath.Join(dir, "missing-dm-token"),
			filepath.Join(dir, "missing-mm-token"),
			mmCert.caFile,
			"",
		)
		// Populate LoopbackKubeRestConfig with a default-audience cluster-admin token to prove
		// clients never touch it and instead mint audience-bound tokens via CreateToken.
		withLoopbackRestConfig(t, &rest.Config{
			Host:        fakeAPI.server.URL,
			BearerToken: "cluster-admin-api-token",
		})
		withLoopbackKubeClient(t, fakeAPI.kubeClient(t))

		_, err := fetchMonitorSnapshot(context.Background(), dmSrv.URL+devicemanager.MonitorSnapshotPath)
		require.NoError(t, err)
		_, err = fetchTopologySnapshot(context.Background(), dmSrv.URL+devicemanager.TopologySnapshotPath)
		require.NoError(t, err)
		ds, err := fetchPluginDownloads(context.Background(), mmSrv.URL+modelstore.DownloadsPath)
		require.NoError(t, err)
		require.Len(t, ds.Downloads, 1)

		reqs := fakeAPI.snapshotCreateTokenRequests()
		require.Len(t, reqs, 2, "expected one cached TokenRequest per distinct audience")
		audiences := make([][]string, 0, len(reqs))
		for _, r := range reqs {
			audiences = append(audiences, r.Audiences)
		}
		assert.ElementsMatch(t, [][]string{
			{devicemanager.SnapshotAudience},
			{modelstore.IngestAudience},
		}, audiences)
	})
}
