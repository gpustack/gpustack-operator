// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0.

package openapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	openspec3 "k8s.io/kube-openapi/pkg/spec3"
	openvalidatespec "k8s.io/kube-openapi/pkg/validation/spec"

	"gpustack.ai/gpustack/pkg/utils/json"
)

func newTestOpenAPISpec(path, schemaName string) *openspec3.OpenAPI {
	return &openspec3.OpenAPI{
		Version: "3.0.0",
		Info: &openvalidatespec.Info{
			InfoProps: openvalidatespec.InfoProps{
				Title:   "test",
				Version: "v1",
			},
		},
		Paths: &openspec3.Paths{
			Paths: map[string]*openspec3.Path{
				path: {
					PathProps: openspec3.PathProps{
						Get: &openspec3.Operation{
							OperationProps: openspec3.OperationProps{
								Description: "get resource",
							},
						},
					},
				},
			},
		},
		Components: &openspec3.Components{
			Schemas: map[string]*openvalidatespec.Schema{
				schemaName: {
					SchemaProps: openvalidatespec.SchemaProps{
						Type: []string{"object"},
					},
				},
			},
		},
	}
}

func newTestSourceHandler(t *testing.T, docs map[string]*openspec3.OpenAPI, calls *atomic.Int32) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls != nil {
			calls.Add(1)
		}
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "application/json", r.Header.Get("Accept"))

		doc, ok := docs[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		bs, err := json.Marshal(doc)
		require.NoError(t, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bs)
	})
}

func TestRouteWithSourceAccessAndMerge(t *testing.T) {
	gvs := []meta.GroupVersion{
		{Group: "worker.gpustack.ai", Version: "v1"},
		{Group: "gpustack.ai", Version: "v1"},
	}
	docs := map[string]*openspec3.OpenAPI{
		"/openapi/v3/apis/worker.gpustack.ai/v1": newTestOpenAPISpec("/apis/worker.gpustack.ai/v1/nodes", "worker.Node"),
		"/openapi/v3/apis/gpustack.ai/v1":        newTestOpenAPISpec("/apis/gpustack.ai/v1/models", "gpustack.Model"),
	}

	tests := []struct {
		name       string
		remoteAddr string
		host       string
		wantStatus int
		wantSource bool
	}{
		{
			name:       "ipv4 loopback with port succeeds",
			remoteAddr: "127.0.0.1:54321",
			host:       "127.0.0.1:8443",
			wantStatus: http.StatusOK,
			wantSource: true,
		},
		{
			name:       "localhost with port succeeds",
			remoteAddr: "127.0.0.1:54321",
			host:       "localhost:8443",
			wantStatus: http.StatusOK,
			wantSource: true,
		},
		{
			name:       "ipv6 loopback with port succeeds",
			remoteAddr: "[::1]:54321",
			host:       "[::1]:8443",
			wantStatus: http.StatusOK,
			wantSource: true,
		},
		{
			name:       "remote peer rejected even with spoofed loopback host",
			remoteAddr: "10.244.0.15:54321",
			host:       "127.0.0.1",
			wantStatus: http.StatusNotFound,
			wantSource: false,
		},
		{
			name:       "remote peer rejected with spoofed localhost host",
			remoteAddr: "10.244.0.15:54321",
			host:       "localhost:8443",
			wantStatus: http.StatusNotFound,
			wantSource: false,
		},
		{
			name:       "loopback peer with non-loopback host rejected",
			remoteAddr: "127.0.0.1:54321",
			host:       "evil.example:8443",
			wantStatus: http.StatusNotFound,
			wantSource: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			source := newTestSourceHandler(t, docs, &calls)
			extenderCalled := false
			ext := func(spec *openspec3.OpenAPI) *openspec3.OpenAPI {
				extenderCalled = true
				spec.Info.Title = "extended"
				return spec
			}

			router := mux.NewRouter()
			RouteWithSource(gvs, router.PathPrefix("/openapi").Methods(http.MethodGet), source, ext)

			req := httptest.NewRequest(http.MethodGet, "/openapi", nil)
			req.RemoteAddr = tt.remoteAddr
			req.Host = tt.host
			rec := httptest.NewRecorder()

			router.ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			if !tt.wantSource {
				assert.Zero(t, calls.Load())
				assert.False(t, extenderCalled)
				return
			}

			assert.Equal(t, int32(2), calls.Load())
			assert.True(t, extenderCalled)
			assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

			var merged openspec3.OpenAPI
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &merged))
			require.NotNil(t, merged.Info)
			assert.Equal(t, "extended", merged.Info.Title)
			assert.Equal(t, "Restful APIs to access GPUStack.", merged.Info.Description)
			require.NotNil(t, merged.Paths)
			assert.Contains(t, merged.Paths.Paths, "/apis/worker.gpustack.ai/v1/nodes")
			assert.Contains(t, merged.Paths.Paths, "/apis/gpustack.ai/v1/models")
			require.NotNil(t, merged.Components)
			assert.Contains(t, merged.Components.Schemas, "worker.Node")
			assert.Contains(t, merged.Components.Schemas, "gpustack.Model")
			assert.Contains(t, merged.Components.SecuritySchemes, "BearerAuth")

			// Subsequent loopback request is served from cache without calling source again.
			rec2 := httptest.NewRecorder()
			router.ServeHTTP(rec2, req)
			assert.Equal(t, http.StatusOK, rec2.Code)
			assert.Equal(t, int32(2), calls.Load())
		})
	}
}

func TestRouteWithSourceNilSourceFailsClosedWithoutDialingHost(t *testing.T) {
	var outboundHits atomic.Int32
	trapSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outboundHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer trapSrv.Close()

	gvs := []meta.GroupVersion{{Group: "worker.gpustack.ai", Version: "v1"}}
	trapHost := trapSrv.Listener.Addr().String()

	router := mux.NewRouter()
	RouteWithSource(gvs, router.PathPrefix("/openapi").Methods(http.MethodGet), nil)

	for range 2 {
		req := httptest.NewRequest(http.MethodGet, "/openapi", nil)
		req.RemoteAddr = "127.0.0.1:54321"
		req.Host = trapHost
		rec := httptest.NewRecorder()

		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	}
	assert.Zero(t, outboundHits.Load())
}

func TestRouteWithSourceErrorsDoNotPoisonCache(t *testing.T) {
	gvs := []meta.GroupVersion{{Group: "worker.gpustack.ai", Version: "v1"}}
	validDoc := newTestOpenAPISpec("/apis/worker.gpustack.ai/v1/nodes", "worker.Node")
	validBytes, err := json.Marshal(validDoc)
	require.NoError(t, err)

	tests := []struct {
		name          string
		firstStatus   int
		firstBody     string
		wantFirstCode int
	}{
		{
			name:          "upstream non-200 does not poison cache",
			firstStatus:   http.StatusBadGateway,
			firstBody:     "upstream error",
			wantFirstCode: http.StatusInternalServerError,
		},
		{
			name:          "invalid json body does not poison cache",
			firstStatus:   http.StatusOK,
			firstBody:     "{not-json",
			wantFirstCode: http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var attempt atomic.Int32
			source := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if attempt.Add(1) == 1 {
					w.WriteHeader(tt.firstStatus)
					_, _ = fmt.Fprint(w, tt.firstBody)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(validBytes)
			})

			router := mux.NewRouter()
			RouteWithSource(gvs, router.PathPrefix("/openapi").Methods(http.MethodGet), source)

			req := httptest.NewRequest(http.MethodGet, "/openapi", nil)
			req.RemoteAddr = "127.0.0.1:54321"
			req.Host = "127.0.0.1:8443"

			rec1 := httptest.NewRecorder()
			router.ServeHTTP(rec1, req)
			assert.Equal(t, tt.wantFirstCode, rec1.Code)
			if tt.firstStatus != http.StatusOK {
				assert.Contains(t, rec1.Body.String(), tt.firstBody)
			}

			rec2 := httptest.NewRecorder()
			router.ServeHTTP(rec2, req)
			assert.Equal(t, http.StatusOK, rec2.Code)
			assert.Equal(t, int32(2), attempt.Load())

			var got openspec3.OpenAPI
			require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &got))
			require.NotNil(t, got.Paths)
			assert.Contains(t, got.Paths.Paths, "/apis/worker.gpustack.ai/v1/nodes")

			// Third request uses cached result.
			rec3 := httptest.NewRecorder()
			router.ServeHTTP(rec3, req)
			assert.Equal(t, http.StatusOK, rec3.Code)
			assert.Equal(t, int32(2), attempt.Load())
		})
	}
}

func TestRouteWithSourceHandlesEmptyGVsAndPartialDocs(t *testing.T) {
	t.Run("empty group versions returns decorated spec", func(t *testing.T) {
		source := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Fatalf("unexpected source call for %s", r.URL.Path)
		})
		router := mux.NewRouter()
		RouteWithSource(nil, router.PathPrefix("/openapi").Methods(http.MethodGet), source)

		req := httptest.NewRequest(http.MethodGet, "/openapi", nil)
		req.RemoteAddr = "127.0.0.1:54321"
		req.Host = "localhost:8443"
		rec := httptest.NewRecorder()

		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)

		var got openspec3.OpenAPI
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.NotNil(t, got.Info)
		assert.Equal(t, "Restful APIs to access GPUStack.", got.Info.Description)
	})

	t.Run("merge into spec with nil paths and components", func(t *testing.T) {
		gvs := []meta.GroupVersion{
			{Group: "empty.gpustack.ai", Version: "v1"},
			{Group: "worker.gpustack.ai", Version: "v1"},
		}
		docs := map[string]*openspec3.OpenAPI{
			"/openapi/v3/apis/empty.gpustack.ai/v1":  {Version: "3.0.0"},
			"/openapi/v3/apis/worker.gpustack.ai/v1": newTestOpenAPISpec("/apis/worker.gpustack.ai/v1/nodes", "worker.Node"),
		}
		source := newTestSourceHandler(t, docs, nil)
		router := mux.NewRouter()
		RouteWithSource(gvs, router.PathPrefix("/openapi").Methods(http.MethodGet), source)

		req := httptest.NewRequest(http.MethodGet, "/openapi", nil)
		req.RemoteAddr = "127.0.0.1:54321"
		req.Host = "127.0.0.1:8443"
		rec := httptest.NewRecorder()

		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)

		var got openspec3.OpenAPI
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.NotNil(t, got.Paths)
		assert.Contains(t, got.Paths.Paths, "/apis/worker.gpustack.ai/v1/nodes")
		require.NotNil(t, got.Components)
		assert.Contains(t, got.Components.Schemas, "worker.Node")
	})
}
