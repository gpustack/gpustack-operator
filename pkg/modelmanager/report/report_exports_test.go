package report

import (
	"context"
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
