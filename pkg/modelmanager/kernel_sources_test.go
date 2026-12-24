package modelmanager

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/modelartifact"
	"gpustack.ai/gpustack/pkg/modelmanager/ingest"
	"gpustack.ai/gpustack/pkg/modelmanager/peer"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/utils/json"
)

func testSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err == nil {
				if d.IsDir() {
					_ = os.Chmod(p, 0o755)
				} else {
					_ = os.Chmod(p, 0o644)
				}
			}
			return nil
		})
	})
	st, err := store.Open(dir)
	require.NoError(t, err)
	return st
}

func publishSyntheticTree(
	t *testing.T, st *store.Store, kind string, files map[string][]byte,
) (string, string) {
	t.Helper()
	entries := make([]modelartifact.ManifestEntry, 0, len(files))
	for rel, content := range files {
		entries = append(entries, modelartifact.ManifestEntry{
			Path:   rel,
			Size:   int64(len(content)),
			Digest: testSHA256(content),
		})
	}
	manifest, err := modelartifact.NewManifest(entries)
	require.NoError(t, err)
	hexDigest := store.HexOf(manifest.Digest)
	require.NotEmpty(t, hexDigest)

	attempt, err := st.NewAttempt(hexDigest)
	require.NoError(t, err)
	treeDir := filepath.Join(attempt.Dir(), "tree")
	for rel, content := range files {
		dst := filepath.Join(treeDir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0o755))
		require.NoError(t, os.WriteFile(dst, content, 0o644))
	}
	listing := peer.Listing{
		Digest:  manifest.Digest,
		Kind:    kind,
		Entries: make([]peer.ManifestFile, 0, len(manifest.Entries)),
	}
	for _, e := range manifest.Entries {
		listing.Entries = append(listing.Entries, peer.ManifestFile{
			Path:   e.Path,
			Size:   e.Size,
			Digest: e.Digest,
		})
	}
	listingBytes, err := json.Marshal(listing)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(attempt.Dir(), "manifest.json"), listingBytes, 0o600))

	marker := store.Marker{
		Digest:         manifest.Digest,
		Attempt:        attempt.Number,
		ManifestFormat: modelartifact.ManifestHeader,
		SizeBytes:      manifest.SizeBytes,
		FileCount:      manifest.FileCount,
		PublishedTime:  time.Unix(1700000000, 0),
		Source:         store.SourceForge,
		Kind:           kind,
	}
	require.NoError(t, attempt.Publish(marker))
	return manifest.Digest, hexDigest
}

func makeTarZstArchive(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	require.NoError(t, err)
	tw := tar.NewWriter(zw)
	for name, content := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     name,
			Size:     int64(len(content)),
			Mode:     0o644,
			ModTime:  time.Unix(0, 0),
		}))
		_, err = tw.Write(content)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func readTarGzEntries(t *testing.T, gzBytes []byte) map[string][]byte {
	t.Helper()
	gr, err := gzip.NewReader(bytes.NewReader(gzBytes))
	require.NoError(t, err)
	defer func() { _ = gr.Close() }()
	tr := tar.NewReader(gr)
	out := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		assert.Equal(t, int64(0o444), hdr.Mode)
		assert.Equal(t, 0, hdr.Uid)
		assert.Equal(t, 0, hdr.Gid)
		assert.Equal(t, time.Unix(0, 0).UTC(), hdr.ModTime.UTC())
		data, rerr := io.ReadAll(tr)
		require.NoError(t, rerr)
		out[hdr.Name] = data
	}
	return out
}

func TestKernelSourcesServer_PlanA_TextAndTarGz(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	keyB := "vllm/0.19/nvidia/sm_90a/rmsnorm/bbbbbbbbbbbbbbbb"
	keyA := "vllm/0.19/nvidia/sm_90a/activation_quant/aaaaaaaaaaaaaaaa"

	srcA := []byte("__global__ void act_kernel() {}\n")
	srcB := []byte("import triton\n@triton.jit\ndef rmsnorm(): pass") // intentionally no trailing newline
	binA := append([]byte{0x7f, 'E', 'L', 'F'}, []byte("fake-cubin-a")...)
	ltA := []byte(`{"schemaVersion":"gpustack-kernel-launch/v1"}`)
	licBytes := []byte("Apache-2.0 Test License\n")

	dm := map[string]any{
		"schemaVersion": ingest.DispatchManifestV2SchemaVersion,
		"compatibility": map[string]any{
			"engine":        "vLLM",
			"engineVersion": "0.19",
			"manufacturer":  "nvidia",
			"architecture":  "sm_90a",
		},
		"checksums": map[string]string{
			"LICENSE":                             testSHA256(licBytes),
			"kernels/act_a/kernel.cubin":          testSHA256(binA),
			"kernels/act_a/launch-table.json":     testSHA256(ltA),
			"sources/act_a.cu":                    testSHA256(srcA),
			"inherited/12345678/sources/rms_b.py": testSHA256(srcB),
			"kernels/rms_b/kernel.py":             testSHA256(srcB),
		},
		"entries": []map[string]any{
			{
				"localKernelKey": keyB,
				"artifactFormat": "python_source",
				"libraryPath":    "kernels/rms_b/kernel.py",
				"librarySha256":  testSHA256(srcB),
				"sourcePath":     "inherited/12345678/sources/rms_b.py",
				"sourceSha256":   testSHA256(srcB),
			},
			{
				"localKernelKey": keyA,
				"artifactFormat": "device_aot",
				"sourcePath":     "sources/act_a.cu",
				"sourceSha256":   testSHA256(srcA),
				"deviceArtifact": map[string]any{
					"sourceDsl":          "cuda_cpp_ptx",
					"deviceBinaryPath":   "kernels/act_a/kernel.cubin",
					"deviceBinarySha256": testSHA256(binA),
					"launchTablePath":    "kernels/act_a/launch-table.json",
					"launchTableSha256":  testSHA256(ltA),
				},
			},
		},
	}
	dmRaw, err := json.Marshal(dm)
	require.NoError(t, err)

	digest, _ := publishSyntheticTree(t, st, store.MarkerKindKernel, map[string][]byte{
		"dispatch-manifest.json":              dmRaw,
		"LICENSE":                             licBytes,
		"kernels/act_a/kernel.cubin":          binA,
		"kernels/act_a/launch-table.json":     ltA,
		"sources/act_a.cu":                    srcA,
		"inherited/12345678/sources/rms_b.py": srcB,
		"kernels/rms_b/kernel.py":             srcB,
	})

	srv := &KernelSourcesServer{
		Store: st,
		Admit: func(r *http.Request) error {
			if r.Header.Get("Authorization") != "Bearer good-token" {
				return errors.New("bad token")
			}
			return nil
		},
		Ready: func() bool { return true },
	}
	handler := srv.Handler()

	doPost := func(req modelstore.KernelSourceRequest, auth string) *httptest.ResponseRecorder {
		raw, merr := json.Marshal(req)
		require.NoError(t, merr)
		httpReq := httptest.NewRequest(http.MethodPost, modelstore.KernelSourcesPath, bytes.NewReader(raw))
		if auth != "" {
			httpReq.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httpReq)
		return rec
	}

	// 1. Default format=text returns all entries sorted lexicographically by LocalKernelKey,
	// with inherited/12345678/sources/rms_b.py normalized to sources/rms_b.py.
	recText := doPost(modelstore.KernelSourceRequest{
		Mode:           modelstore.KernelSourceModeKernel,
		ManifestDigest: digest,
		Format:         modelstore.KernelSourceFormatText,
	}, "Bearer good-token")
	require.Equal(t, http.StatusOK, recText.Code)
	assert.Equal(t, "text/plain; charset=utf-8", recText.Header().Get("Content-Type"))
	wantText := "=== " + keyA + " (sources/act_a.cu) ===\n" +
		string(srcA) + "\n" +
		"=== " + keyB + " (sources/rms_b.py) ===\n" +
		string(srcB) + "\n"
	assert.Equal(t, wantText, recText.Body.String())

	// 2. Single-key filter returns only the matching entry.
	recOne := doPost(modelstore.KernelSourceRequest{
		Mode:           modelstore.KernelSourceModeKernel,
		ManifestDigest: digest,
		Format:         modelstore.KernelSourceFormatText,
		KernelKey:      keyA,
	}, "Bearer good-token")
	require.Equal(t, http.StatusOK, recOne.Code)
	assert.Equal(t, "=== "+keyA+" (sources/act_a.cu) ===\n"+string(srcA), recOne.Body.String())

	// 3. format=tar.gz returns deterministic archive with ONLY dispatch-manifest.json, LICENSE, sources/*.
	recTar1 := doPost(modelstore.KernelSourceRequest{
		Mode:           modelstore.KernelSourceModeKernel,
		ManifestDigest: digest,
		Format:         modelstore.KernelSourceFormatTarGz,
	}, "Bearer good-token")
	require.Equal(t, http.StatusOK, recTar1.Code)
	assert.Equal(t, "application/gzip", recTar1.Header().Get("Content-Type"))

	recTar2 := doPost(modelstore.KernelSourceRequest{
		Mode:           modelstore.KernelSourceModeKernel,
		ManifestDigest: digest,
		Format:         modelstore.KernelSourceFormatTarGz,
	}, "Bearer good-token")
	require.Equal(t, http.StatusOK, recTar2.Code)
	assert.Equal(t, recTar1.Body.Bytes(), recTar2.Body.Bytes(), "tar.gz output must be byte-for-byte deterministic")

	tarFiles := readTarGzEntries(t, recTar1.Body.Bytes())
	assert.Equal(t, map[string][]byte{
		"dispatch-manifest.json": dmRaw,
		"LICENSE":                licBytes,
		"sources/act_a.cu":       srcA,
		"sources/rms_b.py":       srcB,
	}, tarFiles)
	for name := range tarFiles {
		assert.False(t, strings.HasPrefix(name, "kernels/"), "must never expose kernels/* binaries")
	}

	// 4. Missing kernelKey returns 404 KernelKeyNotFound.
	recMissingKey := doPost(modelstore.KernelSourceRequest{
		Mode:           modelstore.KernelSourceModeKernel,
		ManifestDigest: digest,
		Format:         modelstore.KernelSourceFormatText,
		KernelKey:      "vllm/0.19/nvidia/sm_90a/rmsnorm/cccccccccccccccc",
	}, "Bearer good-token")
	require.Equal(t, http.StatusNotFound, recMissingKey.Code)
	assert.Contains(t, recMissingKey.Body.String(), modelstore.KernelSourceReasonKernelKeyNotFound)
}

func TestKernelSourcesServer_SecurityRejections(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	key := "vllm/0.19/nvidia/sm_90a/rmsnorm/1111111111111111"
	validSrc := []byte("__global__ void rms() {}\n")

	makeKernelDM := func(srcPath string, srcBytes []byte) []byte {
		dm := map[string]any{
			"schemaVersion": ingest.DispatchManifestV2SchemaVersion,
			"compatibility": map[string]any{
				"engine":        "vLLM",
				"engineVersion": "0.19",
				"manufacturer":  "nvidia",
				"architecture":  "sm_90a",
			},
			"checksums": map[string]string{
				srcPath: testSHA256(srcBytes),
			},
			"entries": []map[string]any{
				{
					"localKernelKey": key,
					"artifactFormat": "python_source",
					"libraryPath":    "kernels/k/kernel.py",
					"sourcePath":     srcPath,
					"sourceSha256":   testSHA256(srcBytes),
				},
			},
		}
		raw, err := json.Marshal(dm)
		require.NoError(t, err)
		return raw
	}

	// Publish a Model tree (must be rejected with 403).
	modelDigest, _ := publishSyntheticTree(t, st, store.MarkerKindModel, map[string][]byte{
		"config.json": []byte(`{"model_type":"llama"}`),
	})

	// Publish a valid kernel tree, then tamper with symlink on disk.
	symDigest, symHex := publishSyntheticTree(t, st, store.MarkerKindKernel, map[string][]byte{
		"dispatch-manifest.json": makeKernelDM("sources/rms.cu", validSrc),
		"sources/rms.cu":         validSrc,
	})
	symFile := filepath.Join(st.PublishedTree(symHex), "sources", "rms.cu")
	require.NoError(t, os.Chmod(filepath.Dir(symFile), 0o755))
	require.NoError(t, os.Remove(symFile))
	outsideSecret := filepath.Join(t.TempDir(), "host-secret.txt")
	require.NoError(t, os.WriteFile(outsideSecret, validSrc, 0o644))
	require.NoError(t, os.Symlink(outsideSecret, symFile))

	// Publish a kernel tree with ELF binary disguised as sources/bad.cu.
	elfBytes := append([]byte{0x7f, 'E', 'L', 'F'}, []byte("binary-payload")...)
	elfDigest, _ := publishSyntheticTree(t, st, store.MarkerKindKernel, map[string][]byte{
		"dispatch-manifest.json": makeKernelDM("sources/bad.cu", elfBytes),
		"sources/bad.cu":         elfBytes,
	})

	// Publish a kernel tree with tampered file contents vs manifest.json.
	tamperSrc := []byte("__global__ void rms_orig() {}\n")
	tamperDigest, tamperHex := publishSyntheticTree(t, st, store.MarkerKindKernel, map[string][]byte{
		"dispatch-manifest.json": makeKernelDM("sources/rms_tamper.cu", tamperSrc),
		"sources/rms_tamper.cu":  tamperSrc,
	})
	tamperFile := filepath.Join(st.PublishedTree(tamperHex), "sources", "rms_tamper.cu")
	require.NoError(t, os.Chmod(filepath.Dir(tamperFile), 0o755))
	require.NoError(t, os.Chmod(tamperFile, 0o644))
	require.NoError(t, os.WriteFile(tamperFile, []byte("__global__ void tampered() {}\n"), 0o644))

	// Publish a kernel tree with path traversal in sourcePath.
	travDigest, _ := publishSyntheticTree(t, st, store.MarkerKindKernel, map[string][]byte{
		"dispatch-manifest.json": makeKernelDM("sources/../evil.cu", validSrc),
		"evil.cu":                validSrc,
	})

	// Publish a kernel tree with disallowed binary extension (.cubin) in sourcePath.
	cubinDigest, _ := publishSyntheticTree(t, st, store.MarkerKindKernel, map[string][]byte{
		"dispatch-manifest.json": makeKernelDM("sources/evil.cubin", validSrc),
		"sources/evil.cubin":     validSrc,
	})

	// Publish a ForgeState tree with a zstd bomb (> 128 MiB decompressed zeroes).
	var bombBuf bytes.Buffer
	zw, err := zstd.NewWriter(&bombBuf)
	require.NoError(t, err)
	tw := tar.NewWriter(zw)
	bombSize := int64(130 << 20)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     "campaign-snapshot.v1/huge.bin",
		Size:     bombSize,
		Mode:     0o644,
	}))
	zeros := make([]byte, 1<<20)
	for written := int64(0); written < bombSize; written += int64(len(zeros)) {
		_, werr := tw.Write(zeros)
		require.NoError(t, werr)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())
	bombBytes := bombBuf.Bytes()
	bombSnapManifest, err := json.Marshal(map[string]any{
		"schemaVersion": ingest.SnapshotSchemaVersion,
		"entries": []map[string]any{
			{
				"path":   "campaign-snapshot.tar.zst",
				"size":   len(bombBytes),
				"digest": testSHA256(bombBytes),
			},
		},
	})
	require.NoError(t, err)
	bombDigest, _ := publishSyntheticTree(t, st, store.MarkerKindForgeState, map[string][]byte{
		"snapshot-manifest.json":    bombSnapManifest,
		"campaign-snapshot.tar.zst": bombBytes,
	})

	srv := &KernelSourcesServer{
		Store: st,
		Admit: func(r *http.Request) error {
			if r.Header.Get("Authorization") != "Bearer good-token" {
				return errors.New("denied")
			}
			return nil
		},
	}
	h := srv.Handler()

	cases := []struct {
		name     string
		method   string
		auth     string
		req      modelstore.KernelSourceRequest
		wantCode int
	}{
		{
			name:     "GET method rejected with 405",
			method:   http.MethodGet,
			auth:     "Bearer good-token",
			wantCode: http.StatusMethodNotAllowed,
		},
		{
			name:   "missing bearer token rejected with 401",
			method: http.MethodPost,
			req: modelstore.KernelSourceRequest{
				Mode:           modelstore.KernelSourceModeKernel,
				ManifestDigest: modelDigest,
			},
			wantCode: http.StatusUnauthorized,
		},
		{
			name:   "MarkerKindModel rejected with 403",
			method: http.MethodPost,
			auth:   "Bearer good-token",
			req: modelstore.KernelSourceRequest{
				Mode:           modelstore.KernelSourceModeKernel,
				ManifestDigest: modelDigest,
			},
			wantCode: http.StatusForbidden,
		},
		{
			name:   "symlinked source rejected by O_NOFOLLOW",
			method: http.MethodPost,
			auth:   "Bearer good-token",
			req: modelstore.KernelSourceRequest{
				Mode:           modelstore.KernelSourceModeKernel,
				ManifestDigest: symDigest,
			},
			wantCode: http.StatusInternalServerError,
		},
		{
			name:   "ELF magic in sources/ rejected",
			method: http.MethodPost,
			auth:   "Bearer good-token",
			req: modelstore.KernelSourceRequest{
				Mode:           modelstore.KernelSourceModeKernel,
				ManifestDigest: elfDigest,
			},
			wantCode: http.StatusInternalServerError,
		},
		{
			name:   "tampered source file SHA-256 rejected",
			method: http.MethodPost,
			auth:   "Bearer good-token",
			req: modelstore.KernelSourceRequest{
				Mode:           modelstore.KernelSourceModeKernel,
				ManifestDigest: tamperDigest,
			},
			wantCode: http.StatusInternalServerError,
		},
		{
			name:   "path traversal in sourcePath rejected",
			method: http.MethodPost,
			auth:   "Bearer good-token",
			req: modelstore.KernelSourceRequest{
				Mode:           modelstore.KernelSourceModeKernel,
				ManifestDigest: travDigest,
			},
			wantCode: http.StatusInternalServerError,
		},
		{
			name:   "disallowed .cubin extension in sourcePath rejected",
			method: http.MethodPost,
			auth:   "Bearer good-token",
			req: modelstore.KernelSourceRequest{
				Mode:           modelstore.KernelSourceModeKernel,
				ManifestDigest: cubinDigest,
			},
			wantCode: http.StatusInternalServerError,
		},
		{
			name:   "zstd bomb exceeds 128 MiB decompressed cap",
			method: http.MethodPost,
			auth:   "Bearer good-token",
			req: modelstore.KernelSourceRequest{
				Mode:           modelstore.KernelSourceModeForgeState,
				ManifestDigest: bombDigest,
				Allowlist: []modelstore.KernelSourceAllowlistEntry{
					{
						LocalKernelKey: key,
						Slug:           "rms",
						Extension:      ".cu",
						SourceSHA256:   testSHA256(validSrc),
					},
				},
			},
			wantCode: http.StatusUnprocessableEntity,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.req)
			require.NoError(t, err)
			r := httptest.NewRequest(tc.method, modelstore.KernelSourcesPath, bytes.NewReader(raw))
			if tc.auth != "" {
				r.Header.Set("Authorization", tc.auth)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			assert.Equal(t, tc.wantCode, rec.Code, "body=%s", rec.Body.String())
		})
	}

	// Nil Admit must fail closed with 401.
	nilAdmitSrv := &KernelSourcesServer{Store: st}
	rec := httptest.NewRecorder()
	nilAdmitSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, modelstore.KernelSourcesPath, strings.NewReader("{}")))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestKernelSourcesServer_LegacyFallback_KernelAndForgeState(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	keyPy := "vllm/0.19/nvidia/sm_90a/rmsnorm/1111111111111111"
	keyDev := "vllm/0.19/nvidia/sm_90a/activation_quant/2222222222222222"

	pySrc := []byte("def kernel(x): return x\n")
	devSrc := []byte("__global__ void act_cu() {}\n")
	secretBlob := []byte("UNREQUESTED_NON_WINNING_CANDIDATE_SECRET\n")
	devBin := append([]byte{0x7f, 'E', 'L', 'F'}, []byte("cubin-bytes")...)
	devBinSHA := testSHA256(devBin)
	ltBytes := []byte(`{"schemaVersion":"gpustack-kernel-launch/v1"}`)

	// Legacy pre-Plan-A kernel tree (no sourcePath / no sources/*).
	legacyDM := map[string]any{
		"schemaVersion": ingest.DispatchManifestV2SchemaVersion,
		"compatibility": map[string]any{
			"engine":        "vLLM",
			"engineVersion": "0.19",
			"manufacturer":  "nvidia",
			"architecture":  "sm_90a",
		},
		"checksums": map[string]string{
			"kernels/rms_py/kernel.py":         testSHA256(pySrc),
			"kernels/act_cu/kernel.cubin":      devBinSHA,
			"kernels/act_cu/launch-table.json": testSHA256(ltBytes),
		},
		"entries": []map[string]any{
			{
				"localKernelKey": keyPy,
				"artifactFormat": "python_source",
				"libraryPath":    "kernels/rms_py/kernel.py",
				"librarySha256":  testSHA256(pySrc),
			},
			{
				"localKernelKey": keyDev,
				"artifactFormat": "device_aot",
				"deviceArtifact": map[string]any{
					"sourceDsl":          "cuda_cpp_ptx",
					"deviceBinaryPath":   "kernels/act_cu/kernel.cubin",
					"deviceBinarySha256": devBinSHA,
					"launchTablePath":    "kernels/act_cu/launch-table.json",
					"launchTableSha256":  testSHA256(ltBytes),
				},
			},
		},
	}
	legacyDMRaw, err := json.Marshal(legacyDM)
	require.NoError(t, err)
	kernelDigest, _ := publishSyntheticTree(t, st, store.MarkerKindKernel, map[string][]byte{
		"dispatch-manifest.json":           legacyDMRaw,
		"kernels/rms_py/kernel.py":         pySrc,
		"kernels/act_cu/kernel.cubin":      devBin,
		"kernels/act_cu/launch-table.json": ltBytes,
	})

	// ForgeState tree containing campaign-snapshot.tar.zst with CAS blob for pySrc,
	// verified-incumbents.json for devSrc, and an unrequested secret CAS blob.
	incumbentsRaw, err := json.Marshal(map[string]any{
		"entries": map[string]any{
			keyDev: map[string]any{
				"sourceCode":   string(devSrc),
				"sourceSha256": testSHA256(devSrc),
				"compilerProvenance": map[string]any{
					"recordedDeviceBinarySha256": devBinSHA,
				},
			},
		},
	})
	require.NoError(t, err)
	archiveBytes := makeTarZstArchive(t, map[string][]byte{
		"campaign-snapshot.v1/blobs/sha256/" + store.HexOf(testSHA256(pySrc)):      pySrc,
		"campaign-snapshot.v1/blobs/sha256/" + store.HexOf(testSHA256(secretBlob)): secretBlob,
		"campaign-snapshot.v1/verified-incumbents.json":                            incumbentsRaw,
	})
	snapManifestRaw, err := json.Marshal(map[string]any{
		"schemaVersion": ingest.SnapshotSchemaVersion,
		"entries": []map[string]any{
			{
				"path":   "campaign-snapshot.tar.zst",
				"size":   len(archiveBytes),
				"digest": testSHA256(archiveBytes),
			},
		},
	})
	require.NoError(t, err)
	stateDigest, _ := publishSyntheticTree(t, st, store.MarkerKindForgeState, map[string][]byte{
		"snapshot-manifest.json":    snapManifestRaw,
		"campaign-snapshot.tar.zst": archiveBytes,
	})

	srv := &KernelSourcesServer{
		Store: st,
		Admit: func(*http.Request) error { return nil },
	}
	h := srv.Handler()

	// Step 1: Kernel mode returns 404 LegacySourcesMissing with verified metadata only.
	reqBody, err := json.Marshal(modelstore.KernelSourceRequest{
		Mode:           modelstore.KernelSourceModeKernel,
		ManifestDigest: kernelDigest,
		Format:         modelstore.KernelSourceFormatText,
	})
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, modelstore.KernelSourcesPath, bytes.NewReader(reqBody)))
	require.Equal(t, http.StatusNotFound, rec.Code)

	var legacyResp modelstore.KernelSourceLegacyMissingResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &legacyResp))
	assert.Equal(t, modelstore.KernelSourceReasonLegacySourcesMissing, legacyResp.Reason)
	assert.Equal(t, string(legacyDMRaw), legacyResp.DispatchManifestRaw)
	require.Len(t, legacyResp.Entries, 2)
	assert.Equal(t, keyDev, legacyResp.Entries[0].LocalKernelKey)
	assert.Equal(t, "act_cu", legacyResp.Entries[0].Slug)
	assert.Equal(t, ".cu", legacyResp.Entries[0].Extension)
	assert.Equal(t, devBinSHA, legacyResp.Entries[0].DeviceBinarySHA256)
	assert.Equal(t, keyPy, legacyResp.Entries[1].LocalKernelKey)
	assert.Equal(t, "rms_py", legacyResp.Entries[1].Slug)
	assert.Equal(t, ".py", legacyResp.Entries[1].Extension)

	// Step 2: ForgeState mode extracts ONLY the allowlisted sources (CAS blob + incumbent-bound source).
	stateReqBody, err := json.Marshal(modelstore.KernelSourceRequest{
		Mode:           modelstore.KernelSourceModeForgeState,
		ManifestDigest: stateDigest,
		Allowlist: []modelstore.KernelSourceAllowlistEntry{
			{
				LocalKernelKey: keyPy,
				Slug:           "rms_py",
				Extension:      ".py",
				SourceSHA256:   testSHA256(pySrc),
			},
			{
				LocalKernelKey:     keyDev,
				Slug:               "act_cu",
				Extension:          ".cu",
				SourceSHA256:       testSHA256([]byte("legacy-solution-json-digest")), // simulates pre-PR-B solutionSha256
				DeviceBinarySHA256: devBinSHA,
			},
		},
	})
	require.NoError(t, err)
	recState := httptest.NewRecorder()
	h.ServeHTTP(recState, httptest.NewRequest(http.MethodPost, modelstore.KernelSourcesPath, bytes.NewReader(stateReqBody)))
	require.Equal(t, http.StatusOK, recState.Code, "body=%s", recState.Body.String())

	var stateResp modelstore.KernelSourceForgeStateResponse
	require.NoError(t, json.Unmarshal(recState.Body.Bytes(), &stateResp))
	assert.Equal(t, map[string]string{
		keyPy:  string(pySrc),
		keyDev: string(devSrc),
	}, stateResp.Sources)
	assert.NotContains(t, recState.Body.String(), string(secretBlob))

	// Step 3: Wrong deviceBinarySha256 refuses incumbent source with 404.
	badDevReq, err := json.Marshal(modelstore.KernelSourceRequest{
		Mode:           modelstore.KernelSourceModeForgeState,
		ManifestDigest: stateDigest,
		Allowlist: []modelstore.KernelSourceAllowlistEntry{
			{
				LocalKernelKey:     keyDev,
				Slug:               "act_cu",
				Extension:          ".cu",
				DeviceBinarySHA256: "sha256:" + strings.Repeat("e", 64),
			},
		},
	})
	require.NoError(t, err)
	recBad := httptest.NewRecorder()
	h.ServeHTTP(recBad, httptest.NewRequest(http.MethodPost, modelstore.KernelSourcesPath, bytes.NewReader(badDevReq)))
	assert.Equal(t, http.StatusNotFound, recBad.Code)
}
