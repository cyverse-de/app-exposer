package main

import (
	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/cyverse-de/app-exposer/operator"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/operatorauth"
	_ "github.com/cyverse-de/app-exposer/operatordocs"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	echoSwagger "github.com/swaggo/echo-swagger"
)

// App wraps the Echo router and registers operator routes.
type App struct {
	router *echo.Echo
}

//	@title			vice-operator
//	@version		1.0
//	@description	The vice-operator API for managing VICE analyses on remote clusters.
//	@BasePath		/

// AppConfig holds the dependencies for NewApp, grouped into a struct rather
// than a long positional parameter list.
type AppConfig struct {
	Operator          *operator.Operator
	Verifier          *oidc.IDTokenVerifier
	ExpectedClientID  string
	SwaggerCfg        *operatorauth.SwaggerAuthConfig
	AdminRole         string
	AdminEntitlements []string
	ViceUsersCfg      *operatorauth.ViceUsersAuthConfig
}

// NewApp creates a new App with all operator routes registered.
// When cfg.Verifier is non-nil, all API routes require a valid Keycloak JWT
// Bearer token (or a valid session cookie set by the Swagger login flow). The
// token must additionally carry cfg.AdminRole in realm_access.roles or at least
// one value in cfg.AdminEntitlements in its entitlement claim — the API is
// admin-only. cfg.SwaggerCfg controls the Swagger UI login gate; when disabled,
// docs are served without authentication. When cfg.ViceUsersCfg is non-nil, the
// unauthenticated OAuth callback relay is registered.
func NewApp(cfg AppConfig) *App {
	op := cfg.Operator
	verifier := cfg.Verifier
	expectedClientID := cfg.ExpectedClientID
	swaggerCfg := cfg.SwaggerCfg
	adminRole := cfg.AdminRole
	adminEntitlements := cfg.AdminEntitlements
	viceUsersCfg := cfg.ViceUsersCfg

	e := echo.New()
	e.HTTPErrorHandler = htmlErrorHandler(e.HTTPErrorHandler)
	e.Use(middleware.Logger())
	e.Use(middleware.Recover())
	e.Use(middleware.CORS())

	// Landing page; unauthenticated so it also serves as the health check. Its
	// API-docs link goes through the existing Swagger auth gate.
	e.GET("/", op.HandleLandingPage)

	// Swagger UI docs — gated by a session-based login flow when configured,
	// otherwise served openly. These routes are outside the Bearer auth group
	// so the login page and OAuth callback are always reachable.
	if verifier != nil && swaggerCfg.Enabled() {
		e.GET("/docs/login", operatorauth.HandleLogin(swaggerCfg))
		e.GET("/docs/callback", operatorauth.HandleCallback(swaggerCfg, verifier))
		e.GET("/docs/logout", operatorauth.HandleLogout())

		docs := e.Group("/docs")
		docs.Use(operatorauth.SessionMiddleware(verifier, swaggerCfg))
		// InstanceName must match the --instanceName passed to swag init for
		// operatordocs (see Justfile); a mismatch causes echo-swagger to 500
		// on doc.json without logging.
		docs.GET("/*", echoSwagger.EchoWrapHandler(echoSwagger.InstanceName("operator")))
	} else {
		e.GET("/docs/*", echoSwagger.EchoWrapHandler(echoSwagger.InstanceName("operator")))
	}

	// vice-users OAuth callback relay — unauthenticated and outside both the
	// Bearer auth group and the /docs login gate, since Keycloak redirects the
	// end user's browser here directly. Registered only when a state HMAC
	// secret is configured.
	if viceUsersCfg != nil {
		e.GET(operatorauth.ViceUsersCallbackPath, operatorauth.HandleViceUsersCallback(viceUsersCfg))
	}

	// All API routes go through an optional auth group.
	api := e.Group("")
	if verifier != nil {
		api.Use(operatorauth.BearerAuthMiddleware(verifier, expectedClientID, swaggerCfg, adminRole, adminEntitlements))
	}
	api.GET("/capacity", op.HandleCapacity)
	api.POST("/analyses", op.HandleLaunch)
	// Spec launch path (operator-side construction). Static "/analyses/spec"
	// takes priority over the "/analyses/:analysis-id" group below in Echo's
	// router, so it does not collide with the param routes.
	api.POST("/analyses/spec", op.HandleLaunchSpec)
	api.GET("/analyses", op.HandleListing)

	analyses := api.Group("/analyses/:analysis-id")
	analyses.DELETE("", op.HandleExit)
	analyses.POST("/save-and-exit", op.HandleSaveAndExit)
	analyses.GET("/status", op.HandleStatus)
	analyses.GET("/url-ready", op.HandleURLReady)
	analyses.POST("/download-input-files", op.HandleDownloadInputFiles)
	analyses.POST("/save-output-files", op.HandleSaveOutputFiles)
	analyses.GET("/pods", op.HandlePods)
	analyses.GET("/logs", op.HandleLogs)
	analyses.POST("/swap-route", op.HandleSwapRoute)
	analyses.GET("/permissions", op.HandleGetPermissions)
	analyses.PUT("/permissions", op.HandleUpdatePermissions)
	analyses.GET("/active-sessions", op.HandleGetActiveSessions)
	analyses.POST("/logout-user", op.HandleLogoutUser)

	op.RegisterV1Routes(api.Group(opapi.PathPrefix))

	// Admin operations.
	api.POST("/regenerate-network-policies", op.HandleRegenerateNetworkPolicies)

	// Image cache routes.
	api.PUT("/image-cache", op.HandleCacheImages)
	api.POST("/image-cache/refresh", op.HandleRefreshCachedImages)
	api.DELETE("/image-cache", op.HandleRemoveCachedImages)
	api.GET("/image-cache", op.HandleListCachedImages)
	api.GET("/image-cache/:id", op.HandleGetCachedImage)
	api.DELETE("/image-cache/:id", op.HandleDeleteCachedImage)

	return &App{router: e}
}

// Start begins listening on the given address.
func (a *App) Start(addr string) error {
	return a.router.Start(addr)
}

// LoadingApp wraps the Echo router for the loading page server.
type LoadingApp struct {
	router *echo.Echo
}

// NewLoadingApp creates a new loading page server with routes for serving
// loading pages on analysis subdomains.
func NewLoadingApp(op *operator.Operator) *LoadingApp {
	e := echo.New()
	e.HTTPErrorHandler = htmlErrorHandler(e.HTTPErrorHandler)
	e.Use(middleware.Logger())
	e.Use(middleware.Recover())

	e.GET("/", op.HandleLoadingPage)
	e.GET("/loading/status", op.HandleLoadingStatus)

	return &LoadingApp{router: e}
}

// Start begins listening on the given address.
func (a *LoadingApp) Start(addr string) error {
	return a.router.Start(addr)
}
