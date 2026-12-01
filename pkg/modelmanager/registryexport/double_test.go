package registryexport

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	stdjson "encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/modelartifact"
	"gpustack.ai/gpustack/pkg/modelmanager/peer"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
	"gpustack.ai/gpustack/pkg/utils/json"
)

type issuedToken struct {
	left   int32
	scopes map[string]bool
}

// registryDouble is an in-process OCI Distribution registry: it answers the ping, the chunked
// blob upload, the manifest put and the manifest lookup, by basic auth or by a strict scoped
// bearer handshake (HEAD issues pull-only tokens; POST/PATCH/PUT require pull,push), and it can
// inject faults for tests.
type registryDouble struct {
	*httptest.Server
	mu sync.Mutex
	// auth is the "username:password" the registry admits; bearer makes it challenge with a
	// token service. An empty auth admits anyone.
	auth   string
	bearer bool
	// refuseCredential makes every authenticated request a 401 whatever is offered.
	refuseCredential bool
	// manifestStatus, when not 201, is what a manifest put answers after storing nothing.
	manifestStatus int
	// uploadPostStatus, when non-zero, overrides the status of POST /blobs/uploads/ with
	// uploadPostCode as the registry error code.
	uploadPostStatus int
	uploadPostCode   string
	// dropped is how many manifest puts are stored and then answered by dropping the connection.
	dropped atomic.Int32
	// manifestChallenges, when positive, is how many manifest puts are answered with a 401
	// bearer challenge before one is stored. manifestPuts records every put's body in arrival
	// order, and manifestAuths its Authorization header.
	manifestChallenges atomic.Int32
	manifestPuts       [][]byte
	manifestAuths      []string
	// manifestRedirect, when set, is the absolute Location the first manifest put is answered
	// with, as a 307, before one is stored.
	manifestRedirect string
	// manifestDigestWrong, when set, is the Docker-Content-Digest a manifest put answers with
	// instead of the manifest's own; manifestDigestOmitted makes the put answer with none.
	manifestDigestWrong   string
	manifestDigestOmitted bool
	// digestRefused makes the PUT that closes a blob upload answer DIGEST_INVALID, whatever the
	// bytes hash to.
	digestRefused atomic.Bool
	// patchLengths and chunkedPatches record how the blob PATCHes arrived: the Content-Length
	// each carried, and how many came chunked instead.
	patchLengths   []int64
	chunkedPatches int
	// manifestAccepts records the Accept header of every manifest request, in arrival order.
	manifestAccepts []string
	// uploadRedirect, when positive, is how many upload PATCHes are answered with a 307 to an
	// offloaded session under the same host, so a test can see a streamed body replayed.
	uploadRedirect atomic.Int32

	uploads   map[string][]byte
	blobs     map[string][]byte
	manifests map[string][]byte
	tagDigest map[string]string
	requests  []string
	tokenHits atomic.Int32
	// tokenScopes records the requested scopes for each token exchange in arrival order.
	tokenScopes [][]string
	// realmOverride, when set, is the realm the bearer challenge names, so a test can point
	// it at another host or scheme.
	realmOverride string
	// tokenTTLs is how many authenticated requests each issued token admits, in issue order,
	// the last repeating; zero or an empty list admits every request.
	tokenTTLs []int32
	// tokens maps an issued token to its remaining budget and granted scopes.
	tokens map[string]*issuedToken
	issued int
}

const (
	testUser     = "push-bot"
	testPassword = "S3cr3t-MARKER-password"
	testToken    = "a-bearer-token"
	profileID    = "hub"
)

func newRegistryDouble(t *testing.T, auth string, bearer bool) *registryDouble {
	t.Helper()
	return newRegistryDoubleWithCert(t, auth, bearer, nil)
}

// newRegistryDoubleWithCert serves the registry under cert when one is given; every
// httptest server otherwise shares one certificate, which would not tell a trusted registry
// from an untrusted one.
func newRegistryDoubleWithCert(t *testing.T, auth string, bearer bool, cert *tls.Certificate) *registryDouble {
	t.Helper()
	d := &registryDouble{
		auth: auth, bearer: bearer, manifestStatus: http.StatusCreated,
		uploads: map[string][]byte{}, blobs: map[string][]byte{}, manifests: map[string][]byte{}, tagDigest: map[string]string{},
		tokens: map[string]*issuedToken{},
	}
	if cert == nil {
		d.Server = httptest.NewTLSServer(d)
	} else {
		d.Server = httptest.NewUnstartedServer(d)
		d.TLS = &tls.Config{Certificates: []tls.Certificate{*cert}, MinVersion: tls.VersionTLS12}
		d.StartTLS()
	}
	t.Cleanup(d.Close)

	return d
}

// selfSignedCert mints a certificate for 127.0.0.1 that no bundle carries unless told to.
func selfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "untrusted registry"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// pem is the registry's certificate, for a CA bundle that trusts it.
func (d *registryDouble) pem(t *testing.T) string {
	t.Helper()
	return string(pemEncode(t, d.TLS.Certificates[0].Certificate[0]))
}

func (d *registryDouble) log(r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.requests = append(d.requests, r.Method+" "+r.URL.Path)
}

func (d *registryDouble) requestLog() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.requests...)
}

func (d *registryDouble) countRequests(method, prefix string) int {
	n := 0
	for _, r := range d.requestLog() {
		if strings.HasPrefix(r, method+" "+prefix) {
			n++
		}
	}

	return n
}

func (d *registryDouble) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.log(r)
	if r.URL.Path == "/token" {
		d.serveToken(w, r)
		return
	}
	p := r.URL.Path
	switch {
	case p == "/v2/":
		if d.admit(w, r, "", "") {
			w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
			w.WriteHeader(http.StatusOK)
		}
	case strings.Contains(p, "/blobs/uploads/"):
		d.serveUpload(w, r)
	case strings.Contains(p, "/blobs/"):
		repo, digest := splitV2(p, "/blobs/")
		if !d.admit(w, r, repo, "pull") {
			return
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if _, ok := d.blobs[digest]; !ok {
			registryError(w, http.StatusNotFound, "BLOB_UNKNOWN", "blob unknown to registry")
			return
		}
		w.Header().Set("Docker-Content-Digest", digest)
		w.WriteHeader(http.StatusOK)
	case strings.Contains(p, "/manifests/"):
		d.serveManifest(w, r)
	default:
		registryError(w, http.StatusNotFound, "UNSUPPORTED", "not an endpoint of this registry")
	}
}

// tokenHasScope reports whether the granted scopes permit action ("pull" or "push") on repo.
func tokenHasScope(scopes map[string]bool, repo, action string) bool {
	if action == "" {
		return true
	}
	for s := range scopes {
		parts := strings.SplitN(s, ":", 3)
		if len(parts) != 3 || parts[0] != "repository" || parts[1] != repo {
			continue
		}
		actions := strings.Split(parts[2], ",")
		if slices.Contains(actions, action) {
			return true
		}
	}
	return false
}

// admit checks the credential and real Bearer scopes, answering with a challenge on failure.
func (d *registryDouble) admit(w http.ResponseWriter, r *http.Request, repo, action string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.auth == "" {
		return true
	}
	offered := r.Header.Get("Authorization")
	if d.bearer {
		if token, ok := strings.CutPrefix(offered, "Bearer "); ok && !d.refuseCredential {
			if tok := d.tokens[token]; tok != nil && tok.left > 0 && tokenHasScope(tok.scopes, repo, action) {
				tok.left--
				return true
			}
		}
		realm := d.URL + "/token"
		if d.realmOverride != "" {
			realm = d.realmOverride
		}
		challenge := `Bearer realm="` + realm + `",service="` + d.Listener.Addr().String() + `"`
		if repo != "" {
			wantScope := "pull"
			if action == "push" {
				wantScope = "pull,push"
			}
			challenge += `,scope="repository:` + repo + `:` + wantScope + `"`
		}
		w.Header().Set("WWW-Authenticate", challenge)
		registryError(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
		return false
	}
	if token, ok := strings.CutPrefix(offered, "Bearer "); ok && !d.refuseCredential {
		if tok := d.tokens[token]; tok != nil && tok.left > 0 && tokenHasScope(tok.scopes, repo, action) {
			tok.left--
			return true
		}
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte(d.auth))
	if offered == want && !d.refuseCredential {
		return true
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
	registryError(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")

	return false
}

func (d *registryDouble) serveToken(w http.ResponseWriter, r *http.Request) {
	d.tokenHits.Add(1)
	d.mu.Lock()
	auth := d.auth
	refuse := d.refuseCredential
	d.mu.Unlock()

	want := "Basic " + base64.StdEncoding.EncodeToString([]byte(auth))
	if auth != "" && (r.Header.Get("Authorization") != want || refuse) {
		registryError(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
		return
	}

	rawScopes := r.URL.Query()["scope"]
	granted := map[string]bool{}
	var recorded []string
	for _, s := range rawScopes {
		for field := range strings.FieldsSeq(s) {
			granted[field] = true
			recorded = append(recorded, field)
		}
	}

	d.mu.Lock()
	d.issued++
	d.tokenScopes = append(d.tokenScopes, recorded)
	ttl := int32(0)
	if len(d.tokenTTLs) > 0 {
		ttl = d.tokenTTLs[min(d.issued-1, len(d.tokenTTLs)-1)]
	}
	if ttl == 0 {
		ttl = 1 << 30
	}
	token := fmt.Sprintf("%s-%d", testToken, d.issued)
	d.tokens[token] = &issuedToken{left: ttl, scopes: granted}
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = stdjson.NewEncoder(w).Encode(map[string]string{"token": token})
}

func (d *registryDouble) serveUpload(w http.ResponseWriter, r *http.Request) {
	repo, rest := splitV2(r.URL.Path, "/blobs/uploads/")
	if !d.admit(w, r, repo, "push") {
		return
	}
	body := readBody(r)
	d.mu.Lock()
	defer d.mu.Unlock()
	uuid := strings.TrimSuffix(rest, "/")
	switch r.Method {
	case http.MethodPost:
		if d.uploadPostStatus != 0 {
			code := d.uploadPostCode
			if code == "" {
				code = "NAME_UNKNOWN"
			}
			registryError(w, d.uploadPostStatus, code, "repository not found")
			return
		}
		uuid = "upload-" + strconv.Itoa(len(d.uploads)+1)
		d.uploads[uuid] = nil
		w.Header().Set("Location", "/v2/"+repo+"/blobs/uploads/"+uuid)
		w.Header().Set("Docker-Upload-UUID", uuid)
		w.WriteHeader(http.StatusAccepted)
	case http.MethodPatch:
		if n := d.uploadRedirect.Load(); n > 0 {
			d.uploadRedirect.Store(n - 1)
			w.Header().Set("Location", "/v2/"+repo+"/blobs/uploads/"+uuid+"-offloaded?sig=presigned")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		d.patchLengths = append(d.patchLengths, r.ContentLength)
		if len(r.TransferEncoding) > 0 {
			d.chunkedPatches++
		}
		d.uploads[uuid] = append(d.uploads[uuid], body...)
		w.Header().Set("Location", "/v2/"+repo+"/blobs/uploads/"+uuid)
		w.Header().Set("Range", "0-"+strconv.Itoa(len(d.uploads[uuid])-1))
		w.WriteHeader(http.StatusAccepted)
	case http.MethodPut:
		d.uploads[uuid] = append(d.uploads[uuid], body...)
		if d.digestRefused.Load() {
			registryError(w, http.StatusBadRequest, "DIGEST_INVALID", "provided digest did not match uploaded content")
			return
		}
		want := r.URL.Query().Get("digest")
		got := blobDigest(d.uploads[uuid])
		if want != got {
			registryError(w, http.StatusBadRequest, "DIGEST_INVALID", "provided digest did not match uploaded content")
			return
		}
		d.blobs[got] = d.uploads[uuid]
		w.Header().Set("Docker-Content-Digest", got)
		w.WriteHeader(http.StatusCreated)
	default:
		registryError(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "not an upload verb")
	}
}

func (d *registryDouble) serveManifest(w http.ResponseWriter, r *http.Request) {
	repo, ref := splitV2(r.URL.Path, "/manifests/")
	action := "pull"
	if r.Method == http.MethodPut {
		action = "push"
	}
	if !d.admit(w, r, repo, action) {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.manifestAccepts = append(d.manifestAccepts, r.Header.Get("Accept"))
	switch r.Method {
	case http.MethodPut:
		body := readBody(r)
		d.manifestPuts = append(d.manifestPuts, body)
		d.manifestAuths = append(d.manifestAuths, r.Header.Get("Authorization"))
		if loc := d.manifestRedirect; loc != "" {
			d.manifestRedirect = ""
			w.Header().Set("Location", loc)
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		if n := d.manifestChallenges.Load(); n > 0 {
			d.manifestChallenges.Store(n - 1)
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+d.URL+`/token",service="`+
				d.Listener.Addr().String()+`",scope="repository:`+repo+`:pull,push"`)
			registryError(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
			return
		}
		if d.manifestStatus != http.StatusCreated {
			registryError(w, d.manifestStatus, "UNAVAILABLE", "the registry is unavailable")
			return
		}
		digest := blobDigest(body)
		d.manifests[digest] = body
		if !strings.Contains(ref, "sha256:") {
			d.tagDigest[ref] = digest
		}
		if n := d.dropped.Load(); n > 0 {
			d.dropped.Store(n - 1)
			hj, ok := w.(http.Hijacker)
			if !ok {
				registryError(w, http.StatusInternalServerError, "UNSUPPORTED", "cannot drop")
				return
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		w.Header().Set("Docker-Content-Digest", digest)
		if d.manifestDigestWrong != "" {
			w.Header().Set("Docker-Content-Digest", d.manifestDigestWrong)
		}
		if d.manifestDigestOmitted {
			w.Header().Del("Docker-Content-Digest")
		}
		w.Header().Set("Location", "/v2/"+repo+"/manifests/"+digest)
		w.WriteHeader(http.StatusCreated)
	case http.MethodHead, http.MethodGet:
		digest := ref
		if !strings.Contains(ref, "sha256:") {
			digest = d.tagDigest[ref]
		}
		body, ok := d.manifests[digest]
		if !ok {
			registryError(w, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest unknown to registry")
			return
		}
		w.Header().Set("Docker-Content-Digest", digest)
		w.Header().Set("Content-Type", MediaTypeManifest)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(body)
			return
		}
		w.WriteHeader(http.StatusOK)
	default:
		registryError(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "not a manifest verb")
	}
}

func (d *registryDouble) manifestByTag(tag string) (string, []byte, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	digest, ok := d.tagDigest[tag]
	if !ok {
		return "", nil, false
	}
	body := append([]byte(nil), d.manifests[digest]...)

	return digest, body, true
}

func registryError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = stdjson.NewEncoder(w).Encode(map[string]any{"errors": []map[string]string{{"code": code, "message": message}}})
}

func readBody(r *http.Request) []byte {
	var body []byte
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Body.Read(buf)
		body = append(body, buf[:n]...)
		if err != nil {
			return body
		}
	}
}

// splitV2 splits "/v2/<repo><marker><rest>" into the repository and the rest after the marker.
func splitV2(p, marker string) (repo, rest string) {
	p = strings.TrimPrefix(p, "/v2/")
	i := strings.Index(p, marker)
	if i < 0 {
		return p, ""
	}

	return p[:i], p[i+len(marker):]
}

// pusherEnv is everything a push needs: the published tree, the node's object with the
// profile, the credential Secret, the CA ConfigMap and the API reader over them.
type pusherEnv struct {
	pusher *Pusher
	st     *store.Store
	cli    ctrlcli.Client
	double *registryDouble
	rec    Record
	// onDigest is what the attempt reported before any byte left the node.
	onDigest []string
	// secretReads counts the live reads of the credential Secret.
	secretReads atomic.Int32
	// requestsWhenDigested is the double's request log when onDigest was first heard.
	requestsWhenDigested []string
}

func newPusherEnv(t *testing.T, auth string, bearer bool) *pusherEnv {
	t.Helper()
	env := &pusherEnv{double: newRegistryDouble(t, auth, bearer)}
	root := t.TempDir()
	env.rec = publishedStateTree(t, root)
	st, err := store.Open(root)
	require.NoError(t, err)
	env.st = st

	nms := &workercore.NodeModelStore{ObjectMeta: meta.ObjectMeta{Name: "node-1"}, Spec: workercore.NodeModelStoreSpec{
		Hub: workercore.NodeModelStoreHub{HuggingFaceEndpoint: "https://huggingface.co"},
		RegistryExport: &workercore.NodeModelStoreRegistryExport{Profiles: []workercore.NodeModelStoreRegistryExportProfile{
			{
				ID:                  profileID,
				Endpoint:            env.double.URL,
				RepositoryPrefix:    "gpustack/{namespace}/{forger}/{role}/{generation}",
				CredentialSecretRef: workercore.NodeModelStoreRegistryExportKeyRef{Name: "push-secret", Key: "password"},
				CABundleConfigMap:   &workercore.NodeModelStoreRegistryExportKeyRef{Name: "registry-ca", Key: "ca.crt"},
			},
		}},
	}}
	secret := &core.Secret{
		ObjectMeta: meta.ObjectMeta{Namespace: "gpustack-system", Name: "push-secret"},
		Data:       map[string][]byte{"password": []byte(testUser + ":" + testPassword)},
	}
	cm := &core.ConfigMap{
		ObjectMeta: meta.ObjectMeta{Namespace: "gpustack-system", Name: "registry-ca"},
		Data:       map[string]string{"ca.crt": env.double.pem(t)},
	}
	env.cli = ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(nms, secret, cm).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c ctrlcli.WithWatch, key ctrlcli.ObjectKey, obj ctrlcli.Object, opts ...ctrlcli.GetOption) error {
				if _, ok := obj.(*core.Secret); ok {
					env.secretReads.Add(1)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
	env.pusher = &Pusher{Store: env.st, Reader: env.cli, NodeName: "node-1", Namespace: "gpustack-system"}

	return env
}

// attempt runs one push attempt and records when the image digest was announced.
func (env *pusherEnv) attempt(t *testing.T, ctx context.Context, rec Record) Attempt {
	t.Helper()
	return env.pusher.Attempt(ctx, &rec, func(digest string) error {
		env.onDigest = append(env.onDigest, digest)
		env.requestsWhenDigested = env.double.requestLog()
		return nil
	})
}

// publishedStateTree publishes a ForgeState tree with a snapshot manifest in a store at root and
// returns the export record for it.
func publishedStateTree(t *testing.T, root string) Record {
	t.Helper()
	st, err := store.Open(root)
	require.NoError(t, err)
	t.Cleanup(writableAgain(root))

	const db = "campaign-bytes"
	manifestBody := `{"schemaVersion":"gpustack-forge-snapshot/v1","entries":[{"path":"campaign/db.sqlite","size":` +
		strconv.Itoa(len(db)) + `,"digest":"` + blobDigest([]byte(db)) + `"}]}`
	hex := publishFiles(t, st, map[string]string{"campaign/db.sqlite": db, "snapshot-manifest.json": manifestBody})

	return Record{
		Digest: "sha256:" + hex, Kind: store.MarkerKindForgeState,
		Repository: "gpustack/team-a/qwen-decode-forger/decode/3", Profile: profileID,
		Namespace: "team-a", Forger: "qwen-decode-forger", Role: "decode", Generation: 3,
		State: StatePending, QueuedAt: ledgerNow,
	}
}

// publishFiles publishes files as a ForgeState tree, the way an ingest would, and returns its hex.
func publishFiles(t *testing.T, st *store.Store, files map[string]string) string {
	t.Helper()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	entries := make([]modelartifact.ManifestEntry, 0, len(names))
	for _, name := range names {
		body := files[name]
		entries = append(entries, modelartifact.ManifestEntry{
			Path: name, Size: int64(len(body)), Digest: blobDigest([]byte(body)),
		})
	}
	manifest, err := modelartifact.NewManifest(entries)
	require.NoError(t, err)
	hex := store.HexOf(manifest.Digest)
	a, err := st.NewAttempt(hex)
	require.NoError(t, err)
	for _, e := range manifest.Entries {
		dest, err := a.FilePath(e.Path)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o755))
		require.NoError(t, os.WriteFile(dest, []byte(files[e.Path]), 0o644))
	}
	listing := peer.Listing{Digest: manifest.Digest, Kind: store.MarkerKindForgeState}
	for _, e := range manifest.Entries {
		listing.Entries = append(listing.Entries, peer.ManifestFile{Path: e.Path, Size: e.Size, Digest: e.Digest})
	}
	listingBytes, err := json.Marshal(listing)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(a.Dir(), "manifest.json"), listingBytes, 0o600))
	require.NoError(t, a.Publish(store.Marker{
		Digest: manifest.Digest, ManifestFormat: modelartifact.ManifestHeader,
		SizeBytes: manifest.SizeBytes, FileCount: manifest.FileCount,
		Source: store.SourceForge, Kind: store.MarkerKindForgeState,
	}))

	return hex
}

// writableAgain undoes Publish's read-only sealing, so the test's temp dir can be removed.
func writableAgain(root string) func() {
	return func() {
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, _ error) error {
			if d != nil && d.IsDir() {
				_ = os.Chmod(p, 0o755)
			} else if d != nil {
				_ = os.Chmod(p, 0o644)
			}
			return nil
		})
	}
}

// pemEncode is the PEM form of a DER certificate.
func pemEncode(t *testing.T, der []byte) []byte {
	t.Helper()
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// blobDigest is the sha256 digest of the bytes, as a descriptor spells it.
func blobDigest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}
