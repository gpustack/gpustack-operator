// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0.

package extensionroute

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	openspec3 "k8s.io/kube-openapi/pkg/spec3"

	"gpustack.ai/gpustack/pkg/utils/json"
)

func TestRouteWithSource(t *testing.T) {
	gvs := []meta.GroupVersion{{Group: "worker.gpustack.ai", Version: "v1"}}
	source := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/openapi/v3/apis/worker.gpustack.ai/v1" {
			http.NotFound(w, r)
			return
		}
		bs, err := json.Marshal(&openspec3.OpenAPI{Version: "3.0.0"})
		require.NoError(t, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bs)
	})

	router := mux.NewRouter()
	RouteWithSource(gvs, router, source)

	tests := []struct {
		name         string
		path         string
		remoteAddr   string
		host         string
		wantStatus   int
		wantLocation string
	}{
		{
			name:         "loopback ipv4 swagger redirect succeeds",
			path:         "/swagger",
			remoteAddr:   "127.0.0.1:54321",
			host:         "127.0.0.1:8443",
			wantStatus:   http.StatusMovedPermanently,
			wantLocation: "/swagger/",
		},
		{
			name:       "loopback localhost swagger index succeeds",
			path:       "/swagger/",
			remoteAddr: "127.0.0.1:54321",
			host:       "localhost:8443",
			wantStatus: http.StatusOK,
		},
		{
			name:       "loopback ipv6 openapi succeeds",
			path:       "/openapi",
			remoteAddr: "[::1]:54321",
			host:       "[::1]:8443",
			wantStatus: http.StatusOK,
		},
		{
			name:       "remote peer rejected on /openapi even with forged host",
			path:       "/openapi",
			remoteAddr: "10.244.0.15:54321",
			host:       "127.0.0.1",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "remote peer rejected on /swagger even with forged host",
			path:       "/swagger",
			remoteAddr: "10.244.0.15:54321",
			host:       "127.0.0.1",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "remote peer rejected on /swagger/ even with forged host",
			path:       "/swagger/",
			remoteAddr: "10.244.0.15:54321",
			host:       "127.0.0.1",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "remote peer rejected on /swagger/ui asset even with forged host",
			path:       "/swagger/ui/swagger-ui.css",
			remoteAddr: "10.244.0.15:54321",
			host:       "localhost:8443",
			wantStatus: http.StatusNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tt.path, nil)
			req.RemoteAddr = tt.remoteAddr
			req.Host = tt.host
			rec := httptest.NewRecorder()

			router.ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			if tt.wantLocation != "" {
				assert.Equal(t, tt.wantLocation, rec.Header().Get("Location"))
			}
		})
	}
}

func TestRouteWithSourceFailsClosedWithoutSource(t *testing.T) {
	router := mux.NewRouter()
	RouteWithSource([]meta.GroupVersion{{Group: "worker.gpustack.ai", Version: "v1"}}, router, nil)

	req := httptest.NewRequest(http.MethodGet, "/openapi", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Host = "127.0.0.1:8443"
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}
