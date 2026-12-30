package swagger

import (
	"embed"
	"fmt"
	"net/http"

	"github.com/gorilla/mux"

	"gpustack.ai/gpustack/pkg/utils/httpx"
)

// Route registers loopback-only Swagger UI into the given mux route.
func Route(r *mux.Route) {
	p, _ := r.GetPathTemplate()
	h := http.StripPrefix(p, index())
	r.Handler(httpx.LoopbackAccessHandlerFunc(h.ServeHTTP))
}

func index() http.Handler {
	srv := http.FileServer(httpx.FS(ui, httpx.FSOptions().WithEmbedded()))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "", "/", "/index.html":
			_, _ = fmt.Fprint(w, indexPage)
		default:
			srv.ServeHTTP(w, r)
		}
	})
}

// downloaded form https://github.com/swagger-api/swagger-ui/releases.
//
//go:embed ui/*
var ui embed.FS

const indexPage = `
<!DOCTYPE html>
<html lang="en">
	<head>
	    <meta charset="utf-8" />
	    <meta name="viewport" content="width=device-width, initial-scale=1" />
	    <meta name="description" content="GPUStack OpenAPI Swagger UI"/>
	    <title>GPUStack OpenAPI Swagger UI</title>
	    <link rel="icon" type="image/png" href="./ui/favicon-32x32.png" sizes="32x32" />
	    <link rel="icon" type="image/png" href="./ui/favicon-16x16.png" sizes="16x16" />
	    <link rel="stylesheet" type="text/css" href="./ui/swagger-ui.css" />
	    <style>
	      html { box-sizing: border-box; overflow: -moz-scrollbars-vertical; overflow-y: scroll; }
	      *, *:before, *:after { box-sizing: inherit; }
	      body { margin: 0; background: #fafafa; }
	    </style>
	</head>
	<body>
		<div id="swagger-ui"></div>
		<script src="./ui/swagger-ui-bundle.js" charset="UTF-8"></script>
		<script>
		  window.onload = () => {
		    window.ui = SwaggerUIBundle({
		      url: '/openapi',
		      validatorUrl: 'none',
		      dom_id: '#swagger-ui',
		      deepLinking: true,
		      docExpansion: 'none',
		      displayRequestDuration: true,
		      persistAuthorization: true,
		      requestInterceptor: (r) => {
		        if (r.headers.Cookie) {
		          document.cookie = r.headers.Cookie+'; path=/; domain=;'
		        }
		        return r
		      },
		      withCredentials: true,
		    });
		  };
		</script>
	</body>
</html>
`
