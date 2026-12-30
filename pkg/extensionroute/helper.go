package extensionroute

import (
	"net/http"

	"github.com/gorilla/mux"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"

	"gpustack.ai/gpustack/pkg/extensionroute/openapi"
	"gpustack.ai/gpustack/pkg/extensionroute/swagger"
	"gpustack.ai/gpustack/pkg/utils/httpx"
)

// RouteWithSource registers loopback-only OpenAPI and Swagger routes, reading
// OpenAPI v3 documents in-process from source and extending the spec with extenders.
func RouteWithSource(gvs []meta.GroupVersion, r *mux.Router, source http.Handler, extenders ...openapi.Extender) {
	// OpenAPI.
	openapi.RouteWithSource(gvs, r.PathPrefix("/openapi").Methods(http.MethodGet), source, extenders...)

	// Swagger.
	r.Path("/swagger").Handler(httpx.LoopbackAccessHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/swagger/", http.StatusMovedPermanently)
	}))
	swagger.Route(r.PathPrefix("/swagger").Methods(http.MethodGet))
}
