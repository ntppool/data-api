package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo-contrib/v5/echoprometheus"
	echootel "github.com/labstack/echo-otel/v5"
	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"
	slogecho "github.com/samber/slog-echo/v2"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"go.ntppool.org/common/health"
	"go.ntppool.org/common/logger"
	"go.ntppool.org/common/metricsserver"
	"go.ntppool.org/common/tracing"
	"go.ntppool.org/common/version"
	xffecho "go.ntppool.org/common/xff/echo"
	"go.ntppool.org/common/xff/fastlyxff"

	"go.ntppool.org/common/config"

	chdb "go.ntppool.org/data-api/chdb"
	"go.ntppool.org/data-api/ntpdb"
)

type Server struct {
	db     *pgxpool.Pool
	ch     *chdb.ClickHouse
	config *config.Config

	ctx context.Context

	metrics    *metricsserver.Metrics
	tpShutdown []tracing.TpShutdownFunc

	dnsAnswersCalc dnsAnswersCalc
	globalTotals   globalTotalCache
}

// dnsAnswersCalc picks the calculation and format of the DNS answers API.
type dnsAnswersCalc int

const (
	calcCountry dnsAnswersCalc = iota // by client country (the old format)
	calcZone                          // by answering zone
)

func (c dnsAnswersCalc) String() string {
	switch c {
	case calcCountry:
		return "country"
	case calcZone:
		return "zone"
	}
	return fmt.Sprintf("dnsAnswersCalc(%d)", int(c))
}

// parseDNSAnswersCalc parses the dns_answers_calc setting; unset means
// "country".
func parseDNSAnswersCalc(v string) (dnsAnswersCalc, error) {
	switch v {
	case "", "country":
		return calcCountry, nil
	case "zone":
		return calcZone, nil
	}
	return 0, fmt.Errorf("dns_answers_calc: unknown value %q, want \"country\" or \"zone\"", v)
}

func NewServer(ctx context.Context, configFile string) (*Server, error) {
	log := logger.Setup()

	calc, err := parseDNSAnswersCalc(os.Getenv("dns_answers_calc"))
	if err != nil {
		return nil, err
	}
	log.Info("DNS answers calculation", "dns_answers_calc", calc.String())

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

	srv := &Server{
		ch:      ch,
		db:      db,
		ctx:     ctx,
		config:  conf,
		metrics: metricsserver.New(),

		dnsAnswersCalc: calc,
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

	ntpconf := config.New()

	ctx, cancel := context.WithCancel(srv.ctx)
	defer cancel()

	g, _ := errgroup.WithContext(ctx)

	g.Go(func() error {
		version.RegisterMetric("dataapi", srv.metrics.Registry())
		return srv.metrics.ListenAndServe(ctx, 9020)
	})

	g.Go(func() error {
		hclog := log.WithGroup("health")
		hc := health.NewServer(healthHandler(srv, hclog))
		hc.SetLogger(hclog)
		return hc.Listen(ctx, 9019)
	})

	e := echo.New()
	e.Logger = log

	trustOptions := []echo.TrustOption{
		echo.TrustLoopback(true),
		echo.TrustLinkLocal(false),
		echo.TrustPrivateNet(true),
	}

	if fileName := os.Getenv("FASTLY_IPS"); len(fileName) > 0 {
		xff, err := fastlyxff.New(fileName)
		if err != nil {
			return err
		}
		trustOptions = append(trustOptions, xffecho.TrustOptions(xff)...)
	} else {
		log.Warn("Fastly IPs not configured (FASTLY_IPS)")
	}

	e.IPExtractor = echo.ExtractIPFromXFFHeader(trustOptions...)

	e.Use(echoprometheus.NewMiddlewareWithConfig(echoprometheus.MiddlewareConfig{
		Registerer: srv.metrics.Registry(),
	}))

	otelmw, err := echootel.Config{
		SpanStartAttributes: func(c *echo.Context, _ *echootel.Values, attrs []attribute.KeyValue) []attribute.KeyValue {
			if q := c.QueryString(); len(q) > 0 {
				attrs = append(attrs, attribute.String("url.query", q))
			}
			return attrs
		},
	}.ToMiddleware()
	if err != nil {
		return fmt.Errorf("otel middleware: %w", err)
	}
	e.Use(otelmw)

	logConfig := slogecho.DefaultConfig()
	logConfig.WithTraceID = false // done by logger already
	// logConfig.WithRequestHeader = true

	e.Use(slogecho.NewWithConfig(log, logConfig))

	e.Use(
		func(next echo.HandlerFunc) echo.HandlerFunc {
			return func(c *echo.Context) error {
				span := trace.SpanFromContext(c.Request().Context())
				c.Response().Header().Set("Traceparent", span.SpanContext().TraceID().String())

				return next(c)
			}
		},
	)

	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		vinfo := version.VersionInfo()
		v := "data-api/" + vinfo.Version + "+" + vinfo.GitRevShort
		return func(c *echo.Context) error {
			c.Response().Header().Set(echo.HeaderServer, v)
			return next(c)
		}
	})

	e.Use(middleware.CORSWithConfig(middleware.CORSConfig{
		UnsafeAllowOriginFunc: corsAllowOrigin(corsOrigins),
		AllowHeaders:          []string{echo.HeaderOrigin, echo.HeaderContentType, echo.HeaderAccept},
	}))

	e.Pre(middleware.Rewrite(map[string]string{
		"/api/data/*": "/api/$1",
	}))

	// Log the stack of recovered panics and strip it from the error
	// passed back up to the access log and otel middleware.
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			err := next(c)
			var pse *middleware.PanicStackError
			if errors.As(err, &pse) {
				log.ErrorContext(c.Request().Context(), "panic recovered", "panic", pse.Err.Error(), "stack", string(pse.Stack))
				return &middleware.PanicStackError{Err: pse.Err}
			}
			return err
		}
	})
	e.Use(middleware.RecoverWithConfig(middleware.RecoverConfig{DisableStackAll: true}))

	e.GET("/hello", func(c *echo.Context) error {
		ctx := c.Request().Context()
		ctx, span := tracing.Tracer().Start(ctx, "hello")
		defer span.End()

		log.InfoContext(ctx, "hello log")
		return c.String(http.StatusOK, "Hello")
	})

	e.GET("/api/usercc", srv.userCountryData)
	e.GET("/api/server/dns/answers/:server", srv.dnsAnswers)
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

	g.Go(func() error {
		var shutdownErr error
		sc := echo.StartConfig{
			Address:         ":8030",
			GracefulTimeout: 5 * time.Second,
			OnShutdownError: func(err error) {
				shutdownErr = err
			},
		}
		if err := sc.Start(ctx, e); err != nil {
			return err
		}
		return shutdownErr
	})

	return g.Wait()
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
