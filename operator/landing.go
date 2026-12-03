package operator

import (
	"net/http"

	"github.com/cyverse-de/app-exposer/vicepages"
	"github.com/labstack/echo/v4"
)

// HandleLandingPage serves the operator's branded landing page at /. It is
// intentionally unauthenticated so it still doubles as the health check; the
// API-docs link it carries goes through the existing Swagger auth gate.
func (o *Operator) HandleLandingPage(c echo.Context) error {
	html, err := vicepages.LandingPageHTML()
	if err != nil {
		log.Errorf("rendering landing page: %v", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to render landing page")
	}
	return c.HTML(http.StatusOK, html)
}
