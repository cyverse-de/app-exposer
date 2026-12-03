package main

import (
	"net/http"
	"strings"

	"github.com/cyverse-de/app-exposer/vicepages"
	"github.com/labstack/echo/v4"
)

// wantsHTML reports whether the request prefers an HTML response. Browsers send
// an Accept header containing text/html; API clients send application/json, */*,
// or no Accept header at all (e.g. operatorclient), none of which match.
func wantsHTML(c echo.Context) bool {
	return strings.Contains(c.Request().Header.Get(echo.HeaderAccept), echo.MIMETextHTML)
}

// htmlErrorHandler renders a styled HTML error page for browser requests and
// delegates everything else to Echo's default handler, so the JSON API contract
// for machine clients is unchanged.
func htmlErrorHandler(fallback echo.HTTPErrorHandler) echo.HTTPErrorHandler {
	return func(err error, c echo.Context) {
		if c.Response().Committed || c.Request().Method == http.MethodHead || !wantsHTML(c) {
			fallback(err, c)
			return
		}
		code, msg := vicepages.ErrorCodeMessage(err)
		html, rerr := vicepages.ErrorPageHTML(code, msg)
		if rerr != nil {
			log.Errorf("rendering error page: %v", rerr)
			fallback(err, c)
			return
		}
		if werr := c.HTML(code, html); werr != nil {
			log.Errorf("writing error page: %v", werr)
		}
	}
}
