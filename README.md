# monitor-api: Errors and slow pages

**[Example](https://sornisith.github.io/example/monitor-api)**

Shows what goes wrong in your app: errors from the log, counted by message, and how fast every page is. Data stays in your own database, old data is deleted by itself.

![monitor-api](screenshot.png)

## Configuration

```go
monitor := monitorapi.New(monitorapi.Config{Router: r, DB: db.DB, Dialect: string(db.Dialect), Admin: perms.Require("monitor", "manage")})
slog.SetDefault(slog.New(monitor.Logs(slog.Default().Handler()))) // before the other modules
err := monitor.Init()                                             // before the pages
defer monitor.Close(ctx)                                          // before the database closes
```

Open `/admin/monitor`.

### Config

| Field | Type | Default |
| --- | --- | --- |
| `Router` | `gin.IRouter` | required; measures routes that are added after `Init` |
| `DB` | `*sql.DB` | required |
| `Dialect` | `string` | `"sqlite"`, `"postgres"`, `"mysql"` |
| `Table` | `string` | `"nz_monitor"`, also `"nz_monitor_pages"` |
| `Prefix` | `string` | `"/api/monitor"` |
| `Page` | `string` | `"/admin/monitor"` |
| `Admin` | `gin.HandlerFunc` | none = no routes |
| `Slow` | `time.Duration` | 1 second |
| `Skip` | `[]string` | none; starts of paths that are not measured |
| `Keep` | `time.Duration` | 30 days |
| `Every` | `time.Duration` | 10 seconds; how often it saves |
| `Logger` | `*slog.Logger` | `slog.Default()` |

## Custom

```go
report, err := monitor.Report(ctx, 7) // your own page
fmt.Println(report.Failed, "failed requests")

slog.Error("payment failed", "order", id) // one more in the list
```

With `app-kit`:

```go
appkit.Config{BeforeLogin: func(kit *appkit.Kit) error {
	monitor = monitorapi.New(monitorapi.Config{Router: kit.Router, DB: kit.DB.DB, Dialect: string(kit.DB.Dialect),
		Admin: func(c *gin.Context) { kit.Perms.Require("monitor", "manage")(c) }}) // Perms is ready later
	slog.SetDefault(slog.New(monitor.Logs(slog.Default().Handler())))
	return monitor.Init()
}}
```

## API

- `monitorapi.New(config Config) *Module`, `(m *Module) Init() error`, `Close(ctx) error`
- `Logs(next slog.Handler) slog.Handler`
- `Report(ctx, days int) (Report, error)`: `Hits`, `Failed`, `Problems`, `Pages`; 7 days, 90 at most
- `Problem`: `Message`, `Detail`, `Hits`, `FirstAt`, `LastAt`; `Page`: `Route`, `Hits`, `Failed`, `Slow`, `MaxMS`, `Average()`

## Endpoints

| Method | Path | Returns |
| --- | --- | --- |
| `GET` | `/admin/monitor?days=7` | the page |
| `GET` | `/api/monitor?days=7` | `{"days": 7, "hits": 120, "failed": 1, "problems": [...], "pages": [...]}` |

## Limits

- Not for "is the site up?": when the app is down, this is down too. Use a service that opens `/healthz` from outside.
- A crash loses the numbers of the last 10 seconds.
- Do not write passwords or personal data in the log: the last details of an error are saved.
- Live routes (`text/event-stream`) and addresses without a route are not measured.
