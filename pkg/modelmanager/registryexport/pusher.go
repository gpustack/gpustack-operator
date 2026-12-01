package registryexport

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelartifact"
	"gpustack.ai/gpustack/pkg/modelmanager/download"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
)

// ReasonSourceUnavailable is a tree the node no longer holds, so nothing can be exported.
const ReasonSourceUnavailable = download.ReasonSourceUnavailable

// Pusher pushes one export with the profile's configuration as it stands now. The endpoint, the
// proxy, the CA bundle and the credential are read from the API at push time and dropped when
// the attempt ends; none is kept here.
type Pusher struct {
	// Store is the node's cache; the tree is streamed from its published directory.
	Store *store.Store
	// Reader reads the node's NodeModelStore and the profile's Secret and ConfigMap live.
	Reader    ctrlcli.Reader
	NodeName  string
	Namespace string
}

// Attempt is how one push attempt ended.
type Attempt struct {
	Pushed       bool
	ImageDigest  string
	AttemptError *AttemptError
}

// AttemptError is why an attempt ended short of the registry. A terminal failure is not retried:
// nothing on this node would change before the next attempt.
type AttemptError struct {
	Reason   string
	Terminal bool
	Err      error
}

func (f *AttemptError) Error() string { return f.Reason + ": " + f.Err.Error() }

func terminal(reason string, err error) *AttemptError {
	return &AttemptError{Reason: reason, Terminal: true, Err: scrubError(err)}
}

func retryable(reason string, err error) *AttemptError {
	return &AttemptError{Reason: reason, Err: scrubError(err)}
}

// Attempt pushes rec's tree to its repository. onDigest hears the image's manifest digest
// before a byte leaves the node, so a crash mid-push leaves a digest the next start asks the
// registry for. The credential exists only inside this call, in the client it builds.
//
// The push runs once, and once more when the registry refuses the credential it was offered:
// a token expires under a long upload, or the Secret rotated while the push ran. The Secret is
// read again for that one retry, and never a third time.
func (p *Pusher) Attempt(ctx context.Context, rec *Record, onDigest func(string) error) Attempt {
	profile, hub, fail := p.profile(ctx, rec.Profile)
	if fail != nil {
		return Attempt{AttemptError: fail}
	}
	host, err := RegistryHost(profile.Endpoint)
	if err != nil {
		return Attempt{AttemptError: terminal(ReasonInvalidRequest, err)}
	}
	tag, err := tagReference(host, *rec)
	if err != nil {
		return Attempt{AttemptError: terminal(ReasonInvalidRequest, err)}
	}
	ca, fail := p.caBundle(ctx, profile.CABundleConfigMap)
	if fail != nil {
		return Attempt{AttemptError: fail}
	}
	cred, fail := p.credential(ctx, profile.CredentialSecretRef)
	if fail != nil {
		return Attempt{AttemptError: fail}
	}

	res := p.push(ctx, rec, onDigest, host, tag, hub, ca, cred, profile.AllowedAuthHosts)
	if res.AttemptError != nil && credentialRefused(res.AttemptError.Err) {
		cred, fail = p.credential(ctx, profile.CredentialSecretRef)
		if fail != nil {
			return Attempt{ImageDigest: res.ImageDigest, AttemptError: fail}
		}
		res = p.push(ctx, rec, onDigest, host, tag, hub, ca, cred, profile.AllowedAuthHosts)
	}

	return res
}

// push is one pass over the registry: reconciliation by digest when ImageDigest is recorded,
// then single-pass image construction and upload via go-containerregistry/pkg/v1/remote.
func (p *Pusher) push(
	ctx context.Context, rec *Record, onDigest func(string) error,
	host string, tag name.Tag, hub workercore.NodeModelStoreHub, ca []byte, cred credential,
	allowedAuthHosts []string,
) Attempt {
	httpClient, err := modelartifact.NewHTTPClient(modelartifact.HTTPClientOptions{
		HTTPSProxy: hub.HTTPSProxy, NoProxy: hub.NoProxy, CABundle: ca,
	})
	if err != nil {
		return Attempt{AttemptError: terminal(ReasonInvalidRequest, err)}
	}
	defer httpClient.CloseIdleConnections()

	auth := authenticatorFor(cred)
	noRetry := func(error) bool { return false }

	// An earlier attempt may have landed: ask the registry for the image by digest first.
	// Head obtains its own pull-scoped token, independent of Write's pull,push scope.
	if rec.ImageDigest != "" {
		ref, err := digestReference(host, *rec)
		if err != nil {
			return Attempt{AttemptError: terminal(ReasonInvalidRequest, err)}
		}
		headTransport := newPolicyTransport(httpClient.Transport, host, allowedAuthHosts, "")
		headCtx, headCancel := context.WithTimeout(ctx, modelartifact.DefaultRequestTimeout)
		_, err = remote.Head(ref,
			remote.WithContext(headCtx),
			remote.WithAuth(auth),
			remote.WithTransport(headTransport),
			remote.WithUserAgent(userAgent),
			remote.WithRetryPredicate(noRetry),
			remote.WithRetryStatusCodes(),
		)
		headCancel()
		if err == nil {
			return Attempt{Pushed: true, ImageDigest: rec.ImageDigest}
		}
		var te *transport.Error
		isHeadNotFound := errors.As(err, &te) && te.StatusCode == http.StatusNotFound &&
			(te.Request == nil || te.Request.Method == http.MethodHead)
		if !isHeadNotFound {
			return Attempt{AttemptError: classify(err, false)}
		}
	}

	hex := store.HexOf(rec.Digest)
	if !p.Store.IsPublished(hex) {
		return Attempt{AttemptError: terminal(ReasonSourceUnavailable,
			fmt.Errorf("the tree %s is no longer published on this node", hex))}
	}
	exportTmpDir := filepath.Join(p.Store.Root(), "exports")
	// One push runs at a time per node; sweep any stale temp layer left behind by a prior crash
	// outside store's partial/ layout so Store.Partials() never encounters a regular file.
	if stale, globErr := filepath.Glob(filepath.Join(exportTmpDir, ".registryexport-layer-*.tar.gz")); globErr == nil {
		for _, f := range stale {
			_ = os.Remove(f)
		}
	}
	img, err := buildImage(p.Store.PublishedTree(hex), exportTmpDir, *rec)
	if err != nil {
		return Attempt{AttemptError: retryable(ReasonSourceUnavailable, err)}
	}
	defer func() { _ = img.Close() }()

	manifestDigest := img.ManifestDigest()
	// The digest is on record before any upload is opened, so nothing leaves the node unnamed.
	if err := onDigest(manifestDigest); err != nil {
		return Attempt{AttemptError: retryable(ReasonRegistryExportUnavailable, err)}
	}

	writeTransport := newPolicyTransport(httpClient.Transport, host, allowedAuthHosts, manifestDigest)
	writeCtx, writeCancel := context.WithTimeout(ctx, pushRequestTimeout(img.uncompressedSize, img.compressedSize))
	defer writeCancel()

	err = remote.Write(tag, img,
		remote.WithContext(writeCtx),
		remote.WithAuth(auth),
		remote.WithTransport(writeTransport),
		remote.WithUserAgent(userAgent),
		remote.WithJobs(1),
		remote.WithRetryPredicate(noRetry),
		remote.WithRetryStatusCodes(),
	)
	if err != nil {
		return Attempt{ImageDigest: manifestDigest, AttemptError: classify(err, false)}
	}

	return Attempt{Pushed: true, ImageDigest: manifestDigest}
}

func authenticatorFor(cred credential) authn.Authenticator {
	if cred.username == "" && cred.password == "" {
		return authn.Anonymous
	}
	return authn.FromConfig(authn.AuthConfig{
		Username: cred.username,
		Password: cred.password,
		Auth:     base64.StdEncoding.EncodeToString([]byte(cred.username + ":" + cred.password)),
	})
}

// credentialRefused reports whether the registry declined the offered credential (401/403 from
// the registry or an approved auth host), warranting one Secret re-read retry. Foreign-host
// refusals and topology mismatches (errCredentialRefused) do not trigger a Secret retry.
func credentialRefused(err error) bool {
	if errors.Is(err, errForeignAuthChallenge) || errors.Is(err, errCredentialRefused) || errors.Is(err, errRedirectInsecure) {
		return false
	}
	var te *transport.Error
	if errors.As(err, &te) {
		return te.StatusCode == http.StatusUnauthorized || te.StatusCode == http.StatusForbidden
	}

	return false
}

// profile is the export profile the record names, read from the node's live object.
func (p *Pusher) profile(
	ctx context.Context, id string,
) (*workercore.NodeModelStoreRegistryExportProfile, workercore.NodeModelStoreHub, *AttemptError) {
	nms := new(workercore.NodeModelStore)
	if err := p.Reader.Get(ctx, ctrlcli.ObjectKey{Name: p.NodeName}, nms); err != nil {
		if kerrors.IsNotFound(err) {
			return nil, workercore.NodeModelStoreHub{}, terminal(ReasonRegistryExportUnavailable, err)
		}
		return nil, workercore.NodeModelStoreHub{}, retryable(ReasonRegistryExportUnavailable, err)
	}
	// The whole registryExport may be gone while a record waits: that is a profile that no
	// longer exists, which ends the export rather than the plugin.
	if nms.Spec.RegistryExport == nil {
		return nil, workercore.NodeModelStoreHub{}, terminal(ReasonRegistryExportUnavailable,
			fmt.Errorf("profile %q is no longer on the node's NodeModelStore", id))
	}
	for i := range nms.Spec.RegistryExport.Profiles {
		if nms.Spec.RegistryExport.Profiles[i].ID == id {
			return &nms.Spec.RegistryExport.Profiles[i], nms.Spec.Hub, nil
		}
	}

	return nil, workercore.NodeModelStoreHub{}, terminal(ReasonRegistryExportUnavailable,
		fmt.Errorf("profile %q is no longer on the node's NodeModelStore", id))
}

// caBundle is the PEM the export trusts beside the system pool. When ref is nil, nil is returned
// so the client trusts the system root CA pool only and never skips TLS verification.
func (p *Pusher) caBundle(ctx context.Context, ref *workercore.NodeModelStoreRegistryExportKeyRef) ([]byte, *AttemptError) {
	if ref == nil {
		return nil, nil
	}
	cm := new(core.ConfigMap)
	if err := p.Reader.Get(ctx, ctrlcli.ObjectKey{Namespace: p.Namespace, Name: ref.Name}, cm); err != nil {
		if kerrors.IsNotFound(err) {
			return nil, terminal(ReasonInvalidRequest, err)
		}
		return nil, retryable(ReasonInvalidRequest, err)
	}
	ca := []byte(cm.Data[ref.Key])
	if len(ca) == 0 {
		return nil, terminal(ReasonInvalidRequest,
			fmt.Errorf("the ConfigMap %q has no key %q", ref.Name, ref.Key))
	}

	return ca, nil
}

// credential is the push credential of one attempt: the Secret key's value as
// username:password, split at the first colon after trimming trailing CR/LF newlines. It is
// returned to the attempt and written nowhere.
func (p *Pusher) credential(
	ctx context.Context, ref workercore.NodeModelStoreRegistryExportKeyRef,
) (credential, *AttemptError) {
	secret := new(core.Secret)
	if err := p.Reader.Get(ctx, ctrlcli.ObjectKey{Namespace: p.Namespace, Name: ref.Name}, secret); err != nil {
		if kerrors.IsNotFound(err) {
			return credential{}, terminal(ReasonAccessDenied, err)
		}
		return credential{}, retryable(ReasonAccessDenied, err)
	}
	value := strings.TrimRight(string(secret.Data[ref.Key]), "\r\n")
	username, password, ok := strings.Cut(value, ":")
	if !ok {
		return credential{}, terminal(ReasonInvalidRequest,
			fmt.Errorf("the Secret %q key %q is not a username:password pair", ref.Name, ref.Key))
	}
	if username == "" && password == "" {
		return credential{}, terminal(ReasonAccessDenied,
			fmt.Errorf("the Secret %q key %q is empty", ref.Name, ref.Key))
	}

	return credential{username: username, password: password}, nil
}

type credential struct {
	username string
	password string
}

func hasTransportCode(te *transport.Error, code transport.ErrorCode) bool {
	for _, d := range te.Errors {
		if d.Code == code {
			return true
		}
	}
	return false
}

// classify maps registry and transport errors to the closed-vocabulary export reasons and
// terminal/retryable disposition.
func classify(err error, manifest bool) *AttemptError {
	err = scrubError(err)
	if errors.Is(err, errCredentialRefused) {
		return terminal(ReasonAccessDenied, err)
	}
	if errors.Is(err, errDigestMismatch) {
		return terminal(ReasonInvalidRequest, err)
	}
	if errors.Is(err, errRedirectInsecure) {
		return terminal(ReasonAccessDenied, err)
	}
	if errors.Is(err, errForeignAuthChallenge) {
		return retryable(ReasonRegistryUnavailable, err)
	}

	var te *transport.Error
	if !errors.As(err, &te) {
		return retryable(ReasonRegistryUnavailable, err)
	}

	isBlobClose := te.Request != nil &&
		te.Request.Method == http.MethodPut &&
		te.Request.URL != nil &&
		strings.Contains(te.Request.URL.Path, "/blobs/uploads/")
	if isBlobClose && hasTransportCode(te, transport.DigestInvalidErrorCode) {
		return retryable(ReasonSourceUnavailable, err)
	}

	switch te.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return terminal(ReasonAccessDenied, err)
	case http.StatusBadRequest, http.StatusMethodNotAllowed, http.StatusNotAcceptable,
		http.StatusGone, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType,
		http.StatusUnprocessableEntity:
		return terminal(ReasonInvalidRequest, err)
	case http.StatusNotFound:
		if manifest || hasTransportCode(te, transport.NameUnknownErrorCode) {
			return terminal(ReasonInvalidRequest, err)
		}
		if te.Request != nil && te.Request.URL != nil {
			p := te.Request.URL.Path
			if te.Request.Method == http.MethodPut && strings.Contains(p, "/manifests/") {
				return terminal(ReasonInvalidRequest, err)
			}
			if te.Request.Method == http.MethodPost && strings.Contains(p, "/blobs/uploads/") {
				return terminal(ReasonInvalidRequest, err)
			}
		}
	}

	return retryable(ReasonRegistryUnavailable, err)
}
