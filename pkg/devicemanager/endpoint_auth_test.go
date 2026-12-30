package devicemanager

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
	"gpustack.ai/gpustack/pkg/utils/json"
)

const testDefaultAPIAudience = "https://kubernetes.default.svc.cluster.local"

type _fakeAuthAPIServer struct {
	server *httptest.Server

	mu               sync.Mutex
	tokens           map[string]authenticationv1.UserInfo
	tokenAudiences   map[string][]string
	allowedRules     map[string]map[string]bool
	tokenReviewCalls int
	tokenReviews     []authenticationv1.TokenReviewSpec
	sarCalls         []authorizationv1.SubjectAccessReviewSpec
}

func newFakeAuthAPIServer(t *testing.T) *_fakeAuthAPIServer {
	t.Helper()

	f := &_fakeAuthAPIServer{
		tokens: map[string]authenticationv1.UserInfo{
			"metrics-token": {
				Username: "system:serviceaccount:monitoring:prometheus",
				UID:      "uid-metrics",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:monitoring"},
			},
			"default-worker-token": {
				Username: "system:serviceaccount:gpustack-system:gpustack-operator-worker",
				UID:      "uid-worker-default",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:gpustack-system"},
			},
			"snapshot-unprivileged-token": {
				Username: "system:serviceaccount:default:viewer",
				UID:      "uid-viewer-snapshot",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:default"},
			},
			"snapshot-worker-token": {
				Username: "system:serviceaccount:gpustack-system:gpustack-operator-worker",
				UID:      "uid-worker-snapshot",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:gpustack-system"},
			},
		},
		tokenAudiences: map[string][]string{
			"metrics-token":               {testDefaultAPIAudience},
			"default-worker-token":        {testDefaultAPIAudience},
			"snapshot-unprivileged-token": {SnapshotAudience},
			"snapshot-worker-token":       {SnapshotAudience},
		},
		allowedRules: map[string]map[string]bool{
			"system:serviceaccount:monitoring:prometheus": {
				"get:/metrics": true,
			},
			"system:serviceaccount:gpustack-system:gpustack-operator-worker": {
				"get:/metrics":           true,
				"get:/monitor/snapshot":  true,
				"get:/topology/snapshot": true,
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

func (f *_fakeAuthAPIServer) handleTokenReview(w http.ResponseWriter, r *http.Request) {
	var tr authenticationv1.TokenReview
	if err := json.NewDecoder(r.Body).Decode(&tr); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	f.tokenReviewCalls++
	f.tokenReviews = append(f.tokenReviews, tr.Spec)
	u, ok := f.tokens[tr.Spec.Token]
	tokAuds := f.tokenAudiences[tr.Spec.Token]
	f.mu.Unlock()

	tr.TypeMeta = metav1.TypeMeta{
		APIVersion: authenticationv1.SchemeGroupVersion.String(),
		Kind:       "TokenReview",
	}
	if ok {
		requested := tr.Spec.Audiences
		if len(requested) == 0 {
			requested = []string{testDefaultAPIAudience}
		}
		matchedAuds := authenticator.Audiences(requested).Intersect(authenticator.Audiences(tokAuds))
		if len(matchedAuds) > 0 {
			tr.Status = authenticationv1.TokenReviewStatus{
				Authenticated: true,
				User:          u,
				Audiences:     matchedAuds,
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(&tr)
}

func (f *_fakeAuthAPIServer) handleSAR(w http.ResponseWriter, r *http.Request) {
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

func (f *_fakeAuthAPIServer) restConfig() *rest.Config {
	return &rest.Config{Host: f.server.URL}
}

func (f *_fakeAuthAPIServer) resetCounts() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokenReviewCalls = 0
	f.tokenReviews = nil
	f.sarCalls = nil
}

func (f *_fakeAuthAPIServer) snapshotCounts() (int, []authenticationv1.TokenReviewSpec, []authorizationv1.SubjectAccessReviewSpec) {
	f.mu.Lock()
	defer f.mu.Unlock()
	trs := make([]authenticationv1.TokenReviewSpec, len(f.tokenReviews))
	copy(trs, f.tokenReviews)
	sars := make([]authorizationv1.SubjectAccessReviewSpec, len(f.sarCalls))
	copy(sars, f.sarCalls)
	return f.tokenReviewCalls, trs, sars
}

type _recordingWebhookServer struct {
	mux *http.ServeMux
}

func newRecordingWebhookServer() *_recordingWebhookServer {
	return &_recordingWebhookServer{mux: http.NewServeMux()}
}

func (s *_recordingWebhookServer) NeedLeaderElection() bool { return false }

func (s *_recordingWebhookServer) Register(path string, hook http.Handler) {
	s.mux.Handle(path, hook)
}

func (s *_recordingWebhookServer) Start(context.Context) error { return nil }

func (s *_recordingWebhookServer) StartedChecker() ctrlhealthz.Checker {
	return ctrlhealthz.Ping
}

func (s *_recordingWebhookServer) WebhookMux() *http.ServeMux { return s.mux }

type _fakeRouteCtrlManager struct {
	ctrl.Manager

	cache   ctrlcache.Cache
	webhook ctrlwebhook.Server
}

func (m _fakeRouteCtrlManager) GetCache() ctrlcache.Cache            { return m.cache }
func (m _fakeRouteCtrlManager) GetWebhookServer() ctrlwebhook.Server { return m.webhook }
func (m _fakeRouteCtrlManager) Start(context.Context) error          { return nil }

func TestConfig_BuildSnapshotAuthFilter(t *testing.T) {
	fakeAPI := newFakeAuthAPIServer(t)

	t.Run("uses explicit SnapshotAuthFilter override", func(t *testing.T) {
		explicit := manager.NewDisabledAuthFilter()
		cfg := &Config{
			ManagerConfig:      &manager.Config{},
			SnapshotAuthFilter: explicit,
		}
		got, err := cfg.buildSnapshotAuthFilter(&manager.Manager{})
		require.NoError(t, err)
		assert.Same(t, explicit, got)
	})

	t.Run("returns disabled filter when manager auth is disabled", func(t *testing.T) {
		cfg := &Config{
			ManagerConfig: &manager.Config{},
		}
		got, err := cfg.buildSnapshotAuthFilter(&manager.Manager{
			AuthFilter: manager.NewDisabledAuthFilter(),
		})
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.True(t, got.Disabled())
	})

	t.Run("builds audience-bound snapshot filter when auth is enabled", func(t *testing.T) {
		defaultFilter, err := manager.NewAuthFilter(fakeAPI.restConfig(), fakeAPI.server.Client())
		require.NoError(t, err)

		cfg := &Config{
			ManagerConfig: &manager.Config{
				LoopbackKubeRestConfig: *fakeAPI.restConfig(),
				LoopbackKubeHTTPClient: fakeAPI.server.Client(),
			},
		}
		got, err := cfg.buildSnapshotAuthFilter(&manager.Manager{AuthFilter: defaultFilter})
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.False(t, got.Disabled())

		fakeAPI.resetCounts()
		h := got.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		req := httptest.NewRequest(http.MethodGet, MonitorSnapshotPath, nil)
		req.Header.Set("Authorization", "Bearer snapshot-worker-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)

		_, trs, _ := fakeAPI.snapshotCounts()
		require.Len(t, trs, 1)
		assert.Equal(t, []string{SnapshotAudience}, trs[0].Audiences)
	})
}

func TestManager_EndpointAuth(t *testing.T) {
	fakeAPI := newFakeAuthAPIServer(t)
	det, _ := _noManufacturersDetector(t)

	testCases := []struct {
		name              string
		disableAuths      bool
		nilSnapshotFilter bool
		path              string
		authHeader        string
		wantStatus        int
		wantTokenReviews  int
		wantTRAudiences   []string
		wantSARPath       string
		wantSARVerb       string
		wantSARUser       string
	}{
		{
			name:             "unauthenticated /metrics returns 401",
			path:             "/metrics",
			wantStatus:       http.StatusUnauthorized,
			wantTokenReviews: 0,
		},
		{
			name:             "unauthenticated /monitor/snapshot returns 401",
			path:             MonitorSnapshotPath,
			wantStatus:       http.StatusUnauthorized,
			wantTokenReviews: 0,
		},
		{
			name:             "unauthenticated /topology/snapshot returns 401",
			path:             TopologySnapshotPath,
			wantStatus:       http.StatusUnauthorized,
			wantTokenReviews: 0,
		},
		{
			name:             "unauthenticated /livez returns 200",
			path:             "/livez",
			wantStatus:       http.StatusOK,
			wantTokenReviews: 0,
		},
		{
			name:             "unauthenticated /readyz returns 200",
			path:             "/readyz",
			wantStatus:       http.StatusOK,
			wantTokenReviews: 0,
		},
		{
			name:             "invalid token on /metrics returns 401",
			path:             "/metrics",
			authHeader:       "Bearer invalid-token",
			wantStatus:       http.StatusUnauthorized,
			wantTokenReviews: 1,
		},
		{
			name:             "invalid token on /monitor/snapshot returns 401",
			path:             MonitorSnapshotPath,
			authHeader:       "Bearer invalid-token",
			wantStatus:       http.StatusUnauthorized,
			wantTokenReviews: 1,
			wantTRAudiences:  []string{SnapshotAudience},
		},
		{
			name:             "invalid token on /topology/snapshot returns 401",
			path:             TopologySnapshotPath,
			authHeader:       "Bearer invalid-token",
			wantStatus:       http.StatusUnauthorized,
			wantTokenReviews: 1,
			wantTRAudiences:  []string{SnapshotAudience},
		},
		{
			name:             "default-audience metrics token on /metrics returns 200",
			path:             "/metrics",
			authHeader:       "Bearer metrics-token",
			wantStatus:       http.StatusOK,
			wantTokenReviews: 1,
			wantSARPath:      "/metrics",
			wantSARVerb:      "get",
			wantSARUser:      "system:serviceaccount:monitoring:prometheus",
		},
		{
			name:             "default-audience metrics token on /monitor/snapshot returns 401",
			path:             MonitorSnapshotPath,
			authHeader:       "Bearer metrics-token",
			wantStatus:       http.StatusUnauthorized,
			wantTokenReviews: 1,
			wantTRAudiences:  []string{SnapshotAudience},
		},
		{
			name:             "default-audience metrics token on /topology/snapshot returns 401",
			path:             TopologySnapshotPath,
			authHeader:       "Bearer metrics-token",
			wantStatus:       http.StatusUnauthorized,
			wantTokenReviews: 1,
			wantTRAudiences:  []string{SnapshotAudience},
		},
		{
			name:             "default-audience worker API token on /monitor/snapshot returns 401",
			path:             MonitorSnapshotPath,
			authHeader:       "Bearer default-worker-token",
			wantStatus:       http.StatusUnauthorized,
			wantTokenReviews: 1,
			wantTRAudiences:  []string{SnapshotAudience},
		},
		{
			name:             "default-audience worker API token on /topology/snapshot returns 401",
			path:             TopologySnapshotPath,
			authHeader:       "Bearer default-worker-token",
			wantStatus:       http.StatusUnauthorized,
			wantTokenReviews: 1,
			wantTRAudiences:  []string{SnapshotAudience},
		},
		{
			name:             "snapshot-audience token without SAR permission on /monitor/snapshot returns 403",
			path:             MonitorSnapshotPath,
			authHeader:       "Bearer snapshot-unprivileged-token",
			wantStatus:       http.StatusForbidden,
			wantTokenReviews: 1,
			wantTRAudiences:  []string{SnapshotAudience},
			wantSARPath:      MonitorSnapshotPath,
			wantSARVerb:      "get",
			wantSARUser:      "system:serviceaccount:default:viewer",
		},
		{
			name:             "snapshot-audience token without SAR permission on /topology/snapshot returns 403",
			path:             TopologySnapshotPath,
			authHeader:       "Bearer snapshot-unprivileged-token",
			wantStatus:       http.StatusForbidden,
			wantTokenReviews: 1,
			wantTRAudiences:  []string{SnapshotAudience},
			wantSARPath:      TopologySnapshotPath,
			wantSARVerb:      "get",
			wantSARUser:      "system:serviceaccount:default:viewer",
		},
		{
			name:             "snapshot-audience worker token on /monitor/snapshot returns 200",
			path:             MonitorSnapshotPath,
			authHeader:       "Bearer snapshot-worker-token",
			wantStatus:       http.StatusOK,
			wantTokenReviews: 1,
			wantTRAudiences:  []string{SnapshotAudience},
			wantSARPath:      MonitorSnapshotPath,
			wantSARVerb:      "get",
			wantSARUser:      "system:serviceaccount:gpustack-system:gpustack-operator-worker",
		},
		{
			name:             "snapshot-audience worker token on /topology/snapshot returns 200",
			path:             TopologySnapshotPath,
			authHeader:       "Bearer snapshot-worker-token",
			wantStatus:       http.StatusOK,
			wantTokenReviews: 1,
			wantTRAudiences:  []string{SnapshotAudience},
			wantSARPath:      TopologySnapshotPath,
			wantSARVerb:      "get",
			wantSARUser:      "system:serviceaccount:gpustack-system:gpustack-operator-worker",
		},
		{
			name:              "nil snapshot filter fails closed when manager auth is enabled",
			nilSnapshotFilter: true,
			path:              MonitorSnapshotPath,
			authHeader:        "Bearer snapshot-worker-token",
			wantStatus:        http.StatusUnauthorized,
			wantTokenReviews:  0,
		},
		{
			name:             "disabled auth allows unauthenticated /monitor/snapshot",
			disableAuths:     true,
			path:             MonitorSnapshotPath,
			wantStatus:       http.StatusOK,
			wantTokenReviews: 0,
		},
		{
			name:              "disabled manager auth allows /topology/snapshot even with nil snapshot filter",
			disableAuths:      true,
			nilSnapshotFilter: true,
			path:              TopologySnapshotPath,
			wantStatus:        http.StatusOK,
			wantTokenReviews:  0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fakeAPI.resetCounts()

			var (
				defaultFilter  *manager.AuthFilter
				snapshotFilter *manager.AuthFilter
				err            error
			)
			if tc.disableAuths {
				defaultFilter = manager.NewDisabledAuthFilter()
				if !tc.nilSnapshotFilter {
					snapshotFilter = manager.NewDisabledAuthFilter()
				}
			} else {
				defaultFilter, err = manager.NewAuthFilter(fakeAPI.restConfig(), fakeAPI.server.Client())
				require.NoError(t, err)
				if !tc.nilSnapshotFilter {
					snapshotFilter, err = manager.NewAuthFilterForAudiences(
						fakeAPI.restConfig(), fakeAPI.server.Client(), []string{SnapshotAudience},
					)
					require.NoError(t, err)
				}
			}

			webhookSrv := newRecordingWebhookServer()
			m := &Manager{
				Manager: &manager.Manager{
					KubeClient: kubeclientfake.NewSimpleClientset(),
					CtrlManager: manager.CtrlManager{
						Manager: _fakeRouteCtrlManager{
							cache:   &_syncedCache{},
							webhook: webhookSrv,
						},
					},
					AuthFilter: defaultFilter,
				},
				SnapshotAuthFilter: snapshotFilter,
				Detector:           det,
			}

			m.registerRoutes(webhookSrv)
			require.NoError(t, m.Manager.Start(context.Background()))

			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			rec := httptest.NewRecorder()
			webhookSrv.WebhookMux().ServeHTTP(rec, req)

			assert.Equal(t, tc.wantStatus, rec.Code)

			trCount, trs, sars := fakeAPI.snapshotCounts()
			assert.Equal(t, tc.wantTokenReviews, trCount)
			if tc.wantTokenReviews > 0 {
				require.Len(t, trs, tc.wantTokenReviews)
				assert.Equal(t, tc.wantTRAudiences, trs[0].Audiences)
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

			if tc.wantStatus == http.StatusOK {
				switch tc.path {
				case MonitorSnapshotPath:
					var snap MonitorSnapshot
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &snap))
					assert.NotNil(t, snap.Groups)
				case TopologySnapshotPath:
					var snap TopologySnapshot
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &snap))
					assert.NotNil(t, snap.Topologies)
				}
			}
		})
	}
}
