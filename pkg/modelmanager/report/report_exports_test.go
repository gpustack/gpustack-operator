package report

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
)

func exportRecord(digest string, kind workercore.NodeModelStoreRegistryExportKind, repository string,
	state workercore.NodeModelStoreRegistryExportState, reason string, pushedAt *meta.Time,
) workercore.NodeModelStoreRegistryExportStatus {
	return workercore.NodeModelStoreRegistryExportStatus{
		Digest: "sha256:" + digest, Kind: kind, Repository: repository, State: state, Reason: reason, PushedAt: pushedAt,
	}
}

func TestReportCarriesRegistryExports(t *testing.T) {
	env := newTestEnv(t, validSpec())
	env.publish(t, hexOf('a'), 10)
	pushedAt := meta.NewTime(testNow.Add(-time.Hour).UTC().Truncate(time.Second))
	records := []workercore.NodeModelStoreRegistryExportStatus{
		exportRecord(hexOf('a'), workercore.NodeModelStoreRegistryExportKindKernel,
			"registry.example/gpustack/team-a/qwen/decode/3", workercore.NodeModelStoreRegistryExportStatePushed, "", &pushedAt),
		exportRecord(hexOf('b'), workercore.NodeModelStoreRegistryExportKindForgeState,
			"registry.example/gpustack/team-a/qwen/decode/3", workercore.NodeModelStoreRegistryExportStateFailed, "AccessDenied", nil),
		exportRecord(hexOf('c'), workercore.NodeModelStoreRegistryExportKindForgeState,
			"registry.example/gpustack/team-a/qwen/decode/4", workercore.NodeModelStoreRegistryExportStatePending, "", nil),
	}
	env.r.RegistryExports = func() []workercore.NodeModelStoreRegistryExportStatus { return records }

	require.NoError(t, env.r.Report(context.Background()))
	got := env.nms(t).Status.RegistryExports
	require.Len(t, got, 3)
	assert.Equal(t, records[0].Repository, got[0].Repository)
	assert.Equal(t, workercore.NodeModelStoreRegistryExportStatePushed, got[0].State)
	require.NotNil(t, got[0].PushedAt)
	assert.True(t, got[0].PushedAt.UTC().Equal(pushedAt.UTC()), "a time read back is in the local zone and equal all the same")
	assert.Equal(t, workercore.NodeModelStoreRegistryExportKindForgeState, got[1].Kind)
	assert.Equal(t, "AccessDenied", got[1].Reason)
	assert.Nil(t, got[1].PushedAt)
	assert.Equal(t, workercore.NodeModelStoreRegistryExportStatePending, got[2].State)

	// Nothing changed: the same records write nothing.
	writes := env.writes.Load()
	require.NoError(t, env.r.Report(context.Background()))
	assert.Equal(t, writes, env.writes.Load())

	// A record that moves is a state change, written at once.
	records[2].State = workercore.NodeModelStoreRegistryExportStatePushed
	records[2].PushedAt = &pushedAt
	require.NoError(t, env.r.Report(context.Background()))
	assert.Equal(t, writes+1, env.writes.Load())
	got = env.nms(t).Status.RegistryExports
	assert.Equal(t, workercore.NodeModelStoreRegistryExportStatePushed, got[2].State)
}

func TestReportCutsThePushedExportsFirst(t *testing.T) {
	env := newTestEnv(t, validSpec())
	// The hook answers pushed exports first, the order a cut that simply truncated would read:
	// everything an operator can still act on sits behind the cap.
	mk := func(i int, state workercore.NodeModelStoreRegistryExportState) workercore.NodeModelStoreRegistryExportStatus {
		return exportRecord(fmt.Sprintf("%064d", i), workercore.NodeModelStoreRegistryExportKindKernel,
			fmt.Sprintf("registry.example/gpustack/team-a/qwen/decode/%d", i), state, "", nil)
	}
	records := make([]workercore.NodeModelStoreRegistryExportStatus, 0, 300)
	for i := range 100 {
		records = append(records, mk(i, workercore.NodeModelStoreRegistryExportStatePushed))
	}
	for i := 100; i < 250; i++ {
		records = append(records, mk(i, workercore.NodeModelStoreRegistryExportStatePending))
	}
	for i := 250; i < 300; i++ {
		records = append(records, mk(i, workercore.NodeModelStoreRegistryExportStateFailed))
	}
	env.r.RegistryExports = func() []workercore.NodeModelStoreRegistryExportStatus { return records }

	res, err := env.r.Collector.Collect(context.Background())
	require.NoError(t, err)
	status, err := env.r.status(&workercore.NodeModelStore{}, res)
	require.NoError(t, err)
	got := status.RegistryExports
	require.Len(t, got, MaxRegistryExports)

	// The cut keeps every pending and failed export and drops pushed ones, each group in the
	// hook's own order.
	repos := func(ss []workercore.NodeModelStoreRegistryExportStatus) []string {
		out := make([]string, 0, len(ss))
		for _, s := range ss {
			out = append(out, s.Repository)
		}
		return out
	}
	byState := func(state workercore.NodeModelStoreRegistryExportState) []string {
		var out []string
		for _, s := range got {
			if s.State == state {
				out = append(out, s.Repository)
			}
		}
		return out
	}
	assert.Equal(t, repos(records[100:250]), byState(workercore.NodeModelStoreRegistryExportStatePending))
	assert.Equal(t, repos(records[250:300]), byState(workercore.NodeModelStoreRegistryExportStateFailed))
	assert.Equal(t, repos(records[:MaxRegistryExports-200]), byState(workercore.NodeModelStoreRegistryExportStatePushed))
}

func TestReportWithoutTheExportHookWritesNoExports(t *testing.T) {
	env := newTestEnv(t, validSpec())
	env.publish(t, hexOf('a'), 10)
	require.NoError(t, env.r.Report(context.Background()))
	assert.Empty(t, env.nms(t).Status.RegistryExports)
}

func TestReportBoundsRegistryExports(t *testing.T) {
	env := newTestEnv(t, validSpec())
	records := make([]workercore.NodeModelStoreRegistryExportStatus, 0, MaxRegistryExports+1)
	for i := range MaxRegistryExports + 1 {
		records = append(records, exportRecord(hexOf('a'), workercore.NodeModelStoreRegistryExportKindKernel,
			"registry.example/gpustack/team-a/qwen/decode/"+string(rune('0'+i%10))+"/repo-"+string(rune('a'+i%26)),
			workercore.NodeModelStoreRegistryExportStatePending, "", nil))
	}
	env.r.RegistryExports = func() []workercore.NodeModelStoreRegistryExportStatus { return records }
	res, err := env.r.Collector.Collect(context.Background())
	require.NoError(t, err)
	status, err := env.r.status(&workercore.NodeModelStore{}, res)
	require.NoError(t, err)
	assert.Len(t, status.RegistryExports, MaxRegistryExports)
	assert.Equal(t, 256, MaxRegistryExports, "the schema's list cap")
	assert.Equal(t, "ForgeState", store.MarkerKindForgeState, "the status kind and the marker kind share one spelling")
}

func TestReportModelsTreatsForgeStateEqualToKernelAboveUnpinnedModels(t *testing.T) {
	env := newTestEnv(t, validSpec())
	publishKind := func(hex, kind string, lastUsed time.Time) {
		a, err := env.store.NewAttempt(hex)
		require.NoError(t, err)
		require.NoError(t, a.Publish(store.Marker{
			Digest: "sha256:" + hex, SizeBytes: 10, FileCount: 1,
			Source: store.SourceForge, Kind: kind,
		}))
		require.NoError(t, env.store.WriteDigest(hex, store.DigestRecord{LastUsedTime: lastUsed}))
	}

	// Fill with 255 newer unpinned Models, 1 older Kernel, and 1 newer ForgeState:
	// both Kernel and ForgeState must outrank unpinned Models, with newer ForgeState ordered ahead of older Kernel.
	for i := range MaxModels - 1 {
		hex := fmt.Sprintf("%064x", i+1)
		publishKind(hex, store.MarkerKindModel, testNow)
	}
	olderKernelHex := fmt.Sprintf("%064x", 1000)
	newerStateHex := fmt.Sprintf("%064x", 1001)
	publishKind(olderKernelHex, store.MarkerKindKernel, testNow.Add(-3*time.Hour))
	publishKind(newerStateHex, store.MarkerKindForgeState, testNow.Add(-1*time.Hour))

	models, omitted, _, err := env.r.models()
	require.NoError(t, err)
	require.Len(t, models, MaxModels)
	assert.Equal(t, 1, omitted)
	assert.Equal(t, "sha256:"+newerStateHex, models[0].Digest, "newer ForgeState ranks ahead of older Kernel")
	assert.Equal(t, "sha256:"+olderKernelHex, models[1].Digest, "Kernel and ForgeState both outrank unpinned Models")
}
