package app

import (
	"fmt"
	"net/http"

	httpSwagger "github.com/swaggo/http-swagger"

	_ "github.com/martinezsaweczko/telegram-download-golang/docs" // This is required to serve swagger docs, it registers the swagger files with the httpSwagger handler
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/handlers"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/middleware"
)

// initHandlers initializes all HTTP handlers and registers them with the server
func (app *App) initHandlers() error {

	var err error
	// Initialize metrics handler
	metricsHandlerConf := handlers.MetricsHandlerConfig{
		Log: app.log,
		Cfg: app.config,
	}

	app.handlers = &Handlers{}
	app.handlers.metricsHandler = metricsHandlerConf.NewMetricsHandler()

	// Initialize version handler
	app.handlers.versionHandler = (&handlers.VersionHandlerConfig{
		Log:          app.log,
		Cfg:          app.config,
		AppBuildInfo: app.buildInfo,
		BasePath:     app.basePath,
	}).NewVersionHandler()

	// Initialize swagger handler
	swaggerHandlerConf := handlers.SwaggerHandlerConfig{
		Log: app.log,
		Cfg: app.config,
	}
	swaggerHandler := swaggerHandlerConf.NewSwaggerHandler()
	app.handlers.swaggerHandler = swaggerHandler

	// Initialize health handler
	app.handlers.healthHandler = (&handlers.HealthHandlerConfig{
		Log:      app.log,
		Cfg:      app.config,
		BasePath: app.basePath,
		Ready:    app.Ready,
	}).NewHealthHandler()

	// Initialize dummy business logic handler
	app.handlers.dummyBusinessLogicHandler = (&handlers.DummyBusinessLogicHandlerConfig{
		Log:           app.log,
		Observability: app.observability,
		Cfg:           app.config,
		BasePath:      app.basePath,
	}).NewDummyBusinessLogicHandler()

	// The Telegram login and status endpoints drive the login service.
	app.handlers.telegramHandler = (&handlers.TelegramHandlerConfig{
		Log:      app.log,
		Login:    app.login,
		BasePath: app.basePath,
	}).NewTelegramHandler()

	// The channel, job and document endpoints serve the catalog.
	if c := app.catalog; c != nil {
		app.handlers.channelsHandler = (&handlers.ChannelsHandlerConfig{
			Log: app.log, Channels: c.Channels, Jobs: c.Jobs, BasePath: app.basePath,
		}).NewChannelsHandler()
		app.handlers.jobsHandler = (&handlers.JobsHandlerConfig{
			Log: app.log, Jobs: c.Jobs, BasePath: app.basePath,
		}).NewJobsHandler()
		app.handlers.documentsHandler = (&handlers.DocumentsHandlerConfig{
			Log: app.log, Documents: c.Documents, BasePath: app.basePath,
		}).NewDocumentsHandler()
		if c.WatchStatus != nil {
			app.handlers.watchHandler = (&handlers.WatchHandlerConfig{
				Log: app.log, Watch: c.WatchStatus, BasePath: app.basePath,
			}).NewWatchHandler()
		}
	}

	// With authentication disabled there are no keys, no JWT service and no
	// token handler; validate rejects the development token endpoint then.
	if app.config.Auth.Disabled {
		return nil
	}

	// Initialize the JWT service once; it is shared by the token handler and the authorization middleware
	app.jwtService, err = service.NewJWTService(service.JWTServiceConfig{
		PrivateKey: app.config.JWT.PrivateKey,
		PublicKey:  app.config.JWT.PublicKey,
		Issuer:     app.config.JWT.Issuer,
		Audience:   app.config.JWT.Audience,
		TTL:        app.config.JWT.TokenTTL,
		Log:        app.log,
	})
	if err != nil {
		app.log.Error("Failed to initialize JWT service", "error", err)
		return fmt.Errorf("failed to initialize JWT service: %w", err)
	}

	// Initialize the token handler only when the development token endpoint is enabled
	if app.config.JWT.DevTokenEndpoint {
		app.handlers.tokenHandler = (&handlers.TokenHandlerConfig{
			Log:        app.log,
			Cfg:        app.config,
			JWTService: app.jwtService,
			BasePath:   app.basePath,
		}).NewTokenHandler()
	}

	return nil
}

// passThrough is the authorization middleware when authentication is
// disabled: it serves every request unchanged, with no claims in the context.
func passThrough(next http.Handler) http.Handler { return next }

// authorization returns the middleware guarding protected routes. It is the
// only place that depends on whether authentication is disabled.
func (app *App) authorization() middleware.Middleware {
	if app.config.Auth.Disabled {
		app.log.Warn("Authentication disabled: every API route is open to anyone who can reach the listen address; run this service only on an internal network",
			"address", app.config.Server.Address, "port", app.config.Server.Port)
		return passThrough
	}
	return middleware.AuthorizationMiddleware(app.log, app.jwtService)
}

// registerRoutes installs the global middleware chain and registers all routes
func (app *App) registerRoutes() error {
	metricsPath := app.config.Observability.MetricsPath

	// Probes and metrics scrapes are logged at Debug to keep the logs readable.
	quietPaths := []string{handlers.LivenessPath, handlers.ReadinessPath, app.basePath + "/health"}
	if metricsPath != "" && app.metricsServer == nil {
		quietPaths = append(quietPaths, metricsPath)
	}

	metrics, err := middleware.Metrics(app.observability.MeterProvider)
	if err != nil {
		return fmt.Errorf("failed to initialize metrics middleware: %w", err)
	}

	// Global chain, outermost first: every request (including unmatched
	// routes) gets a server span continuing any propagated trace, request
	// count and duration metrics, a request ID, an access log entry, panic
	// recovery, CORS and a body size limit. Probes and scrapes are not traced.
	app.server.Use(
		middleware.Tracing(app.observability.Trace, app.observability.Propagator, quietPaths...),
		metrics,
		middleware.RequestID,
		middleware.Logging(app.log, quietPaths...),
		middleware.Recovery(app.log),
		middleware.CORS(app.config.Server.CORSAllowedOrigins),
		middleware.BodyLimit(app.config.Server.MaxBodyBytes),
	)

	// Create authorization middleware for protected endpoints: a JWT check,
	// or a pass-through when authentication is disabled.
	authorizationMiddleware := app.authorization()

	switch {
	case metricsPath == "":
	case app.observability.MetricsHandler == nil:
		app.log.Warn("Metrics path configured but no metrics handler provided; metrics endpoint disabled", "path", metricsPath)
	case app.metricsServer != nil:
		// Its own listener: only the metrics path, with no API route, no
		// probe and no CORS, so the port can be opened to the monitoring
		// system alone. Scrapes are not traced.
		app.log.Info("Registering metrics handler on the metrics listener", "path", metricsPath)
		app.metricsServer.Use(middleware.Logging(app.log, metricsPath), middleware.Recovery(app.log))
		app.handlers.metricsHandler.RegisterRoutes(app.metricsServer, app.observability.MetricsHandler)
	default:
		app.log.Info("Registering metrics handler", "path", metricsPath)
		app.handlers.metricsHandler.RegisterRoutes(app.server, app.observability.MetricsHandler)
	}

	// Liveness, readiness and legacy health routes
	app.handlers.healthHandler.RegisterRoutes(app.server)

	app.handlers.versionHandler.RegisterRoutes(app.server)

	// Register the unauthenticated token handler only when explicitly enabled for development
	if app.handlers.tokenHandler != nil {
		app.log.Warn("Development token endpoint enabled: anyone can mint tokens; never enable it in production",
			"path", app.basePath+"/token")
		app.handlers.tokenHandler.RegisterRoutes(app.server)
	}

	// Protected routes add the authorization middleware on top of the global chain
	app.handlers.dummyBusinessLogicHandler.RegisterRoutes(app.server, authorizationMiddleware)
	// A token gives access to the Telegram account: every route needs it.
	app.handlers.telegramHandler.RegisterRoutes(app.server, authorizationMiddleware)
	if app.handlers.channelsHandler != nil {
		app.handlers.channelsHandler.RegisterRoutes(app.server, authorizationMiddleware)
		app.handlers.jobsHandler.RegisterRoutes(app.server, authorizationMiddleware)
		app.handlers.documentsHandler.RegisterRoutes(app.server, authorizationMiddleware)
	}
	if app.handlers.watchHandler != nil {
		app.handlers.watchHandler.RegisterRoutes(app.server, authorizationMiddleware)
	}

	app.handlers.swaggerHandler.RegisterRoutes(app.server, httpSwagger.WrapHandler)
	return nil
}
