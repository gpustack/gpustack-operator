// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0.

package swagger

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
)

func TestRoute(t *testing.T) {
	router := mux.NewRouter()
	Route(router.PathPrefix("/swagger").Methods(http.MethodGet))

	tests := []struct {
		name         string
		path         string
		remoteAddr   string
		host         string
		wantStatus   int
		wantContains string
	}{
		{
			name:         "loopback ipv4 with port serves swagger index",
			path:         "/swagger/",
			remoteAddr:   "127.0.0.1:54321",
			host:         "127.0.0.1:8443",
			wantStatus:   http.StatusOK,
			wantContains: "SwaggerUIBundle",
		},
		{
			name:         "loopback localhost with port serves index.html",
			path:         "/swagger/index.html",
			remoteAddr:   "127.0.0.1:54321",
			host:         "localhost:8443",
			wantStatus:   http.StatusOK,
			wantContains: "SwaggerUIBundle",
		},
		{
			name:       "loopback ipv6 with port serves static ui asset",
			path:       "/swagger/ui/swagger-ui.css",
			remoteAddr: "[::1]:54321",
			host:       "[::1]:8443",
			wantStatus: http.StatusOK,
		},
		{
			name:       "remote peer rejected on swagger index with spoofed host",
			path:       "/swagger/",
			remoteAddr: "10.244.0.15:54321",
			host:       "127.0.0.1",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "remote peer rejected on swagger asset with spoofed localhost",
			path:       "/swagger/ui/swagger-ui.css",
			remoteAddr: "10.244.0.15:54321",
			host:       "localhost:8443",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "loopback peer rejected with non-loopback host",
			path:       "/swagger/",
			remoteAddr: "127.0.0.1:54321",
			host:       "evil.example:8443",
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
			if tt.wantContains != "" {
				assert.Contains(t, rec.Body.String(), tt.wantContains)
			}
		})
	}
}
