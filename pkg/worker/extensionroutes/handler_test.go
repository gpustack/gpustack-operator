package extensionroutes

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/utils/json"
)

func TestIndexInProcessOpenAPIAndLoopbackGuard(t *testing.T) {
	var seenPaths []string
	source := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths = append(seenPaths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/openapi/v3/apis/worker.gpustack.ai/v1":
			_, _ = w.Write([]byte(`{"openapi":"3.0.0","info":{"title":"worker","version":"v1"},"paths":{"/apis/worker.gpustack.ai/v1/":{"get":{}},"/apis/worker.gpustack.ai/v1/instances":{"get":{}}}}`))
		case "/openapi/v3/apis/gpustack.ai/v1":
			_, _ = w.Write([]byte(`{"openapi":"3.0.0","info":{"title":"gpustack","version":"v1"},"paths":{"/apis/gpustack.ai/v1/":{"get":{}},"/apis/gpustack.ai/v1/settings":{"get":{}}}}`))
		default:
			http.NotFound(w, r)
		}
	})

	handler := Index(source)

	cases := []struct {
		name       string
		path       string
		remoteAddr string
		host       string
		wantStatus int
		checkBody  func(t *testing.T, body []byte)
	}{
		{
			name:       "remote openapi rejected even with spoofed loopback host",
			path:       "/openapi",
			remoteAddr: "10.244.0.9:45678",
			host:       "127.0.0.1:31443",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "remote swagger redirect rejected",
			path:       "/swagger",
			remoteAddr: "10.244.0.9:45678",
			host:       "127.0.0.1",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "remote swagger ui rejected",
			path:       "/swagger/",
			remoteAddr: "10.244.0.9:45678",
			host:       "localhost:31443",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "loopback swagger redirects to trailing slash",
			path:       "/swagger",
			remoteAddr: "127.0.0.1:54321",
			host:       "127.0.0.1:31443",
			wantStatus: http.StatusMovedPermanently,
		},
		{
			name:       "loopback swagger ui served",
			path:       "/swagger/",
			remoteAddr: "127.0.0.1:54321",
			host:       "localhost:31443",
			wantStatus: http.StatusOK,
		},
		{
			name:       "loopback openapi merges group versions in-process",
			path:       "/openapi",
			remoteAddr: "127.0.0.1:54321",
			host:       "localhost:31443",
			wantStatus: http.StatusOK,
			checkBody: func(t *testing.T, body []byte) {
				t.Helper()
				var doc map[string]any
				require.NoError(t, json.Unmarshal(body, &doc))
				paths, ok := doc["paths"].(map[string]any)
				require.True(t, ok)
				assert.Contains(t, paths, "/apis/worker.gpustack.ai/v1/instances")
				assert.Contains(t, paths, "/apis/gpustack.ai/v1/settings")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "https://"+tc.host+tc.path, nil)
			req.RemoteAddr = tc.remoteAddr
			req.Host = tc.host

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			assert.Equal(t, tc.wantStatus, rec.Code)
			if tc.checkBody != nil {
				tc.checkBody(t, rec.Body.Bytes())
			}
		})
	}

	assert.ElementsMatch(t, []string{
		"/openapi/v3/apis/worker.gpustack.ai/v1",
		"/openapi/v3/apis/gpustack.ai/v1",
	}, seenPaths)
}

func TestIndexNilSourceFailsClosed(t *testing.T) {
	handler := Index(nil)

	req := httptest.NewRequest(http.MethodGet, "https://127.0.0.1:31443/openapi", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Host = "127.0.0.1:31443"

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}
