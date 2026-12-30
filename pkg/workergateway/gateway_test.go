package workergateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/webserver"
	"gpustack.ai/gpustack/pkg/workergateway/manager"
)

func TestWrapMetricsHandler(t *testing.T) {
	tests := []struct {
		name       string
		unixSocket bool
		remoteAddr string
		host       string
		wantStatus int
		wantCalled bool
	}{
		{
			name:       "unix socket allows local request with localhost host",
			unixSocket: true,
			remoteAddr: "@",
			host:       "localhost",
			wantStatus: http.StatusOK,
			wantCalled: true,
		},
		{
			name:       "unix socket allows request with custom host",
			unixSocket: true,
			remoteAddr: "@",
			host:       "worker-gateway",
			wantStatus: http.StatusOK,
			wantCalled: true,
		},
		{
			name:       "tcp allows ipv4 loopback with port",
			unixSocket: false,
			remoteAddr: "127.0.0.1:54321",
			host:       "127.0.0.1:8080",
			wantStatus: http.StatusOK,
			wantCalled: true,
		},
		{
			name:       "tcp allows ipv4 loopback with localhost and port",
			unixSocket: false,
			remoteAddr: "127.0.0.1:54321",
			host:       "localhost:8080",
			wantStatus: http.StatusOK,
			wantCalled: true,
		},
		{
			name:       "tcp allows ipv6 loopback with port",
			unixSocket: false,
			remoteAddr: "[::1]:54321",
			host:       "[::1]:8080",
			wantStatus: http.StatusOK,
			wantCalled: true,
		},
		{
			name:       "tcp rejects remote peer",
			unixSocket: false,
			remoteAddr: "10.244.0.15:54321",
			host:       "10.244.0.15:8080",
			wantStatus: http.StatusNotFound,
			wantCalled: false,
		},
		{
			name:       "tcp rejects remote peer with spoofed loopback host",
			unixSocket: false,
			remoteAddr: "10.244.0.15:54321",
			host:       "127.0.0.1:8080",
			wantStatus: http.StatusNotFound,
			wantCalled: false,
		},
		{
			name:       "tcp rejects loopback peer with non-loopback host",
			unixSocket: false,
			remoteAddr: "127.0.0.1:54321",
			host:       "example.com",
			wantStatus: http.StatusNotFound,
			wantCalled: false,
		},
		{
			name:       "tcp rejects non-tcp remote address",
			unixSocket: false,
			remoteAddr: "@",
			host:       "localhost",
			wantStatus: http.StatusNotFound,
			wantCalled: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			called := false
			inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusOK)
			})

			handler := wrapMetricsHandler(inner, tt.unixSocket)
			req := httptest.NewRequest(http.MethodGet, "http://example.com/metrics", nil)
			req.RemoteAddr = tt.remoteAddr
			req.Host = tt.host
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantCalled, called)
		})
	}
}

type stubAddr string

func (a stubAddr) Network() string { return string(a) }
func (a stubAddr) String() string  { return string(a) }

type stubListener struct {
	addr net.Addr
}

func (l *stubListener) Accept() (net.Conn, error) { return nil, io.EOF }
func (l *stubListener) Close() error              { return nil }
func (l *stubListener) Addr() net.Addr            { return l.addr }

func tempUnixSocketPath(t *testing.T) string {
	t.Helper()

	dir, err := os.MkdirTemp("", "wg-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	return filepath.Join(dir, "s.sock")
}

func TestIsUnixListener(t *testing.T) {
	unixPath := tempUnixSocketPath(t)
	unixLis, err := net.Listen("unix", unixPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unixLis.Close() })

	tcpLis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = tcpLis.Close() })

	tests := []struct {
		name string
		lis  net.Listener
		want bool
	}{
		{
			name: "nil listener",
			lis:  nil,
			want: false,
		},
		{
			name: "listener with nil addr",
			lis:  &stubListener{addr: nil},
			want: false,
		},
		{
			name: "real unix listener",
			lis:  unixLis,
			want: true,
		},
		{
			name: "real tcp listener",
			lis:  tcpLis,
			want: false,
		},
		{
			name: "unixpacket network addr",
			lis:  &stubListener{addr: stubAddr("unixpacket")},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isUnixListener(tt.lis))
		})
	}
}

func startTestWorkerGateway(t *testing.T, lis net.Listener) *WorkerGateway {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	cfg := &Config{
		ManagerConfig: &manager.Config{},
		ServerConfig: &webserver.Config{
			Listener: lis,
		},
	}
	wg, err := cfg.Apply(ctx)
	require.NoError(t, err)

	errCh := make(chan error, 1)
	go func() {
		errCh <- wg.Start(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errCh:
			if err != nil && !errors.Is(err, context.Canceled) {
				assert.NoError(t, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("worker gateway did not stop in time")
		}
	})

	return wg
}

func TestWorkerGatewayMetricsEndpoint_UnixSocket(t *testing.T) {
	sockPath := tempUnixSocketPath(t)
	lis, err := net.Listen("unix", sockPath)
	require.NoError(t, err)

	wg := startTestWorkerGateway(t, lis)
	require.True(t, wg.UnixSocket)

	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
	t.Cleanup(client.CloseIdleConnections)

	tests := []struct {
		name string
		host string
	}{
		{name: "localhost host", host: "localhost"},
		{name: "arbitrary host over unix socket", host: "worker-gateway"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, "http://unix/metrics", nil)
			require.NoError(t, err)
			req.Host = tt.host

			resp, err := client.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, http.StatusOK, resp.StatusCode)
		})
	}
}

func TestWorkerGatewayMetricsEndpoint_TCP(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	wg := startTestWorkerGateway(t, lis)
	require.False(t, wg.UnixSocket)

	host, port, err := wg.Server.HostPort()
	require.NoError(t, err)
	addr := net.JoinHostPort(host, fmt.Sprintf("%d", port))

	client := &http.Client{
		Timeout: 5 * time.Second,
	}
	t.Cleanup(client.CloseIdleConnections)

	tests := []struct {
		name       string
		host       string
		wantStatus int
	}{
		{
			name:       "ipv4 loopback host with port allowed",
			host:       addr,
			wantStatus: http.StatusOK,
		},
		{
			name:       "localhost with port allowed",
			host:       fmt.Sprintf("localhost:%d", port),
			wantStatus: http.StatusOK,
		},
		{
			name:       "non-loopback host rejected",
			host:       "example.com",
			wantStatus: http.StatusNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/metrics", nil)
			require.NoError(t, err)
			req.Host = tt.host

			resp, err := client.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, tt.wantStatus, resp.StatusCode)
		})
	}
}

func TestWorkerGatewayMetricsEndpoint_TCPIPv6(t *testing.T) {
	lis, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("ipv6 loopback unavailable: %v", err)
	}

	wg := startTestWorkerGateway(t, lis)
	require.False(t, wg.UnixSocket)

	host, port, err := wg.Server.HostPort()
	require.NoError(t, err)
	addr := net.JoinHostPort(host, fmt.Sprintf("%d", port))

	client := &http.Client{
		Timeout: 5 * time.Second,
	}
	t.Cleanup(client.CloseIdleConnections)

	tests := []struct {
		name       string
		host       string
		wantStatus int
	}{
		{
			name:       "ipv6 loopback host with port allowed",
			host:       addr,
			wantStatus: http.StatusOK,
		},
		{
			name:       "localhost with port allowed over ipv6",
			host:       fmt.Sprintf("localhost:%d", port),
			wantStatus: http.StatusOK,
		},
		{
			name:       "non-loopback host rejected over ipv6",
			host:       "example.com",
			wantStatus: http.StatusNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/metrics", nil)
			require.NoError(t, err)
			req.Host = tt.host

			resp, err := client.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, tt.wantStatus, resp.StatusCode)
		})
	}
}
