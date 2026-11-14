package server

import (
	"strings"

	"github.com/labstack/echo/v5"
)

const (
	apiDataPrefix = "/api/data/"
	apiPrefix     = "/api/"
)

// stripAPIDataPrefix serves /api/data/... as /api/..., the path the routes
// are registered under.
//
// It changes URL.Path and URL.RawPath only, and leaves the path segments as
// sent. middleware.Rewrite rebuilds the URL with url.URL.Parse, which removes
// "." segments: /api/data/zone/counts/. (the "." zone) became
// /api/zone/counts/ and matched no route.
func stripAPIDataPrefix(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		u := c.Request().URL
		if p, ok := strings.CutPrefix(u.Path, apiDataPrefix); ok {
			u.Path = apiPrefix + p
			if p, ok := strings.CutPrefix(u.RawPath, apiDataPrefix); ok {
				u.RawPath = apiPrefix + p
			}
		}
		return next(c)
	}
}
