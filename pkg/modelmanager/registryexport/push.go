package registryexport

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	"gpustack.ai/gpustack/pkg/modelartifact"
)

// userAgent names the plugin to the registry.
const userAgent = "gpustack-operator"

// maxErrorBody bounds the error body drained when discarding a refused response.
const maxErrorBody = 64 << 10

// maxRedirects bounds the HTTPS redirect chain the export transport follows.
const maxRedirects = 5

// errCredentialRefused marks a challenge or request the credential must not answer: a Bearer
// token realm outside the configured registry host and allowedAuthHosts, a non-https realm, or
// a URL carrying userinfo. It ends the export as AccessDenied; nothing was sent.
var errCredentialRefused = errors.New("the credential is not sent to the realm the challenge names")

// errForeignAuthChallenge marks a 401 or 403 from a host outside the configured registry and
// allowedAuthHosts, such as an object-storage upload location whose pre-signed URL expired. It
// is retried as RegistryUnavailable without re-reading credentials.
var errForeignAuthChallenge = errors.New("an upload location off the registry refused its request")

// errDigestMismatch marks a manifest put the registry answered with a digest other than the
// manifest's own: the export fails rather than record a digest the bytes do not address.
var errDigestMismatch = errors.New("DigestMismatch: the registry's answer for a manifest put is not the manifest's own digest")

// errRedirectInsecure marks an answer that points the export at plain http: a redirect to follow
// or an upload location to use. The bytes and the credential would travel in the clear, so the
// export refuses it whatever it promises.
var errRedirectInsecure = errors.New("RedirectInsecure: the registry pointed the export at plain http")

// errPlainHTTPPing marks the localhost/RFC1918 plain-HTTP ping fallback that go-containerregistry
// races beside HTTPS. Refusing it with a distinct sentinel keeps an HTTPS TLS failure retryable
// rather than misclassified as a server-issued insecure redirect.
var errPlainHTTPPing = errors.New("plain http registry ping is disallowed")

// policyTransport wraps the base HTTP transport to enforce export security and reliability
// invariants under go-containerregistry/pkg/v1/remote:
//   - HTTPS only on every request and redirect
//   - At most 5 redirects
//   - Credentials scoped strictly to {host} union allowedAuthHosts (case-insensitive, :443-normalized)
//   - Foreign-host 401/403 mapped to retryable errForeignAuthChallenge
//   - Manifest PUT Docker-Content-Digest verified against expectedManifestDigest
//   - URL queries and userinfo scrubbed from returned errors
type policyTransport struct {
	host                   string
	allowedAuthHosts       map[string]struct{}
	client                 *http.Client
	expectedManifestDigest string
}

var _ http.RoundTripper = (*policyTransport)(nil)

func newPolicyTransport(base http.RoundTripper, host string, allowedAuthHosts []string, expectedManifestDigest string) *policyTransport {
	allowed := make(map[string]struct{}, len(allowedAuthHosts)+1)
	if nh := normalizeHTTPSHost(host); nh != "" {
		allowed[nh] = struct{}{}
	}
	for _, h := range allowedAuthHosts {
		if nh := normalizeHTTPSHost(h); nh != "" {
			allowed[nh] = struct{}{}
		}
	}
	pt := &policyTransport{
		host:                   host,
		allowedAuthHosts:       allowed,
		expectedManifestDigest: expectedManifestDigest,
	}
	pt.client = &http.Client{
		Transport:     base,
		Timeout:       0,
		CheckRedirect: pt.checkRedirect,
	}
	return pt
}

func (p *policyTransport) isAllowedAuthHost(h string) bool {
	nh := normalizeHTTPSHost(h)
	if nh == "" {
		return false
	}
	_, ok := p.allowedAuthHosts[nh]
	return ok
}

func (p *policyTransport) checkRedirect(nextReq *http.Request, via []*http.Request) error {
	if nextReq.URL.Scheme != "https" {
		return fmt.Errorf("%w: %s %s redirects to %s",
			errRedirectInsecure, via[0].Method, via[0].URL.Path, scrubURL(nextReq.URL))
	}
	if nextReq.URL.User != nil {
		return fmt.Errorf("%w: %s %s redirects to %s with userinfo",
			errCredentialRefused, via[0].Method, via[0].URL.Path, scrubURL(nextReq.URL))
	}
	if len(via) > maxRedirects {
		return fmt.Errorf("the registry redirected %s %s past five redirects, which the export does not follow",
			via[0].Method, via[0].URL.Path)
	}
	if !p.isAllowedAuthHost(nextReq.URL.Host) {
		nextReq.Header.Del("Authorization")
	} else if auth := via[0].Header.Get("Authorization"); auth != "" && nextReq.Header.Get("Authorization") == "" {
		nextReq.Header.Set("Authorization", auth) // nolint: gosec // host is verified HTTPS and in allowedAuthHosts
	}
	return nil
}

func (p *policyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil {
		return nil, errors.New("request URL is nil")
	}
	hasAuth := req.Header.Get("Authorization") != ""
	if req.URL.Scheme != "https" {
		if req.Method == http.MethodGet && req.URL.Path == "/v2/" && !hasAuth && sameHTTPSHost(req.URL.Host, p.host) {
			return nil, errPlainHTTPPing
		}
		if hasAuth {
			return nil, fmt.Errorf("%w: the challenge names non-https realm %s", errCredentialRefused, scrubURL(req.URL))
		}
		return nil, fmt.Errorf("%w: request to %s is not https", errRedirectInsecure, scrubURL(req.URL))
	}
	if req.URL.User != nil {
		return nil, fmt.Errorf("%w: URL %s carries userinfo", errCredentialRefused, scrubURL(req.URL))
	}
	if hasAuth && !p.isAllowedAuthHost(req.URL.Host) {
		return nil, fmt.Errorf("%w: the registry on %q authenticates on the separate host %q, which is not listed in allowedAuthHosts",
			errCredentialRefused, p.host, req.URL.Host)
	}

	outReq := req.Clone(req.Context())
	outReq.RequestURI = ""
	resp, err := p.client.Do(outReq)
	if err != nil {
		return nil, scrubError(err)
	}

	respHost := outReq.URL.Host
	if resp.Request != nil && resp.Request.URL != nil {
		respHost = resp.Request.URL.Host
	}
	if !p.isAllowedAuthHost(respHost) &&
		(resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%w: %s %s answered %d", errForeignAuthChallenge, req.Method, respHost, resp.StatusCode)
	}

	if p.expectedManifestDigest != "" &&
		req.Method == http.MethodPut &&
		strings.Contains(req.URL.Path, "/manifests/") &&
		resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if got := resp.Header.Get("Docker-Content-Digest"); got != "" && got != p.expectedManifestDigest {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
			_ = resp.Body.Close()
			return nil, fmt.Errorf("%w: the registry answered %q, the manifest's own digest is %q",
				errDigestMismatch, got, p.expectedManifestDigest)
		}
	}

	// When go-containerregistry's bearerTransport refreshes an expired token on 401 it retries
	// the same *http.Request directly. Rewind lazily via GetBody so the retry sends full bytes
	// without leaking an opened reader when no retry occurs.
	if resp.StatusCode == http.StatusUnauthorized &&
		p.isAllowedAuthHost(respHost) &&
		req.GetBody != nil &&
		len(resp.Header.Values("Www-Authenticate")) > 0 {
		req.Body = &lazyReplayBody{getBody: req.GetBody}
	}

	return resp, nil
}

// lazyReplayBody defers calling GetBody until the first Read so no file descriptor is opened
// unless a retry actually consumes the request body.
type lazyReplayBody struct {
	getBody func() (io.ReadCloser, error)
	rc      io.ReadCloser
}

func (b *lazyReplayBody) Read(p []byte) (int, error) {
	if b.rc == nil {
		rc, err := b.getBody()
		if err != nil {
			return 0, err
		}
		b.rc = rc
	}
	return b.rc.Read(p)
}

func (b *lazyReplayBody) Close() error {
	if b.rc == nil {
		return nil
	}
	return b.rc.Close()
}

// normalizeHTTPSHost canonicalizes an HTTPS host string to lowercase host:port with default port 443.
func normalizeHTTPSHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	if h == "" {
		return ""
	}
	if host, port, err := net.SplitHostPort(h); err == nil {
		if port == "" {
			port = "443"
		}
		return net.JoinHostPort(host, port)
	}
	bare := strings.TrimPrefix(strings.TrimSuffix(h, "]"), "[")
	return net.JoinHostPort(bare, "443")
}

// sameHTTPSHost reports whether a and b name the same HTTPS host, ignoring case and explicit :443.
func sameHTTPSHost(a, b string) bool {
	na, nb := normalizeHTTPSHost(a), normalizeHTTPSHost(b)
	return na != "" && na == nb
}

// pushRequestTimeout bounds a push attempt using both uncompressed and compressed sizes so
// highly compressible trees still receive sufficient time for upload and registry verification.
func pushRequestTimeout(uncompressedBytes, compressedBytes int64) time.Duration {
	total := max(uncompressedBytes, 0) + max(compressedBytes, 0)
	return modelartifact.DefaultRequestTimeout + time.Duration(total>>20)*time.Second
}

// scrubURL returns u without userinfo, query parameters, or fragment so pre-signed signatures
// and embedded credentials never appear in errors or logs.
func scrubURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	cp := *u
	cp.User = nil
	cp.RawQuery = ""
	cp.Fragment = ""
	return cp.String()
}

// scrubURLString removes userinfo, query parameters, and fragment from a raw URL string.
func scrubURLString(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		if i := strings.IndexByte(raw, '?'); i >= 0 {
			return raw[:i]
		}
		return raw
	}
	return scrubURL(u)
}

// scrubError strips URL query strings and userinfo from url.Error and transport.Error values
// before they are logged or returned.
func scrubError(err error) error {
	if err == nil {
		return nil
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		ue.URL = scrubURLString(ue.URL)
	}
	var te *transport.Error
	if errors.As(err, &te) && te.Request != nil && te.Request.URL != nil {
		cloned := *te.Request
		u := *te.Request.URL
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		cloned.URL = &u
		te.Request = &cloned
	}
	return err
}
