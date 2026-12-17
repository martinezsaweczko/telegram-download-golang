package handlers

import (
	"log/slog"
	"net/http"

	"github.com/martinezsaweczko/telegram-download-golang/internal/config"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/middleware"
)

// SwaggerPath is the route prefix serving the Swagger UI and OpenAPI document.
const SwaggerPath = "/swagger/"

// SwaggerIndexPath is the Swagger UI page the root path redirects to.
const SwaggerIndexPath = SwaggerPath + "index.html"

// SwaggerHandlerConfig holds dependencies for the swagger handler.
type SwaggerHandlerConfig struct {
	Log *slog.Logger
	Cfg *config.Config
}

// SwaggerHandler registers the Swagger UI route.
type SwaggerHandler struct {
	log *slog.Logger
	cfg *config.Config
}

// NewSwaggerHandler creates a new swagger handler
func (s *SwaggerHandlerConfig) NewSwaggerHandler() *SwaggerHandler {
	return &SwaggerHandler{
		log: s.Log,
		cfg: s.Cfg,
	}
}

// RegisterRoutes serves handler for every path under SwaggerPath, and
// redirects the root path (exactly "/", nothing below it) to the Swagger UI.
func (s *SwaggerHandler) RegisterRoutes(router Router, handler http.Handler, middlewares ...middleware.Middleware) {
	root := http.HandlerFunc(redirectToSwagger)
	if len(middlewares) > 0 {
		router.HandleWithMiddleware("GET "+SwaggerPath, handler, middlewares...)
		router.HandleWithMiddleware("GET /{$}", root, middlewares...)
	} else {
		router.Handle("GET "+SwaggerPath, handler)
		router.Handle("GET /{$}", root)
	}
}

// redirectToSwagger answers 302 Found, not a permanent redirect, so browsers
// do not cache it if the root path ever serves something else.
func redirectToSwagger(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, SwaggerIndexPath, http.StatusFound)
}
