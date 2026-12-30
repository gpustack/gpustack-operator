package extensionroutes

import (
	"net/http"

	"github.com/gorilla/mux"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"

	gpustack "gpustack.ai/gpustack/api/v1"
	worker "gpustack.ai/gpustack/api/worker/v1"
	"gpustack.ai/gpustack/pkg/extensionroute"
)

// Index returns the loopback-only Swagger and OpenAPI handler, reading
// OpenAPI v3 documents in-process from source.
func Index(source http.Handler) http.Handler {
	r := mux.NewRouter()

	openapiGVs := []meta.GroupVersion{
		worker.GroupVersion,
		gpustack.GroupVersion,
	}

	// Extend routes.
	extensionroute.RouteWithSource(openapiGVs, r, source)

	return r
}
