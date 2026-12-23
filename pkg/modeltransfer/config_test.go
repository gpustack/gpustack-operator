package modeltransfer

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"

	kubefake "gpustack.ai/gpustack/pkg/kubeclients/kubernetes/fake"
	"gpustack.ai/gpustack/pkg/modeltransfer/broker"
)

func validOptions() *Options {
	opts := NewOptions()
	opts.NodeName = "node-1"
	opts.PhysicalBytes = 1 << 30
	opts.WorkerID = "source-worker-node-1"
	opts.VendorScope = "ascend"
	opts.WorkerNamespace = "operator"
	opts.SessionTLSCert = "/tls/cert"
	opts.SessionTLSKey = "/tls/key"
	return opts
}

func TestOptionsValidate(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Options)
		err    string
	}{
		{"valid", func(*Options) {}, ""},
		{"zero connection settings", func(o *Options) { o.KubeConnTimeout, o.KubeConnQPS, o.KubeConnBurst = 0, 0, 0 }, ""},
		{"short timeout", func(o *Options) { o.KubeConnTimeout = time.Second }, "kube-conn-timeout"},
		{"negative timeout", func(o *Options) { o.KubeConnTimeout = -time.Second }, "kube-conn-timeout"},
		{"NaN qps", func(o *Options) { o.KubeConnQPS = math.NaN() }, "kube-conn-qps"},
		{"infinite qps", func(o *Options) { o.KubeConnQPS = math.Inf(1) }, "kube-conn-qps"},
		{"small qps", func(o *Options) { o.KubeConnQPS = 9 }, "kube-conn-qps"},
		{"negative qps", func(o *Options) { o.KubeConnQPS = -1 }, "kube-conn-qps"},
		{"small burst", func(o *Options) { o.KubeConnBurst = 9 }, "kube-conn-burst"},
		{"negative burst", func(o *Options) { o.KubeConnBurst = -1 }, "kube-conn-burst"},
		{"burst equals qps", func(o *Options) { o.KubeConnBurst = 200 }, "kube-conn-burst"},
		{"no node name", func(o *Options) { o.NodeName = "" }, "node-name"},
		{"no cache root", func(o *Options) { o.CacheRoot = "" }, "cache-root"},
		{"no broker root", func(o *Options) { o.BrokerRoot = "" }, "broker-root"},
		{"no control address", func(o *Options) { o.ControlAddr = "" }, "control-addr"},
		{"valid unix control address", func(o *Options) { o.ControlAddr = "unix:///run/model-transfer/control.sock" }, ""},
		{"valid ipv6 loopback control address", func(o *Options) { o.ControlAddr = "[::1]:9250" }, ""},
		{"valid localhost control address", func(o *Options) { o.ControlAddr = "localhost:9250" }, ""},
		{"empty unix control path", func(o *Options) { o.ControlAddr = "unix://" }, "control-addr"},
		{"relative unix control path", func(o *Options) { o.ControlAddr = "unix://control.sock" }, "control-addr"},
		{"root unix control path", func(o *Options) { o.ControlAddr = "unix:///" }, "control-addr"},
		{"unix control path with query", func(o *Options) { o.ControlAddr = "unix:///run/model-transfer/control.sock?x=1" }, "control-addr"},
		{"non-loopback control address", func(o *Options) { o.ControlAddr = "10.0.0.2:9250" }, "control-addr"},
		{"wildcard control address", func(o *Options) { o.ControlAddr = "0.0.0.0:9250" }, "control-addr"},
		{"https control address", func(o *Options) { o.ControlAddr = "https://127.0.0.1:9250" }, "control-addr"},
		{"no worker address", func(o *Options) { o.WorkerAddr = "" }, "worker-addr"},
		{"valid http worker address", func(o *Options) { o.WorkerAddr = "http://127.0.0.1:9252" }, ""},
		{"valid ipv6 worker address", func(o *Options) { o.WorkerAddr = "http://[::1]:9252" }, ""},
		{"valid localhost worker address", func(o *Options) { o.WorkerAddr = "localhost:9252" }, ""},
		{"valid unix worker address", func(o *Options) { o.WorkerAddr = "unix:///run/model-transfer/worker.sock" }, ""},
		{"empty unix worker path", func(o *Options) { o.WorkerAddr = "unix://" }, "worker-addr"},
		{"relative unix worker path", func(o *Options) { o.WorkerAddr = "unix://worker.sock" }, "worker-addr"},
		{"root unix worker path", func(o *Options) { o.WorkerAddr = "unix:///" }, "worker-addr"},
		{"unix worker path with fragment", func(o *Options) { o.WorkerAddr = "unix:///run/model-transfer/worker.sock#frag" }, "worker-addr"},
		{"non-loopback http worker address", func(o *Options) { o.WorkerAddr = "http://10.0.0.2:9252" }, "worker-addr"},
		{"remote host worker address", func(o *Options) { o.WorkerAddr = "example.com:9252" }, "worker-addr"},
		{"https loopback worker address", func(o *Options) { o.WorkerAddr = "https://127.0.0.1:9252" }, "worker-addr"},
		{"worker address with path", func(o *Options) { o.WorkerAddr = "http://127.0.0.1:9252/extra" }, "worker-addr"},
		{"worker address with userinfo", func(o *Options) { o.WorkerAddr = "http://user@127.0.0.1:9252" }, "worker-addr"},
		{"worker address missing port", func(o *Options) { o.WorkerAddr = "http://127.0.0.1" }, "worker-addr"},
		{"zero physical bytes derives one at start", func(o *Options) { o.PhysicalBytes = 0 }, ""},
		{"negative physical bytes", func(o *Options) { o.PhysicalBytes = -1 }, "physical-bytes"},
		{"no generations", func(o *Options) { o.MaxGenerations = 0 }, "max-generations"},
		{"no lease ttl", func(o *Options) { o.LeaseTTL = 0 }, "lease-ttl"},
		{"no worker namespace", func(o *Options) { o.WorkerNamespace = "" }, "worker-namespace"},
		{"no TLS pair", func(o *Options) { o.SessionTLSCert, o.SessionTLSKey = "", "" }, "session-tls"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := validOptions()
			tc.mutate(opts)
			err := opts.Validate()
			if tc.err == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.err)
		})
	}
}

func TestKubeConnectionFlags(t *testing.T) {
	opts := validOptions()
	fs := pflag.NewFlagSet("model-transfer", pflag.ContinueOnError)
	opts.AddFlags(fs)
	require.NoError(t, fs.Parse([]string{
		"--kube-conn-timeout=30s", "--kube-conn-qps=100",
		"--kube-conn-burst=300", "--kube-content-type=application/json",
	}))
	assert.Equal(t, 30*time.Second, opts.KubeConnTimeout)
	assert.Equal(t, float64(100), opts.KubeConnQPS)
	assert.Equal(t, 300, opts.KubeConnBurst)
	assert.Equal(t, "application/json", opts.KubeContentType)
}

func TestMemoryLimitFlags(t *testing.T) {
	opts := validOptions()
	opts.PhysicalBytes = 0
	fs := pflag.NewFlagSet("model-transfer", pflag.ContinueOnError)
	opts.AddFlags(fs)
	require.NoError(t, fs.Parse([]string{
		"--max-memory-bytes=8589934592", "--min-memory-bytes=2147483648", "--max-sessions=32",
	}))
	assert.Equal(t, int64(8<<30), opts.PhysicalBytes,
		"--max-memory-bytes drives the same ceiling as --physical-bytes")
	assert.Equal(t, int64(2<<30), opts.MinMemoryBytes)
	assert.Equal(t, int32(32), opts.MaxSessions)
}

func TestWriteBootstrapCredentialReplacesSymlinkAtomically(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim.txt")
	require.NoError(t, os.WriteFile(victim, []byte("untouched"), 0o600))

	bootstrap := filepath.Join(dir, "bootstrap")
	require.NoError(t, os.Symlink(victim, bootstrap))

	cfg := &Config{BootstrapFile: bootstrap}
	token, err := cfg.writeBootstrapCredential()
	require.NoError(t, err)
	assert.Len(t, token, 64)

	victimData, err := os.ReadFile(victim)
	require.NoError(t, err)
	assert.Equal(t, "untouched", string(victimData), "symlink target must not be overwritten")

	fi, err := os.Lstat(bootstrap)
	require.NoError(t, err)
	assert.Zero(t, fi.Mode()&os.ModeSymlink, "bootstrap file must be a regular file after atomic rename")
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	got, err := os.ReadFile(bootstrap)
	require.NoError(t, err)
	assert.Equal(t, token, string(got))
}

func TestWorkerAndControlAddrFlagsAndComplete(t *testing.T) {
	defaults := NewOptions()
	assert.Equal(t, "127.0.0.1:9250", defaults.ControlAddr)
	assert.Equal(t, "127.0.0.1:9252", defaults.WorkerAddr)

	opts := validOptions()
	fs := pflag.NewFlagSet("model-transfer", pflag.ContinueOnError)
	opts.AddFlags(fs)
	require.NoError(t, fs.Parse([]string{
		"--control-addr=unix:///run/model-transfer/control.sock",
		"--worker-addr=unix:///run/model-transfer/worker.sock",
	}))
	assert.Equal(t, "unix:///run/model-transfer/control.sock", opts.ControlAddr)
	assert.Equal(t, "unix:///run/model-transfer/worker.sock", opts.WorkerAddr)

	for _, tc := range []struct {
		name           string
		workerAddr     string
		wantRuntimeURL string
	}{
		{name: "default tcp host:port", workerAddr: "127.0.0.1:9252", wantRuntimeURL: "http://127.0.0.1:9252/v1/runtime"},
		{name: "http scheme", workerAddr: "http://127.0.0.1:9252", wantRuntimeURL: "http://127.0.0.1:9252/v1/runtime"},
		{name: "unix socket", workerAddr: "unix:///run/model-transfer/worker.sock", wantRuntimeURL: "http://unix/v1/runtime"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := validOptions()
			o.CacheRoot, o.BrokerRoot = t.TempDir(), t.TempDir()
			o.WorkerAddr = tc.workerAddr
			cfg, err := o.complete(&rest.Config{Host: "https://127.0.0.1"})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, cfg.Close()) })
			assert.Equal(t, tc.workerAddr, cfg.WorkerAddr)
			assert.Equal(t, tc.wantRuntimeURL, cfg.runtimeURL)
			assert.NotNil(t, cfg.runtimeClient)
		})
	}
}

// TestResolveMemoryLimits pins the silent corrections: a floor below 1 GiB
// resolves up to it, a zero ceiling derives one sixteenth of the node's
// total RAM, a small ceiling rises to the floor, and a session cap below
// one resolves to the default of 64.
func TestResolveMemoryLimits(t *testing.T) {
	meminfo := filepath.Join(t.TempDir(), "meminfo")
	require.NoError(t, os.WriteFile(meminfo, []byte(
		"MemTotal:       32768 kB\n"+
			"MemFree:         1024 kB\n"+
			"MemAvailable:    2048 kB\n"+
			"Buffers:          128 kB\n",
	), 0o644))

	t.Run("zero ceiling derives one sixteenth of total RAM", func(t *testing.T) {
		o := validOptions()
		o.PhysicalBytes = 0
		o.ResolveMemoryLimits(meminfo)
		assert.Equal(t, int64(1<<30), o.PhysicalBytes,
			"32768 kB / 16 = 2 MiB, under the floor, so the floor stands")
		assert.Equal(t, int64(1<<30), o.MinMemoryBytes)
		assert.Equal(t, int32(64), o.MaxSessions)
	})

	t.Run("a real total RAM derives one sixteenth of it", func(t *testing.T) {
		large := filepath.Join(t.TempDir(), "meminfo")
		require.NoError(t, os.WriteFile(large, []byte(
			"MemTotal:      536870912 kB\n"+
				"MemAvailable: 107374182 kB\n",
		), 0o644))
		o := validOptions()
		o.PhysicalBytes = 0
		o.ResolveMemoryLimits(large)
		assert.Equal(t, int64(32<<30), o.PhysicalBytes,
			"512 GiB / 16 = 32 GiB")
	})

	t.Run("unreadable meminfo falls back to the floor", func(t *testing.T) {
		o := validOptions()
		o.PhysicalBytes = 0
		o.ResolveMemoryLimits(filepath.Join(t.TempDir(), "absent"))
		assert.Equal(t, int64(1<<30), o.PhysicalBytes)
	})

	t.Run("a ceiling under the floor rises to it", func(t *testing.T) {
		o := validOptions()
		o.PhysicalBytes = 1 << 20
		o.ResolveMemoryLimits(meminfo)
		assert.Equal(t, int64(1<<30), o.PhysicalBytes)
	})

	t.Run("a floor under 1 GiB resolves up to it", func(t *testing.T) {
		o := validOptions()
		o.PhysicalBytes = 4 << 30
		o.MinMemoryBytes = 1 << 20
		o.ResolveMemoryLimits(meminfo)
		assert.Equal(t, int64(1<<30), o.MinMemoryBytes)
		assert.Equal(t, int64(4<<30), o.PhysicalBytes)
	})

	t.Run("a session cap below one resolves to the default", func(t *testing.T) {
		o := validOptions()
		o.MaxSessions = 0
		o.ResolveMemoryLimits(meminfo)
		assert.Equal(t, int32(64), o.MaxSessions)
	})

	t.Run("configured values pass through", func(t *testing.T) {
		o := validOptions()
		o.PhysicalBytes = 16 << 30
		o.MinMemoryBytes = 2 << 30
		o.MaxSessions = 32
		o.ResolveMemoryLimits(meminfo)
		assert.Equal(t, int64(16<<30), o.PhysicalBytes)
		assert.Equal(t, int64(2<<30), o.MinMemoryBytes)
		assert.Equal(t, int32(32), o.MaxSessions)
	})
}

func TestCompleteConnectionSettings(t *testing.T) {
	for _, tc := range []struct {
		name            string
		timeout         time.Duration
		qps             float64
		burst           int
		contentType     string
		input           rest.Config
		wantTimeout     time.Duration
		wantQPS         float32
		wantBurst       int
		wantContentType string
	}{
		{name: "defaults", wantQPS: 200, wantBurst: 400},
		{name: "preserve supplied config", input: rest.Config{QPS: 50, Burst: 100, Timeout: time.Minute, ContentType: "application/json"}, wantQPS: 50, wantBurst: 100, wantTimeout: time.Minute, wantContentType: "application/json"},
		{name: "explicit overrides", timeout: 30 * time.Second, qps: 100, burst: 300, contentType: "application/json", input: rest.Config{QPS: 50, Burst: 100, Timeout: time.Minute}, wantQPS: 100, wantBurst: 300, wantTimeout: 30 * time.Second, wantContentType: "application/json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := validOptions()
			opts.CacheRoot, opts.BrokerRoot = t.TempDir(), t.TempDir()
			opts.KubeConnTimeout, opts.KubeConnQPS, opts.KubeConnBurst, opts.KubeContentType = tc.timeout, tc.qps, tc.burst, tc.contentType
			input := tc.input
			input.Host = "https://127.0.0.1"
			before := input
			cfg, err := opts.complete(&input)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, cfg.Close()) })
			assert.Equal(t, before, input)
			assert.Equal(t, tc.wantTimeout, cfg.RestConfig.Timeout)
			assert.Equal(t, tc.wantQPS, cfg.RestConfig.QPS)
			assert.Equal(t, tc.wantBurst, cfg.RestConfig.Burst)
			assert.Equal(t, tc.wantContentType, cfg.RestConfig.ContentType)
		})
	}
}

func TestDefaultWorkerNamespaceRequiresConfiguration(t *testing.T) {
	assert.Empty(t, NewOptions().WorkerNamespace)
}

func TestCompleteOpensStoreAndBroker(t *testing.T) {
	opts := validOptions()
	opts.CacheRoot = t.TempDir()
	opts.BrokerRoot = t.TempDir()
	opts.PhysicalBytes = 1 << 30
	opts.LeaseTTL = time.Minute

	staging := filepath.Join(opts.BrokerRoot, "manifest-staging")
	require.NoError(t, os.MkdirAll(staging, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(staging, "orphan"), []byte("page"), 0o600))
	unowned := filepath.Join(opts.BrokerRoot, "unrelated")
	require.NoError(t, os.WriteFile(unowned, []byte("keep"), 0o600))
	restCfg := &rest.Config{Host: "https://127.0.0.1"}
	cfg, err := opts.complete(restCfg)
	require.NoError(t, err)
	require.NotNil(t, cfg.Store)
	require.NotNil(t, cfg.Broker)
	require.NotNil(t, cfg.Authorizer)
	require.NotNil(t, cfg.Client)
	assert.Equal(t, staging, cfg.manifestPageRoot)
	assert.NoDirExists(t, staging)
	assert.FileExists(t, unowned)
	assert.Equal(t, "node-1", cfg.NodeName)
	assert.Equal(t, "ascend", cfg.VendorScope)
	assert.Zero(t, restCfg.QPS, "caller rest.Config must not be mutated in place")
	assert.Equal(t, float32(defaultKubeConnQPS), cfg.RestConfig.QPS)
	assert.Equal(t, defaultKubeConnBurst, cfg.RestConfig.Burst)
	t.Cleanup(func() { _ = cfg.Close() })
}

func TestCompleteReinitializesVirginLedgerOnNodeChange(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(t *testing.T, brokerRoot string)
		wantErr bool
	}{
		{
			name: "virgin ledger re-initializes cleanly under new node name",
		},
		{
			name: "non-virgin ledger with issued counter fails closed",
			mutate: func(t *testing.T, brokerRoot string) {
				require.NoError(t, os.WriteFile(filepath.Join(brokerRoot, "next-generation"), []byte("1\n"), 0o600))
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cacheRoot, brokerRoot := t.TempDir(), t.TempDir()
			restCfg := &rest.Config{Host: "https://127.0.0.1"}

			opts1 := validOptions()
			opts1.CacheRoot, opts1.BrokerRoot = cacheRoot, brokerRoot
			opts1.NodeName = "node-1"
			cfg1, err := opts1.complete(restCfg)
			require.NoError(t, err)
			require.NoError(t, cfg1.Close())

			id1Raw, err := os.ReadFile(filepath.Join(brokerRoot, "identity"))
			require.NoError(t, err)
			id1 := strings.TrimSpace(string(id1Raw))

			if tc.mutate != nil {
				tc.mutate(t, brokerRoot)
			}

			opts2 := validOptions()
			opts2.CacheRoot, opts2.BrokerRoot = cacheRoot, brokerRoot
			opts2.NodeName = "node-2"
			cfg2, err := opts2.complete(restCfg)
			if tc.wantErr {
				require.ErrorIs(t, err, broker.ErrReservationUnavailable)
				require.ErrorContains(t, err, "initialize authority inventory")
				return
			}
			require.NoError(t, err)
			require.NoError(t, cfg2.Close())

			id2Raw, err := os.ReadFile(filepath.Join(brokerRoot, "identity"))
			require.NoError(t, err)
			id2 := strings.TrimSpace(string(id2Raw))
			assert.NotEqual(t, id1, id2)

			// A third start on node-2 keeps the rotated identity.
			cfg3, err := opts2.complete(restCfg)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, cfg3.Close()) })
			id3Raw, err := os.ReadFile(filepath.Join(brokerRoot, "identity"))
			require.NoError(t, err)
			assert.Equal(t, id2, strings.TrimSpace(string(id3Raw)))
		})
	}
}

// TestLiveWorkersReadsAcrossNamespaces exercises the listing helper; production supplies
// the operator namespace and records workers by Pod UID.
func TestLiveWorkersReadsAcrossNamespaces(t *testing.T) {
	pod := func(ns, name, node string, phase core.PodPhase, component string) *core.Pod {
		labels := map[string]string{}
		if component != "" {
			labels["app.kubernetes.io/component"] = component
		}

		return &core.Pod{
			ObjectMeta: meta.ObjectMeta{Namespace: ns, Name: name, UID: types.UID(name), Labels: labels},
			Spec:       core.PodSpec{NodeName: node},
			Status:     core.PodStatus{Phase: phase},
		}
	}
	cli := kubefake.NewSimpleClientset(
		pod("team-a", "warm-node1-source", "node-1", core.PodRunning, SourceWorkerComponent),
		pod("team-b", "warm-node2-source", "node-2", core.PodRunning, SourceWorkerComponent),
		pod("team-a", "warm-node3-source", "node-1", core.PodFailed, SourceWorkerComponent),
		pod("team-a", "someone-else", "node-1", core.PodRunning, "something-else"),
	)
	cfg := &Config{NodeName: "node-1", Client: cli, WorkerLabel: SourceWorkerLabel}

	live, err := cfg.LiveWorkers(context.Background())
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{
		"warm-node1-source": true,
		"warm-node3-source": false,
	}, live, "this node's workers read from both namespaces, a failed one reads dead, and another node's worker and another component's Pod are invisible")

	narrowed := &Config{NodeName: "", Client: cli, WorkerLabel: SourceWorkerLabel}
	live, err = narrowed.LiveWorkers(context.Background())
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{
		"warm-node1-source": true,
		"warm-node2-source": true,
		"warm-node3-source": false,
	}, live, "an unset node reads every node's workers")

	namespaced := &Config{NodeName: "", Client: cli, WorkerNamespace: "team-a", WorkerLabel: SourceWorkerLabel}
	live, err = namespaced.LiveWorkers(context.Background())
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"warm-node1-source": true, "warm-node3-source": false}, live,
		"a non-empty namespace narrows the read to that namespace")
}
