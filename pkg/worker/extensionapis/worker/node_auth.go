package worker

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	authenticationv1 "k8s.io/api/authentication/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	klog "k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	"gpustack.ai/gpustack/pkg/devicemanager"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/system"
	"gpustack.ai/gpustack/pkg/utils/httpx"
	"gpustack.ai/gpustack/pkg/worker/kuberess"
)

const (
	_nodeTokenExpirationSeconds        = int64(3600)
	_nodeTokenRefreshMargin            = 5 * time.Minute
	_nodeTokenMintTimeout              = 10 * time.Second
	_defaultWorkerServiceAccount       = "gpustack-operator-worker"
	_defaultModelManagerServiceAccount = "gpustack-operator-model-manager"
	_defaultModelManagerCAFile         = "/var/run/gpustack/model-manager-certs/ca.crt"
)

// Package-level path and server-name hooks overridable in tests.
var (
	_deviceManagerSnapshotTokenFile = devicemanager.SnapshotTokenFile
	_modelManagerIngestTokenFile    = modelstore.IngestTokenFile
	_modelManagerCAFile             = _defaultModelManagerCAFile
	_modelManagerServerName         = ""
)

type _cachedAudienceToken struct {
	token     string
	expiresAt time.Time
}

type _audienceTokenCache struct {
	mu      sync.Mutex
	entries map[string]_cachedAudienceToken
	flight  singleflight.Group
	now     func() time.Time
}

var _nodeTokenCache = &_audienceTokenCache{}

func (c *_audienceTokenCache) nowTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *_audienceTokenCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = nil
}

func (c *_audienceTokenCache) cached(audience string) (string, bool) {
	now := c.nowTime()
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[audience]; ok &&
		entry.token != "" &&
		now.Add(_nodeTokenRefreshMargin).Before(entry.expiresAt) {
		return entry.token, true
	}
	return "", false
}

// get resolves an audience-bound bearer token. It reads the projected token file on every call so
// kubelet rotations take effect immediately. When the projected file is absent and a loopback
// Kubernetes client is configured, it mints and caches a short-lived TokenRequest bound to
// audience. When neither exists, it returns an empty token so unauthenticated stub tests keep
// working without ever touching the default API-server credential.
func (c *_audienceTokenCache) get(ctx context.Context, audience, tokenFile string) (string, error) {
	if path := strings.TrimSpace(tokenFile); path != "" {
		b, err := os.ReadFile(path)
		if err == nil {
			token := strings.TrimSpace(string(b))
			if token == "" {
				return "", fmt.Errorf("projected token file %q is empty", path)
			}
			return token, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("read projected token file %q: %w", path, err)
		}
	}

	kubeClient := system.LoopbackKubeClient.Get()
	if kubeClient == nil {
		return "", nil
	}

	if token, ok := c.cached(audience); ok {
		return token, nil
	}

	ch := c.flight.DoChan(audience, func() (any, error) {
		if token, ok := c.cached(audience); ok {
			return token, nil
		}

		mintCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), _nodeTokenMintTimeout)
		defer cancel()

		tr, err := kubeClient.CoreV1().ServiceAccounts(kuberess.SystemNamespaceName).CreateToken(
			mintCtx,
			workerServiceAccountName(),
			&authenticationv1.TokenRequest{
				Spec: authenticationv1.TokenRequestSpec{
					Audiences:         []string{audience},
					ExpirationSeconds: ptr.To(_nodeTokenExpirationSeconds),
				},
			},
			meta.CreateOptions{},
		)
		if err != nil {
			if kerrors.IsNotFound(err) {
				klog.V(4).InfoS("service account token mint unavailable; omitting bearer token",
					"audience", audience, "err", err)
				return "", nil
			}
			return "", fmt.Errorf("mint %s token via TokenRequest: %w", audience, err)
		}
		token := strings.TrimSpace(tr.Status.Token)
		if token == "" {
			klog.V(4).InfoS("service account token mint returned empty token; omitting bearer token",
				"audience", audience)
			return "", nil
		}

		expiresAt := tr.Status.ExpirationTimestamp.Time
		if expiresAt.IsZero() {
			expiresAt = c.nowTime().Add(time.Duration(_nodeTokenExpirationSeconds) * time.Second)
		}

		c.mu.Lock()
		if c.entries == nil {
			c.entries = make(map[string]_cachedAudienceToken)
		}
		c.entries[audience] = _cachedAudienceToken{
			token:     token,
			expiresAt: expiresAt,
		}
		c.mu.Unlock()

		return token, nil
	})

	select {
	case <-ctx.Done():
		return "", fmt.Errorf("mint %s token: caller canceled while waiting for TokenRequest: %w", audience, ctx.Err())
	case res := <-ch:
		if res.Err != nil {
			return "", res.Err
		}
		return res.Val.(string), nil
	}
}

func workerServiceAccountName() string {
	if sa := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_NAME")); sa != "" {
		return sa
	}
	if sa := strings.TrimSpace(kuberess.SystemRoutingServiceName); sa != "" {
		return sa
	}
	return _defaultWorkerServiceAccount
}

// deviceManagerSnapshotToken resolves an audience-bound gpustack-device-manager bearer token.
func deviceManagerSnapshotToken(ctx context.Context) (string, error) {
	return _nodeTokenCache.get(ctx, devicemanager.SnapshotAudience, _deviceManagerSnapshotTokenFile)
}

// modelManagerIngestToken resolves an audience-bound gpustack-model-ingest bearer token.
func modelManagerIngestToken(ctx context.Context) (string, error) {
	return _nodeTokenCache.get(ctx, modelstore.IngestAudience, _modelManagerIngestTokenFile)
}

// noRedirect prevents HTTP clients from following redirects and forwarding bearer credentials
// to another destination.
func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func modelManagerTLSServerName() string {
	if sn := strings.TrimSpace(_modelManagerServerName); sn != "" {
		return sn
	}
	sa := strings.TrimSpace(system.ModelManagerServiceAccount.Get())
	if sa == "" {
		sa = _defaultModelManagerServiceAccount
	}
	return fmt.Sprintf("%s.%s.svc.cluster.local", sa, kuberess.SystemNamespaceName)
}

// _pluginDownloadsUnauthClient is used only when no bearer token is sent and no model-manager CA
// bundle exists on disk (for example, local stub unit tests).
var _pluginDownloadsUnauthClient = &http.Client{
	Transport: httpx.Transport(httpx.TransportOptions().WithoutProxy().WithTLSClientConfig(
		&tls.Config{InsecureSkipVerify: true}, // nolint: gosec
	)),
	CheckRedirect: noRedirect,
}

type _caClientCache struct {
	mu         sync.Mutex
	caPEM      []byte
	serverName string
	client     *http.Client
}

var _pluginDownloadsClientCache = &_caClientCache{}

func (c *_caClientCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.caPEM = nil
	c.serverName = ""
	c.client = nil
}

// pluginDownloadsHTTPClient returns a redirect-disabled, proxy-disabled HTTP client for
// model-manager /model/downloads requests. Whenever a bearer token is being sent
// (requireVerifiedTLS=true), it fails closed if the model-manager CA bundle is missing or invalid
// and never falls back to unverified TLS.
func pluginDownloadsHTTPClient(requireVerifiedTLS bool) (*http.Client, error) {
	caFile := strings.TrimSpace(_modelManagerCAFile)
	if caFile == "" {
		caFile = _defaultModelManagerCAFile
	}

	pemBytes, err := os.ReadFile(caFile)
	if err != nil {
		if requireVerifiedTLS || !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read model-manager CA file %q: %w; refusing unverified TLS", caFile, err)
		}
		return _pluginDownloadsUnauthClient, nil
	}

	serverName := modelManagerTLSServerName()

	_pluginDownloadsClientCache.mu.Lock()
	defer _pluginDownloadsClientCache.mu.Unlock()
	if _pluginDownloadsClientCache.client != nil &&
		_pluginDownloadsClientCache.serverName == serverName &&
		bytes.Equal(_pluginDownloadsClientCache.caPEM, pemBytes) {
		return _pluginDownloadsClientCache.client, nil
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("model-manager CA file %q contains no valid PEM certificates", caFile)
	}

	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
		ServerName: serverName,
	}
	client := &http.Client{
		Transport:     httpx.Transport(httpx.TransportOptions().WithoutProxy().WithTLSClientConfig(tlsCfg)),
		CheckRedirect: noRedirect,
	}

	_pluginDownloadsClientCache.caPEM = bytes.Clone(pemBytes)
	_pluginDownloadsClientCache.serverName = serverName
	_pluginDownloadsClientCache.client = client
	return client, nil
}
