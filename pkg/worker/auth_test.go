package worker

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/pprof"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	openapinamer "k8s.io/apiserver/pkg/endpoints/openapi"
	apirest "k8s.io/apiserver/pkg/registry/rest"
	genericapiserver "k8s.io/apiserver/pkg/server"
	genericoptions "k8s.io/apiserver/pkg/server/options"
	"k8s.io/client-go/rest"
	"k8s.io/component-base/compatibility"
	"k8s.io/component-base/metrics/legacyregistry"

	"gpustack.ai/gpustack/api"
	gpustackv1 "gpustack.ai/gpustack/api/v1"
	"gpustack.ai/gpustack/api/worker"
	workerv1 "gpustack.ai/gpustack/api/worker/v1"
	"gpustack.ai/gpustack/pkg/extensionapi"
	"gpustack.ai/gpustack/pkg/utils/httpx"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/worker/extensionapis"
	"gpustack.ai/gpustack/pkg/worker/extensionroutes"
)

func TestIsAnonymousAllowedPath(t *testing.T) {
	cases := []struct {
		name string
		path string
		want bool
	}{
		{name: "livez exact", path: "/livez", want: true},
		{name: "readyz exact", path: "/readyz", want: true},
		{name: "openapi exact", path: "/openapi", want: true},
		{name: "swagger exact", path: "/swagger", want: true},
		{name: "swagger slash", path: "/swagger/", want: true},
		{name: "swagger asset", path: "/swagger/index.html", want: true},
		{name: "debug pprof", path: "/debug/pprof/", want: true},
		{name: "debug flags", path: "/debug/flags/v", want: true},
		{name: "validate webhook", path: "/validate-worker-gpustack-ai-v1alpha1-instance", want: true},
		{name: "mutate webhook", path: "/mutate-worker-gpustack-ai-v1alpha1-instance", want: true},
		{name: "metrics denied", path: "/metrics", want: false},
		{name: "openapi v2 denied", path: "/openapi/v2", want: false},
		{name: "openapi v3 denied", path: "/openapi/v3", want: false},
		{name: "openapi v3 group denied", path: "/openapi/v3/apis/worker.gpustack.ai/v1", want: false},
		{name: "openapi trailing slash denied", path: "/openapi/", want: false},
		{name: "apis denied", path: "/apis", want: false},
		{name: "apis group denied", path: "/apis/worker.gpustack.ai/v1", want: false},
		{name: "root denied", path: "/", want: false},
		{name: "empty denied", path: "", want: false},
		{name: "relative path denied", path: "livez", want: false},
		{name: "bare debug denied", path: "/debug", want: false},
		{name: "livez subpath denied", path: "/livez/ping", want: false},
		{name: "double slash metrics denied", path: "//metrics", want: false},
		{name: "double slash livez denied", path: "//livez", want: false},
		{name: "swagger traversal to metrics denied", path: "/swagger/../metrics", want: false},
		{name: "openapi traversal to metrics denied", path: "/openapi/../metrics", want: false},
		{name: "debug traversal to metrics denied", path: "/debug/../metrics", want: false},
		{name: "validate traversal to metrics denied", path: "/validate-foo/../metrics", want: false},
		{name: "swagger dot segment denied", path: "/swagger/./index.html", want: false},
		{name: "swagger double slash denied", path: "/swagger//index.html", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isAnonymousAllowedPath(tc.path))
		})
	}
}

func TestWrapPathScopedAnonymousAuthenticator(t *testing.T) {
	t.Run("nil delegate returns nil", func(t *testing.T) {
		assert.Nil(t, wrapPathScopedAnonymousAuthenticator(nil))
	})

	anonResp := &authenticator.Response{User: &user.DefaultInfo{Name: user.Anonymous}}
	userResp := &authenticator.Response{User: &user.DefaultInfo{Name: "system:serviceaccount:default:app"}}
	sentinelErr := errors.New("token review failed")

	cases := []struct {
		name     string
		delegate authenticator.Request
		req      *http.Request
		wantOK   bool
		wantErr  error
		wantUser string
	}{
		{
			name: "delegate error preserved on allowed path",
			delegate: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
				return nil, false, sentinelErr
			}),
			req:     httptest.NewRequest(http.MethodGet, "/livez", nil),
			wantOK:  false,
			wantErr: sentinelErr,
		},
		{
			name: "delegate unauthenticated preserved on allowed path",
			delegate: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
				return nil, false, nil
			}),
			req:    httptest.NewRequest(http.MethodGet, "/livez", nil),
			wantOK: false,
		},
		{
			name: "authenticated user allowed on metrics",
			delegate: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
				return userResp, true, nil
			}),
			req:      httptest.NewRequest(http.MethodGet, "/metrics", nil),
			wantOK:   true,
			wantUser: "system:serviceaccount:default:app",
		},
		{
			name: "anonymous allowed on livez",
			delegate: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
				return anonResp, true, nil
			}),
			req:      httptest.NewRequest(http.MethodGet, "/livez", nil),
			wantOK:   true,
			wantUser: user.Anonymous,
		},
		{
			name: "anonymous rejected on metrics",
			delegate: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
				return anonResp, true, nil
			}),
			req:    httptest.NewRequest(http.MethodGet, "/metrics", nil),
			wantOK: false,
		},
		{
			name: "anonymous rejected when request is nil",
			delegate: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
				return anonResp, true, nil
			}),
			req:    nil,
			wantOK: false,
		},
		{
			name: "anonymous rejected when URL is nil",
			delegate: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
				return anonResp, true, nil
			}),
			req:    &http.Request{},
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := wrapPathScopedAnonymousAuthenticator(tc.delegate)
			resp, ok, err := wrapped.AuthenticateRequest(tc.req)
			assert.Equal(t, tc.wantOK, ok)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
				return
			}
			assert.NoError(t, err)
			if tc.wantUser != "" {
				require.NotNil(t, resp)
				require.NotNil(t, resp.User)
				assert.Equal(t, tc.wantUser, resp.User.GetName())
			} else {
				assert.Nil(t, resp)
			}
		})
	}
}

func TestAggregatorOpenAPIAuthorizer(t *testing.T) {
	aggUser := &user.DefaultInfo{Name: aggregatorUserName}
	anonUser := &user.DefaultInfo{Name: user.Anonymous}
	otherUser := &user.DefaultInfo{Name: "system:serviceaccount:default:viewer"}

	cases := []struct {
		name  string
		attrs authorizer.Attributes
		want  authorizer.Decision
	}{
		{
			name:  "nil attributes",
			attrs: nil,
			want:  authorizer.DecisionNoOpinion,
		},
		{
			name: "aggregator get openapi v2 allowed",
			attrs: authorizer.AttributesRecord{
				User: aggUser, Verb: "get", Path: "/openapi/v2",
			},
			want: authorizer.DecisionAllow,
		},
		{
			name: "aggregator get openapi v3 allowed",
			attrs: authorizer.AttributesRecord{
				User: aggUser, Verb: "get", Path: "/openapi/v3",
			},
			want: authorizer.DecisionAllow,
		},
		{
			name: "aggregator get openapi v3 group allowed",
			attrs: authorizer.AttributesRecord{
				User: aggUser, Verb: "get", Path: "/openapi/v3/apis/worker.gpustack.ai/v1",
			},
			want: authorizer.DecisionAllow,
		},
		{
			name: "aggregator post openapi v2 no opinion",
			attrs: authorizer.AttributesRecord{
				User: aggUser, Verb: "post", Path: "/openapi/v2",
			},
			want: authorizer.DecisionNoOpinion,
		},
		{
			name: "aggregator resource request no opinion",
			attrs: authorizer.AttributesRecord{
				User: aggUser, Verb: "get", Path: "/openapi/v2", ResourceRequest: true,
			},
			want: authorizer.DecisionNoOpinion,
		},
		{
			name: "aggregator metrics no opinion",
			attrs: authorizer.AttributesRecord{
				User: aggUser, Verb: "get", Path: "/metrics",
			},
			want: authorizer.DecisionNoOpinion,
		},
		{
			name: "aggregator traversal under openapi v3 no opinion",
			attrs: authorizer.AttributesRecord{
				User: aggUser, Verb: "get", Path: "/openapi/v3/../../metrics",
			},
			want: authorizer.DecisionNoOpinion,
		},
		{
			name: "anonymous get openapi v2 no opinion",
			attrs: authorizer.AttributesRecord{
				User: anonUser, Verb: "get", Path: "/openapi/v2",
			},
			want: authorizer.DecisionNoOpinion,
		},
		{
			name: "regular user get openapi v3 no opinion",
			attrs: authorizer.AttributesRecord{
				User: otherUser, Verb: "get", Path: "/openapi/v3",
			},
			want: authorizer.DecisionNoOpinion,
		},
		{
			name: "nil user no opinion",
			attrs: authorizer.AttributesRecord{
				Verb: "get", Path: "/openapi/v2",
			},
			want: authorizer.DecisionNoOpinion,
		},
	}

	authz := wrapAggregatorOpenAPIAuthorizer(nil)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decision, _, err := authz.Authorize(t.Context(), tc.attrs)
			require.NoError(t, err)
			assert.Equal(t, tc.want, decision)
		})
	}
}

type fakeWorkerStorage struct {
	obj      runtime.Object
	list     runtime.Object
	singular string
}

func (s *fakeWorkerStorage) New() runtime.Object {
	return s.obj.DeepCopyObject()
}

func (s *fakeWorkerStorage) Destroy() {}

func (s *fakeWorkerStorage) NamespaceScoped() bool {
	return false
}

func (s *fakeWorkerStorage) NewList() runtime.Object {
	return s.list.DeepCopyObject()
}

func (s *fakeWorkerStorage) List(_ context.Context, _ *metainternalversion.ListOptions) (runtime.Object, error) {
	return s.list.DeepCopyObject(), nil
}

func (s *fakeWorkerStorage) ConvertToTable(_ context.Context, _, _ runtime.Object) (*metav1.Table, error) {
	return &metav1.Table{}, nil
}

func (s *fakeWorkerStorage) GetSingularName() string {
	return s.singular
}

var (
	_ apirest.Storage              = (*fakeWorkerStorage)(nil)
	_ apirest.Scoper               = (*fakeWorkerStorage)(nil)
	_ apirest.Lister               = (*fakeWorkerStorage)(nil)
	_ apirest.SingularNameProvider = (*fakeWorkerStorage)(nil)
)

type testFrontProxyCerts struct {
	caFile     string
	caPEM      string
	clientCert *x509.Certificate
}

func generateTestFrontProxyCerts(t *testing.T) testFrontProxyCerts {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-front-proxy-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)

	clientKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	clientTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "front-proxy-client"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	clientDER, err := x509.CreateCertificate(rand.Reader, clientTmpl, caCert, &clientKey.PublicKey, caKey)
	require.NoError(t, err)
	clientCert, err := x509.ParseCertificate(clientDER)
	require.NoError(t, err)

	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}))
	caFile := filepath.Join(t.TempDir(), "front-proxy-ca.crt")
	require.NoError(t, os.WriteFile(caFile, []byte(caPEM), 0o600))
	return testFrontProxyCerts{
		caFile:     caFile,
		caPEM:      caPEM,
		clientCert: clientCert,
	}
}

func newFakeCoreAPIServer(t *testing.T, certs testFrontProxyCerts) string {
	t.Helper()

	tokens := map[string]authenticationv1.UserInfo{
		"authorized-token": {
			Username: "system:serviceaccount:monitoring:prometheus",
			UID:      "uid-prom",
			Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:monitoring"},
		},
		"unauthorized-token": {
			Username: "system:serviceaccount:default:viewer",
			UID:      "uid-viewer",
			Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:default"},
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/kube-system/configmaps/extension-apiserver-authentication", func(w http.ResponseWriter, _ *http.Request) {
		cm := &corev1.ConfigMap{
			TypeMeta: metav1.TypeMeta{
				APIVersion: "v1",
				Kind:       "ConfigMap",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      "extension-apiserver-authentication",
				Namespace: "kube-system",
			},
			Data: map[string]string{
				"client-ca-file":                     certs.caPEM,
				"requestheader-client-ca-file":       certs.caPEM,
				"requestheader-allowed-names":        `["front-proxy-client"]`,
				"requestheader-username-headers":     `["X-Remote-User"]`,
				"requestheader-group-headers":        `["X-Remote-Group"]`,
				"requestheader-extra-headers-prefix": `["X-Remote-Extra-"]`,
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cm)
	})
	mux.HandleFunc("/apis/authentication.k8s.io/v1/tokenreviews", func(w http.ResponseWriter, r *http.Request) {
		var tr authenticationv1.TokenReview
		if err := json.NewDecoder(r.Body).Decode(&tr); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		tr.TypeMeta = metav1.TypeMeta{
			APIVersion: authenticationv1.SchemeGroupVersion.String(),
			Kind:       "TokenReview",
		}
		if u, ok := tokens[tr.Spec.Token]; ok {
			tr.Status = authenticationv1.TokenReviewStatus{
				Authenticated: true,
				User:          u,
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(&tr)
	})
	mux.HandleFunc("/apis/authorization.k8s.io/v1/subjectaccessreviews", func(w http.ResponseWriter, r *http.Request) {
		var sar authorizationv1.SubjectAccessReview
		if err := json.NewDecoder(r.Body).Decode(&sar); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sar.TypeMeta = metav1.TypeMeta{
			APIVersion: authorizationv1.SchemeGroupVersion.String(),
			Kind:       "SubjectAccessReview",
		}
		// Only prometheus is authorized, and only on /metrics and /apis discovery paths.
		// system:aggregator is intentionally denied by SAR to verify aggregatorOpenAPIAuthorizer.
		if sar.Spec.User == "system:serviceaccount:monitoring:prometheus" && sar.Spec.NonResourceAttributes != nil {
			p := sar.Spec.NonResourceAttributes.Path
			v := sar.Spec.NonResourceAttributes.Verb
			if v == "get" && (p == "/metrics" || p == "/apis" || p == "/apis/worker.gpustack.ai/v1") {
				sar.Status.Allowed = true
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(&sar)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	kubeconfigPath := filepath.Join(t.TempDir(), "kubeconfig")
	kubeconfig := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: fake
  cluster:
    server: %s
contexts:
- name: fake
  context:
    cluster: fake
    user: fake
current-context: fake
users:
- name: fake
  user:
    token: loopback-token
`, srv.URL)
	require.NoError(t, os.WriteFile(kubeconfigPath, []byte(kubeconfig), 0o600))
	return kubeconfigPath
}

func newTestWorkerAPIServer(t *testing.T, kubeconfigPath string, certs testFrontProxyCerts, disableAuths bool) *genericapiserver.GenericAPIServer {
	t.Helper()

	opts := NewOptions()
	opts.DisableAuths = disableAuths
	authn, authz := opts.buildAuthOptions(kubeconfigPath)
	if authn != nil {
		// Load front-proxy CA directly from file so verification works synchronously without running ConfigMap informers.
		authn.SkipInClusterLookup = true
		authn.RequestHeader = genericoptions.RequestHeaderAuthenticationOptions{
			ClientCAFile:        certs.caFile,
			UsernameHeaders:     []string{"X-Remote-User"},
			GroupHeaders:        []string{"X-Remote-Group"},
			ExtraHeaderPrefixes: []string{"X-Remote-Extra-"},
			AllowedNames:        []string{"front-proxy-client"},
		}
	}

	apiSrvCfg := genericapiserver.NewRecommendedConfig(extensionapis.Codecs)
	apiSrvCfg.ExternalAddress = "127.0.0.1:31443"
	apiSrvCfg.LoopbackClientConfig = &rest.Config{Host: "https://127.0.0.1:31443"}
	apiSrvCfg.ClientConfig = apiSrvCfg.LoopbackClientConfig
	apiSrvCfg.EnableMetrics = false
	apiSrvCfg.EnableProfiling = false
	apiSrvCfg.EnableIndex = false
	apiSrvCfg.DisabledPostStartHooks.Insert(
		"priority-and-fairness-filter",
		"max-in-flight-filter",
		"storage-object-count-tracker-hook",
	)
	apiSrvCfg.EffectiveVersion = compatibility.NewEffectiveVersionFromString("1.36", "", "")

	require.NoError(t, applyAPIServerAuth(apiSrvCfg, authn, authz))

	openapiDefinitionsGetter := extensionapi.MergeOpenAPIDefinitionsGetter(
		worker.GetOpenAPIDefinitions,
		api.GetOpenAPIDefinitions,
	)
	apiSrvCfg.OpenAPIConfig = genericapiserver.DefaultOpenAPIConfig(
		openapiDefinitionsGetter, openapinamer.NewDefinitionNamer(extensionapis.Scheme),
	)
	apiSrvCfg.OpenAPIConfig.Info.Title = "GPUStack Test"
	apiSrvCfg.OpenAPIConfig.Info.Version = "v0.0.0-test"
	apiSrvCfg.OpenAPIV3Config = genericapiserver.DefaultOpenAPIV3Config(
		openapiDefinitionsGetter, openapinamer.NewDefinitionNamer(extensionapis.Scheme),
	)
	apiSrvCfg.OpenAPIV3Config.Info.Title = "GPUStack Test"
	apiSrvCfg.OpenAPIV3Config.Info.Version = "v0.0.0-test"

	apiSrv, err := apiSrvCfg.Complete().New("gpustack-test", genericapiserver.NewEmptyDelegate())
	require.NoError(t, err)

	// Register internal versions matching extensionapi.ExecuteSetup so API installation works.
	extensionapis.Scheme.AddKnownTypes(
		schema.GroupVersion{Group: workerv1.GroupVersion.Group, Version: runtime.APIVersionInternal},
		&workerv1.Instance{},
		&workerv1.InstanceList{},
	)
	extensionapis.Scheme.AddKnownTypes(
		schema.GroupVersion{Group: gpustackv1.GroupVersion.Group, Version: runtime.APIVersionInternal},
		&gpustackv1.Setting{},
		&gpustackv1.SettingList{},
	)

	workerAGI := genericapiserver.NewDefaultAPIGroupInfo(
		workerv1.GroupVersion.Group,
		extensionapis.Scheme,
		extensionapis.ParameterCodec,
		extensionapis.Codecs,
	)
	workerAGI.VersionedResourcesStorageMap[workerv1.GroupVersion.Version] = map[string]apirest.Storage{
		"instances": &fakeWorkerStorage{
			obj:      &workerv1.Instance{},
			list:     &workerv1.InstanceList{},
			singular: "instance",
		},
	}

	coreAGI := genericapiserver.NewDefaultAPIGroupInfo(
		gpustackv1.GroupVersion.Group,
		extensionapis.Scheme,
		extensionapis.ParameterCodec,
		extensionapis.Codecs,
	)
	coreAGI.VersionedResourcesStorageMap[gpustackv1.GroupVersion.Version] = map[string]apirest.Storage{
		"settings": &fakeWorkerStorage{
			obj:      &gpustackv1.Setting{},
			list:     &gpustackv1.SettingList{},
			singular: "setting",
		},
	}

	require.NoError(t, apiSrv.InstallAPIGroups(&workerAGI, &coreAGI))

	mu := apiSrv.Handler.NonGoRestfulMux
	mu.Handle("/metrics", legacyregistry.Handler())
	mu.Handle("/debug/pprof/", httpx.LoopbackAccessHandlerFunc(pprof.Index))
	mu.HandleFunc("/validate-worker-gpustack-ai-v1alpha1-instance", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","response":{"allowed":true}}`))
	})
	mu.HandleFunc("/mutate-worker-gpustack-ai-v1alpha1-instance", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","response":{"allowed":true}}`))
	})
	mu.NotFoundHandler(extensionroutes.Index(mu))

	apiSrv.PrepareRun()
	return apiSrv
}

func TestWorkerAPIServerAuthMatrix(t *testing.T) {
	certs := generateTestFrontProxyCerts(t)
	kubeconfigPath := newFakeCoreAPIServer(t, certs)
	apiSrv := newTestWorkerAPIServer(t, kubeconfigPath, certs, false)

	const (
		remotePeer = "10.244.0.9:45678"
		remoteHost = "gpustack-operator.gpustack-system.svc:31443"
		localPeer  = "127.0.0.1:54321"
	)

	cases := []struct {
		name         string
		method       string
		path         string
		remoteAddr   string
		host         string
		token        string
		frontProxyAs string
		wantStatus   int
		checkBody    func(t *testing.T, body []byte)
	}{
		// Credential-less requests: protected paths rejected with 401.
		{
			name:       "unauthenticated metrics returns 401",
			method:     http.MethodGet,
			path:       "/metrics",
			remoteAddr: remotePeer,
			host:       remoteHost,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "unauthenticated openapi v2 returns 401",
			method:     http.MethodGet,
			path:       "/openapi/v2",
			remoteAddr: remotePeer,
			host:       remoteHost,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "unauthenticated openapi v3 returns 401",
			method:     http.MethodGet,
			path:       "/openapi/v3",
			remoteAddr: remotePeer,
			host:       remoteHost,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "unauthenticated openapi v3 group returns 401",
			method:     http.MethodGet,
			path:       "/openapi/v3/apis/worker.gpustack.ai/v1",
			remoteAddr: remotePeer,
			host:       remoteHost,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "unauthenticated apis discovery returns 401",
			method:     http.MethodGet,
			path:       "/apis",
			remoteAddr: remotePeer,
			host:       remoteHost,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "unauthenticated worker api group returns 401",
			method:     http.MethodGet,
			path:       "/apis/worker.gpustack.ai/v1",
			remoteAddr: remotePeer,
			host:       remoteHost,
			wantStatus: http.StatusUnauthorized,
		},

		// Credential-less probes and admission webhooks remain reachable.
		{
			name:       "unauthenticated livez returns 200",
			method:     http.MethodGet,
			path:       "/livez",
			remoteAddr: remotePeer,
			host:       remoteHost,
			wantStatus: http.StatusOK,
		},
		{
			name:       "unauthenticated readyz returns 200",
			method:     http.MethodGet,
			path:       "/readyz",
			remoteAddr: remotePeer,
			host:       remoteHost,
			wantStatus: http.StatusOK,
		},
		{
			name:       "unauthenticated validating webhook returns 200",
			method:     http.MethodPost,
			path:       "/validate-worker-gpustack-ai-v1alpha1-instance",
			remoteAddr: remotePeer,
			host:       remoteHost,
			wantStatus: http.StatusOK,
		},
		{
			name:       "unauthenticated mutating webhook returns 200",
			method:     http.MethodPost,
			path:       "/mutate-worker-gpustack-ai-v1alpha1-instance",
			remoteAddr: remotePeer,
			host:       remoteHost,
			wantStatus: http.StatusOK,
		},

		// Remote peer blocked from loopback-only routes even with spoofed Host.
		{
			name:       "remote swagger with spoofed host returns 404",
			method:     http.MethodGet,
			path:       "/swagger",
			remoteAddr: remotePeer,
			host:       "127.0.0.1",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "remote swagger trailing slash with spoofed host returns 404",
			method:     http.MethodGet,
			path:       "/swagger/",
			remoteAddr: remotePeer,
			host:       "127.0.0.1",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "remote openapi with spoofed host returns 404",
			method:     http.MethodGet,
			path:       "/openapi",
			remoteAddr: remotePeer,
			host:       "127.0.0.1",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "remote debug pprof with spoofed host returns 404",
			method:     http.MethodGet,
			path:       "/debug/pprof/",
			remoteAddr: remotePeer,
			host:       "127.0.0.1",
			wantStatus: http.StatusNotFound,
		},

		// Loopback peer reaches Swagger UI, merged in-process OpenAPI, and debug pprof.
		{
			name:       "loopback swagger redirects to trailing slash",
			method:     http.MethodGet,
			path:       "/swagger",
			remoteAddr: localPeer,
			host:       "127.0.0.1:31443",
			wantStatus: http.StatusMovedPermanently,
		},
		{
			name:       "loopback swagger ui returns 200",
			method:     http.MethodGet,
			path:       "/swagger/",
			remoteAddr: localPeer,
			host:       "localhost:31443",
			wantStatus: http.StatusOK,
		},
		{
			name:       "loopback openapi reads in-process v3 specs and returns 200",
			method:     http.MethodGet,
			path:       "/openapi",
			remoteAddr: localPeer,
			host:       "localhost:31443",
			wantStatus: http.StatusOK,
			checkBody: func(t *testing.T, body []byte) {
				t.Helper()
				var doc map[string]any
				require.NoError(t, json.Unmarshal(body, &doc))
				assert.Equal(t, "3.0.0", doc["openapi"])
				paths, ok := doc["paths"].(map[string]any)
				require.True(t, ok)
				assert.NotEmpty(t, paths)
			},
		},
		{
			name:       "loopback debug pprof returns 200",
			method:     http.MethodGet,
			path:       "/debug/pprof/",
			remoteAddr: localPeer,
			host:       "127.0.0.1:31443",
			wantStatus: http.StatusOK,
		},

		// Path traversal attempts never bypass anonymous path restrictions.
		{
			name:       "remote swagger path traversal to metrics returns 401",
			method:     http.MethodGet,
			path:       "/swagger/../metrics",
			remoteAddr: remotePeer,
			host:       "127.0.0.1",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "loopback swagger path traversal to metrics returns 401",
			method:     http.MethodGet,
			path:       "/swagger/../metrics",
			remoteAddr: localPeer,
			host:       "127.0.0.1:31443",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "remote openapi path traversal to metrics returns 401",
			method:     http.MethodGet,
			path:       "/openapi/../metrics",
			remoteAddr: remotePeer,
			host:       "127.0.0.1",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "loopback double slash metrics returns 401",
			method:     http.MethodGet,
			path:       "//metrics",
			remoteAddr: localPeer,
			host:       "127.0.0.1:31443",
			wantStatus: http.StatusUnauthorized,
		},

		// Invalid Bearer token returns 401 on ALL paths including probes and webhooks.
		{
			name:       "invalid token on metrics returns 401",
			method:     http.MethodGet,
			path:       "/metrics",
			remoteAddr: remotePeer,
			host:       remoteHost,
			token:      "invalid-token",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "invalid token on livez returns 401",
			method:     http.MethodGet,
			path:       "/livez",
			remoteAddr: remotePeer,
			host:       remoteHost,
			token:      "invalid-token",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "invalid token on validating webhook returns 401",
			method:     http.MethodPost,
			path:       "/validate-worker-gpustack-ai-v1alpha1-instance",
			remoteAddr: remotePeer,
			host:       remoteHost,
			token:      "invalid-token",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "invalid token on openapi v2 returns 401",
			method:     http.MethodGet,
			path:       "/openapi/v2",
			remoteAddr: remotePeer,
			host:       remoteHost,
			token:      "invalid-token",
			wantStatus: http.StatusUnauthorized,
		},

		// Valid Bearer token without RBAC returns 403.
		{
			name:       "unauthorized token on metrics returns 403",
			method:     http.MethodGet,
			path:       "/metrics",
			remoteAddr: remotePeer,
			host:       remoteHost,
			token:      "unauthorized-token",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "unauthorized token on apis returns 403",
			method:     http.MethodGet,
			path:       "/apis",
			remoteAddr: remotePeer,
			host:       remoteHost,
			token:      "unauthorized-token",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "unauthorized token on worker api group returns 403",
			method:     http.MethodGet,
			path:       "/apis/worker.gpustack.ai/v1",
			remoteAddr: remotePeer,
			host:       remoteHost,
			token:      "unauthorized-token",
			wantStatus: http.StatusForbidden,
		},

		// Valid Bearer token with RBAC returns 200.
		{
			name:       "authorized token on metrics returns 200",
			method:     http.MethodGet,
			path:       "/metrics",
			remoteAddr: remotePeer,
			host:       remoteHost,
			token:      "authorized-token",
			wantStatus: http.StatusOK,
		},
		{
			name:       "authorized token on apis returns 200",
			method:     http.MethodGet,
			path:       "/apis",
			remoteAddr: remotePeer,
			host:       remoteHost,
			token:      "authorized-token",
			wantStatus: http.StatusOK,
		},
		{
			name:       "authorized token on worker api group returns 200",
			method:     http.MethodGet,
			path:       "/apis/worker.gpustack.ai/v1",
			remoteAddr: remotePeer,
			host:       remoteHost,
			token:      "authorized-token",
			wantStatus: http.StatusOK,
		},

		// Authenticated system:aggregator can read OpenAPI v2 and v3 even when SAR denies them,
		// but cannot read /metrics when SAR denies /metrics.
		{
			name:         "aggregator openapi v2 returns 200 even when SAR denies",
			method:       http.MethodGet,
			path:         "/openapi/v2",
			remoteAddr:   remotePeer,
			host:         remoteHost,
			frontProxyAs: aggregatorUserName,
			wantStatus:   http.StatusOK,
		},
		{
			name:         "aggregator openapi v3 returns 200 even when SAR denies",
			method:       http.MethodGet,
			path:         "/openapi/v3",
			remoteAddr:   remotePeer,
			host:         remoteHost,
			frontProxyAs: aggregatorUserName,
			wantStatus:   http.StatusOK,
		},
		{
			name:         "aggregator openapi v3 group returns 200 even when SAR denies",
			method:       http.MethodGet,
			path:         "/openapi/v3/apis/worker.gpustack.ai/v1",
			remoteAddr:   remotePeer,
			host:         remoteHost,
			frontProxyAs: aggregatorUserName,
			wantStatus:   http.StatusOK,
		},
		{
			name:         "aggregator metrics returns 403 when SAR denies",
			method:       http.MethodGet,
			path:         "/metrics",
			remoteAddr:   remotePeer,
			host:         remoteHost,
			frontProxyAs: aggregatorUserName,
			wantStatus:   http.StatusForbidden,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var body *strings.Reader
			if tc.method == http.MethodPost {
				body = strings.NewReader(`{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview"}`)
			} else {
				body = strings.NewReader("")
			}
			req := httptest.NewRequest(tc.method, "https://"+tc.host+"/", body)
			// Assign raw path directly so traversal inputs such as /swagger/../metrics reach the handler unchanged.
			req.URL = &url.URL{Scheme: "https", Host: tc.host, Path: tc.path}
			req.RequestURI = tc.path
			req.RemoteAddr = tc.remoteAddr
			req.Host = tc.host
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			if tc.frontProxyAs != "" {
				req.TLS = &tls.ConnectionState{
					HandshakeComplete: true,
					PeerCertificates:  []*x509.Certificate{certs.clientCert},
				}
				req.Header.Set("X-Remote-User", tc.frontProxyAs)
			}

			rec := httptest.NewRecorder()
			apiSrv.Handler.ServeHTTP(rec, req)

			assert.Equal(t, tc.wantStatus, rec.Code, "unexpected status for %s %s: body=%s", tc.method, tc.path, rec.Body.String())
			if tc.checkBody != nil {
				tc.checkBody(t, rec.Body.Bytes())
			}
		})
	}
}

func TestWorkerAPIServerDisableAuths(t *testing.T) {
	certs := generateTestFrontProxyCerts(t)
	kubeconfigPath := newFakeCoreAPIServer(t, certs)
	apiSrv := newTestWorkerAPIServer(t, kubeconfigPath, certs, true)

	req := httptest.NewRequest(http.MethodGet, "https://worker.gpustack-system.svc:31443/metrics", nil)
	req.RemoteAddr = "10.244.0.9:45678"
	req.Host = "worker.gpustack-system.svc:31443"

	rec := httptest.NewRecorder()
	apiSrv.Handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestApplyAPIServerAuthErrors(t *testing.T) {
	t.Run("invalid authn kubeconfig returns error", func(t *testing.T) {
		opts := NewOptions()
		authn, _ := opts.buildAuthOptions(filepath.Join(t.TempDir(), "missing-kubeconfig"))
		apiSrvCfg := genericapiserver.NewRecommendedConfig(extensionapis.Codecs)

		err := applyAPIServerAuth(apiSrvCfg, authn, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "apply authentication config")
	})

	t.Run("invalid authz kubeconfig returns error", func(t *testing.T) {
		opts := NewOptions()
		_, authz := opts.buildAuthOptions(filepath.Join(t.TempDir(), "missing-kubeconfig"))
		apiSrvCfg := genericapiserver.NewRecommendedConfig(extensionapis.Codecs)

		err := applyAPIServerAuth(apiSrvCfg, nil, authz)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "apply authorization config")
	})
}
