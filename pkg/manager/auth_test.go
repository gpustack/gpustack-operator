package manager

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlhealthz "sigs.k8s.io/controller-runtime/pkg/healthz"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"

	kubeclientfake "gpustack.ai/gpustack/pkg/kubeclients/kubernetes/fake"
	"gpustack.ai/gpustack/pkg/utils/json"
)

type _FakeAuthServer struct {
	server *httptest.Server

	mu               sync.Mutex
	tokens           map[string]authenticationv1.UserInfo
	tokenAudiences   map[string][]string
	allowedRules     map[string]map[string]bool // user -> "verb:path" -> allowed
	tokenReviewCalls int
	tokenReviews     []authenticationv1.TokenReviewSpec
	sarCalls         []authorizationv1.SubjectAccessReviewSpec
}

func newFakeAuthServer(t *testing.T) *_FakeAuthServer {
	t.Helper()

	f := &_FakeAuthServer{
		tokens: map[string]authenticationv1.UserInfo{
			"metrics-token": {
				Username: "system:serviceaccount:monitoring:prometheus",
				UID:      "uid-metrics",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:monitoring"},
			},
			"worker-token": {
				Username: "system:serviceaccount:gpustack-system:gpustack-operator-worker",
				UID:      "uid-worker",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:gpustack-system"},
			},
			"unprivileged-token": {
				Username: "system:serviceaccount:default:viewer",
				UID:      "uid-viewer",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:default"},
			},
			"scoped-worker-token": {
				Username: "system:serviceaccount:gpustack-system:gpustack-operator-worker",
				UID:      "uid-worker-scoped",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:gpustack-system"},
			},
			"scoped-unprivileged-token": {
				Username: "system:serviceaccount:default:viewer",
				UID:      "uid-viewer-scoped",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:default"},
			},
			"other-audience-token": {
				Username: "system:serviceaccount:gpustack-system:gpustack-operator-worker",
				UID:      "uid-worker-other",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:gpustack-system"},
			},
		},
		tokenAudiences: map[string][]string{
			"metrics-token":             {"https://kubernetes.default.svc.cluster.local"},
			"worker-token":              {"https://kubernetes.default.svc.cluster.local"},
			"unprivileged-token":        {"https://kubernetes.default.svc.cluster.local"},
			"scoped-worker-token":       {"gpustack.ai/node-agent"},
			"scoped-unprivileged-token": {"gpustack.ai/node-agent"},
			"other-audience-token":      {"other.example/service"},
		},
		allowedRules: map[string]map[string]bool{
			"system:serviceaccount:monitoring:prometheus": {
				"get:/metrics": true,
			},
			"system:serviceaccount:gpustack-system:gpustack-operator-worker": {
				"get:/metrics":           true,
				"get:/monitor/snapshot":  true,
				"get:/topology/snapshot": true,
				"get:/model/downloads":   true,
				"post:/model/downloads":  true,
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

func (f *_FakeAuthServer) handleTokenReview(w http.ResponseWriter, r *http.Request) {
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
		matchedAuds := tokAuds
		if len(tr.Spec.Audiences) > 0 {
			matchedAuds = authenticator.Audiences(tr.Spec.Audiences).Intersect(authenticator.Audiences(tokAuds))
			ok = len(matchedAuds) > 0
		}
		if ok {
			tr.Status = authenticationv1.TokenReviewStatus{
				Authenticated: true,
				User:          u,
				Audiences:     matchedAuds,
			}
		} else {
			tr.Status = authenticationv1.TokenReviewStatus{
				Authenticated: false,
			}
		}
	} else {
		tr.Status = authenticationv1.TokenReviewStatus{
			Authenticated: false,
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(&tr)
}

func (f *_FakeAuthServer) handleSAR(w http.ResponseWriter, r *http.Request) {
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

func (f *_FakeAuthServer) restConfig() *rest.Config {
	return &rest.Config{
		Host: f.server.URL,
	}
}

func (f *_FakeAuthServer) resetCounts() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokenReviewCalls = 0
	f.tokenReviews = nil
	f.sarCalls = nil
}

func (f *_FakeAuthServer) snapshotCounts() (int, []authorizationv1.SubjectAccessReviewSpec) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sars := make([]authorizationv1.SubjectAccessReviewSpec, len(f.sarCalls))
	copy(sars, f.sarCalls)
	return f.tokenReviewCalls, sars
}

func (f *_FakeAuthServer) snapshotTokenReviews() []authenticationv1.TokenReviewSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	trs := make([]authenticationv1.TokenReviewSpec, len(f.tokenReviews))
	copy(trs, f.tokenReviews)
	return trs
}

type _RecordingWebhookServer struct {
	mux *http.ServeMux
}

func newRecordingWebhookServer() *_RecordingWebhookServer {
	return &_RecordingWebhookServer{mux: http.NewServeMux()}
}

func (s *_RecordingWebhookServer) NeedLeaderElection() bool { return false }

func (s *_RecordingWebhookServer) Register(path string, hook http.Handler) {
	s.mux.Handle(path, hook)
}

func (s *_RecordingWebhookServer) Start(context.Context) error { return nil }

func (s *_RecordingWebhookServer) StartedChecker() ctrlhealthz.Checker {
	return ctrlhealthz.Ping
}

func (s *_RecordingWebhookServer) WebhookMux() *http.ServeMux { return s.mux }

type _FakeRouteCtrlManager struct {
	ctrl.Manager

	cache   ctrlcache.Cache
	webhook ctrlwebhook.Server
}

func (m _FakeRouteCtrlManager) GetCache() ctrlcache.Cache            { return m.cache }
func (m _FakeRouteCtrlManager) GetWebhookServer() ctrlwebhook.Server { return m.webhook }
func (m _FakeRouteCtrlManager) Start(context.Context) error          { return nil }

func TestOptions_DisableAuthsFlags(t *testing.T) {
	t.Run("registers --disable-auths by default", func(t *testing.T) {
		opts := NewOptions()
		fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
		opts.AddFlags(fs)

		flag := fs.Lookup("disable-auths")
		require.NotNil(t, flag, "--disable-auths should be registered by default")
		assert.False(t, opts.DisableAuths)

		require.NoError(t, fs.Parse([]string{"--disable-auths=true"}))
		assert.True(t, opts.DisableAuths)
	})

	t.Run("WithoutDisableAuthsOption omits --disable-auths", func(t *testing.T) {
		opts := NewOptions()
		fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
		opts.AddFlags(fs, WithoutDisableAuthsOption())

		assert.Nil(t, fs.Lookup("disable-auths"), "--disable-auths should be omitted")
		assert.False(t, opts.DisableAuths)
	})
}

func TestAuthFilter_DelegatingTokenReviewAndSAR(t *testing.T) {
	fakeAPI := newFakeAuthServer(t)

	testCases := []struct {
		name               string
		disableAuths       bool
		method             string
		path               string
		authHeader         string
		wantStatus         int
		wantDownstreamCall bool
		wantTokenReviews   int
		wantSARPath        string
		wantSARVerb        string
		wantSARUser        string
	}{
		{
			name:               "missing authorization header is rejected as 401 without anonymous access",
			method:             http.MethodGet,
			path:               "/metrics",
			wantStatus:         http.StatusUnauthorized,
			wantDownstreamCall: false,
			wantTokenReviews:   0,
		},
		{
			name:               "invalid bearer token is rejected as 401",
			method:             http.MethodGet,
			path:               "/metrics",
			authHeader:         "Bearer invalid-token",
			wantStatus:         http.StatusUnauthorized,
			wantDownstreamCall: false,
			wantTokenReviews:   1,
		},
		{
			name:               "valid token denied by SAR returns 403 and sends exact non-resource path and verb",
			method:             http.MethodGet,
			path:               "/metrics",
			authHeader:         "Bearer unprivileged-token",
			wantStatus:         http.StatusForbidden,
			wantDownstreamCall: false,
			wantTokenReviews:   1,
			wantSARPath:        "/metrics",
			wantSARVerb:        "get",
			wantSARUser:        "system:serviceaccount:default:viewer",
		},
		{
			name:               "metrics-only token denied on /monitor/snapshot returns 403",
			method:             http.MethodGet,
			path:               "/monitor/snapshot",
			authHeader:         "Bearer metrics-token",
			wantStatus:         http.StatusForbidden,
			wantDownstreamCall: false,
			wantTokenReviews:   1,
			wantSARPath:        "/monitor/snapshot",
			wantSARVerb:        "get",
			wantSARUser:        "system:serviceaccount:monitoring:prometheus",
		},
		{
			name:               "valid token allowed by SAR on /metrics returns 200",
			method:             http.MethodGet,
			path:               "/metrics",
			authHeader:         "Bearer metrics-token",
			wantStatus:         http.StatusOK,
			wantDownstreamCall: true,
			wantTokenReviews:   1,
			wantSARPath:        "/metrics",
			wantSARVerb:        "get",
			wantSARUser:        "system:serviceaccount:monitoring:prometheus",
		},
		{
			name:               "worker token allowed by SAR on /monitor/snapshot returns 200",
			method:             http.MethodGet,
			path:               "/monitor/snapshot",
			authHeader:         "Bearer worker-token",
			wantStatus:         http.StatusOK,
			wantDownstreamCall: true,
			wantTokenReviews:   1,
			wantSARPath:        "/monitor/snapshot",
			wantSARVerb:        "get",
			wantSARUser:        "system:serviceaccount:gpustack-system:gpustack-operator-worker",
		},
		{
			name:               "POST request sends lowercase HTTP verb in non-resource SAR",
			method:             http.MethodPost,
			path:               "/model/downloads",
			authHeader:         "Bearer worker-token",
			wantStatus:         http.StatusOK,
			wantDownstreamCall: true,
			wantTokenReviews:   1,
			wantSARPath:        "/model/downloads",
			wantSARVerb:        "post",
			wantSARUser:        "system:serviceaccount:gpustack-system:gpustack-operator-worker",
		},
		{
			name:               "disabled auth passes through without credentials",
			disableAuths:       true,
			method:             http.MethodGet,
			path:               "/metrics",
			wantStatus:         http.StatusOK,
			wantDownstreamCall: true,
			wantTokenReviews:   0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fakeAPI.resetCounts()

			var (
				filter *AuthFilter
				err    error
			)
			if tc.disableAuths {
				filter = NewDisabledAuthFilter()
			} else {
				filter, err = NewAuthFilter(fakeAPI.restConfig(), fakeAPI.server.Client())
				require.NoError(t, err)
			}

			called := false
			var gotUser user.Info
			downstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				gotUser, _ = request.UserFrom(r.Context())
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("ok"))
			})

			req := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			rec := httptest.NewRecorder()

			filter.Wrap(downstream).ServeHTTP(rec, req)

			assert.Equal(t, tc.wantStatus, rec.Code)
			assert.Equal(t, tc.wantDownstreamCall, called)
			if tc.wantDownstreamCall && !tc.disableAuths {
				require.NotNil(t, gotUser)
				assert.Equal(t, tc.wantSARUser, gotUser.GetName())
			}

			trCount, sars := fakeAPI.snapshotCounts()
			assert.Equal(t, tc.wantTokenReviews, trCount)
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
		})
	}
}

func TestAuthFilter_ConstructorsAndEdgeCases(t *testing.T) {
	t.Run("NewAuthFilter rejects nil or hostless rest config", func(t *testing.T) {
		_, err := NewAuthFilter(nil, nil)
		require.Error(t, err)

		_, err = NewAuthFilter(&rest.Config{}, nil)
		require.Error(t, err)
	})

	t.Run("NewAuthFilter constructs HTTP client when nil", func(t *testing.T) {
		fakeAPI := newFakeAuthServer(t)
		filter, err := NewAuthFilter(fakeAPI.restConfig(), nil)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		req.Header.Set("Authorization", "Bearer metrics-token")
		rec := httptest.NewRecorder()
		filter.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})).ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("NewAuthFilterWith rejects nil authenticator or authorizer", func(t *testing.T) {
		validAuthn := authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
			return &authenticator.Response{User: &user.DefaultInfo{Name: "alice"}}, true, nil
		})
		validAuthz := authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
			return authorizer.DecisionAllow, "", nil
		})

		_, err := NewAuthFilterWith(nil, validAuthz)
		require.Error(t, err)

		_, err = NewAuthFilterWith(validAuthn, nil)
		require.Error(t, err)
	})

	t.Run("NewAuthFilterWith handles authenticator and authorizer outcomes", func(t *testing.T) {
		testCases := []struct {
			name       string
			authn      authenticator.Request
			authz      authorizer.Authorizer
			wantStatus int
		}{
			{
				name: "authenticator error returns 401",
				authn: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
					return nil, false, errors.New("tokenreview failed")
				}),
				authz: authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
					return authorizer.DecisionAllow, "", nil
				}),
				wantStatus: http.StatusUnauthorized,
			},
			{
				name: "authenticator ok with nil response returns 401",
				authn: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
					return nil, true, nil
				}),
				authz: authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
					return authorizer.DecisionAllow, "", nil
				}),
				wantStatus: http.StatusUnauthorized,
			},
			{
				name: "authenticator ok with nil user returns 401",
				authn: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
					return &authenticator.Response{User: nil}, true, nil
				}),
				authz: authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
					return authorizer.DecisionAllow, "", nil
				}),
				wantStatus: http.StatusUnauthorized,
			},
			{
				name: "authorizer error returns 403",
				authn: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
					return &authenticator.Response{User: &user.DefaultInfo{Name: "alice"}}, true, nil
				}),
				authz: authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
					return authorizer.DecisionNoOpinion, "", errors.New("sar failed")
				}),
				wantStatus: http.StatusForbidden,
			},
			{
				name: "authorizer no opinion returns 403",
				authn: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
					return &authenticator.Response{User: &user.DefaultInfo{Name: "alice"}}, true, nil
				}),
				authz: authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
					return authorizer.DecisionNoOpinion, "no rule matched", nil
				}),
				wantStatus: http.StatusForbidden,
			},
			{
				name: "authorizer deny returns 403",
				authn: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
					return &authenticator.Response{User: &user.DefaultInfo{Name: "alice"}}, true, nil
				}),
				authz: authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
					return authorizer.DecisionDeny, "explicit deny", nil
				}),
				wantStatus: http.StatusForbidden,
			},
			{
				name: "authorizer allow returns 200",
				authn: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
					return &authenticator.Response{User: &user.DefaultInfo{Name: "alice"}}, true, nil
				}),
				authz: authorizer.AuthorizerFunc(func(_ context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
					assert.False(t, a.IsResourceRequest())
					assert.Equal(t, "/metrics", a.GetPath())
					assert.Equal(t, "get", a.GetVerb())
					return authorizer.DecisionAllow, "", nil
				}),
				wantStatus: http.StatusOK,
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				filter, err := NewAuthFilterWith(tc.authn, tc.authz)
				require.NoError(t, err)

				rec := httptest.NewRecorder()
				filter.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
				assert.Equal(t, tc.wantStatus, rec.Code)
			})
		}
	})

	t.Run("nil or unconfigured filter and nil manager fail closed without panic", func(t *testing.T) {
		var nilFilter *AuthFilter
		rec := httptest.NewRecorder()
		nilFilter.Wrap(nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		assert.Equal(t, http.StatusUnauthorized, rec.Code)

		emptyFilter := &AuthFilter{}
		rec = httptest.NewRecorder()
		emptyFilter.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		assert.Equal(t, http.StatusUnauthorized, rec.Code)

		noAuthzFilter := &AuthFilter{
			authenticator: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
				return &authenticator.Response{User: &user.DefaultInfo{Name: "alice"}}, true, nil
			}),
		}
		rec = httptest.NewRecorder()
		noAuthzFilter.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		assert.Equal(t, http.StatusForbidden, rec.Code)

		var nilMgr *Manager
		rec = httptest.NewRecorder()
		nilMgr.WrapWithAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})
}

func TestConfig_BuildAuthFilter(t *testing.T) {
	t.Run("fails explicitly when auth enabled without kube rest config", func(t *testing.T) {
		cfg := &Config{DisableAuths: false}
		_, err := cfg.Apply(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "auth filter")
	})

	t.Run("returns disabled filter when DisableAuths is true without kube rest config", func(t *testing.T) {
		cfg := &Config{DisableAuths: true}
		filter, err := cfg.buildAuthFilter()
		require.NoError(t, err)
		require.NotNil(t, filter)

		rec := httptest.NewRecorder()
		filter.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("returns preconfigured AuthFilter when set", func(t *testing.T) {
		prebuilt := NewDisabledAuthFilter()
		cfg := &Config{AuthFilter: prebuilt}
		filter, err := cfg.buildAuthFilter()
		require.NoError(t, err)
		assert.Same(t, prebuilt, filter)
	})

	t.Run("builds delegating filter when auth enabled with kube rest config", func(t *testing.T) {
		fakeAPI := newFakeAuthServer(t)
		cfg := &Config{
			DisableAuths:           false,
			LoopbackKubeRestConfig: *fakeAPI.restConfig(),
			LoopbackKubeHTTPClient: fakeAPI.server.Client(),
		}
		filter, err := cfg.buildAuthFilter()
		require.NoError(t, err)
		require.NotNil(t, filter)

		rec := httptest.NewRecorder()
		filter.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})
}

func TestManager_StartRoutesAuth(t *testing.T) {
	fakeAPI := newFakeAuthServer(t)
	enabledFilter, err := NewAuthFilter(fakeAPI.restConfig(), fakeAPI.server.Client())
	require.NoError(t, err)

	testCases := []struct {
		name       string
		filter     *AuthFilter
		path       string
		authHeader string
		wantStatus int
	}{
		{
			name:       "metrics without token returns 401 when auth enabled",
			filter:     enabledFilter,
			path:       "/metrics",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "metrics with invalid token returns 401 when auth enabled",
			filter:     enabledFilter,
			path:       "/metrics",
			authHeader: "Bearer bad-token",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "metrics with unauthorized token returns 403 when auth enabled",
			filter:     enabledFilter,
			path:       "/metrics",
			authHeader: "Bearer unprivileged-token",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "metrics with authorized token returns 200 when auth enabled",
			filter:     enabledFilter,
			path:       "/metrics",
			authHeader: "Bearer metrics-token",
			wantStatus: http.StatusOK,
		},
		{
			name:       "livez without token returns 200 when auth enabled",
			filter:     enabledFilter,
			path:       "/livez",
			wantStatus: http.StatusOK,
		},
		{
			name:       "readyz without token returns 200 when auth enabled",
			filter:     enabledFilter,
			path:       "/readyz",
			wantStatus: http.StatusOK,
		},
		{
			name:       "metrics without token returns 200 when auth disabled",
			filter:     NewDisabledAuthFilter(),
			path:       "/metrics",
			wantStatus: http.StatusOK,
		},
		{
			name:       "livez without token returns 200 when auth disabled",
			filter:     NewDisabledAuthFilter(),
			path:       "/livez",
			wantStatus: http.StatusOK,
		},
		{
			name:       "readyz without token returns 200 when auth disabled",
			filter:     NewDisabledAuthFilter(),
			path:       "/readyz",
			wantStatus: http.StatusOK,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			webhookSrv := newRecordingWebhookServer()
			m := &Manager{
				KubeClient: kubeclientfake.NewSimpleClientset(),
				CtrlManager: CtrlManager{
					Manager: _FakeRouteCtrlManager{
						cache:   _FakeCache{synced: true},
						webhook: webhookSrv,
					},
				},
				AuthFilter: tc.filter,
				sentinel:   _CtrlManagerSentinel{done: make(chan struct{})},
			}

			require.NoError(t, m.Start(context.Background()))

			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			rec := httptest.NewRecorder()
			webhookSrv.WebhookMux().ServeHTTP(rec, req)

			assert.Equal(t, tc.wantStatus, rec.Code)
		})
	}
}

func TestAuthFilter_ForAudiences(t *testing.T) {
	fakeAPI := newFakeAuthServer(t)

	testCases := []struct {
		name               string
		audiences          []string
		mutateAfterCreate  bool
		path               string
		authHeader         string
		wantErr            bool
		wantStatus         int
		wantDownstreamCall bool
		wantSpecAudiences  []string
		wantSARCalls       int
	}{
		{
			name:      "rejects empty audience entry",
			audiences: []string{""},
			wantErr:   true,
		},
		{
			name:      "rejects whitespace audience entry",
			audiences: []string{"   "},
			wantErr:   true,
		},
		{
			name:               "default-audience token is rejected as 401 when audience is required",
			audiences:          []string{"gpustack.ai/node-agent"},
			path:               "/monitor/snapshot",
			authHeader:         "Bearer worker-token",
			wantStatus:         http.StatusUnauthorized,
			wantDownstreamCall: false,
			wantSpecAudiences:  []string{"gpustack.ai/node-agent"},
			wantSARCalls:       0,
		},
		{
			name:               "wrong-audience token is rejected as 401",
			audiences:          []string{"gpustack.ai/node-agent"},
			path:               "/monitor/snapshot",
			authHeader:         "Bearer other-audience-token",
			wantStatus:         http.StatusUnauthorized,
			wantDownstreamCall: false,
			wantSpecAudiences:  []string{"gpustack.ai/node-agent"},
			wantSARCalls:       0,
		},
		{
			name:               "matching-audience token denied by SAR returns 403",
			audiences:          []string{"gpustack.ai/node-agent"},
			path:               "/monitor/snapshot",
			authHeader:         "Bearer scoped-unprivileged-token",
			wantStatus:         http.StatusForbidden,
			wantDownstreamCall: false,
			wantSpecAudiences:  []string{"gpustack.ai/node-agent"},
			wantSARCalls:       1,
		},
		{
			name:               "matching-audience token allowed by SAR returns 200",
			audiences:          []string{"gpustack.ai/node-agent"},
			path:               "/monitor/snapshot",
			authHeader:         "Bearer scoped-worker-token",
			wantStatus:         http.StatusOK,
			wantDownstreamCall: true,
			wantSpecAudiences:  []string{"gpustack.ai/node-agent"},
			wantSARCalls:       1,
		},
		{
			name:               "multiple audiences are forwarded verbatim and isolated from caller mutation",
			audiences:          []string{"gpustack.ai/node-agent", "gpustack.ai/metrics"},
			mutateAfterCreate:  true,
			path:               "/monitor/snapshot",
			authHeader:         "Bearer scoped-worker-token",
			wantStatus:         http.StatusOK,
			wantDownstreamCall: true,
			wantSpecAudiences:  []string{"gpustack.ai/node-agent", "gpustack.ai/metrics"},
			wantSARCalls:       1,
		},
		{
			name:               "nil audiences leaves TokenReview spec audiences empty",
			audiences:          nil,
			path:               "/monitor/snapshot",
			authHeader:         "Bearer worker-token",
			wantStatus:         http.StatusOK,
			wantDownstreamCall: true,
			wantSpecAudiences:  nil,
			wantSARCalls:       1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fakeAPI.resetCounts()

			auds := append([]string(nil), tc.audiences...)
			filter, err := NewAuthFilterForAudiences(fakeAPI.restConfig(), fakeAPI.server.Client(), auds)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			if tc.mutateAfterCreate && len(auds) > 0 {
				auds[0] = "mutated.example/audience"
			}

			called := false
			downstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusOK)
			})

			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			rec := httptest.NewRecorder()

			filter.Wrap(downstream).ServeHTTP(rec, req)

			assert.Equal(t, tc.wantStatus, rec.Code)
			assert.Equal(t, tc.wantDownstreamCall, called)

			trs := fakeAPI.snapshotTokenReviews()
			require.Len(t, trs, 1)
			assert.Equal(t, tc.wantSpecAudiences, trs[0].Audiences)

			_, sars := fakeAPI.snapshotCounts()
			assert.Len(t, sars, tc.wantSARCalls)
		})
	}

	t.Run("configured audiences fail closed when authenticator returns empty audiences", func(t *testing.T) {
		filter := &AuthFilter{
			audiences: authenticator.Audiences{"gpustack.ai/node-agent"},
			authenticator: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
				return &authenticator.Response{
					User: &user.DefaultInfo{Name: "alice"},
				}, true, nil
			}),
			authorizer: authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
				return authorizer.DecisionAllow, "", nil
			}),
		}

		called := false
		rec := httptest.NewRecorder()
		filter.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			called = true
			w.WriteHeader(http.StatusOK)
		})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/monitor/snapshot", nil))

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.False(t, called)
	})
}

func TestAuthFilter_Disabled(t *testing.T) {
	fakeAPI := newFakeAuthServer(t)
	enabledFilter, err := NewAuthFilter(fakeAPI.restConfig(), fakeAPI.server.Client())
	require.NoError(t, err)
	audienceFilter, err := NewAuthFilterForAudiences(fakeAPI.restConfig(), fakeAPI.server.Client(), []string{"gpustack.ai/node-agent"})
	require.NoError(t, err)
	customFilter, err := NewAuthFilterWith(
		authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
			return &authenticator.Response{User: &user.DefaultInfo{Name: "alice"}}, true, nil
		}),
		authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
			return authorizer.DecisionAllow, "", nil
		}),
	)
	require.NoError(t, err)

	testCases := []struct {
		name   string
		filter *AuthFilter
		want   bool
	}{
		{
			name:   "nil filter returns false",
			filter: nil,
			want:   false,
		},
		{
			name:   "zero value filter returns false",
			filter: &AuthFilter{},
			want:   false,
		},
		{
			name:   "disabled filter returns true",
			filter: NewDisabledAuthFilter(),
			want:   true,
		},
		{
			name:   "default enabled filter returns false",
			filter: enabledFilter,
			want:   false,
		},
		{
			name:   "audience-bound filter returns false",
			filter: audienceFilter,
			want:   false,
		},
		{
			name:   "custom filter returns false",
			filter: customFilter,
			want:   false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.filter.Disabled())
		})
	}
}
