package registryexport

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"gpustack.ai/gpustack/pkg/modelartifact"
)

// userAgent names the plugin to the registry.
const userAgent = "gpustack-operator"

// maxErrorBody bounds the error document read from a refusal.
const maxErrorBody = 64 << 10

// client is an OCI Distribution API client for one repository on one registry. It authenticates
// every request with the credential it was built with, by basic auth or by the bearer token a
// challenge asks for, and follows an https redirect the registry sends, at most five, while the
// credential stays scoped to the registry the profile configured.
//
// The credential is the client's and the client's alone; nothing here logs it or hands it out.
type client struct {
	http     *http.Client
	host     string // the registry, host and port
	repo     string // the repository path
	username string
	password string
	// token is the bearer token a challenge asked for, reused until the registry refuses it.
	token string
}

// errCredentialRefused marks a challenge the credential must not answer: a realm that is not the
// configured registry's own https host, or that carries a userinfo. It ends the export as
// AccessDenied; nothing was sent.
var errCredentialRefused = errors.New("the credential is not sent to the realm the challenge names")

// errDigestMismatch marks a manifest put the registry answered with a digest other than the
// manifest's own: the export fails rather than record a digest the bytes do not address.
var errDigestMismatch = errors.New("DigestMismatch: the registry's answer for a manifest put is not the manifest's own digest")

// manifestAccept is what a manifest request offers to consume: the OCI media type this client
// pushes and the Docker schema 2 one a registry that predates OCI answers with.
const manifestAccept = MediaTypeManifest + ", application/vnd.docker.distribution.manifest.v2+json"

// codeDigestInvalid is the registry's error code for an upload that does not hash to the digest
// its closing PUT claimed.
const codeDigestInvalid = "DIGEST_INVALID"

// httpError is a refusal the registry answered with. Code is the registry's own error code,
// such as NAME_UNKNOWN, when its body carried one.
type httpError struct {
	Status int
	Code   string
	Method string
	Path   string
}

func (e *httpError) Error() string {
	msg := fmt.Sprintf("the registry answered %d %s to %s %s", e.Status, http.StatusText(e.Status), e.Method, e.Path)
	if e.Code != "" {
		msg += " (" + e.Code + ")"
	}

	return msg
}

// newClient builds the client for host and repo over the plugin's HTTP client, which carries the
// proxy and the CA bundle. An empty username admits anonymous requests.
func newClient(httpClient *http.Client, host, repo, username, password string) *client {
	return &client{http: httpClient, host: host, repo: repo, username: username, password: password}
}

// apiURL is a URL under the repository's path in the registry's API.
func (c *client) apiURL(resource string) *url.URL {
	return &url.URL{Scheme: "https", Host: c.host, Path: "/v2/" + c.repo + "/" + resource}
}

// errRedirectInsecure marks an answer that points the export at plain http: a redirect to
// follow or an upload location to use. The bytes and the credential would travel in the clear,
// so the export refuses it whatever it promises.
var errRedirectInsecure = errors.New("RedirectInsecure: the registry pointed the export at plain http")

// send sends one request, authenticating it, and repeats it once with the credentials a 401
// challenge asks for. A body that can be sent again is rewound to its start for the repeat; a
// body that cannot is not repeated, and the 401 stands as though the credential was refused.
// length, when not negative, is the body's size and is sent as its Content-Length, so a body of
// known size is not chunked; accept, when not empty, is the Accept the request carries.
// replay, when the body is a stream, re-opens it so a 307 or 308 redirect can carry the same
// bytes to the location the registry names; a body held in bytes already carries one.
func (c *client) send(
	ctx context.Context, method string, u *url.URL, body io.Reader, contentType, accept string, length int64,
	replay func() (io.ReadCloser, error),
) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	if replay != nil {
		// shortcut: a body replayed by GetBody is read to its end by the transport but not closed
		// when a layer PATCH is redirected; revisit when a registry redirects blob uploads.
		req.GetBody = replay
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if length >= 0 {
		req.ContentLength = length
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}
	challenge := resp.Header.Get("WWW-Authenticate")
	_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
	_ = resp.Body.Close()
	if err != nil || c.username == "" {
		return nil, &httpError{Status: resp.StatusCode, Method: method, Path: u.Path}
	}
	// Only a request without a body, or with a body that can be sent again, is repeated: a
	// stream that was sent once cannot be sent twice. Every push opens with a request without
	// a body, so a bearer handshake has happened before any stream is sent.
	replayable := body == nil
	if _, ok := body.(replayer); ok {
		replayable = true
	}
	if c.token != "" || !replayable || !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
		// The credential was already sent, or the challenge names a scheme this client does not speak.
		return nil, &httpError{Status: resp.StatusCode, Method: method, Path: u.Path}
	}
	if err := c.fetchToken(ctx, challenge); err != nil {
		return nil, err
	}
	// The first attempt consumed the body. A body that can be sent again is rewound, so the
	// repeated request carries the same bytes and the same length, not an empty one.
	if r, ok := body.(replayer); ok {
		if _, err := r.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("rewind the body of %s %s to resend it: %w", method, u.Path, err)
		}
	}
	req2, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	req2.Header = req.Header.Clone()
	req2.GetBody = req.GetBody
	req2.ContentLength = req.ContentLength
	resp, err = c.do(req2)
	if err != nil {
		return nil, err
	}

	return resp, nil
}

// do adds the credential to a request and sends it. The credential travels to the configured
// registry's own https endpoint alone: any other scheme or host, wherever a location or a
// redirect points, carries none, so a foreign upload location answers for itself. A redirect
// the client's policy returns here, one that leaves https or one past the cap, is refused: the
// one that leaves https by name, the other as an answer the export does not follow.
func (c *client) do(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme == "https" && strings.EqualFold(req.URL.Host, c.host) {
		switch {
		case c.token != "":
			req.Header.Set("Authorization", "Bearer "+c.token)
		case c.username != "":
			req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(c.username+":"+c.password)))
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := resp.Header.Get("Location")
		_ = resp.Body.Close()
		if target, perr := req.URL.Parse(loc); perr == nil && target.Scheme != "" && target.Scheme != "https" {
			return nil, fmt.Errorf("%w: %s %s redirects to %s", errRedirectInsecure, req.Method, req.URL.Path, loc)
		}
		return nil, fmt.Errorf("the registry redirected %s %s to %s, which the export does not follow",
			req.Method, req.URL.Path, loc)
	}

	return resp, nil
}

// pushRequestTimeout bounds one registry request by the bytes it may carry: the base covers
// the round trips, and each MiB adds a second, so a slow link is not cut under a large tree.
// The handshake keeps the base alone.
func pushRequestTimeout(bodyBytes int64) time.Duration {
	return modelartifact.DefaultRequestTimeout + time.Duration(bodyBytes>>20)*time.Second
}

var challengeParam = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9_]*)="([^"]*)"`)

// fetchToken performs the bearer handshake: it asks the realm the challenge names for a token,
// with the credential, and keeps the token for the requests that follow.
func (c *client) fetchToken(ctx context.Context, challenge string) error {
	// The handshake keeps a fixed deadline, whatever the sizes of the requests around it.
	ctx, cancel := context.WithTimeout(ctx, modelartifact.DefaultRequestTimeout)
	defer cancel()
	params := map[string]string{}
	for _, m := range challengeParam.FindAllStringSubmatch(challenge, -1) {
		params[m[1]] = m[2]
	}
	// The credential travels to the configured registry's own host over https and nowhere
	// else: a challenge naming another host, another scheme or a userinfo is refused, whatever
	// it promises, rather than answered with the credential.
	realm, err := url.Parse(params["realm"])
	switch {
	case params["realm"] == "" || err != nil || realm.Scheme != "https" || realm.Host == "" || realm.User != nil:
		return fmt.Errorf("%w: the challenge names no plain https realm", errCredentialRefused)
	case realm.Host != c.host:
		// The rule stands: the credential travels only to the configured registry host. The
		// diagnosis is the topology, not a refusal: this registry authenticates on a host the
		// profile cannot name.
		return fmt.Errorf("%w: the registry on %q authenticates on the separate host %q, which this profile does not support",
			errCredentialRefused, c.host, realm.Host)
	}
	scope := params["scope"]
	if scope == "" {
		scope = "repository:" + c.repo + ":pull,push"
	}
	q := url.Values{"scope": {scope}}
	if params["service"] != "" {
		q.Set("service", params["service"])
	}
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	if c.username != "" {
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(c.username+":"+c.password)))
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return &httpError{Status: resp.StatusCode, Method: http.MethodGet, Path: req.URL.Path}
	}
	var tok struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxErrorBody)).Decode(&tok); err != nil {
		return fmt.Errorf("the token service's answer does not parse: %w", err)
	}
	if tok.Token == "" {
		tok.Token = tok.AccessToken
	}
	if tok.Token == "" {
		return errors.New("the token service returned no token")
	}
	c.token = tok.Token

	return nil
}

// uploadBlob streams a blob to the repository in the chunked upload the distribution API
// defines: a POST opens the upload, a PATCH sends the bytes, and a PUT naming the digest closes
// it. The registry verifies the digest when it closes the upload.
//
// A body that is not a *bytes.Reader is sent with chunked transfer encoding, which is why the
// PATCH is used rather than one PUT of an unknown length.
func (c *client) uploadBlob(ctx context.Context, desc Descriptor, body io.Reader, reopen func() (io.ReadCloser, error)) error {
	// The registry transport carries no client-level timeout, which would bound a whole
	// streamed PATCH that cannot resume: this upload session gets one deadline, scaled from
	// the bytes it may carry.
	ctx, cancel := context.WithTimeout(ctx, pushRequestTimeout(desc.Size))
	defer cancel()
	resp, err := c.send(ctx, http.MethodPost, c.apiURL("blobs/uploads/"), nil, "", "", -1, nil)
	if err != nil {
		return err
	}
	location, err := c.location(resp)
	if err != nil {
		// The answer cannot be used; its body is closed so the connection does not leak.
		_ = resp.Body.Close()
		return opError("open the blob upload", err)
	}
	if err := discard(resp); err != nil {
		return opError("open the blob upload", err)
	}
	if location == nil {
		return opError("open the blob upload", errors.New("the registry opened no upload location"))
	}

	// The blob's size is on record, so the PATCH carries it as Content-Length rather than
	// chunking a stream of unknown length.
	resp, err = c.send(ctx, http.MethodPatch, location, body, "application/octet-stream", "", desc.Size, reopen)
	if err != nil {
		return opError("send the blob", err)
	}
	next, err := c.location(resp)
	if err != nil {
		// The answer cannot be used; its body is closed so the connection does not leak.
		_ = resp.Body.Close()
		return opError("send the blob", err)
	}
	if next != nil {
		location = next
	}
	if err := discard(resp); err != nil {
		return opError("send the blob", err)
	}

	q := location.Query()
	q.Set("digest", desc.Digest)
	location.RawQuery = q.Encode()
	resp, err = c.send(ctx, http.MethodPut, location, nil, "", "", -1, nil)
	if err != nil {
		return opError("close the blob upload", err)
	}

	return opError("close the blob upload", discard(resp))
}

// putManifest stores the manifest under the reference and returns the digest the registry
// reports for it. An answer that names another digest than the manifest's own fails the put,
// and an absent header falls back to the manifest's own digest.
func (c *client) putManifest(ctx context.Context, reference string, img *Image) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, pushRequestTimeout(int64(len(img.Manifest.Body))))
	defer cancel()
	resp, err := c.send(ctx, http.MethodPut, c.apiURL("manifests/"+reference),
		bytes.NewReader(img.Manifest.Body), img.Manifest.MediaType, manifestAccept, -1, nil)
	if err != nil {
		return "", opError("put the manifest", err)
	}
	if err := discard(resp); err != nil {
		return "", opError("put the manifest", err)
	}
	digest := resp.Header.Get("Docker-Content-Digest")
	if digest != "" && digest != img.Manifest.Digest {
		return "", opError("put the manifest", fmt.Errorf("%w: the registry answered %q, the manifest's own digest is %q",
			errDigestMismatch, digest, img.Manifest.Digest))
	}
	if digest == "" {
		digest = img.Manifest.Digest
	}

	return digest, nil
}

// hasManifest asks whether the registry holds the manifest digest. A 404 is a plain false.
func (c *client) hasManifest(ctx context.Context, digest string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, pushRequestTimeout(0))
	defer cancel()
	resp, err := c.send(ctx, http.MethodHead, c.apiURL("manifests/"+digest), nil, "", manifestAccept, -1, nil)
	if err != nil {
		return false, opError("ask for the manifest", err)
	}
	if err := discard(resp); err != nil {
		var he *httpError
		if errors.As(err, &he) && he.Status == http.StatusNotFound {
			return false, nil
		}
		return false, opError("ask for the manifest", err)
	}

	return true, nil
}

// location reads the upload location a response carries, relative to the request or absolute.
// Only https is followed, relative or absolute: a location on another https host is one a
// registry offloading its blobs to object storage names, and it answers for itself with its
// own grant, so no credential travels with the upload. A location on plain http is refused
// whatever it promises.
func (c *client) location(resp *http.Response) (*url.URL, error) {
	loc := resp.Header.Get("Location")
	if loc == "" {
		return nil, nil
	}
	base := &url.URL{Scheme: "https", Host: c.host}
	ref, err := base.Parse(loc)
	if err != nil {
		return nil, fmt.Errorf("the upload location %q does not parse: %w", loc, err)
	}
	if ref.Scheme != "https" {
		return nil, fmt.Errorf("%w: the upload location %q is not https", errRedirectInsecure, loc)
	}

	return ref, nil
}

// discard reads a successful answer's body, so the connection is reused, and turns a refusal
// into the error it is. ok lists the statuses that are not refusals.
func discard(resp *http.Response) error {
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return responseError(resp)
	}
	_, err := io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))

	return err
}

// responseError turns a refusal into an httpError, with the registry's error code when it sent one.
func responseError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	method, path := "", ""
	if resp.Request != nil {
		method, path = resp.Request.Method, resp.Request.URL.Path
	}
	he := &httpError{Status: resp.StatusCode, Method: method, Path: path}
	var doc struct {
		Errors []struct {
			Code string `json:"code"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &doc) == nil && len(doc.Errors) > 0 {
		he.Code = doc.Errors[0].Code
	}

	return he
}

// operationError names the step of a push a failure happened in.
type operationError struct {
	op  string
	err error
}

// replayer is a request body that can be sent again.
type replayer interface {
	Seek(int64, int) (int64, error)
}

func (e *operationError) Error() string { return e.op + ": " + e.err.Error() }
func (e *operationError) Unwrap() error { return e.err }

func opError(op string, err error) error {
	if err == nil {
		return nil
	}
	return &operationError{op: op, err: err}
}
