package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/labstack/echo/v5"
	"golang.org/x/sync/errgroup"

	"go.ntppool.org/common/logger"
	"go.ntppool.org/data-api/answershare"
	"go.ntppool.org/data-api/ntpdb"
)

// dnsAnswersByZone is the calculation and format by answering zone, over a
// fixed 72-hour window with the netspeed in effect in each 5-minute bucket.
func (srv *Server) dnsAnswersByZone(c *echo.Context, ip netip.Addr) error {
	ctx := c.Request().Context()
	serverIP := ip.String()
	log := logger.Setup().With("server", serverIP)

	qtype, ipVersion := "A", "v4"
	if ip.Is6() {
		qtype, ipVersion = "AAAA", "v6"
	}

	start, end := answershare.Window(time.Now())

	in := answershare.Input{}

	g, gctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		q := ntpdb.NewWrappedQuerier(ntpdb.New(srv.db))
		if _, err := q.GetServerNetspeed(gctx, serverIP); err != nil {
			// pgx.ErrNoRows: not a server
			return err
		}
		zones, err := q.GetServerZoneNames(gctx, serverIP)
		if err != nil {
			return fmt.Errorf("GetServerZoneNames: %w", err)
		}
		in.Zones = zones
		return nil
	})

	g.Go(func() error {
		var err error
		in.ServerLog, err = srv.ch.ServerNetspeedLog(gctx, serverIP, start, end)
		return err
	})

	g.Go(func() error {
		var err error
		in.GlobalTotal, err = srv.globalTotals.get(gctx, qtype, start, end, srv.ch.GlobalAnswerTotal)
		return err
	})

	if err := g.Wait(); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return c.String(http.StatusNotFound, "Not found")
		}
		log.ErrorContext(ctx, "dns answers by zone", "err", err)
		return c.String(http.StatusInternalServerError, "database error")
	}

	if len(in.Zones) > 0 {
		g, gctx := errgroup.WithContext(ctx)

		g.Go(func() error {
			var err error
			in.Buckets, err = srv.ch.ZoneAnswerBuckets(gctx, serverIP, qtype, in.Zones, start, end)
			return err
		})

		g.Go(func() error {
			var err error
			in.ZoneLog, err = srv.ch.ZoneNetspeedLog(gctx, ipVersion, in.Zones, start, end)
			return err
		})

		if err := g.Wait(); err != nil {
			log.ErrorContext(ctx, "dns answers by zone", "err", err)
			return c.String(http.StatusInternalServerError, "database error")
		}
	}

	resp := answershare.Compute(in)
	resp.PointSymbol = pointSymbol

	c.Response().Header().Set("Cache-Control", "public,max-age=1800")

	return c.JSONPretty(http.StatusOK, resp, "")
}
