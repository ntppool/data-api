package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"

	"go.ntppool.org/common/ekko"
	"go.ntppool.org/common/health"
	"go.ntppool.org/common/logger"
	"go.ntppool.org/common/metricsserver"
	"go.ntppool.org/common/tracing"
	"go.ntppool.org/common/version"
	xffecho "go.ntppool.org/common/xff/echo"
	"go.ntppool.org/common/xff/fastlyxff"

	"go.ntppool.org/common/config"

	chdb "go.ntppool.org/data-api/chdb"
	"go.ntppool.org/data-api/dataauth"
	"go.ntppool.org/data-api/ntpdb"
)

type Server struct {
	db     *pgxpool.Pool
	ch     *chdb.ClickHouse
	config *config.Config

	ctx context.Context

	metrics    *metricsserver.Metrics
	tpShutdown []tracing.TpShutdownFunc

	globalTotals globalTotalCache

	// dataAuth is nil when the protected routes are off (no
	// DATA_API_TOKEN_* settings).
	dataAuth        *dataauth.Verifier
	vendorDNSReader vendorDNSReader
	nowFunc         func() time.Time // nil: time.Now
}

func NewServer(ctx context.Context, configFile string) (*Server, error) {
	log := logger.Setup()

	ch, err := chdb.New(ctx, configFile)
	if err != nil {
		return nil, fmt.Errorf("clickhouse open: %w", err)
	}
	db, err := ntpdb.OpenDB(ctx, configFile)
	if err != nil {
		return nil, fmt.Errorf("postgres open: %w", err)
	}

	conf := config.New()
	if !conf.Valid() {
		log.Error("invalid ntppool config")
	}

	dataAuth, err := newDataTokenVerifier(ctx)
	if err != nil {
		return nil, fmt.Errorf("data token verifier: %w", err)
	}
	if dataAuth == nil {
		log.Info("vendor DNS routes off: no data token settings")
	}

	srv := &Server{
		ch:              ch,
		db:              db,
		ctx:             ctx,
		config:          conf,
		metrics:         metricsserver.New(),
		dataAuth:        dataAuth,
		vendorDNSReader: ch,
	}

	tpShutdown, err := tracing.InitTracer(ctx, &tracing.TracerConfig{
		ServiceName: "data-api",
		Environment: conf.DeploymentMode(),
	})
	if err != nil {
		return nil, fmt.Errorf("tracing init: %w", err)
	}

	srv.tpShutdown = append(srv.tpShutdown, tpShutdown)
	return srv, nil
}

func (srv *Server) Run() error {
	log := logger.Setup()

	ctx, cancel := context.WithCancel(srv.ctx)
	defer cancel()

	// gctx is cancelled when any of the servers returns an error, so the
	// others shut down too and Run returns it.
	g, gctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		version.RegisterMetric("dataapi", srv.metrics.Registry())
		return srv.metrics.ListenAndServe(gctx, 9020)
	})

	g.Go(func() error {
		hclog := log.WithGroup("health")
		hc := health.NewServer(healthHandler(srv, hclog))
		hc.SetLogger(hclog)
		return hc.Listen(gctx, 9019)
	})

	ek, err := srv.newEkko()
	if err != nil {
		return err
	}

	g.Go(func() error {
		return ek.Start(gctx)
	})

	return g.Wait()
}

// newEkko configures the API server on port 8030. "dataapi" is the
// Prometheus subsystem (dataapi_requests_total etc.) and the Server header
// name.
func (srv *Server) newEkko() (*ekko.Ekko, error) {
	log := logger.Setup()

	opts := []ekko.Option{
		ekko.WithPort(8030),
		ekko.WithPrometheus(srv.metrics.Registry()),
		ekko.WithGzipConfig(middleware.GzipConfig{
			// graph images are already compressed
			Skipper: func(c *echo.Context) bool {
				return strings.HasPrefix(c.Request().URL.Path, "/graph/")
			},
		}),
		ekko.WithEchoSetup(srv.setupRoutes),
	}

	if fileName := os.Getenv("FASTLY_IPS"); len(fileName) > 0 {
		xff, err := fastlyxff.New(fileName)
		if err != nil {
			return nil, err
		}
		opts = append(opts, ekko.WithTrustOptions(xffecho.TrustOptions(xff)...))
	} else {
		log.Warn("Fastly IPs not configured (FASTLY_IPS)")
	}

	return ekko.New("dataapi", opts...)
}

// setupRoutes adds CORS, the /api/data/ prefix handling and the API routes to the
// Echo instance ekko has set up.
func (srv *Server) setupRoutes(e *echo.Echo) error {
	log := logger.Setup()
	ntpconf := config.New()

	e.Use(middleware.CORSWithConfig(middleware.CORSConfig{
		UnsafeAllowOriginFunc: corsAllowOrigin(corsOrigins),
		AllowHeaders: []string{
			echo.HeaderOrigin, echo.HeaderContentType, echo.HeaderAccept,
			echo.HeaderAuthorization,
		},
		MaxAge: corsMaxAge,
	}))

	e.Pre(stripAPIDataPrefix)

	e.GET("/hello", func(c *echo.Context) error {
		ctx := c.Request().Context()
		ctx, span := tracing.Tracer().Start(ctx, "hello")
		defer span.End()

		log.InfoContext(ctx, "hello log")
		return c.String(http.StatusOK, "Hello")
	})

	e.GET("/api/usercc", srv.userCountryData)
	e.GET("/api/server/dns/answers/:server", srv.dnsAnswers)
	e.GET("/api/server/dns/answers/zone/:server", srv.dnsAnswersZone)
	e.GET("/api/server/scores/:server/:mode", srv.history)
	e.GET("/api/dns/counts", srv.dnsQueryCounts)
	e.GET("/api/v2/test/grafana-table", srv.testGrafanaTable)
	e.GET("/api/v2/server/scores/:server/:mode", srv.scoresTimeRange)

	if len(ntpconf.WebHostname()) > 0 {
		e.POST("/api/server/scores/:server/:mode", func(c *echo.Context) error {
			// POST requests used to work, so make them not error out
			mode := c.Param("mode")
			server := c.Param("server")
			query := c.Request().URL.Query()
			return c.Redirect(
				http.StatusSeeOther,
				ntpconf.WebURL(
					fmt.Sprintf("/scores/%s/%s", server, mode),
					&query,
				),
			)
		})
	}
	e.GET("/graph/:server/:type", srv.graphImage)

	e.GET("/api/zone/counts/:zone_name", srv.zoneCounts)

	// Vendor DNS data needs a data token. The routes exist only when the
	// verifier is configured, which only the production deployment does.
	if srv.dataAuth != nil {
		e.GET("/api/vendor/dns/queries/:zone", srv.vendorDNS, srv.requireDataToken)
		e.GET("/api/vendor/dns/summary/:zone", srv.vendorDNSSummary, srv.requireDataToken)
	}

	return nil
}

func (srv *Server) Shutdown(ctx context.Context) error {
	logger.Setup().Info("Shutting down")
	errs := []error{}
	for _, fn := range srv.tpShutdown {
		err := fn(ctx)
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (srv *Server) userCountryData(c *echo.Context) error {
	log := logger.Setup()
	ctx, span := tracing.Tracer().Start(c.Request().Context(), "userCountryData")
	defer span.End()

	q := ntpdb.NewWrappedQuerier(ntpdb.New(srv.db))
	zoneStats, err := ntpdb.GetZoneStats(ctx, q)
	if err != nil {
		log.ErrorContext(ctx, "GetZoneStats", "err", err)
		return c.String(http.StatusInternalServerError, err.Error())
	}
	if zoneStats == nil {
		log.InfoContext(ctx, "didn't get zoneStats")
	}

	data, err := srv.ch.UserCountryData(ctx)
	if err != nil {
		log.ErrorContext(ctx, "UserCountryData", "err", err)
		return c.String(http.StatusInternalServerError, err.Error())
	}

	return c.JSON(http.StatusOK, struct {
		UserCountry *chdb.UserCountry
		ZoneStats   *ntpdb.ZoneStats
	}{
		UserCountry: data,
		ZoneStats:   zoneStats,
	})
}

func (srv *Server) dnsQueryCounts(c *echo.Context) error {
	log := logger.Setup()
	ctx, span := tracing.Tracer().Start(c.Request().Context(), "dnsQueryCounts")
	defer span.End()

	data, err := srv.ch.DNSQueries(ctx)
	if err != nil {
		log.ErrorContext(ctx, "dnsQueryCounts", "err", err)
		return c.String(http.StatusInternalServerError, err.Error())
	}

	hdr := c.Response().Header()
	hdr.Set("Cache-Control", "s-maxage=30,max-age=60")

	return c.JSON(http.StatusOK, data)
}

func healthHandler(srv *Server, log *slog.Logger) func(w http.ResponseWriter, req *http.Request) {
	return func(w http.ResponseWriter, req *http.Request) {
		ctx := req.Context()
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		stats := srv.db.Stat()
		if stats.TotalConns() > 3 {
			log.InfoContext(ctx, "health requests", "url", req.URL.String(), "total_conns", stats.TotalConns())
		}

		err := runHealthCheck(ctx, log, "all", healthCheckSlowThreshold, func() []any {
			return []any{"path", req.URL.Path}
		}, func(ctx context.Context) error {
			g, ctx := errgroup.WithContext(ctx)

			g.Go(func() error {
				return runHealthCheck(ctx, log, "clickhouse.scores", healthCheckSlowThreshold, func() []any {
					stats := srv.ch.Scores.Stats()
					return []any{
						"open_connections", stats.Open,
						"idle_connections", stats.Idle,
						"max_open_connections", stats.MaxOpenConns,
						"max_idle_connections", stats.MaxIdleConns,
					}
				}, srv.ch.Scores.Ping)
			})

			g.Go(func() error {
				return runHealthCheck(ctx, log, "clickhouse.logs", healthCheckSlowThreshold, func() []any {
					stats := srv.ch.Logs.Stats()
					return []any{
						"open_connections", stats.Open,
						"idle_connections", stats.Idle,
						"max_open_connections", stats.MaxOpenConns,
						"max_idle_connections", stats.MaxIdleConns,
					}
				}, srv.ch.Logs.Ping)
			})

			g.Go(func() error {
				return runHealthCheck(ctx, log, "postgres", healthCheckSlowThreshold, func() []any {
					stats := srv.db.Stat()
					return []any{
						"open_connections", stats.TotalConns(),
						"in_use_connections", stats.AcquiredConns(),
						"idle_connections", stats.IdleConns(),
						"max_connections", stats.MaxConns(),
						"wait_count", stats.EmptyAcquireCount(),
						"wait_duration", stats.EmptyAcquireWaitTime(),
					}
				}, srv.db.Ping)
			})

			return g.Wait()
		})
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, err = w.Write([]byte("db ping err"))
			if err != nil {
				log.ErrorContext(ctx, "could not write response", "err", err)
			}
			return
		}
		w.WriteHeader(http.StatusOK)
		_, err = w.Write([]byte("ok"))
		if err != nil {
			log.ErrorContext(ctx, "could not write response", "err", err)
		}
	}
}
