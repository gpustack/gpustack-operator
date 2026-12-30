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
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"

	"gpustack.ai/gpustack/pkg/devicemanager"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes"
	kubeclientfake "gpustack.ai/gpustack/pkg/kubeclients/kubernetes/fake"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/system"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/utils/varx"
	"gpustack.ai/gpustack/pkg/worker/kuberess"
)

func withLoopbackRestConfig(t *testing.T, cfg *rest.Config) {
	t.Helper()
	prev := system.LoopbackKubeRestConfig.Get()
	system.LoopbackKubeRestConfig = varx.Once[rest.Config]{}
	if cfg != nil {
		system.LoopbackKubeRestConfig.Configure(*cfg)
	}
	t.Cleanup(func() {
		system.LoopbackKubeRestConfig = varx.Once[rest.Config]{}
		system.LoopbackKubeRestConfig.Configure(prev)
	})
}

func withLoopbackKubeClient(t *testing.T, cli kubernetes.Interface) {
	t.Helper()
	prev := system.LoopbackKubeClient.Get()
	system.LoopbackKubeClient = varx.Once[kubernetes.Interface]{}
	if cli != nil {
		system.LoopbackKubeClient.Configure(cli)
	}
	_nodeTokenCache.reset()
	t.Cleanup(func() {
		_nodeTokenCache.reset()
		system.LoopbackKubeClient = varx.Once[kubernetes.Interface]{}
		if prev != nil {
			system.LoopbackKubeClient.Configure(prev)
		}
	})
}

func withNodeAuthHooks(t *testing.T, dmTokenFile, mmTokenFile, mmCAFile, mmServerName string) {
	t.Helper()
	prevDM := _deviceManagerSnapshotTokenFile
	prevMM := _modelManagerIngestTokenFile
	prevCA := _modelManagerCAFile
	prevSN := _modelManagerServerName
	prevNow := _nodeTokenCache.now

	_deviceManagerSnapshotTokenFile = dmTokenFile
	_modelManagerIngestTokenFile = mmTokenFile
	_modelManagerCAFile = mmCAFile
	_modelManagerServerName = mmServerName
	_nodeTokenCache.reset()
	_pluginDownloadsClientCache.reset()

	t.Cleanup(func() {
		_deviceManagerSnapshotTokenFile = prevDM
		_modelManagerIngestTokenFile = prevMM
		_modelManagerCAFile = prevCA
		_modelManagerServerName = prevSN
		_nodeTokenCache.now = prevNow
		_nodeTokenCache.reset()
		_pluginDownloadsClientCache.reset()
	})
}

func writeTokenFile(t *testing.T, path, token string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(token), 0o600))
}

type testCAAndServerCert struct {
	caPEM      []byte
	caFile     string
	serverCert tls.Certificate
}

// newTestCAAndServerCert generates a self-signed CA and leaf server certificate valid for
// dnsNames, writing the CA certificate to a file under t.TempDir().
func newTestCAAndServerCert(t *testing.T, dnsNames ...string) testCAAndServerCert {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "gpustack-test-ca"},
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
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		DNSNames:     dnsNames,
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	require.NoError(t, err)
	srvKeyDER, err := x509.MarshalECPrivateKey(srvKey)
	require.NoError(t, err)

	srvCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER})
	srvKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: srvKeyDER})
	tlsCert, err := tls.X509KeyPair(srvCertPEM, srvKeyPEM)
	require.NoError(t, err)

	caFile := filepath.Join(t.TempDir(), "ca.crt")
	require.NoError(t, os.WriteFile(caFile, caPEM, 0o600))

	return testCAAndServerCert{
		caPEM:      caPEM,
		caFile:     caFile,
		serverCert: tlsCert,
	}
}

func startCAVerifiedTLSServer(t *testing.T, cert tls.Certificate, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func TestAudienceTokenResolution(t *testing.T) {
	t.Run("never reads LoopbackKubeRestConfig cluster-admin token", func(t *testing.T) {
		missingDM := filepath.Join(t.TempDir(), "missing-dm-token")
		missingMM := filepath.Join(t.TempDir(), "missing-mm-token")
		withNodeAuthHooks(t, missingDM, missingMM, filepath.Join(t.TempDir(), "missing-ca.crt"), "")
		withLoopbackKubeClient(t, nil)
		withLoopbackRestConfig(t, &rest.Config{
			Host:        "https://127.0.0.1:6443",
			BearerToken: "cluster-admin-api-token",
		})

		dmTok, err := deviceManagerSnapshotToken(context.Background())
		require.NoError(t, err)
		assert.Empty(t, dmTok)

		mmTok, err := modelManagerIngestToken(context.Background())
		require.NoError(t, err)
		assert.Empty(t, mmTok)
	})

	t.Run("reads projected token file dynamically on every call", func(t *testing.T) {
		dir := t.TempDir()
		dmFile := filepath.Join(dir, "dm-token")
		mmFile := filepath.Join(dir, "mm-token")
		writeTokenFile(t, dmFile, "  dm-token-v1 \n")
		writeTokenFile(t, mmFile, "  mm-token-v1 \n")

		withNodeAuthHooks(t, dmFile, mmFile, filepath.Join(dir, "missing-ca.crt"), "")
		withLoopbackKubeClient(t, nil)

		gotDM, err := deviceManagerSnapshotToken(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "dm-token-v1", gotDM)

		gotMM, err := modelManagerIngestToken(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "mm-token-v1", gotMM)

		writeTokenFile(t, dmFile, "dm-token-v2\n")
		writeTokenFile(t, mmFile, "mm-token-v2\n")

		gotDM, err = deviceManagerSnapshotToken(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "dm-token-v2", gotDM)

		gotMM, err = modelManagerIngestToken(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "mm-token-v2", gotMM)
	})

	t.Run("empty projected token file fails closed", func(t *testing.T) {
		dir := t.TempDir()
		dmFile := filepath.Join(dir, "dm-empty")
		mmFile := filepath.Join(dir, "mm-empty")
		writeTokenFile(t, dmFile, " \n\t ")
		writeTokenFile(t, mmFile, " \n\t ")

		withNodeAuthHooks(t, dmFile, mmFile, filepath.Join(dir, "missing-ca.crt"), "")
		withLoopbackKubeClient(t, nil)

		_, err := deviceManagerSnapshotToken(context.Background())
		require.Error(t, err)
		_, err = modelManagerIngestToken(context.Background())
		require.Error(t, err)
	})

	t.Run("mints via TokenRequest when projected file is absent and refreshes within 5m of expiry", func(t *testing.T) {
		dir := t.TempDir()
		missingDM := filepath.Join(dir, "missing-dm-token")
		missingMM := filepath.Join(dir, "missing-mm-token")
		withNodeAuthHooks(t, missingDM, missingMM, filepath.Join(dir, "missing-ca.crt"), "")

		baseTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		currentTime := baseTime
		_nodeTokenCache.now = func() time.Time { return currentTime }

		var calls atomic.Int32
		fakeCli := kubeclientfake.NewSimpleClientset()
		fakeCli.PrependReactor("create", "serviceaccounts", func(action ktesting.Action) (bool, runtime.Object, error) {
			createAction, ok := action.(ktesting.CreateAction)
			if !ok || action.GetSubresource() != "token" {
				return false, nil, nil
			}
			req, ok := createAction.GetObject().(*authenticationv1.TokenRequest)
			if !ok {
				return false, nil, errors.New("unexpected token request type")
			}
			n := calls.Add(1)
			assert.Equal(t, kuberess.SystemNamespaceName, action.GetNamespace())
			require.Len(t, req.Spec.Audiences, 1)
			require.NotNil(t, req.Spec.ExpirationSeconds)
			assert.Equal(t, int64(3600), *req.Spec.ExpirationSeconds)

			resp := req.DeepCopy()
			resp.Status = authenticationv1.TokenRequestStatus{
				Token:               fmt.Sprintf("minted-%s-%d", req.Spec.Audiences[0], n),
				ExpirationTimestamp: metav1.NewTime(currentTime.Add(time.Hour)),
			}
			return true, resp, nil
		})
		withLoopbackKubeClient(t, fakeCli)

		tok1, err := deviceManagerSnapshotToken(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "minted-"+devicemanager.SnapshotAudience+"-1", tok1)
		assert.Equal(t, int32(1), calls.Load())

		// Still 10 minutes before expiry: served from cache without calling CreateToken again.
		currentTime = baseTime.Add(50 * time.Minute)
		tok2, err := deviceManagerSnapshotToken(context.Background())
		require.NoError(t, err)
		assert.Equal(t, tok1, tok2)
		assert.Equal(t, int32(1), calls.Load())

		// Within 5 minutes of expiry: refreshed via CreateToken.
		currentTime = baseTime.Add(56 * time.Minute)
		tok3, err := deviceManagerSnapshotToken(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "minted-"+devicemanager.SnapshotAudience+"-2", tok3)
		assert.Equal(t, int32(2), calls.Load())

		// Distinct audience maintains its own cache entry.
		mmTok, err := modelManagerIngestToken(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "minted-"+modelstore.IngestAudience+"-3", mmTok)
		assert.Equal(t, int32(3), calls.Load())
	})

	t.Run("omits header on TokenRequest 404 and propagates non-404 errors", func(t *testing.T) {
		dir := t.TempDir()
		withNodeAuthHooks(t,
			filepath.Join(dir, "missing-dm"),
			filepath.Join(dir, "missing-mm"),
			filepath.Join(dir, "missing-ca.crt"),
			"",
		)

		notFoundCli := kubeclientfake.NewSimpleClientset()
		notFoundCli.PrependReactor("create", "serviceaccounts", func(action ktesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() != "token" {
				return false, nil, nil
			}
			return true, nil, kerrors.NewNotFound(schema.GroupResource{Resource: "serviceaccounts"}, _defaultWorkerServiceAccount)
		})
		withLoopbackKubeClient(t, notFoundCli)

		tok, err := deviceManagerSnapshotToken(context.Background())
		require.NoError(t, err)
		assert.Empty(t, tok)

		forbiddenCli := kubeclientfake.NewSimpleClientset()
		forbiddenCli.PrependReactor("create", "serviceaccounts", func(action ktesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() != "token" {
				return false, nil, nil
			}
			return true, nil, kerrors.NewForbidden(schema.GroupResource{Resource: "serviceaccounts"}, _defaultWorkerServiceAccount, errors.New("denied"))
		})
		withLoopbackKubeClient(t, forbiddenCli)

		_, err = deviceManagerSnapshotToken(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "mint "+devicemanager.SnapshotAudience+" token via TokenRequest")
	})

	t.Run("coalesces concurrent TokenRequest mints for the same audience", func(t *testing.T) {
		dir := t.TempDir()
		withNodeAuthHooks(t,
			filepath.Join(dir, "missing-dm"),
			filepath.Join(dir, "missing-mm"),
			filepath.Join(dir, "missing-ca.crt"),
			"",
		)

		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		fakeCli := kubeclientfake.NewSimpleClientset()
		fakeCli.PrependReactor("create", "serviceaccounts", func(action ktesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() != "token" {
				return false, nil, nil
			}
			createAction, ok := action.(ktesting.CreateAction)
			if !ok {
				return false, nil, errors.New("unexpected action")
			}
			req, ok := createAction.GetObject().(*authenticationv1.TokenRequest)
			if !ok {
				return false, nil, errors.New("unexpected token request type")
			}
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
			resp := req.DeepCopy()
			resp.Status = authenticationv1.TokenRequestStatus{
				Token:               "coalesced-dm-token",
				ExpirationTimestamp: metav1.NewTime(time.Now().Add(time.Hour)),
			}
			return true, resp, nil
		})
		withLoopbackKubeClient(t, fakeCli)

		const callers = 6
		tokens := make([]string, callers)
		errs := make([]error, callers)
		var wg sync.WaitGroup
		wg.Add(callers)

		// Start the first caller so it enters CreateToken before siblings arrive.
		go func() {
			defer wg.Done()
			tokens[0], errs[0] = deviceManagerSnapshotToken(context.Background())
		}()
		<-started

		for i := 1; i < callers; i++ {
			go func(idx int) {
				defer wg.Done()
				tokens[idx], errs[idx] = deviceManagerSnapshotToken(context.Background())
			}(i)
		}

		// Give sibling goroutines a brief moment to join the in-flight singleflight call.
		time.Sleep(20 * time.Millisecond)
		close(release)
		wg.Wait()

		assert.Equal(t, int32(1), calls.Load())
		for i := range callers {
			require.NoError(t, errs[i])
			assert.Equal(t, "coalesced-dm-token", tokens[i])
		}
	})

	t.Run("caller cancellation returns distinct error without aborting shared mint", func(t *testing.T) {
		dir := t.TempDir()
		withNodeAuthHooks(t,
			filepath.Join(dir, "missing-dm"),
			filepath.Join(dir, "missing-mm"),
			filepath.Join(dir, "missing-ca.crt"),
			"",
		)

		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		fakeCli := kubeclientfake.NewSimpleClientset()
		fakeCli.PrependReactor("create", "serviceaccounts", func(action ktesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() != "token" {
				return false, nil, nil
			}
			createAction, ok := action.(ktesting.CreateAction)
			if !ok {
				return false, nil, errors.New("unexpected action")
			}
			req, ok := createAction.GetObject().(*authenticationv1.TokenRequest)
			if !ok {
				return false, nil, errors.New("unexpected token request type")
			}
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
			resp := req.DeepCopy()
			resp.Status = authenticationv1.TokenRequestStatus{
				Token:               "detached-dm-token",
				ExpirationTimestamp: metav1.NewTime(time.Now().Add(time.Hour)),
			}
			return true, resp, nil
		})
		withLoopbackKubeClient(t, fakeCli)

		canceledCtx, cancel := context.WithCancel(context.Background())
		canceledErrCh := make(chan error, 1)
		go func() {
			_, err := deviceManagerSnapshotToken(canceledCtx)
			canceledErrCh <- err
		}()
		<-started

		siblingTokCh := make(chan string, 1)
		siblingErrCh := make(chan error, 1)
		go func() {
			tok, err := deviceManagerSnapshotToken(context.Background())
			siblingTokCh <- tok
			siblingErrCh <- err
		}()
		time.Sleep(20 * time.Millisecond)

		cancel()
		err := <-canceledErrCh
		require.ErrorIs(t, err, context.Canceled)
		assert.Contains(t, err.Error(), "caller canceled while waiting for TokenRequest")

		close(release)
		require.NoError(t, <-siblingErrCh)
		assert.Equal(t, "detached-dm-token", <-siblingTokCh)
		assert.Equal(t, int32(1), calls.Load())
	})
}

func TestPluginDownloadsHTTPClient_TLSFailClosedAndRotation(t *testing.T) {
	defaultServerName := fmt.Sprintf("%s.%s.svc.cluster.local", _defaultModelManagerServiceAccount, kuberess.SystemNamespaceName)

	t.Run("fails closed when bearer token is sent and CA file is missing", func(t *testing.T) {
		dir := t.TempDir()
		withNodeAuthHooks(t,
			filepath.Join(dir, "missing-dm"),
			filepath.Join(dir, "missing-mm"),
			filepath.Join(dir, "missing-ca.crt"),
			defaultServerName,
		)
		_, err := pluginDownloadsHTTPClient(true)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "refusing unverified TLS")
	})

	t.Run("fails closed when CA file contains invalid PEM", func(t *testing.T) {
		dir := t.TempDir()
		badCA := filepath.Join(dir, "bad-ca.crt")
		require.NoError(t, os.WriteFile(badCA, []byte("not-a-pem-cert"), 0o600))

		withNodeAuthHooks(t,
			filepath.Join(dir, "missing-dm"),
			filepath.Join(dir, "missing-mm"),
			badCA,
			defaultServerName,
		)
		_, err := pluginDownloadsHTTPClient(true)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no valid PEM certificates")
	})

	t.Run("reuses verified client and rebuilds on CA rotation", func(t *testing.T) {
		cert1 := newTestCAAndServerCert(t, defaultServerName)
		cert2 := newTestCAAndServerCert(t, defaultServerName)

		dir := t.TempDir()
		caPath := filepath.Join(dir, "ca.crt")
		require.NoError(t, os.WriteFile(caPath, cert1.caPEM, 0o600))

		withNodeAuthHooks(t,
			filepath.Join(dir, "missing-dm"),
			filepath.Join(dir, "missing-mm"),
			caPath,
			defaultServerName,
		)

		cli1, err := pluginDownloadsHTTPClient(true)
		require.NoError(t, err)
		cli1Again, err := pluginDownloadsHTTPClient(true)
		require.NoError(t, err)
		assert.Same(t, cli1, cli1Again)

		require.NoError(t, os.WriteFile(caPath, cert2.caPEM, 0o600))
		cli2, err := pluginDownloadsHTTPClient(true)
		require.NoError(t, err)
		assert.NotSame(t, cli1, cli2)
	})
}

func TestNodeEndpointClients_DynamicProjectedTokensAndRedirectRefusal(t *testing.T) {
	defaultServerName := fmt.Sprintf("%s.%s.svc.cluster.local", _defaultModelManagerServiceAccount, kuberess.SystemNamespaceName)

	t.Run("device-manager clients send rotated projected token and refuse redirects", func(t *testing.T) {
		targets := []struct {
			name    string
			path    string
			payload any
			call    func(ctx context.Context, url string) error
		}{
			{
				name:    "fetchMonitorSnapshot",
				path:    devicemanager.MonitorSnapshotPath,
				payload: &devicemanager.MonitorSnapshot{},
				call: func(ctx context.Context, url string) error {
					_, err := fetchMonitorSnapshot(ctx, url)
					return err
				},
			},
			{
				name:    "fetchTopologySnapshot",
				path:    devicemanager.TopologySnapshotPath,
				payload: &devicemanager.TopologySnapshot{},
				call: func(ctx context.Context, url string) error {
					_, err := fetchTopologySnapshot(ctx, url)
					return err
				},
			},
		}

		for _, target := range targets {
			t.Run(target.name, func(t *testing.T) {
				var expectedAuth atomic.Value
				expectedAuth.Store("Bearer dm-token-v1")

				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, target.path, r.URL.Path)
					want, _ := expectedAuth.Load().(string)
					if r.Header.Get("Authorization") != want {
						http.Error(w, "unauthorized", http.StatusUnauthorized)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					bs, err := json.Marshal(target.payload)
					require.NoError(t, err)
					_, _ = w.Write(bs)
				}))
				t.Cleanup(srv.Close)

				dir := t.TempDir()
				dmFile := filepath.Join(dir, "dm-token")
				writeTokenFile(t, dmFile, "dm-token-v1\n")
				withNodeAuthHooks(t, dmFile, filepath.Join(dir, "missing-mm"), filepath.Join(dir, "missing-ca.crt"), "")
				withLoopbackKubeClient(t, nil)

				require.NoError(t, target.call(context.Background(), srv.URL+target.path))

				writeTokenFile(t, dmFile, "dm-token-v2\n")
				expectedAuth.Store("Bearer dm-token-v2")
				require.NoError(t, target.call(context.Background(), srv.URL+target.path))

				var redirectTargetHits atomic.Int32
				trapTarget := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					redirectTargetHits.Add(1)
					w.WriteHeader(http.StatusOK)
				}))
				t.Cleanup(trapTarget.Close)

				redirector := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, trapTarget.URL+target.path, http.StatusFound)
				}))
				t.Cleanup(redirector.Close)

				err := target.call(context.Background(), redirector.URL+target.path)
				require.Error(t, err)
				assert.Zero(t, redirectTargetHits.Load())
			})
		}
	})

	t.Run("fetchPluginDownloads verifies CA, rotates ingest token, and refuses redirects", func(t *testing.T) {
		cert := newTestCAAndServerCert(t, defaultServerName)
		var expectedAuth atomic.Value
		expectedAuth.Store("Bearer ingest-token-v1")

		srv := startCAVerifiedTLSServer(t, cert.serverCert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, modelstore.DownloadsPath, r.URL.Path)
			want, _ := expectedAuth.Load().(string)
			if r.Header.Get("Authorization") != want {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			bs, err := json.Marshal(&modelstore.Downloads{
				Downloads: []modelstore.Download{{Digest: "sha256:abc", DownloadedBytes: 10, SizeBytes: 20}},
			})
			require.NoError(t, err)
			_, _ = w.Write(bs)
		}))

		dir := t.TempDir()
		mmFile := filepath.Join(dir, "mm-token")
		writeTokenFile(t, mmFile, "ingest-token-v1\n")
		withNodeAuthHooks(t, filepath.Join(dir, "missing-dm"), mmFile, cert.caFile, "")
		withLoopbackKubeClient(t, nil)

		ds, err := fetchPluginDownloads(context.Background(), srv.URL+modelstore.DownloadsPath)
		require.NoError(t, err)
		require.Len(t, ds.Downloads, 1)

		writeTokenFile(t, mmFile, "ingest-token-v2\n")
		expectedAuth.Store("Bearer ingest-token-v2")
		_, err = fetchPluginDownloads(context.Background(), srv.URL+modelstore.DownloadsPath)
		require.NoError(t, err)

		var redirectTargetHits atomic.Int32
		trapTarget := startCAVerifiedTLSServer(t, cert.serverCert, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			redirectTargetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		redirector := startCAVerifiedTLSServer(t, cert.serverCert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, trapTarget.URL+modelstore.DownloadsPath, http.StatusFound)
		}))

		_, err = fetchPluginDownloads(context.Background(), redirector.URL+modelstore.DownloadsPath)
		require.Error(t, err)
		assert.Zero(t, redirectTargetHits.Load())
	})
}
