# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

The **NTP Pool data API server**: a Go REST API (Echo v5) behind ntppool.org. It reads operational data (servers, zones, monitors) from PostgreSQL and analytics data (DNS query logs, log scores) from ClickHouse. Endpoints are documented in `API.md`.

## Commands

```bash
make sqlc          # sqlc compile + generate, then go generate ./ntpdb (otel.go)
make generate      # make sqlc, then go generate ./...
go run . server    # run locally; reads ./database.yaml (override with --database-config)
go test ./...
go test ./chdb -run TestLogscoresWeekBound   # single test
gofumpt -w <files>
```

sqlc and gowrap are `tool` entries in `go.mod` (run as `go tool sqlc`, `go tool github.com/hexdigest/gowrap/cmd/gowrap`). Always regenerate through `make sqlc` rather than calling sqlc alone: `ntpdb/otel.go` is generated from the local `ntpdb/opentelemetry.gowrap` template via the `//go:generate` line in `ntpdb/dbconn.go`, and skipping that step leaves `otel.go` out of sync with `querier.go`.

## Architecture

### PostgreSQL (`ntpdb/`)
- `schema.sql` (a pg_dump) + `query.sql` → sqlc (`engine: postgresql`, `sql_package: pgx/v5`) → `ntpdb/{db,models,querier,query.sql}.go`. Type overrides in `sqlc.yaml` map `bigint` to Go `int` and `log_scores.attributes` to `go.ntppool.org/common/types.LogScoreAttributes`.
- Generated files carry a `Code generated ... DO NOT EDIT` header. The other files in `ntpdb/` (`tx.go`, `dbconn.go`, `monitor.go`, `server.go`, `zone_stats.go`) are hand-written.
- `OpenDB` returns a `*pgxpool.Pool` via `go.ntppool.org/common/database/pgdb`, configured from the top-level keys of `database.yaml` (`user`, `pass`, `host`, `port`, `name`, `sslmode`).
- `tx.go` defines `QuerierTx` (the `Querier` interface plus `Begin`/`Commit`/`Rollback`/`Conn`); `otel.go` wraps it with tracing spans.
- Handlers check for missing rows with `errors.Is(err, pgx.ErrNoRows)`.

### ClickHouse (`chdb/`)
- Two connections, `Logs` (DNS query data) and `Scores` (log scores), configured under `clickhouse.logs` and `clickhouse.scores` in the same `database.yaml`.
- Schemas/DDL for the ClickHouse databases are maintained in `../ch-schema`, not in this repository.
- Queries are hand-written SQL, not sqlc. `chdb/logscores.go` adds `toStartOfWeek(ts)` bounds so queries can use the `log_scores` primary key; keep them when changing those queries.
- Log score rows are scanned into ClickHouse-typed locals (unsigned ints) and converted to `ntpdb.LogScore` (`scanLogScore`), so the history code uses the same model for both backends.

### Score history: two backends
`/api/server/scores/:server/:mode` (`server/history.go`) reads from ClickHouse by default, or from PostgreSQL when `?source=m` is passed. With no `source` parameter, the `default_source` environment variable decides. `logscores/history.go` has both implementations (`GetHistoryClickHouse`, `GetHistoryPostgres`).

### HTTP server (`server/`)
- The API server is built with `go.ntppool.org/common/ekko` (`newEkko` in `server/server.go`), which adds the otel, access log, Prometheus, recover, gzip and security header middleware. The ekko name `dataapi` is the Prometheus subsystem (`dataapi_requests_total`, `dataapi_request_duration_seconds`; the Grafana dashboards and alerts in flux-ntp and flux query these) and the `Server:` header prefix.
- Routes, the CORS middleware and the `/api/data/` prefix handling (`server/apidata.go`) are registered in `setupRoutes` (`server/server.go`); each handler lives in its own file (`zones.go`, `dnsanswers.go`, `history.go`, `grafana.go`, `graph_image.go`).
- Ports: 8030 API, 9019 health checks (pings PostgreSQL and both ClickHouse connections, `healthcheck.go`), 9020 Prometheus metrics.
- Logging, tracing, metrics, health, XFF (Fastly) and version handling come from `go.ntppool.org/common`.
- CLI entry point is cobra: `main.go` → `cmd/root.go` → `cmd/servercmd.go`.

## Configuration

`database.yaml` holds credentials for both databases. It is untracked; in development the PostgreSQL credentials come from Vault (`vault read database/creds/ntp-askntp`).

## CI

Woodpecker (`.woodpecker.yaml`) uses woodpecker-std markers (`go-test`, `go-build`, `docker`), expanded by the woodpecker-std config extension (docs in `../woodpecker-std/docs`). `go-test` downloads modules (`private_modules` for the `go.ntppool.org` modules on gitea.develooper.com), then runs `go test -v ./...` and `go build ./...`. `go-build` builds `dist/data-api`, which the `Dockerfile` copies; `docker` builds the image with kaniko and pushes `ntppool/data-api` (dry run on pull requests).
