package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/labstack/echo/v5"
	"golang.org/x/sync/errgroup"

	"go.ntppool.org/data-api/answershare"
	"go.ntppool.org/data-api/ntpdb"
)

// dnsAnswersByZone is the calculation and format by answering zone, over a
// fixed 72-hour window with the netspeed in effect in each 5-minute bucket.
func (srv *Server) dnsAnswersByZone(ctx context.Context, c *echo.Context, log *slog.Logger, ip netip.Addr) error {
	serverIP := ip.String()

	qtype, ipVersion := answerQtype(ip), ntpdb.ServersIpVersionV4
	if ip.Is6() {
		ipVersion = ntpdb.ServersIpVersionV6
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
		if len(zones) == 0 {
			return nil
		}

		// The zone queries only need the zones, so they start here rather
		// than wait for the other queries.
		g.Go(func() error {
			var err error
			in.Buckets, err = srv.ch.ZoneAnswerBuckets(gctx, serverIP, qtype, zones, start, end)
			return err
		})
		g.Go(func() error {
			var err error
			in.ZoneLog, err = srv.ch.ZoneNetspeedLog(gctx, string(ipVersion), zones, start, end)
			return err
		})
		return nil
	})

	g.Go(func() error {
		var err error
		in.ServerLog, err = srv.ch.ServerNetspeedLog(gctx, serverIP, start, end)
		return err
	})

	g.Go(func() error {
		var err error
		in.ServerTotal, err = srv.ch.ServerAnswerTotal(gctx, serverIP, qtype, start, end)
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

	c.Response().Header().Set("Cache-Control", "public,max-age=1800")

	return c.JSONPretty(http.StatusOK, answershare.Compute(in), "")
}
