package registryexport

import (
	"bytes"
	"context"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/utils/json"
)

// captureKlog routes klog into a buffer for the test at the verbosity the worker logs at, and
// back to stderr after it.
func captureKlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	flags := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(flags)
	require.NoError(t, flags.Set("v", "5"))
	require.NoError(t, flags.Set("logtostderr", "false"))
	klog.SetOutput(&buf)
	t.Cleanup(func() {
		klog.Flush()
		_ = flags.Set("v", "0")
		_ = flags.Set("logtostderr", "true")
		klog.SetOutput(os.Stderr)
	})

	return &buf
}

// TestTheCredentialAppearsInNoLogOrRecord pushes once successfully and once against a registry
// that refuses the credential, through the worker so its log lines are covered too, and then
// looks for the password everywhere it could have been written: the log, every file under the
// node's cache root, the NodeModelStore object, and the registry's request log.
func TestTheCredentialAppearsInNoLogOrRecord(t *testing.T) {
	logs := captureKlog(t)
	env := newQueueEnv(t, testUser+":"+testPassword)
	_, _, err := env.queue.Enqueue(env.rec)
	require.NoError(t, err)
	env.queue.RunDue(context.Background())
	require.Equal(t, StatePushed, env.record(t).State)

	// A second export, to a registry that refuses the credential: the failure path logs too.
	env.double.mu.Lock()
	env.double.refuseCredential = true
	env.double.mu.Unlock()
	second := env.rec
	second.Repository = "gpustack/team-a/qwen-decode-forger/decode/4"
	_, _, err = env.queue.Enqueue(second)
	require.NoError(t, err)
	env.queue.RunDue(context.Background())
	records := env.ledger.List()
	require.Len(t, records, 2)
	require.Equal(t, StateFailed, records[1].State)

	klog.Flush()
	assert.Contains(t, logs.String(), "registry export", "the pushes logged something")
	assert.NotContains(t, logs.String(), testPassword, "no log line carries the credential")
	assert.NotContains(t, logs.String(), testUser+":"+testPassword)

	// Every file under the cache root: the ledger, the published tree, nothing else. The walk
	// must reach the ledger, which is why the ledger is opened where the store names it.
	var files []string
	require.NoError(t, filepath.WalkDir(env.st.Root(), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, p)
		}
		return nil
	}))
	require.NotEmpty(t, files)
	assert.Contains(t, files, env.st.ExportsPath(), "the export ledger is under the cache root this proof walks")
	for _, p := range files {
		raw, err := os.ReadFile(p)
		require.NoError(t, err, p)
		assert.NotContains(t, string(raw), testPassword, "%s carries the credential", p)
	}

	// The NodeModelStore names the Secret, never its content.
	nms := new(workercore.NodeModelStore)
	require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: "node-1"}, nms))
	rawNMS, err := json.Marshal(nms)
	require.NoError(t, err)
	assert.Contains(t, string(rawNMS), "push-secret", "the profile names the Secret")
	assert.NotContains(t, string(rawNMS), testPassword)

	// The record the ingest hands over, and the status it becomes, carry no credential either.
	rawRec, err := json.Marshal(env.ledger.List())
	require.NoError(t, err)
	assert.NotContains(t, string(rawRec), testPassword)
	rawStatus, err := json.Marshal(env.queue.Status())
	require.NoError(t, err)
	assert.NotContains(t, string(rawStatus), testPassword)

	for _, line := range env.double.requestLog() {
		assert.False(t, strings.Contains(line, "Authorization"), "the request log names no header")
	}
}

func TestNoSkipTLSPathExists(t *testing.T) {
	// The client is built from the plugin's HTTP client alone; nothing in the package turns
	// verification off, and an untrusted registry fails the push rather than being trusted.
	env := newPusherEnv(t, testUser+":"+testPassword, false)
	other := newRegistryDoubleWithCert(t, testUser+":"+testPassword, false, ptr.To(selfSignedCert(t)))
	nms := new(workercore.NodeModelStore)
	require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: "node-1"}, nms))
	nms.Spec.RegistryExport.Profiles[0].Endpoint = other.URL
	require.NoError(t, env.cli.Update(context.Background(), nms))

	res := env.attempt(t, context.Background(), env.rec)
	require.NotNil(t, res.AttemptError)
	assert.Contains(t, res.AttemptError.Err.Error(), "certificate")
	assert.Empty(t, other.requestLog())
}
