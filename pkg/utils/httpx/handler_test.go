// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0.

package httpx

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLoopbackAccessHandlerFunc(t *testing.T) {
	tests := []struct {
		name       string
		remoteAddr string
		host       string
		wantStatus int
		wantCalled bool
	}{
		{
			name:       "ipv4 loopback peer with port and ipv4 host with port",
			remoteAddr: "127.0.0.1:54321",
			host:       "127.0.0.1:8443",
			wantStatus: http.StatusOK,
			wantCalled: true,
		},
		{
			name:       "ipv4 loopback peer without port and ipv4 host without port",
			remoteAddr: "127.0.0.1",
			host:       "127.0.0.1",
			wantStatus: http.StatusOK,
			wantCalled: true,
		},
		{
			name:       "ipv4 non-default loopback range peer with localhost host",
			remoteAddr: "127.0.0.2:54321",
			host:       "localhost:8443",
			wantStatus: http.StatusOK,
			wantCalled: true,
		},
		{
			name:       "ipv4 loopback peer with localhost and port",
			remoteAddr: "127.0.0.1:54321",
			host:       "localhost:8443",
			wantStatus: http.StatusOK,
			wantCalled: true,
		},
		{
			name:       "ipv4 loopback peer with uppercase localhost and port",
			remoteAddr: "127.0.0.1:54321",
			host:       "LOCALHOST:8443",
			wantStatus: http.StatusOK,
			wantCalled: true,
		},
		{
			name:       "ipv4 loopback peer with bare localhost",
			remoteAddr: "127.0.0.1:54321",
			host:       "localhost",
			wantStatus: http.StatusOK,
			wantCalled: true,
		},
		{
			name:       "ipv6 loopback peer with port and bracketed ipv6 host with port",
			remoteAddr: "[::1]:54321",
			host:       "[::1]:8443",
			wantStatus: http.StatusOK,
			wantCalled: true,
		},
		{
			name:       "ipv6 loopback peer with port and bracketed ipv6 host without port",
			remoteAddr: "[::1]:54321",
			host:       "[::1]",
			wantStatus: http.StatusOK,
			wantCalled: true,
		},
		{
			name:       "ipv6 loopback peer without port and bare ipv6 host",
			remoteAddr: "::1",
			host:       "::1",
			wantStatus: http.StatusOK,
			wantCalled: true,
		},
		{
			name:       "ipv6 loopback peer with brackets without port and localhost host",
			remoteAddr: "[::1]",
			host:       "localhost:8443",
			wantStatus: http.StatusOK,
			wantCalled: true,
		},
		{
			name:       "remote ipv4 peer with spoofed ipv4 loopback host",
			remoteAddr: "10.244.0.15:54321",
			host:       "127.0.0.1",
			wantStatus: http.StatusNotFound,
			wantCalled: false,
		},
		{
			name:       "remote ipv4 peer with spoofed localhost host and port",
			remoteAddr: "192.0.2.10:54321",
			host:       "localhost:8443",
			wantStatus: http.StatusNotFound,
			wantCalled: false,
		},
		{
			name:       "remote ipv6 peer with spoofed ipv6 loopback host",
			remoteAddr: "[2001:db8::1]:54321",
			host:       "[::1]:8443",
			wantStatus: http.StatusNotFound,
			wantCalled: false,
		},
		{
			name:       "loopback peer with non-loopback host",
			remoteAddr: "127.0.0.1:54321",
			host:       "evil.example",
			wantStatus: http.StatusNotFound,
			wantCalled: false,
		},
		{
			name:       "loopback peer with non-loopback host and port",
			remoteAddr: "127.0.0.1:54321",
			host:       "evil.example:8443",
			wantStatus: http.StatusNotFound,
			wantCalled: false,
		},
		{
			name:       "loopback peer with empty host",
			remoteAddr: "127.0.0.1:54321",
			host:       "",
			wantStatus: http.StatusNotFound,
			wantCalled: false,
		},
		{
			name:       "loopback peer with invalid host port",
			remoteAddr: "127.0.0.1:54321",
			host:       "localhost:badport",
			wantStatus: http.StatusNotFound,
			wantCalled: false,
		},
		{
			name:       "loopback peer with bracketed non-ipv6 host",
			remoteAddr: "127.0.0.1:54321",
			host:       "[localhost]:8443",
			wantStatus: http.StatusNotFound,
			wantCalled: false,
		},
		{
			name:       "empty remote address",
			remoteAddr: "",
			host:       "127.0.0.1:8443",
			wantStatus: http.StatusNotFound,
			wantCalled: false,
		},
		{
			name:       "malformed remote address",
			remoteAddr: "not-an-ip:54321",
			host:       "127.0.0.1:8443",
			wantStatus: http.StatusNotFound,
			wantCalled: false,
		},
		{
			name:       "unix socket remote address",
			remoteAddr: "@",
			host:       "localhost",
			wantStatus: http.StatusNotFound,
			wantCalled: false,
		},
		{
			name:       "remote address with invalid port",
			remoteAddr: "127.0.0.1:badport",
			host:       "127.0.0.1:8443",
			wantStatus: http.StatusNotFound,
			wantCalled: false,
		},
		{
			name:       "remote address with bracketed non-ipv6",
			remoteAddr: "[127.0.0.1]:54321",
			host:       "127.0.0.1:8443",
			wantStatus: http.StatusNotFound,
			wantCalled: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			called := false
			handler := LoopbackAccessHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				w.WriteHeader(http.StatusOK)
			})

			req := httptest.NewRequest(http.MethodGet, "http://example.com/debug/pprof/", nil)
			req.RemoteAddr = tt.remoteAddr
			req.Host = tt.host
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantCalled, called)
		})
	}
}
