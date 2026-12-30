package modelmanager

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlhealthz "sigs.k8s.io/controller-runtime/pkg/healthz"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"

	kubeclientfake "gpustack.ai/gpustack/pkg/kubeclients/kubernetes/fake"
	"gpustack.ai/gpustack/pkg/manager"
	"gpustack.ai/gpustack/pkg/modelmanager/ingest"
	"gpustack.ai/gpustack/pkg/modelmanager/materialize"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/systemname"
	"gpustack.ai/gpustack/pkg/utils/json"
)

const testDefaultAPIAudience = "https://kubernetes.default.svc.cluster.local"

type fakeAuthAPIServer struct {
	server *httptest.Server

	mu               sync.Mutex
	tokens           map[string]authenticationv1.UserInfo
	tokenAudiences   map[string][]string
	allowedRules     map[string]map[string]bool
	tokenReviewCalls int
	sarCalls         []authorizationv1.SubjectAccessReviewSpec
}

func newFakeAuthAPIServer(t *testing.T) *fakeAuthAPIServer {
	t.Helper()

	f := &fakeAuthAPIServer{
		tokens: map[string]authenticationv1.UserInfo{
			"metrics-token": {
				Username: "system:serviceaccount:monitoring:prometheus",
				UID:      "uid-metrics",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:monitoring"},
			},
			"unauthorized-metrics-token": {
				Username: "system:serviceaccount:default:viewer",
				UID:      "uid-viewer",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:default"},
			},
			"api-worker-token": {
				Username: "system:serviceaccount:gpustack-system:gpustack-operator-worker",
				UID:      "uid-worker-api",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:gpustack-system"},
			},
			"wrong-sa-ingest-token": {
				Username: "system:serviceaccount:default:other",
				UID:      "uid-other-ingest",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:default"},
			},
			"worker-ingest-token": {
				Username: "system:serviceaccount:gpustack-system:gpustack-operator-worker",
				UID:      "uid-worker-ingest",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:gpustack-system"},
			},
		},
		tokenAudiences: map[string][]string{
			"metrics-token":              {testDefaultAPIAudience},
			"unauthorized-metrics-token": {testDefaultAPIAudience},
			"api-worker-token":           {testDefaultAPIAudience},
			"wrong-sa-ingest-token":      {modelstore.IngestAudience},
			"worker-ingest-token":        {modelstore.IngestAudience},
		},
		allowedRules: map[string]map[string]bool{
			"system:serviceaccount:monitoring:prometheus": {
				"get:/metrics": true,
			},
			"system:serviceaccount:gpustack-system:gpustack-operator-worker": {
				"get:/metrics":         true,
				"get:/model/downloads": true,
			},
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/apis/authentication.k8s.io/v1/tokenreviews", f.handleTokenReview)
	mux.HandleFunc("/apis/authorization.k8s.io/v1/subjectaccessreviews", f.handleSAR)

	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeAuthAPIServer) reviewToken(spec authenticationv1.TokenReviewSpec) authenticationv1.TokenReviewStatus {
	f.mu.Lock()
	u, ok := f.tokens[spec.Token]
	tokAuds := f.tokenAudiences[spec.Token]
	f.mu.Unlock()

	if !ok {
		return authenticationv1.TokenReviewStatus{Authenticated: false}
	}
	requested := spec.Audiences
	if len(requested) == 0 {
		requested = []string{testDefaultAPIAudience}
	}
	matchedAuds := authenticator.Audiences(requested).Intersect(authenticator.Audiences(tokAuds))
	if len(matchedAuds) == 0 {
		return authenticationv1.TokenReviewStatus{Authenticated: false}
	}
	return authenticationv1.TokenReviewStatus{
		Authenticated: true,
		User:          u,
		Audiences:     matchedAuds,
	}
}

func (f *fakeAuthAPIServer) handleTokenReview(w http.ResponseWriter, r *http.Request) {
	var tr authenticationv1.TokenReview
	if err := json.NewDecoder(r.Body).Decode(&tr); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	f.tokenReviewCalls++
	f.mu.Unlock()

	tr.TypeMeta = metav1.TypeMeta{
		APIVersion: authenticationv1.SchemeGroupVersion.String(),
		Kind:       "TokenReview",
	}
	tr.Status = f.reviewToken(tr.Spec)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(&tr)
}

func (f *fakeAuthAPIServer) handleSAR(w http.ResponseWriter, r *http.Request) {
	var sar authorizationv1.SubjectAccessReview
	if err := json.NewDecoder(r.Body).Decode(&sar); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	f.sarCalls = append(f.sarCalls, sar.Spec)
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
	sar.Status = authorizationv1.SubjectAccessReviewStatus{
		Allowed: allowed,
	}
	if !allowed {
		sar.Status.Reason = "forbidden by test RBAC"
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(&sar)
}

func (f *fakeAuthAPIServer) restConfig() *rest.Config {
	return &rest.Config{Host: f.server.URL}
}

func (f *fakeAuthAPIServer) resetCounts() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokenReviewCalls = 0
	f.sarCalls = nil
}

func (f *fakeAuthAPIServer) snapshotCounts() (int, []authorizationv1.SubjectAccessReviewSpec) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sars := make([]authorizationv1.SubjectAccessReviewSpec, len(f.sarCalls))
	copy(sars, f.sarCalls)
	return f.tokenReviewCalls, sars
}

type fakeIngestTokenReviewer struct {
	api *fakeAuthAPIServer

	mu      sync.Mutex
	calls   int
	reviews []authenticationv1.TokenReviewSpec
}

func (r *fakeIngestTokenReviewer) Create(
	_ context.Context, review *authenticationv1.TokenReview, _ metav1.CreateOptions,
) (*authenticationv1.TokenReview, error) {
	r.mu.Lock()
	r.calls++
	r.reviews = append(r.reviews, review.Spec)
	r.mu.Unlock()

	out := review.DeepCopy()
	out.Status = r.api.reviewToken(review.Spec)
	return out, nil
}

func (r *fakeIngestTokenReviewer) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = 0
	r.reviews = nil
}

func (r *fakeIngestTokenReviewer) snapshot() (int, []authenticationv1.TokenReviewSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	revs := make([]authenticationv1.TokenReviewSpec, len(r.reviews))
	copy(revs, r.reviews)
	return r.calls, revs
}

type syncedRouteCache struct {
	ctrlcache.Cache
}

func (syncedRouteCache) WaitForCacheSync(context.Context) bool { return true }

type recordingWebhookServer struct {
	mux *http.ServeMux
}

func newRecordingWebhookServer() *recordingWebhookServer {
	return &recordingWebhookServer{mux: http.NewServeMux()}
}

func (s *recordingWebhookServer) NeedLeaderElection() bool { return false }

func (s *recordingWebhookServer) Register(path string, hook http.Handler) {
	s.mux.Handle(path, hook)
}

func (s *recordingWebhookServer) Start(context.Context) error { return nil }

func (s *recordingWebhookServer) StartedChecker() ctrlhealthz.Checker {
	return ctrlhealthz.Ping
}

func (s *recordingWebhookServer) WebhookMux() *http.ServeMux { return s.mux }

type fakeRouteCtrlManager struct {
	ctrl.Manager

	cache   ctrlcache.Cache
	webhook ctrlwebhook.Server
}

func (m fakeRouteCtrlManager) GetCache() ctrlcache.Cache            { return m.cache }
func (m fakeRouteCtrlManager) GetWebhookServer() ctrlwebhook.Server { return m.webhook }
func (m fakeRouteCtrlManager) Start(context.Context) error          { return nil }

func TestManager_EndpointAuth(t *testing.T) {
	fakeAPI := newFakeAuthAPIServer(t)
	ingestReviewer := &fakeIngestTokenReviewer{api: fakeAPI}

	testCases := []struct {
		name              string
		disableAuths      bool
		nilIngestAdmit    bool
		method            string
		path              string
		authHeader        string
		wantStatus        int
		wantTokenReviews  int
		wantIngestReviews int
		wantSARPath       string
		wantSARVerb       string
		wantSARUser       string
	}{
		{
			name:             "unauthenticated /metrics returns 401",
			method:           http.MethodGet,
			path:             "/metrics",
			wantStatus:       http.StatusUnauthorized,
			wantTokenReviews: 0,
		},
		{
			name:              "unauthenticated /model/downloads returns 401",
			method:            http.MethodGet,
			path:              modelstore.DownloadsPath,
			wantStatus:        http.StatusUnauthorized,
			wantTokenReviews:  0,
			wantIngestReviews: 0,
		},
		{
			name:             "unauthenticated /livez returns 200",
			method:           http.MethodGet,
			path:             "/livez",
			wantStatus:       http.StatusOK,
			wantTokenReviews: 0,
		},
		{
			name:             "unauthenticated /readyz returns 200",
			method:           http.MethodGet,
			path:             "/readyz",
			wantStatus:       http.StatusOK,
			wantTokenReviews: 0,
		},
		{
			name:             "invalid token on /metrics returns 401",
			method:           http.MethodGet,
			path:             "/metrics",
			authHeader:       "Bearer invalid-token",
			wantStatus:       http.StatusUnauthorized,
			wantTokenReviews: 1,
		},
		{
			name:              "invalid token on /model/downloads returns 401",
			method:            http.MethodGet,
			path:              modelstore.DownloadsPath,
			authHeader:        "Bearer invalid-token",
			wantStatus:        http.StatusUnauthorized,
			wantTokenReviews:  0,
			wantIngestReviews: 1,
		},
		{
			name:             "default-audience metrics token on /metrics returns 200",
			method:           http.MethodGet,
			path:             "/metrics",
			authHeader:       "Bearer metrics-token",
			wantStatus:       http.StatusOK,
			wantTokenReviews: 1,
			wantSARPath:      "/metrics",
			wantSARVerb:      "get",
			wantSARUser:      "system:serviceaccount:monitoring:prometheus",
		},
		{
			name:             "unauthorized default-audience token on /metrics returns 403",
			method:           http.MethodGet,
			path:             "/metrics",
			authHeader:       "Bearer unauthorized-metrics-token",
			wantStatus:       http.StatusForbidden,
			wantTokenReviews: 1,
			wantSARPath:      "/metrics",
			wantSARVerb:      "get",
			wantSARUser:      "system:serviceaccount:default:viewer",
		},
		{
			name:              "default-audience metrics token on /model/downloads returns 401",
			method:            http.MethodGet,
			path:              modelstore.DownloadsPath,
			authHeader:        "Bearer metrics-token",
			wantStatus:        http.StatusUnauthorized,
			wantTokenReviews:  0,
			wantIngestReviews: 1,
		},
		{
			name:              "default-audience API worker token on /model/downloads returns 401",
			method:            http.MethodGet,
			path:              modelstore.DownloadsPath,
			authHeader:        "Bearer api-worker-token",
			wantStatus:        http.StatusUnauthorized,
			wantTokenReviews:  0,
			wantIngestReviews: 1,
		},
		{
			name:              "wrong-SA ingest-audience token on /model/downloads returns 401",
			method:            http.MethodGet,
			path:              modelstore.DownloadsPath,
			authHeader:        "Bearer wrong-sa-ingest-token",
			wantStatus:        http.StatusUnauthorized,
			wantTokenReviews:  0,
			wantIngestReviews: 1,
		},
		{
			name:              "worker SA ingest-audience token on /model/downloads returns 200",
			method:            http.MethodGet,
			path:              modelstore.DownloadsPath,
			authHeader:        "Bearer worker-ingest-token",
			wantStatus:        http.StatusOK,
			wantTokenReviews:  0,
			wantIngestReviews: 1,
		},
		{
			name:              "nil ingestAdmit fails closed on /model/downloads when auth is enabled",
			nilIngestAdmit:    true,
			method:            http.MethodGet,
			path:              modelstore.DownloadsPath,
			authHeader:        "Bearer worker-ingest-token",
			wantStatus:        http.StatusUnauthorized,
			wantTokenReviews:  0,
			wantIngestReviews: 0,
		},
		{
			name:             "unauthenticated POST /ingest/v1/trees rejected with 401 by ingestAdmit",
			method:           http.MethodPost,
			path:             modelstore.IngestTreesPath,
			wantStatus:       http.StatusUnauthorized,
			wantTokenReviews: 0,
		},
		{
			name:              "invalid token POST /ingest/v1/trees rejected with 401 by ingestAdmit",
			method:            http.MethodPost,
			path:              modelstore.IngestTreesPath,
			authHeader:        "Bearer invalid-ingest-token",
			wantStatus:        http.StatusUnauthorized,
			wantTokenReviews:  0,
			wantIngestReviews: 1,
		},
		{
			name:             "unauthenticated POST /model/v1/kernel-sources rejected with 401 by ingestAdmit",
			method:           http.MethodPost,
			path:             modelstore.KernelSourcesPath,
			wantStatus:       http.StatusUnauthorized,
			wantTokenReviews: 0,
		},
		{
			name:              "invalid token POST /model/v1/kernel-sources rejected with 401 by ingestAdmit",
			method:            http.MethodPost,
			path:              modelstore.KernelSourcesPath,
			authHeader:        "Bearer invalid-ingest-token",
			wantStatus:        http.StatusUnauthorized,
			wantTokenReviews:  0,
			wantIngestReviews: 1,
		},
		{
			name:             "disabled auth allows unauthenticated /model/downloads",
			disableAuths:     true,
			method:           http.MethodGet,
			path:             modelstore.DownloadsPath,
			wantStatus:       http.StatusOK,
			wantTokenReviews: 0,
		},
		{
			name:             "disabled auth still enforces ingestAdmit on /ingest/v1/trees",
			disableAuths:     true,
			method:           http.MethodPost,
			path:             modelstore.IngestTreesPath,
			wantStatus:       http.StatusUnauthorized,
			wantTokenReviews: 0,
		},
		{
			name:             "disabled auth still enforces ingestAdmit on /model/v1/kernel-sources",
			disableAuths:     true,
			method:           http.MethodPost,
			path:             modelstore.KernelSourcesPath,
			wantStatus:       http.StatusUnauthorized,
			wantTokenReviews: 0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fakeAPI.resetCounts()
			ingestReviewer.reset()

			var (
				filter      *manager.AuthFilter
				ingestAdmit func(*http.Request) error
				err         error
			)
			if tc.disableAuths {
				filter = manager.NewDisabledAuthFilter()
			} else {
				filter, err = manager.NewAuthFilter(fakeAPI.restConfig(), fakeAPI.server.Client())
				require.NoError(t, err)
			}
			if !tc.nilIngestAdmit {
				ingestAdmit, err = ingest.NewTokenAdmit(
					systemname.NamespaceName,
					"gpustack-operator-worker",
					ingestReviewer,
				)
				require.NoError(t, err)
			}

			webhookSrv := newRecordingWebhookServer()
			m := &Manager{
				Manager: &manager.Manager{
					KubeClient: kubeclientfake.NewSimpleClientset(),
					CtrlManager: manager.CtrlManager{
						Manager: fakeRouteCtrlManager{
							cache:   syncedRouteCache{},
							webhook: webhookSrv,
						},
					},
					AuthFilter: filter,
				},
			}

			ingestServer := &ingest.Server{
				Admit: ingestAdmit,
				Ready: func() bool { return true },
			}
			kernelSourcesServer := &KernelSourcesServer{
				Admit: ingestAdmit,
				Ready: func() bool { return true },
			}
			progress := func() map[string]materialize.DownloadProgress {
				return map[string]materialize.DownloadProgress{}
			}

			m.registerRoutes(webhookSrv, progress, ingestAdmit, ingestServer, kernelSourcesServer)
			require.NoError(t, m.Manager.Start(context.Background()))

			req := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			rec := httptest.NewRecorder()
			webhookSrv.WebhookMux().ServeHTTP(rec, req)

			assert.Equal(t, tc.wantStatus, rec.Code)

			trCount, sars := fakeAPI.snapshotCounts()
			assert.Equal(t, tc.wantTokenReviews, trCount)
			ingestCount, ingestReviews := ingestReviewer.snapshot()
			assert.Equal(t, tc.wantIngestReviews, ingestCount)
			if tc.wantIngestReviews > 0 {
				require.Len(t, ingestReviews, tc.wantIngestReviews)
				assert.Equal(t, []string{modelstore.IngestAudience}, ingestReviews[0].Audiences)
			}
			if tc.wantSARPath != "" {
				require.Len(t, sars, 1)
				assert.Nil(t, sars[0].ResourceAttributes)
				require.NotNil(t, sars[0].NonResourceAttributes)
				assert.Equal(t, tc.wantSARPath, sars[0].NonResourceAttributes.Path)
				assert.Equal(t, tc.wantSARVerb, sars[0].NonResourceAttributes.Verb)
				assert.Equal(t, tc.wantSARUser, sars[0].User)
			} else {
				assert.Empty(t, sars)
			}

			if tc.wantStatus == http.StatusOK && tc.path == modelstore.DownloadsPath {
				var got modelstore.Downloads
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
				assert.NotNil(t, got.Downloads)
			}
		})
	}
}
