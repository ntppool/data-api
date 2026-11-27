package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/labstack/echo/v5"
	"go.ntppool.org/common/logger"
	"go.ntppool.org/common/tracing"

	chdb "go.ntppool.org/data-api/chdb"
	"go.ntppool.org/data-api/dataauth"
)

// vendorDNSReader reads the vendor zone DNS series; *chdb.ClickHouse in
// production.
type vendorDNSReader interface {
	VendorDNS(ctx context.Context, key string, step time.Duration, from, to time.Time) ([]chdb.VendorDNSPoint, error)
	VendorDNSSummary(ctx context.Context, key string, periods []chdb.SummaryPeriod, to time.Time) (*chdb.VendorDNSSummary, error)
}

const (
	envDataTokenIssuer  = "DATA_API_TOKEN_ISSUER"
	envDataTokenJWKSURL = "DATA_API_TOKEN_JWKS_URL"
)

// newDataTokenVerifier returns the data token verifier configured by
// DATA_API_TOKEN_ISSUER and DATA_API_TOKEN_JWKS_URL, or nil when neither is
// set. Setting only one is an error.
func newDataTokenVerifier(ctx context.Context) (*dataauth.Verifier, error) {
	issuer := os.Getenv(envDataTokenIssuer)
	jwksURL := os.Getenv(envDataTokenJWKSURL)
	switch {
	case issuer == "" && jwksURL == "":
		return nil, nil
	case issuer == "" || jwksURL == "":
		return nil, fmt.Errorf("set both %s and %s, or neither", envDataTokenIssuer, envDataTokenJWKSURL)
	}
	return dataauth.NewVerifier(ctx, dataauth.Config{Issuer: issuer, JWKSURL: jwksURL})
}

func (srv *Server) now() time.Time {
	if srv.nowFunc != nil {
		return srv.nowFunc()
	}
	return time.Now()
}

// requireDataToken verifies the bearer data token and puts its principal in
// the request context. Every response it or the handler sends is
// private, no-store.
func (srv *Server) requireDataToken(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		c.Response().Header().Set("Cache-Control", "private, no-store")

		ctx := c.Request().Context()
		log := logger.FromContext(ctx)

		raw, ok := bearerToken(c.Request().Header.Get(echo.HeaderAuthorization))
		if !ok {
			return invalidToken(c, "missing bearer token")
		}

		p, err := srv.dataAuth.Verify(ctx, raw)
		if err != nil {
			if errors.Is(err, dataauth.ErrKeysUnavailable) {
				log.WarnContext(ctx, "data token keys not loaded")
				return echo.NewHTTPError(http.StatusServiceUnavailable, "token verification is not available yet")
			}
			log.InfoContext(ctx, "data token rejected", "err", err)
			return invalidToken(c, "invalid token")
		}

		log.InfoContext(ctx, "data token",
			"sub", p.Subject,
			"client_id", p.ClientID,
			"jti", p.TokenID,
			"environment", p.Environment,
		)

		c.SetRequest(c.Request().WithContext(dataauth.WithPrincipal(ctx, p)))
		return next(c)
	}
}

func bearerToken(h string) (string, bool) {
	scheme, token, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	return token, token != ""
}

func invalidToken(c *echo.Context, msg string) error {
	c.Response().Header().Set(echo.HeaderWWWAuthenticate, `Bearer error="invalid_token"`)
	return echo.NewHTTPError(http.StatusUnauthorized, msg)
}

func insufficientScope(c *echo.Context) error {
	c.Response().Header().Set(echo.HeaderWWWAuthenticate, `Bearer error="insufficient_scope"`)
	return echo.NewHTTPError(http.StatusForbidden, "the token does not cover this zone")
}

// parseVendorZone returns the canonical key for the zone parameter.
func parseVendorZone(c *echo.Context) (string, error) {
	key, err := chdb.ParseVendorZoneKey(c.Param("zone"))
	if err != nil {
		return "", echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	return key, nil
}

// checkVendorZoneGrant checks the principal's access to the zone, then that
// its root has a series. since is zero when reads are not limited.
func checkVendorZoneGrant(c *echo.Context, key string) (time.Time, error) {
	p, ok := dataauth.PrincipalFromContext(c.Request().Context())
	if !ok {
		return time.Time{}, errors.New("no principal in the request context")
	}
	since, ok := p.VendorZoneAccess(key)
	if !ok {
		return time.Time{}, insufficientScope(c)
	}
	if err := chdb.VendorRootServed(key); err != nil {
		return time.Time{}, echo.NewHTTPError(http.StatusNotFound, chdb.ErrRootNotServed.Error())
	}
	return since, nil
}

// vendorReadError maps a reader error to the response.
func vendorReadError(ctx context.Context, err error) error {
	if errors.Is(err, chdb.ErrRootNotServed) {
		return echo.NewHTTPError(http.StatusNotFound, chdb.ErrRootNotServed.Error())
	}
	logger.FromContext(ctx).ErrorContext(ctx, "vendor dns read", "err", err)
	return echo.NewHTTPError(http.StatusInternalServerError, "internal error")
}

func roundUp(t time.Time, d time.Duration) time.Time {
	r := t.Truncate(d)
	if r.Before(t) {
		r = r.Add(d)
	}
	return r
}

func laterOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

const (
	vendorStep5m       = 5 * time.Minute
	vendorStep1h       = time.Hour
	vendorMaxRange5m   = 7 * 24 * time.Hour
	vendorMaxRange1h   = 366 * 24 * time.Hour
	vendorDefaultRange = 24 * time.Hour
	vendorAutoStep5m   = 48 * time.Hour
)

// vendorEarliest is the earliest from the series accepts; the data starts
// in November 2023.
var vendorEarliest = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

type vendorDNSRange struct {
	step     time.Duration
	stepName string
	from, to time.Time
}

// parseVendorDNSRange reads from, to and step. from must be from 2000 on
// and before both to and now. The range limits apply to the requested from
// and to; the result is rounded to the step, and a to in the future is
// clamped to now.
func parseVendorDNSRange(c *echo.Context, now time.Time) (vendorDNSRange, error) {
	var r vendorDNSRange
	bad := func(format string, a ...any) error {
		return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf(format, a...))
	}

	to := now
	if s := c.QueryParam("to"); s != "" {
		t, err := parseRelativeTime(s, now)
		if err != nil {
			return r, bad("invalid to parameter: %s", err)
		}
		to = t
	}
	from := to.Add(-vendorDefaultRange)
	if s := c.QueryParam("from"); s != "" {
		t, err := parseRelativeTime(s, now)
		if err != nil {
			return r, bad("invalid from parameter: %s", err)
		}
		from = t
	}
	switch {
	case from.Before(vendorEarliest):
		return r, bad("from must not be before %s", vendorEarliest.Format(time.RFC3339))
	case !from.Before(to):
		return r, bad("from must be before to")
	case !from.Before(now):
		// to is clamped to now below, so a later from has no windows.
		return r, bad("from must be before now")
	}
	span := to.Sub(from)

	switch s := c.QueryParam("step"); s {
	case "":
		if span <= vendorAutoStep5m {
			r.step, r.stepName = vendorStep5m, "5m"
		} else {
			r.step, r.stepName = vendorStep1h, "1h"
		}
	case "5m":
		r.step, r.stepName = vendorStep5m, s
	case "1h":
		r.step, r.stepName = vendorStep1h, s
	default:
		return r, bad("step must be 5m or 1h")
	}

	switch {
	case r.step == vendorStep5m && span > vendorMaxRange5m:
		return r, bad("the range for step 5m is at most 7 days")
	case r.step == vendorStep1h && span > vendorMaxRange1h:
		return r, bad("the range for step 1h is at most 366 days")
	}

	if to.After(now) {
		to = now
	}
	r.from = from.UTC().Truncate(r.step)
	r.to = roundUp(to.UTC(), r.step)
	return r, nil
}

type vendorDNSResponse struct {
	Zone   string           `json:"zone"`
	Step   string           `json:"step"`
	From   time.Time        `json:"from"`
	To     time.Time        `json:"to"`
	Points []vendorDNSPoint `json:"points"`
}

type vendorDNSPoint struct {
	TS      time.Time `json:"ts"`
	Queries uint64    `json:"queries"`
	PeakQPS *uint64   `json:"peak_qps"`
	P95QPS  *uint64   `json:"p95_qps"`
}

// vendorDNS serves GET /api/vendor/dns/queries/:zone, the vendor zone's
// query series.
func (srv *Server) vendorDNS(c *echo.Context) error {
	ctx, span := tracing.Tracer().Start(c.Request().Context(), "vendorDNS")
	defer span.End()

	key, err := parseVendorZone(c)
	if err != nil {
		return err
	}
	r, err := parseVendorDNSRange(c, srv.now())
	if err != nil {
		return err
	}
	since, err := checkVendorZoneGrant(c, key)
	if err != nil {
		return err
	}
	if !since.IsZero() {
		r.from = laterOf(r.from, roundUp(since, r.step))
	}

	points, err := srv.vendorDNSReader.VendorDNS(ctx, key, r.step, r.from, r.to)
	if err != nil {
		span.RecordError(err)
		return vendorReadError(ctx, err)
	}

	resp := vendorDNSResponse{
		Zone:   key,
		Step:   r.stepName,
		From:   r.from,
		To:     r.to,
		Points: make([]vendorDNSPoint, 0, len(points)),
	}
	for _, p := range points {
		resp.Points = append(resp.Points, vendorDNSPoint{
			TS:      p.Window.UTC(),
			Queries: p.Queries,
			PeakQPS: p.PeakQPS,
			P95QPS:  p.P95QPS,
		})
	}
	return c.JSON(http.StatusOK, resp)
}

// vendorSummaryPeriods are the summary's periods, newest first.
var vendorSummaryPeriods = []struct {
	name string
	d    time.Duration
}{
	{"7d", 7 * 24 * time.Hour},
	{"30d", 30 * 24 * time.Hour},
	{"365d", 365 * 24 * time.Hour},
	{"1095d", 1095 * 24 * time.Hour},
}

type vendorDNSSummaryResponse struct {
	Zone    string                   `json:"zone"`
	To      time.Time                `json:"to"`
	Periods []vendorDNSSummaryPeriod `json:"periods"`
}

type vendorDNSSummaryPeriod struct {
	Period    string     `json:"period"`
	From      time.Time  `json:"from"`
	Queries   uint64     `json:"queries"`
	AvgQPS    *float64   `json:"avg_qps"`
	PeakQPS   *uint64    `json:"peak_qps"`
	PeakAt    *time.Time `json:"peak_at"`
	MaxP95QPS *uint64    `json:"max_p95_qps"`
}

// vendorDNSSummary serves GET /api/vendor/dns/summary/:zone: queries,
// average and peak queries per second for the last 7, 30, 365 and 1095
// days, up to the start of the current hour.
func (srv *Server) vendorDNSSummary(c *echo.Context) error {
	ctx, span := tracing.Tracer().Start(c.Request().Context(), "vendorDNSSummary")
	defer span.End()

	key, err := parseVendorZone(c)
	if err != nil {
		return err
	}
	since, err := checkVendorZoneGrant(c, key)
	if err != nil {
		return err
	}

	to := srv.now().UTC().Truncate(time.Hour)
	periods := make([]chdb.SummaryPeriod, len(vendorSummaryPeriods))
	for i, p := range vendorSummaryPeriods {
		from := to.Add(-p.d)
		if !since.IsZero() {
			from = laterOf(from, roundUp(since.UTC(), time.Hour))
		}
		periods[i] = chdb.SummaryPeriod{Name: p.name, From: from}
	}

	summary, err := srv.vendorDNSReader.VendorDNSSummary(ctx, key, periods, to)
	if err != nil {
		span.RecordError(err)
		return vendorReadError(ctx, err)
	}
	if len(summary.Periods) != len(periods) {
		err := fmt.Errorf("vendor dns summary: %d periods, want %d", len(summary.Periods), len(periods))
		span.RecordError(err)
		return vendorReadError(ctx, err)
	}

	resp := vendorDNSSummaryResponse{Zone: key, To: to}
	for i, row := range summary.Periods {
		// A period starts no earlier than the zone's first hour with
		// queries, so the hours before the zone had traffic don't lower
		// the average. The hours without queries after it still count.
		from := periods[i].From
		if summary.FirstQuery != nil {
			from = laterOf(from, *summary.FirstQuery)
		}
		p := vendorDNSSummaryPeriod{Period: periods[i].Name, From: from}
		// A period that starts at or after to (a grant's since in the
		// current hour) is empty.
		if from.Before(to) {
			avg := float64(row.Queries) / to.Sub(from).Seconds()
			p.Queries, p.AvgQPS = row.Queries, &avg
			p.PeakQPS, p.PeakAt, p.MaxP95QPS = row.PeakQPS, row.PeakAt, row.MaxP95QPS
		}
		resp.Periods = append(resp.Periods, p)
	}
	return c.JSON(http.StatusOK, resp)
}
