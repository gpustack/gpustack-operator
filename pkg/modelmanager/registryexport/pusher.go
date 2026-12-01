package registryexport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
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
	return &AttemptError{Reason: reason, Terminal: true, Err: err}
}

func retryable(reason string, err error) *AttemptError {
	return &AttemptError{Reason: reason, Err: err}
}

// Attempt pushes rec's tree to its repository. onDigest hears the image's manifest digest
// before a byte leaves the node, so a crash mid-push leaves a digest the next start asks the
// registry for. The credential exists only inside this call, in the client it builds.
//
// The push runs once, and once more when the registry refuses the credential it was offered
// after a handshake: a token expires under a long upload, or the Secret rotated while the push
// ran. The Secret is read again for that one retry, and never a third time.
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

	res := p.push(ctx, rec, onDigest, host, tag, hub, ca, cred)
	if res.AttemptError != nil && credentialRefused(res.AttemptError.Err) {
		cred, fail = p.credential(ctx, profile.CredentialSecretRef)
		if fail != nil {
			return Attempt{ImageDigest: res.ImageDigest, AttemptError: fail}
		}
		res = p.push(ctx, rec, onDigest, host, tag, hub, ca, cred)
	}

	return res
}

// push is one pass over the registry: the reconciliation by digest, then the upload of the image
// built from the published tree.
func (p *Pusher) push(
	ctx context.Context, rec *Record, onDigest func(string) error,
	host string, tag name.Tag, hub workercore.NodeModelStoreHub, ca []byte, cred credential,
) Attempt {
	httpClient, err := modelartifact.NewHTTPClient(modelartifact.HTTPClientOptions{
		HTTPSProxy: hub.HTTPSProxy, NoProxy: hub.NoProxy, CABundle: ca,
	})
	if err != nil {
		return Attempt{AttemptError: terminal(ReasonInvalidRequest, err)}
	}
	// The push transport carries no client-level timeout: it would bound a whole streamed blob
	// PATCH, which cannot resume. Each request carries its own deadline instead. Redirects are
	// followed while they stay on https and never past five: the credential travels only to the
	// endpoint the profile named, and a registry that offloads uploads to object storage works
	// through its own pre-signed locations.
	httpClient.Timeout = 0
	httpClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			// Never to plain http: the answer is returned to the caller, which refuses it by name.
			return http.ErrUseLastResponse
		}
		if len(via) > 5 {
			return fmt.Errorf("the registry redirected %s %s past five redirects, which the export does not follow",
				via[0].Method, via[0].URL.Path)
		}
		if !strings.EqualFold(req.URL.Host, host) {
			// The credential is scoped to the configured registry: Go would copy it to a host
			// it considers close enough, and a foreign location answers for itself.
			req.Header.Del("Authorization")
		}
		return nil
	}
	c := newClient(httpClient, host, rec.Repository, cred.username, cred.password)

	// An earlier attempt may have landed: the registry is asked for the image by digest first.
	if rec.ImageDigest != "" {
		ref, err := digestReference(host, *rec)
		if err != nil {
			return Attempt{AttemptError: terminal(ReasonInvalidRequest, err)}
		}
		held, err := c.hasManifest(ctx, ref.DigestStr())
		if err != nil {
			return Attempt{AttemptError: classify(err, false)}
		}
		if held {
			return Attempt{Pushed: true, ImageDigest: rec.ImageDigest}
		}
	}

	hex := store.HexOf(rec.Digest)
	if !p.Store.IsPublished(hex) {
		return Attempt{AttemptError: terminal(ReasonSourceUnavailable,
			fmt.Errorf("the tree %s is no longer published on this node", hex))}
	}
	img, err := buildImage(p.Store.PublishedTree(hex), *rec)
	if err != nil {
		return Attempt{AttemptError: retryable(ReasonSourceUnavailable, err)}
	}
	// The digest is on record before any upload is opened, so nothing leaves the node unnamed.
	if err := onDigest(img.Manifest.Digest); err != nil {
		return Attempt{AttemptError: retryable(ReasonRegistryExportUnavailable, err)}
	}

	stream, err := img.layerStream()
	if err != nil {
		return Attempt{ImageDigest: img.Manifest.Digest, AttemptError: retryable(ReasonSourceUnavailable, err)}
	}
	// img.layerStream re-opens the tree as the same gzip-compressed tar, so a redirect under the
	// upload replays the layer byte for byte; a re-open that fails ends the attempt as retryable.
	if err := c.uploadBlob(ctx, img.Layer, stream, img.layerStream); err != nil {
		_ = stream.Close()
		return Attempt{ImageDigest: img.Manifest.Digest, AttemptError: classify(err, false)}
	}
	_ = stream.Close()
	if err := c.uploadBlob(ctx, img.Config.descriptor(), bytes.NewReader(img.Config.Body), nil); err != nil {
		return Attempt{ImageDigest: img.Manifest.Digest, AttemptError: classify(err, false)}
	}
	reported, err := c.putManifest(ctx, tag.TagStr(), img)
	if err != nil {
		return Attempt{ImageDigest: img.Manifest.Digest, AttemptError: classify(err, true)}
	}

	return Attempt{Pushed: true, ImageDigest: reported}
}

// credentialRefused says the registry declined the credential this pass offered: the 401 of an
// expired token or a rotated Secret, or a 403. A credential the registry never took is one the
// next pass reads again; a failure of any other kind is not a credential's.
func credentialRefused(err error) bool {
	var he *httpError
	if errors.As(err, &he) {
		return he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden
	}

	return errors.Is(err, errCredentialRefused)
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

// caBundle is the PEM the export trusts beside the system pool.
func (p *Pusher) caBundle(ctx context.Context, ref workercore.NodeModelStoreRegistryExportKeyRef) ([]byte, *AttemptError) {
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
// username:password, split at the first colon. It is returned to the attempt and written nowhere.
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
	value := string(secret.Data[ref.Key])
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

// classify says whether the failure ends the export or waits for a retry. The registry's
// refusals of the request itself, a credential it will not take or a repository it does not
// know, are terminal; its outages and every failure to reach it are not. A 404 while uploading
// is an upload session the registry dropped, which a fresh attempt recreates; a 404 while
// putting the manifest is a repository the registry does not have. A digest the registry
// refuses on the PUT that closes a blob is waited out: the tree under published/ is read-only,
// so the next attempt re-hashes the same bytes and pushes them again.
func classify(err error, manifest bool) *AttemptError {
	if errors.Is(err, errCredentialRefused) {
		return terminal(ReasonAccessDenied, err)
	}
	if errors.Is(err, errDigestMismatch) {
		return terminal(ReasonInvalidRequest, err)
	}
	// An answer that points the export at plain http is a registry the operator must fix, not an
	// outage to wait out: the credential and the bytes would travel in the clear.
	if errors.Is(err, errRedirectInsecure) {
		return terminal(ReasonAccessDenied, err)
	}
	var he *httpError
	if !errors.As(err, &he) {
		return retryable(ReasonRegistryUnavailable, err)
	}
	var oe *operationError
	if errors.As(err, &oe) && oe.op == "close the blob upload" && he.Code == codeDigestInvalid {
		return retryable(ReasonSourceUnavailable, err)
	}
	switch he.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return terminal(ReasonAccessDenied, err)
	case http.StatusBadRequest, http.StatusMethodNotAllowed, http.StatusNotAcceptable,
		http.StatusGone, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType,
		http.StatusUnprocessableEntity:
		return terminal(ReasonInvalidRequest, err)
	case http.StatusNotFound:
		if manifest {
			return terminal(ReasonInvalidRequest, err)
		}
	}
	return retryable(ReasonRegistryUnavailable, err)
}
