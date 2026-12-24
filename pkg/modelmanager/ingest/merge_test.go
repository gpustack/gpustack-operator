package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/modelartifact"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
	"gpustack.ai/gpustack/pkg/modelstore"
)

func sha256Of(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func writeDeviceAOTTree(
	t *testing.T,
	dir string,
	localKey string,
	kernelSubdir string,
	cubinContent []byte,
	launchTableContent []byte,
) string {
	t.Helper()
	binRel := "kernels/" + kernelSubdir + "/kernel.cubin"
	ltRel := "kernels/" + kernelSubdir + "/launch-table.json"

	for rel, data := range map[string][]byte{
		binRel: cubinContent,
		ltRel:  launchTableContent,
	} {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, data, 0o644))
	}

	binDigest := sha256Of(cubinContent)
	ltDigest := sha256Of(launchTableContent)

	manifest := map[string]any{
		"schemaVersion": DispatchManifestV2SchemaVersion,
		"compatibility": map[string]any{
			"engine":        "vLLM",
			"engineVersion": "0.34",
			"manufacturer":  "nvidia",
			"architecture":  "sm_89",
		},
		"checksums": map[string]string{
			binRel: binDigest,
			ltRel:  ltDigest,
		},
		"entries": []map[string]any{
			{
				"artifactFormat": artifactFormatDeviceAOT,
				"localKernelKey": localKey,
				"definition":     "def_" + kernelSubdir,
				"entrypoint":     "run",
				"deviceArtifact": map[string]any{
					"sourceDsl":          "triton",
					"deviceBinaryPath":   binRel,
					"deviceBinarySha256": binDigest,
					"launchTablePath":    ltRel,
					"launchTableSha256":  ltDigest,
					"maxWorkspaceBytes":  0,
				},
			},
		},
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, dispatchManifestFileName), raw, 0o644))
	return sha256Of(raw)
}

func TestDecodeIngestRequest_BaseArtifactDigestValidation(t *testing.T) {
	t.Parallel()

	validDigest := sha256Of([]byte("base-manifest"))
	req, err := decodeIngestRequest(strings.NewReader(`{
		"namespace": "ns",
		"forgerName": "mdf",
		"podName": "pod-1",
		"podUID": "uid-1",
		"kind": "kernel",
		"baseArtifactDigest": "` + validDigest + `"
	}`))
	require.NoError(t, err)
	require.Equal(t, validDigest, req.BaseArtifactDigest)

	_, err = decodeIngestRequest(strings.NewReader(`{
		"namespace": "ns",
		"forgerName": "mdf",
		"podName": "pod-1",
		"podUID": "uid-1",
		"kind": "kernel",
		"baseArtifactDigest": "not-a-digest"
	}`))
	require.Error(t, err)

	_, err = decodeIngestRequest(strings.NewReader(`{
		"namespace": "ns",
		"forgerName": "mdf",
		"podName": "pod-1",
		"podUID": "uid-1",
		"kind": "forgeState",
		"baseArtifactDigest": "` + validDigest + `"
	}`))
	require.Error(t, err)
}

func TestCopyAndPublish_CumulativeBaseKernelTreeMerge(t *testing.T) {
	t.Parallel()

	storeDir := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(storeDir, func(p string, d os.DirEntry, err error) error {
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
	st, err := store.Open(storeDir)
	require.NoError(t, err)

	srv := &Server{
		NodeID: "node-a",
		Store:  st,
		Now:    func() time.Time { return time.Unix(1700000000, 0) },
	}

	keyRMS := "vllm/0.34/nvidia/sm_89/rmsnorm/1111111111111111"
	keyAct := "vllm/0.34/nvidia/sm_89/activation_quant/2222222222222222"

	// Publish generation 1 with rmsnorm under shared subdir name "k0" to also exercise collision relocation.
	gen1Dir := t.TempDir()
	gen1DispatchDigest := writeDeviceAOTTree(
		t, gen1Dir, keyRMS, "k0",
		[]byte("cubin-rmsnorm-v1"),
		[]byte(`{"schemaVersion":"gpustack-kernel-launch/v1","op":"rmsnorm"}`),
	)
	var copied1 atomic.Int64
	resp1, err := srv.copyAndPublish(context.Background(), gen1Dir, publishPlan{
		kind:            store.MarkerKindKernel,
		maxTotalBytes:   MaxTotalBytes,
		dispatchDigest:  gen1DispatchDigest,
		verifiedEntries: 1,
	}, &copied1)
	require.NoError(t, err)
	require.Equal(t, []string{keyRMS}, resp1.KernelKeys)

	// Publish generation 2 with activation_quant reusing the same relative path "k0" and merging base gen 1.
	gen2Dir := t.TempDir()
	gen2DispatchDigest := writeDeviceAOTTree(
		t, gen2Dir, keyAct, "k0",
		[]byte("cubin-act-v2"),
		[]byte(`{"schemaVersion":"gpustack-kernel-launch/v1","op":"activation_quant"}`),
	)
	var copied2 atomic.Int64
	resp2, err := srv.copyAndPublish(context.Background(), gen2Dir, publishPlan{
		kind:               store.MarkerKindKernel,
		maxTotalBytes:      MaxTotalBytes,
		dispatchDigest:     gen2DispatchDigest,
		verifiedEntries:    1,
		baseArtifactDigest: resp1.ManifestDigest,
	}, &copied2)
	require.NoError(t, err)
	require.Equal(t, []string{keyAct, keyRMS}, resp2.KernelKeys)
	require.NotEqual(t, resp1.ManifestDigest, resp2.ManifestDigest)
	require.NotEqual(t, gen2DispatchDigest, resp2.DispatchManifestDigest)

	// Inspect published merged tree: both entries exist, and the colliding gen-1 file was relocated cleanly.
	mergedTree := st.PublishedTree(store.HexOf(resp2.ManifestDigest))
	rawManifest, err := os.ReadFile(filepath.Join(mergedTree, dispatchManifestFileName))
	require.NoError(t, err)
	require.Equal(t, resp2.DispatchManifestDigest, sha256Of(rawManifest))

	var doc struct {
		Checksums map[string]string `json:"checksums"`
		Entries   []struct {
			LocalKernelKey string `json:"localKernelKey"`
			DeviceArtifact struct {
				DeviceBinaryPath   string `json:"deviceBinaryPath"`
				DeviceBinarySha256 string `json:"deviceBinarySha256"`
				LaunchTablePath    string `json:"launchTablePath"`
				LaunchTableSha256  string `json:"launchTableSha256"`
			} `json:"deviceArtifact"`
		} `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(rawManifest, &doc))
	require.Len(t, doc.Entries, 2)

	byKey := map[string]struct {
		binPath string
		binSha  string
	}{}
	for _, e := range doc.Entries {
		byKey[e.LocalKernelKey] = struct {
			binPath string
			binSha  string
		}{e.DeviceArtifact.DeviceBinaryPath, e.DeviceArtifact.DeviceBinarySha256}
		binBytes, rerr := os.ReadFile(filepath.Join(mergedTree, filepath.FromSlash(e.DeviceArtifact.DeviceBinaryPath)))
		require.NoError(t, rerr)
		require.Equal(t, e.DeviceArtifact.DeviceBinarySha256, sha256Of(binBytes))
		require.Equal(t, e.DeviceArtifact.DeviceBinarySha256, doc.Checksums[e.DeviceArtifact.DeviceBinaryPath])
	}
	require.Equal(t, "kernels/k0/kernel.cubin", byKey[keyAct].binPath)
	require.True(t, strings.HasPrefix(byKey[keyRMS].binPath, "inherited/"))

	// Generation 3 replacing rmsnorm overrides the old rmsnorm while retaining activation_quant.
	gen3Dir := t.TempDir()
	gen3DispatchDigest := writeDeviceAOTTree(
		t, gen3Dir, keyRMS, "k1",
		[]byte("cubin-rmsnorm-v3"),
		[]byte(`{"schemaVersion":"gpustack-kernel-launch/v1","op":"rmsnorm-v3"}`),
	)
	var copied3 atomic.Int64
	resp3, err := srv.copyAndPublish(context.Background(), gen3Dir, publishPlan{
		kind:               store.MarkerKindKernel,
		maxTotalBytes:      MaxTotalBytes,
		dispatchDigest:     gen3DispatchDigest,
		verifiedEntries:    1,
		baseArtifactDigest: resp2.ManifestDigest,
	}, &copied3)
	require.NoError(t, err)
	require.Equal(t, []string{keyAct, keyRMS}, resp3.KernelKeys)

	// Unpublished base artifact digest is a retryable eventual-consistency race (503).
	genMissingBaseDir := t.TempDir()
	genMissingBaseDispatch := writeDeviceAOTTree(
		t, genMissingBaseDir, keyRMS, "k2",
		[]byte("cubin-rmsnorm-v4"),
		[]byte(`{"schemaVersion":"gpustack-kernel-launch/v1","op":"rmsnorm-v4"}`),
	)
	var copiedMissing atomic.Int64
	_, err = srv.copyAndPublish(context.Background(), genMissingBaseDir, publishPlan{
		kind:               store.MarkerKindKernel,
		maxTotalBytes:      MaxTotalBytes,
		dispatchDigest:     genMissingBaseDispatch,
		verifiedEntries:    1,
		baseArtifactDigest: "sha256:" + strings.Repeat("f", 64),
	}, &copiedMissing)
	require.Error(t, err)
	var httpErr *httpError
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, 503, httpErr.code)
	require.Equal(t, "BaseKernelMergeUnavailable", httpErr.reason)

	// Malformed base artifact digest is a permanent validation error (422).
	var copiedInvalid atomic.Int64
	_, err = srv.copyAndPublish(context.Background(), genMissingBaseDir, publishPlan{
		kind:               store.MarkerKindKernel,
		maxTotalBytes:      MaxTotalBytes,
		dispatchDigest:     genMissingBaseDispatch,
		verifiedEntries:    1,
		baseArtifactDigest: "not-a-sha256-digest",
	}, &copiedInvalid)
	require.Error(t, err)
	httpErr = nil
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, 422, httpErr.code)
	require.Equal(t, "BaseKernelMergeFailed", httpErr.reason)

	// Canceled context inside mergeBaseKernelTree must be marked transient so ingest maps it to 503.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	genCancelRaw, err := os.ReadFile(filepath.Join(genMissingBaseDir, dispatchManifestFileName))
	require.NoError(t, err)
	cancelBuf := bytes.NewBuffer(genCancelRaw)
	cancelEntries := []modelartifact.ManifestEntry{
		{Path: dispatchManifestFileName, Size: int64(len(genCancelRaw)), Digest: sha256Of(genCancelRaw)},
	}
	var cancelTotal int64
	var copiedCanceled atomic.Int64
	_, _, err = srv.mergeBaseKernelTree(
		canceledCtx, resp2.ManifestDigest, t.TempDir(), cancelBuf, &cancelEntries, MaxTotalBytes, &cancelTotal, &copiedCanceled,
	)
	require.Error(t, err)
	require.ErrorIs(t, err, errBaseMergeTransient)
	require.ErrorIs(t, err, context.Canceled)

	// Verify wire round-trip preserves BaseArtifactDigest.
	encoded, err := json.Marshal(modelstore.IngestTreeRequest{
		Namespace:          "ns",
		ForgerName:         "mdf",
		PodName:            "pod-3",
		PodUID:             "uid-3",
		Kind:               modelstore.IngestKindKernel,
		BaseArtifactDigest: resp2.ManifestDigest,
	})
	require.NoError(t, err)
	decoded, err := decodeIngestRequest(bytes.NewReader(encoded))
	require.NoError(t, err)
	require.Equal(t, resp2.ManifestDigest, decoded.BaseArtifactDigest)
}

func TestMergeBaseKernelTreePreservesIRHash16AndCaptureUnits(t *testing.T) {
	t.Parallel()

	storeDir := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(storeDir, func(p string, d os.DirEntry, err error) error {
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
	st, err := store.Open(storeDir)
	require.NoError(t, err)
	srv := &Server{
		NodeID: "node-1",
		Store:  st,
		Now:    func() time.Time { return testTime },
	}

	fxKey := "vllm/0.8/nvidia/sm_90a/fx_subgraph/0123456789abcdef"
	customKey := "vllm/0.8/nvidia/sm_90a/custom_op/fedcba9876543210"
	const irHash = "1234567890abcdef"

	writeTree := func(dir, key, libName, ir string) string {
		libContent := []byte("def run(x): return x\n")
		solContent := []byte(`{"name":"sol"}`)
		traceContent := []byte(`{"status":"PASSED"}`)
		for rel, data := range map[string][]byte{
			"kernels/" + libName: libContent,
			"solutions/s.json":   solContent,
			"traces/t.json":      traceContent,
		} {
			full := filepath.Join(dir, filepath.FromSlash(rel))
			require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
			require.NoError(t, os.WriteFile(full, data, 0o644))
		}
		entry := map[string]any{
			"localKernelKey": key,
			"libraryPath":    "kernels/" + libName,
			"librarySha256":  sha256Of(libContent),
			"solutionPath":   "solutions/s.json",
			"solutionSha256": sha256Of(solContent),
			"tracePath":      "traces/t.json",
			"traceSha256":    sha256Of(traceContent),
		}
		if ir != "" {
			entry["irHash16"] = ir
		}
		doc := map[string]any{
			"schemaVersion": DispatchManifestSchemaVersion,
			"compatibility": map[string]any{
				"engine":        "vllm",
				"engineVersion": "0.8.5",
				"manufacturer":  "nvidia",
				"architecture":  "sm_90a",
			},
			"checksums": map[string]string{
				"kernels/" + libName: sha256Of(libContent),
				"solutions/s.json":   sha256Of(solContent),
				"traces/t.json":      sha256Of(traceContent),
			},
			"entries": []any{entry},
		}
		raw, err := json.Marshal(doc)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, dispatchManifestFileName), raw, 0o644))
		return sha256Of(raw)
	}

	gen1Dir := t.TempDir()
	gen1Dispatch := writeTree(gen1Dir, fxKey, "fx.py", irHash)
	var copied1 atomic.Int64
	resp1, err := srv.copyAndPublish(context.Background(), gen1Dir, publishPlan{
		kind:            store.MarkerKindKernel,
		maxTotalBytes:   MaxTotalBytes,
		dispatchDigest:  gen1Dispatch,
		verifiedEntries: 1,
	}, &copied1)
	require.NoError(t, err)

	gen2Dir := t.TempDir()
	gen2Dispatch := writeTree(gen2Dir, customKey, "custom.py", "")
	var copied2 atomic.Int64
	resp2, err := srv.copyAndPublish(context.Background(), gen2Dir, publishPlan{
		kind:               store.MarkerKindKernel,
		maxTotalBytes:      MaxTotalBytes,
		dispatchDigest:     gen2Dispatch,
		verifiedEntries:    1,
		baseArtifactDigest: resp1.ManifestDigest,
	}, &copied2)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{fxKey, customKey}, resp2.KernelKeys)

	mergedPath := filepath.Join(st.PublishedTree(store.HexOf(resp2.ManifestDigest)), dispatchManifestFileName)
	mergedRaw, err := os.ReadFile(mergedPath)
	require.NoError(t, err)
	var merged dispatchManifest
	require.NoError(t, json.Unmarshal(mergedRaw, &merged))
	require.Len(t, merged.Entries, 2)
	foundIR := ""
	for _, e := range merged.Entries {
		if e.LocalKernelKey == fxKey {
			foundIR = e.IRHash16
		}
	}
	require.Equal(t, irHash, foundIR)
}

func TestCopyAndPublish_CumulativeMergePreservesSourcePathAndCollisionRelocation(t *testing.T) {
	t.Parallel()

	storeDir := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(storeDir, func(p string, d os.DirEntry, err error) error {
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
	st, err := store.Open(storeDir)
	require.NoError(t, err)
	srv := &Server{
		NodeID: "node-a",
		Store:  st,
		Now:    func() time.Time { return time.Unix(1700000000, 0) },
	}

	writePlanATree := func(dir, key, slug, srcBody, cubinBody string) string {
		binRel := "kernels/" + slug + "/kernel.cubin"
		ltRel := "kernels/" + slug + "/launch-table.json"
		srcRel := "sources/" + slug + ".cu"
		ltBytes := []byte(`{"schemaVersion":"gpustack-kernel-launch/v1"}`)
		for rel, data := range map[string][]byte{
			binRel: []byte(cubinBody),
			ltRel:  ltBytes,
			srcRel: []byte(srcBody),
		} {
			full := filepath.Join(dir, filepath.FromSlash(rel))
			require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
			require.NoError(t, os.WriteFile(full, data, 0o644))
		}
		doc := map[string]any{
			"schemaVersion": DispatchManifestV2SchemaVersion,
			"compatibility": map[string]any{
				"engine":        "vLLM",
				"engineVersion": "0.34",
				"manufacturer":  "nvidia",
				"architecture":  "sm_89",
			},
			"checksums": map[string]string{
				binRel: sha256Of([]byte(cubinBody)),
				ltRel:  sha256Of(ltBytes),
				srcRel: sha256Of([]byte(srcBody)),
			},
			"entries": []map[string]any{
				{
					"artifactFormat": artifactFormatDeviceAOT,
					"localKernelKey": key,
					"sourcePath":     srcRel,
					"sourceSha256":   sha256Of([]byte(srcBody)),
					"deviceArtifact": map[string]any{
						"sourceDsl":          "cuda_cpp_ptx",
						"deviceBinaryPath":   binRel,
						"deviceBinarySha256": sha256Of([]byte(cubinBody)),
						"launchTablePath":    ltRel,
						"launchTableSha256":  sha256Of(ltBytes),
					},
				},
			},
		}
		raw, merr := json.MarshalIndent(doc, "", "  ")
		require.NoError(t, merr)
		require.NoError(t, os.WriteFile(filepath.Join(dir, dispatchManifestFileName), raw, 0o644))
		return sha256Of(raw)
	}

	key1 := "vllm/0.34/nvidia/sm_89/rmsnorm/1111111111111111"
	key2 := "vllm/0.34/nvidia/sm_89/activation_quant/2222222222222222"
	key3 := "vllm/0.34/nvidia/sm_89/rope_kv_append/3333333333333333"

	// Gen 1 uses slug "shared".
	g1Dir := t.TempDir()
	g1Digest := writePlanATree(g1Dir, key1, "shared", "__global__ void g1() {}\n", "cubin-g1")
	var c1 atomic.Int64
	r1, err := srv.copyAndPublish(context.Background(), g1Dir, publishPlan{
		kind:            store.MarkerKindKernel,
		maxTotalBytes:   MaxTotalBytes,
		dispatchDigest:  g1Digest,
		verifiedEntries: 1,
	}, &c1)
	require.NoError(t, err)

	// Gen 2 reuses slug "shared" for a different key -> gen 1 sourcePath relocates to inherited/<hex8>/sources/shared.cu.
	g2Dir := t.TempDir()
	g2Digest := writePlanATree(g2Dir, key2, "shared", "__global__ void g2() {}\n", "cubin-g2")
	var c2 atomic.Int64
	r2, err := srv.copyAndPublish(context.Background(), g2Dir, publishPlan{
		kind:               store.MarkerKindKernel,
		maxTotalBytes:      MaxTotalBytes,
		dispatchDigest:     g2Digest,
		verifiedEntries:    1,
		baseArtifactDigest: r1.ManifestDigest,
	}, &c2)
	require.NoError(t, err)

	// Gen 3 adds key3 with slug "shared" too -> both inherited entries keep valid DispatchSourceRelPathPattern paths.
	g3Dir := t.TempDir()
	g3Digest := writePlanATree(g3Dir, key3, "shared", "__global__ void g3() {}\n", "cubin-g3")
	var c3 atomic.Int64
	r3, err := srv.copyAndPublish(context.Background(), g3Dir, publishPlan{
		kind:               store.MarkerKindKernel,
		maxTotalBytes:      MaxTotalBytes,
		dispatchDigest:     g3Digest,
		verifiedEntries:    1,
		baseArtifactDigest: r2.ManifestDigest,
	}, &c3)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{key1, key2, key3}, r3.KernelKeys)

	mergedTree := st.PublishedTree(store.HexOf(r3.ManifestDigest))
	raw, err := os.ReadFile(filepath.Join(mergedTree, dispatchManifestFileName))
	require.NoError(t, err)
	var dm dispatchManifest
	require.NoError(t, json.Unmarshal(raw, &dm))
	require.Len(t, dm.Entries, 3)
	for _, e := range dm.Entries {
		require.True(t, DispatchSourceRelPathPattern.MatchString(e.SourcePath), "unexpected sourcePath %q", e.SourcePath)
		b, rerr := os.ReadFile(filepath.Join(mergedTree, filepath.FromSlash(e.SourcePath)))
		require.NoError(t, rerr)
		require.Equal(t, e.SourceSHA256, sha256Of(b))
		require.Equal(t, e.SourceSHA256, dm.Checksums[e.SourcePath])
	}
}
