package modelforger

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/utils/json"
)

func hostPortFromServer(t *testing.T, srv *httptest.Server) (string, int) {
	t.Helper()
	host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	return host, port
}

func TestIngestClient_SuccessTokenRotationAndClusterCA(t *testing.T) {
	t.Parallel()

	tokenPath := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("projected-token-v1\n"), 0o600))

	var seenAuth []string
	manifestDigest := "sha256:" + strings.Repeat("1", 64)
	dispatchDigest := "sha256:" + strings.Repeat("2", 64)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, modelstore.IngestTreesPath, r.URL.Path)
		seenAuth = append(seenAuth, r.Header.Get("Authorization"))

		var req modelstore.IngestTreeRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		require.Equal(t, "team-a", req.Namespace)
		require.Equal(t, "pod-uid-1", req.PodUID)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(modelstore.IngestTreeResponse{
			ManifestDigest:         manifestDigest,
			DispatchManifestDigest: dispatchDigest,
			SizeBytes:              2048,
			FileCount:              4,
			SeedNode:               "node-1",
		})
	}))
	defer srv.Close()

	// Write server certificate as cluster CA PEM file to verify strict CA validation.
	caPath := filepath.Join(t.TempDir(), "ca.crt")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	require.NoError(t, os.WriteFile(caPath, certPEM, 0o600))

	client, err := NewIngestClient(
		WithIngestTokenFile(tokenPath),
		WithIngestCAFile(caPath),
		WithIngestTimeout(5*time.Second),
	)
	require.NoError(t, err)

	host, port := hostPortFromServer(t, srv)
	req := modelstore.IngestTreeRequest{
		Namespace:  "team-a",
		ForgerName: "qwen-forger",
		ForgerUID:  "forger-uid-1",
		PodName:    "qwen-forger-sb-1",
		PodUID:     "pod-uid-1",
	}

	resp, err := client.IngestTree(context.Background(), host, port, req)
	require.NoError(t, err)
	require.Equal(t, manifestDigest, resp.ManifestDigest)
	require.Equal(t, dispatchDigest, resp.DispatchManifestDigest)
	require.Equal(t, "node-1", resp.SeedNode)

	// Rotate projected token on disk and confirm next call reads it freshly.
	require.NoError(t, os.WriteFile(tokenPath, []byte("projected-token-v2\n"), 0o600))
	_, err = client.IngestTree(context.Background(), host, port, req)
	require.NoError(t, err)
	require.Equal(t, []string{"Bearer projected-token-v1", "Bearer projected-token-v2"}, seenAuth)

	// Also verify WithIngestRootCAs path.
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	clientPool, err := NewIngestClient(WithIngestTokenFile(tokenPath), WithIngestRootCAs(pool))
	require.NoError(t, err)
	_, err = clientPool.IngestTree(context.Background(), host, port, req)
	require.NoError(t, err)
}

func TestIngestClient_ErrorClassification(t *testing.T) {
	t.Parallel()

	tokenPath := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("tok-1"), 0o600))

	cases := []struct {
		name       string
		status     int
		reason     string
		msg        string
		wantTarget error
	}{
		{name: "400 bad request", status: http.StatusBadRequest, reason: "InvalidRequest", msg: "bad fields", wantTarget: ErrIngestBadRequest},
		{name: "401 unauthorized", status: http.StatusUnauthorized, reason: "Unauthorized", msg: "bad token", wantTarget: ErrIngestUnauthorized},
		{name: "403 forbidden", status: http.StatusForbidden, reason: "SandboxNotActive", msg: "pod not active", wantTarget: ErrIngestForbidden},
		{name: "409 conflict", status: http.StatusConflict, reason: "SandboxNotTerminated", msg: "init still running", wantTarget: ErrIngestConflict},
		{name: "422 unprocessable", status: http.StatusUnprocessableEntity, reason: "VerificationFailed", msg: "report invalid", wantTarget: ErrIngestInvalidOutput},
		{name: "507 insufficient storage", status: http.StatusInsufficientStorage, reason: "InsufficientCapacity", msg: "disk full", wantTarget: ErrIngestInsufficientStorage},
		{name: "503 service unavailable", status: http.StatusServiceUnavailable, reason: "NotReady", msg: "starting", wantTarget: ErrIngestServerError},
	}

	req := modelstore.IngestTreeRequest{
		Namespace:  "team-a",
		ForgerName: "qwen-forger",
		PodName:    "sb-1",
		PodUID:     "uid-1",
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"reason": tc.reason,
					"error":  tc.msg,
				})
			}))
			defer srv.Close()

			client, err := NewIngestClient(
				WithIngestTokenFile(tokenPath),
				WithIngestInsecureSkipVerify(true),
			)
			require.NoError(t, err)

			host, port := hostPortFromServer(t, srv)
			_, err = client.IngestTree(context.Background(), host, port, req)
			require.Error(t, err)
			require.ErrorIs(t, err, tc.wantTarget)

			var ingestErr *IngestError
			require.ErrorAs(t, err, &ingestErr)
			require.Equal(t, tc.status, ingestErr.StatusCode)
			require.Equal(t, tc.reason, ingestErr.Reason)
			require.Contains(t, ingestErr.Error(), tc.reason)
		})
	}
}

func TestIngestClient_ValidationMissingTokenAndRedirectRefusal(t *testing.T) {
	t.Parallel()

	// Bad CA file fails NewIngestClient.
	_, err := NewIngestClient(WithIngestCAFile(filepath.Join(t.TempDir(), "missing.crt")))
	require.Error(t, err)

	badCAPath := filepath.Join(t.TempDir(), "bad.crt")
	require.NoError(t, os.WriteFile(badCAPath, []byte("not pem"), 0o600))
	_, err = NewIngestClient(WithIngestCAFile(badCAPath))
	require.Error(t, err)

	// Missing token file fails call.
	client, err := NewIngestClient(
		WithIngestTokenFile(filepath.Join(t.TempDir(), "no-token")),
		WithIngestInsecureSkipVerify(true),
	)
	require.NoError(t, err)

	_, err = client.IngestTree(context.Background(), "", 32444, modelstore.IngestTreeRequest{})
	require.ErrorIs(t, err, ErrIngestBadRequest)

	_, err = client.IngestTree(context.Background(), "127.0.0.1", 32444, modelstore.IngestTreeRequest{
		Namespace:  "ns",
		ForgerName: "fg",
		PodName:    "pod",
		PodUID:     "uid",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "projected ingest token")

	// Refuses HTTP redirects.
	tokenPath := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("tok"), 0o600))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer srv.Close()

	redirClient, err := NewIngestClient(
		WithIngestTokenFile(tokenPath),
		WithIngestInsecureSkipVerify(true),
	)
	require.NoError(t, err)
	host, port := hostPortFromServer(t, srv)
	_, err = redirClient.IngestTree(context.Background(), host, port, modelstore.IngestTreeRequest{
		Namespace:  "ns",
		ForgerName: "fg",
		PodName:    "pod",
		PodUID:     "uid",
	})
	require.ErrorIs(t, err, ErrIngestRedirectRefused)

	// Empty token file, invalid port, oversized response, and invalid response digests.
	emptyTok := filepath.Join(t.TempDir(), "empty-tok")
	require.NoError(t, os.WriteFile(emptyTok, []byte("   \n"), 0o600))
	emptyTokClient, err := NewIngestClient(WithIngestTokenFile(emptyTok), WithIngestInsecureSkipVerify(true))
	require.NoError(t, err)
	_, err = emptyTokClient.IngestTree(context.Background(), host, port, modelstore.IngestTreeRequest{
		Namespace: "ns", ForgerName: "fg", PodName: "pod", PodUID: "uid",
	})
	require.Error(t, err)

	_, err = redirClient.IngestTree(context.Background(), host, 70000, modelstore.IngestTreeRequest{
		Namespace: "ns", ForgerName: "fg", PodName: "pod", PodUID: "uid",
	})
	require.ErrorIs(t, err, ErrIngestBadRequest)

	bigSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("a", 512)))
	}))
	defer bigSrv.Close()
	bigHost, bigPort := hostPortFromServer(t, bigSrv)
	smallClient, err := NewIngestClient(
		WithIngestTokenFile(tokenPath),
		WithIngestInsecureSkipVerify(true),
		WithIngestMaxResponseBytes(64),
	)
	require.NoError(t, err)
	_, err = smallClient.IngestTree(context.Background(), bigHost, bigPort, modelstore.IngestTreeRequest{
		Namespace: "ns", ForgerName: "fg", PodName: "pod", PodUID: "uid",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeded")

	// IngestError.Error() formatting variants.
	require.Contains(t, (&IngestError{StatusCode: 500, Message: "boom"}).Error(), "boom")
	require.Contains(t, (&IngestError{StatusCode: 500, Reason: "Internal"}).Error(), "Internal")
	require.Contains(t, (&IngestError{StatusCode: 500}).Error(), "500")
}

func TestIngestClient_KindAndDigestRules(t *testing.T) {
	t.Parallel()

	tokenPath := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("tok-1"), 0o600))
	manifestDigest := "sha256:" + strings.Repeat("a", 64)
	dispatchDigest := "sha256:" + strings.Repeat("b", 64)
	snapshotDigest := "sha256:" + strings.Repeat("c", 64)

	cases := []struct {
		name        string
		req         modelstore.IngestTreeRequest
		resp        modelstore.IngestTreeResponse
		wantErrText string
		wantProfile string
	}{
		{
			name: "forgeState accepts an empty dispatch digest and passes the profile echo through",
			req:  modelstore.IngestTreeRequest{Kind: modelstore.IngestKindForgeState, RegistryExportProfile: "team"},
			resp: modelstore.IngestTreeResponse{
				RegistryExportProfile: "team", ManifestDigest: manifestDigest,
			},
			wantProfile: "team",
		},
		{
			name: "forgeState accepts a valid snapshotManifestDigest",
			req:  modelstore.IngestTreeRequest{Kind: modelstore.IngestKindForgeState},
			resp: modelstore.IngestTreeResponse{
				ManifestDigest: manifestDigest, SnapshotManifestDigest: snapshotDigest,
			},
		},
		{
			name: "forgeState rejects a malformed snapshotManifestDigest",
			req:  modelstore.IngestTreeRequest{Kind: modelstore.IngestKindForgeState},
			resp: modelstore.IngestTreeResponse{
				ManifestDigest: manifestDigest, SnapshotManifestDigest: "not-a-digest",
			},
			wantErrText: "snapshotManifestDigest",
		},
		{
			name: "forgeState carrying kernel keys is refused",
			req:  modelstore.IngestTreeRequest{Kind: modelstore.IngestKindForgeState},
			resp: modelstore.IngestTreeResponse{
				ManifestDigest: manifestDigest, KernelKeys: []string{"rmsnorm"},
			},
			wantErrText: "kernelKeys",
		},
		{
			name: "an omitted kind is a kernel tree and needs both digests",
			req:  modelstore.IngestTreeRequest{RegistryExportProfile: "team"},
			resp: modelstore.IngestTreeResponse{
				ManifestDigest: manifestDigest, DispatchManifestDigest: dispatchDigest,
			},
		},
		{
			name:        "a kernel tree without a dispatch digest is refused",
			req:         modelstore.IngestTreeRequest{Kind: modelstore.IngestKindKernel},
			resp:        modelstore.IngestTreeResponse{ManifestDigest: manifestDigest},
			wantErrText: "dispatchManifestDigest",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var seenReq modelstore.IngestTreeRequest
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, json.NewDecoder(r.Body).Decode(&seenReq))
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(tc.resp)
			}))
			defer srv.Close()

			// Verification stays on: the client trusts the server's own certificate as its CA.
			caPath := filepath.Join(t.TempDir(), "ca.crt")
			certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
			require.NoError(t, os.WriteFile(caPath, certPEM, 0o600))
			client, err := NewIngestClient(WithIngestTokenFile(tokenPath), WithIngestCAFile(caPath))
			require.NoError(t, err)

			req := tc.req
			req.Namespace, req.ForgerName, req.PodName, req.PodUID = "team-a", "qwen-forger", "sb-1", "uid-1"
			host, port := hostPortFromServer(t, srv)
			resp, err := client.IngestTree(context.Background(), host, port, req)

			require.Equal(t, tc.req.Kind, seenReq.Kind, "the request's kind travels as the caller set it")
			require.Equal(t, tc.req.RegistryExportProfile, seenReq.RegistryExportProfile)
			if tc.wantErrText != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.wantErrText)
				require.Nil(t, resp, "a refused answer records no digest")
				return
			}
			require.NoError(t, err)
			require.Equal(t, manifestDigest, resp.ManifestDigest)
			require.Equal(t, tc.wantProfile, resp.RegistryExportProfile)
		})
	}
}

func TestIngestClient_WithIngestServerNameOverPodIP(t *testing.T) {
	t.Parallel()

	const serviceDNS = "gpustack-model-manager.gpustack-system.svc.cluster.local"
	manifestDigest := "sha256:" + strings.Repeat("c", 64)
	dispatchDigest := "sha256:" + strings.Repeat("d", 64)

	// Mint a CA and a server leaf certificate carrying ONLY a DNS SAN (zero IP SANs).
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "gpustack-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: serviceDNS},
		DNSNames:     []string{serviceDNS},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	require.NoError(t, err)

	caPath := filepath.Join(t.TempDir(), "ca.crt")
	require.NoError(t, os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600))
	tokenPath := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("projected-jwt"), 0o600))

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NotNil(t, r.TLS)
		require.Equal(t, serviceDNS, r.TLS.ServerName)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(modelstore.IngestTreeResponse{
			ManifestDigest:         manifestDigest,
			DispatchManifestDigest: dispatchDigest,
		})
	}))
	srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{leafDER},
			PrivateKey:  leafKey,
		}},
	}
	srv.StartTLS()
	defer srv.Close()

	_, port := hostPortFromServer(t, srv)
	req := modelstore.IngestTreeRequest{
		Namespace:  "team-a",
		ForgerName: "qwen-forger",
		PodName:    "sb-1",
		PodUID:     "uid-1",
	}

	// Dialing by 127.0.0.1 IP with matching WithIngestServerName succeeds.
	okClient, err := NewIngestClient(
		WithIngestTokenFile(tokenPath),
		WithIngestCAFile(caPath),
		WithIngestServerName(serviceDNS),
	)
	require.NoError(t, err)
	resp, err := okClient.IngestTree(context.Background(), "127.0.0.1", port, req)
	require.NoError(t, err)
	require.Equal(t, manifestDigest, resp.ManifestDigest)

	// Dialing by 127.0.0.1 IP without WithIngestServerName fails because the cert has no IP SAN.
	noSNIClient, err := NewIngestClient(
		WithIngestTokenFile(tokenPath),
		WithIngestCAFile(caPath),
	)
	require.NoError(t, err)
	_, err = noSNIClient.IngestTree(context.Background(), "127.0.0.1", port, req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "127.0.0.1")

	// Dialing with a mismatched ServerName fails hostname verification.
	wrongSNIClient, err := NewIngestClient(
		WithIngestTokenFile(tokenPath),
		WithIngestCAFile(caPath),
		WithIngestServerName("wrong-service.gpustack-system.svc.cluster.local"),
	)
	require.NoError(t, err)
	_, err = wrongSNIClient.IngestTree(context.Background(), "127.0.0.1", port, req)
	require.Error(t, err)
}

func TestIngestClient_TimeoutScalingAndPerCallDeadline(t *testing.T) {
	t.Parallel()

	// Table cases for IngestTimeoutForBytes.
	timeoutCases := []struct {
		name       string
		limitBytes int64
		want       time.Duration
	}{
		{name: "zero defaults to 2m", limitBytes: 0, want: DefaultIngestTimeout},
		{name: "negative defaults to 2m", limitBytes: -1, want: DefaultIngestTimeout},
		{name: "50Mi adds 1s", limitBytes: 50 << 20, want: DefaultIngestTimeout + time.Second},
		{name: "256Mi rounds up at 50Mi/s", limitBytes: 256 << 20, want: DefaultIngestTimeout + 6*time.Second},
		{name: "16Gi exceeds 7m and stays under MaxIngestTimeout", limitBytes: 16 << 30, want: DefaultIngestTimeout + 328*time.Second},
		{name: "huge byte limit caps at MaxIngestTimeout without overflow", limitBytes: math.MaxInt64, want: MaxIngestTimeout},
	}
	for _, tc := range timeoutCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, IngestTimeoutForBytes(tc.limitBytes))
		})
	}

	tokenPath := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("tok"), 0o600))
	manifestDigest := "sha256:" + strings.Repeat("e", 64)
	dispatchDigest := "sha256:" + strings.Repeat("f", 64)

	slowSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(120 * time.Millisecond):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(modelstore.IngestTreeResponse{
				ManifestDigest:         manifestDigest,
				DispatchManifestDigest: dispatchDigest,
			})
		case <-r.Context().Done():
		}
	}))
	defer slowSrv.Close()
	host, port := hostPortFromServer(t, slowSrv)
	req := modelstore.IngestTreeRequest{
		Namespace:  "team-a",
		ForgerName: "qwen-forger",
		PodName:    "sb-1",
		PodUID:     "uid-1",
	}

	// Explicit WithIngestTimeout enforces a short client timeout.
	shortClient, err := NewIngestClient(
		WithIngestTokenFile(tokenPath),
		WithIngestInsecureSkipVerify(true),
		WithIngestTimeout(30*time.Millisecond),
	)
	require.NoError(t, err)
	_, err = shortClient.IngestTree(context.Background(), host, port, req)
	require.Error(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// Default client without explicit WithIngestTimeout honors a longer per-call context deadline
	// rather than clamping it to c.timeout when c.timeout is shorter than the caller's budget.
	customDefaultClient, err := NewIngestClient(
		WithIngestTokenFile(tokenPath),
		WithIngestInsecureSkipVerify(true),
	)
	require.NoError(t, err)
	customDefaultClient.timeout = 30 * time.Millisecond // simulate baseline shorter than per-call budget

	// Without a caller deadline, fallback c.timeout (30ms) triggers DeadlineExceeded.
	_, err = customDefaultClient.IngestTree(context.Background(), host, port, req)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// With a per-call context deadline (e.g. IngestTimeoutForBytes(16<<30)), the longer deadline wins.
	longCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := customDefaultClient.IngestTree(longCtx, host, port, req)
	require.NoError(t, err)
	require.Equal(t, manifestDigest, resp.ManifestDigest)
}
