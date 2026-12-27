// Package monitorapi:
//
//	monitor := monitorapi.New(monitorapi.Config{Router: r, DB: db.DB, Dialect: string(db.Dialect), Admin: perms.Require("monitor", "manage")})
//	slog.SetDefault(slog.New(monitor.Logs(slog.Default().Handler()))) // before the other modules
//	err := monitor.Init()
//	defer monitor.Close(ctx)
//
// Routes: GET /admin/monitor  GET /api/monitor?days=7
// Custom: Config{Slow: 500 * time.Millisecond, Skip: []string{"/art/"}}
package monitorapi

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	componentui "github.com/SORNISITH/component-ui"
	dbtable "github.com/SORNISITH/db-table"
	"github.com/gin-gonic/gin"
)

// Problem [Public]: one kind of error; the same message counts as one.
type Problem struct {
	ID      string `db:"id,key,size=40" json:"id"`
	Message string `db:"message,size=300" json:"message"`
	Detail  string `db:"detail" json:"detail"` // from the last time
	Hits    int64  `db:"hits" json:"hits"`
	FirstAt int64  `db:"first_at" json:"first_at"` // UnixMilli
	LastAt  int64  `db:"last_at,index" json:"last_at"`
}

// Page [Public]: how fast one route is.
type Page struct {
	ID      string `db:"id,key,size=300" json:"-"` // "2026-12-27 GET /p/:slug"
	Day     string `db:"day,size=10,index" json:"-"`
	Route   string `db:"route,size=280" json:"route"`
	Hits    int64  `db:"hits" json:"hits"`
	Failed  int64  `db:"failed" json:"failed"` // status 500 and more
	Slow    int64  `db:"slow" json:"slow"`     // slower than Config.Slow
	TotalMS int64  `db:"total_ms" json:"-"`
	MaxMS   int64  `db:"max_ms" json:"max_ms"`
}

// Average [Public]: milliseconds for one request.
func (p Page) Average() int64 { return p.TotalMS / max(p.Hits, 1) }

// Report [Public]: what happened in the last days.
type Report struct {
	Days     int       `json:"days"`
	Hits     int64     `json:"hits"`
	Failed   int64     `json:"failed"`
	Problems []Problem `json:"problems"` // newest first, 100 at most
	Pages    []Page    `json:"pages"`    // slowest first, 100 at most
}

// Config [Public]: settings and dependencies.
type Config struct {
	Router  gin.IRouter     // required, measures all routes that are added after Init
	DB      *sql.DB         // required
	Dialect string          // "sqlite" (default) | "postgres" | "mysql"
	Table   string          // "nz_monitor" (default), also "nz_monitor_pages"
	Prefix  string          // "/api/monitor" (default)
	Page    string          // "/admin/monitor" (default)
	Admin   gin.HandlerFunc // perms.Require("monitor", "manage"); nil -> no routes
	Slow    time.Duration   // time.Second (default)
	Skip    []string        // []string{"/art/"}, starts of paths that are not measured
	Keep    time.Duration   // 30 * 24 * time.Hour (default), older data is deleted
	Every   time.Duration   // 10 * time.Second (default), how often it saves
	Logger  *slog.Logger    // slog.Default() (default)
}

// Module [Public]: collects errors and slow pages.
type Module struct {
	config   Config
	problems dbtable.Table[Problem]
	pages    dbtable.Table[Page]

	mu          sync.Mutex // for the two maps
	newProblems map[string]Problem
	newPages    map[string]Page
	saving      sync.Mutex // one save at a time
	cleaned     time.Time
	stop        chan struct{}
	stopOnce    sync.Once
	stopped     sync.WaitGroup
}

//go:embed web/page.html
var pageHTML string

var page = template.Must(template.New("page.html").Funcs(componentui.Funcs()).Funcs(template.FuncMap{
	"when": func(ms int64) string { return time.UnixMilli(ms).Format("2006-01-02 15:04") },
}).Parse(pageHTML))

// most is the number of different errors in memory.
const most = 500

// New [Public]: creates the module.
func New(config Config) *Module {
	for value, fallback := range map[*string]string{&config.Dialect: "sqlite", &config.Table: "nz_monitor", &config.Prefix: "/api/monitor", &config.Page: "/admin/monitor"} {
		if *value == "" {
			*value = fallback
		}
	}
	for value, fallback := range map[*time.Duration]time.Duration{&config.Slow: time.Second, &config.Keep: 30 * 24 * time.Hour, &config.Every: 10 * time.Second} {
		if *value <= 0 {
			*value = fallback
		}
	}
	return &Module{
		config: config, newProblems: map[string]Problem{}, newPages: map[string]Page{}, stop: make(chan struct{}),
		problems: dbtable.Table[Problem]{DB: config.DB, Dialect: config.Dialect, Name: config.Table},
		pages:    dbtable.Table[Page]{DB: config.DB, Dialect: config.Dialect, Name: config.Table + "_pages"},
	}
}

// Init [Public]: creates the tables, starts to measure and mounts the routes.
func (m *Module) Init() error {
	c := m.config
	if c.Router == nil || c.DB == nil {
		return errors.New("monitor-api: Router and DB are required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := errors.Join(m.problems.Sync(ctx), m.pages.Sync(ctx)); err != nil {
		return fmt.Errorf("monitor-api: %w", err)
	}
	c.Router.Use(m.measure)
	if c.Admin != nil {
		c.Router.GET(c.Prefix, c.Admin, m.handleReport)
		c.Router.GET(c.Page, c.Admin, m.handlePage)
	}
	m.stopped.Go(m.work)
	return nil
}

// Close [Public]: saves the last numbers; call it before the database closes.
func (m *Module) Close(ctx context.Context) error {
	m.stopOnce.Do(func() { close(m.stop) })
	m.stopped.Wait()
	return m.save(ctx)
}

// work [Private]: saves again and again until Close.
func (m *Module) work() {
	tick := time.NewTicker(m.config.Every)
	defer tick.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-tick.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := m.save(ctx); err != nil {
			m.logger().Warn("monitor-api: save, it tries again", "error", err)
		}
		cancel()
	}
}

// logger [Private]: the logger of the app, also when it is set after New.
func (m *Module) logger() *slog.Logger {
	if m.config.Logger != nil {
		return m.config.Logger
	}
	return slog.Default()
}

// measure [Private]: counts one request and its time; it never stops the page.
func (m *Module) measure(c *gin.Context) {
	start, finished := time.Now(), false
	defer func() { // also after a panic
		route := c.FullPath()
		if route == "" || strings.HasPrefix(c.Writer.Header().Get("Content-Type"), "text/event-stream") ||
			slices.ContainsFunc(m.config.Skip, func(skip string) bool { return strings.HasPrefix(c.Request.URL.Path, skip) }) {
			return
		}
		took := time.Since(start)
		p := Page{Route: cut(c.Request.Method+" "+route, 280), Day: start.Format(time.DateOnly), Hits: 1, TotalMS: took.Milliseconds(), MaxMS: took.Milliseconds()}
		p.ID = p.Day + " " + p.Route
		if !finished || c.Writer.Status() >= 500 {
			p.Failed = 1
		}
		if took > m.config.Slow {
			p.Slow = 1
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		m.addPage(p)
	}()
	c.Next()
	finished = true
}

// addPage [Private]: adds numbers in memory; the caller holds mu.
func (m *Module) addPage(p Page) {
	if old, ok := m.newPages[p.ID]; ok {
		p.Hits, p.Failed, p.Slow, p.TotalMS, p.MaxMS = p.Hits+old.Hits, p.Failed+old.Failed, p.Slow+old.Slow, p.TotalMS+old.TotalMS, max(p.MaxMS, old.MaxMS)
	}
	m.newPages[p.ID] = p
}

// addProblem [Private]: adds an error in memory; the caller holds mu.
// shortcut: 500 different errors between two saves, more are only in the log.
func (m *Module) addProblem(p Problem) {
	old, ok := m.newProblems[p.ID]
	if !ok && len(m.newProblems) >= most {
		return
	}
	if ok {
		if old.LastAt > p.LastAt {
			p.LastAt, p.Detail = old.LastAt, old.Detail
		}
		p.Hits, p.FirstAt = p.Hits+old.Hits, min(p.FirstAt, old.FirstAt)
	}
	m.newProblems[p.ID] = p
}

// save [Private]: writes the numbers from memory to the database; what fails stays in memory.
func (m *Module) save(ctx context.Context) error {
	m.saving.Lock()
	defer m.saving.Unlock()
	m.mu.Lock()
	problems, pages := m.newProblems, m.newPages
	m.newProblems, m.newPages = map[string]Problem{}, map[string]Page{}
	m.mu.Unlock()
	var err error
	for id, p := range problems {
		if err = write(ctx, m.problems, p, "UPDATE {t} SET hits = hits + ?, detail = ?, last_at = ? WHERE id = ?", p.Hits, p.Detail, p.LastAt, id); err != nil {
			break
		}
		delete(problems, id)
	}
	for id, p := range pages {
		if err != nil {
			break
		}
		if err = write(ctx, m.pages, p, "UPDATE {t} SET hits = hits + ?, failed = failed + ?, slow = slow + ?, total_ms = total_ms + ?, max_ms = CASE WHEN max_ms < ? THEN ? ELSE max_ms END WHERE id = ?",
			p.Hits, p.Failed, p.Slow, p.TotalMS, p.MaxMS, p.MaxMS, id); err == nil {
			delete(pages, id)
		}
	}
	if err != nil {
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, p := range problems {
			m.addProblem(p)
		}
		for _, p := range pages {
			m.addPage(p)
		}
		return err
	}
	if time.Since(m.cleaned) < time.Hour {
		return nil
	}
	oldest := time.Now().Add(-m.config.Keep)
	_, err = m.problems.Exec(ctx, "DELETE FROM {t} WHERE last_at < ?", oldest.UnixMilli())
	_, err2 := m.pages.Exec(ctx, "DELETE FROM {t} WHERE day < ?", oldest.Format(time.DateOnly))
	if err = errors.Join(err, err2); err == nil {
		m.cleaned = time.Now()
	}
	return err
}

// write [Private]: changes a row, or makes it.
func write[T any](ctx context.Context, table dbtable.Table[T], row T, update string, args ...any) error {
	var failed error
	for range 2 { // the second time: another server made the row
		if n, err := table.Exec(ctx, update, args...); err != nil || n > 0 {
			return err
		}
		if failed = table.Insert(ctx, row); failed == nil {
			return nil
		}
	}
	return failed
}

// Report [Public]: errors and pages of the last days, today included; 7 (default), 90 at most.
func (m *Module) Report(ctx context.Context, days int) (Report, error) {
	if days <= 0 {
		days = 7
	}
	out := Report{Days: min(days, 90), Pages: []Page{}}
	if err := m.save(ctx); err != nil {
		return out, err
	}
	now := time.Now()
	from := time.Date(now.Year(), now.Month(), now.Day()-out.Days+1, 0, 0, 0, 0, now.Location())
	var err error
	if out.Problems, err = m.problems.Find(ctx, "WHERE last_at >= ? ORDER BY last_at DESC LIMIT 100", from.UnixMilli()); err != nil {
		return out, err
	}
	rows, err := m.pages.Find(ctx, "WHERE day >= ?", from.Format(time.DateOnly))
	if err != nil {
		return out, err
	}
	place := map[string]int{}
	for _, p := range rows {
		out.Hits, out.Failed = out.Hits+p.Hits, out.Failed+p.Failed
		i, ok := place[p.Route]
		if !ok {
			place[p.Route] = len(out.Pages)
			out.Pages = append(out.Pages, p)
			continue
		}
		o := &out.Pages[i]
		o.Hits, o.Failed, o.Slow, o.TotalMS, o.MaxMS = o.Hits+p.Hits, o.Failed+p.Failed, o.Slow+p.Slow, o.TotalMS+p.TotalMS, max(o.MaxMS, p.MaxMS)
	}
	slices.SortFunc(out.Pages, func(a, b Page) int {
		return cmp.Or(cmp.Compare(b.Average(), a.Average()), cmp.Compare(b.MaxMS, a.MaxMS), cmp.Compare(a.Route, b.Route))
	})
	out.Pages = out.Pages[:min(len(out.Pages), 100)]
	return out, nil
}

// handleReport [Route]: GET /api/monitor?days=7
func (m *Module) handleReport(c *gin.Context) {
	days, _ := strconv.Atoi(c.Query("days"))
	report, err := m.Report(c.Request.Context(), days)
	if err != nil {
		m.logger().Warn("monitor-api: report", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "something went wrong, try again"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, report)
}

// handlePage [Route]: GET /admin/monitor?days=7
func (m *Module) handlePage(c *gin.Context) {
	days, _ := strconv.Atoi(c.Query("days"))
	report, err := m.Report(c.Request.Context(), days)
	var out bytes.Buffer
	if err == nil {
		err = page.Execute(&out, report)
	}
	if err != nil {
		m.logger().Warn("monitor-api: page", "error", err)
		c.String(http.StatusInternalServerError, "something went wrong, try again")
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Data(http.StatusOK, "text/html; charset=utf-8", out.Bytes())
}

// logs [Private]: log handler that also counts errors.
type logs struct {
	slog.Handler
	m    *Module
	more []slog.Attr
}

// Logs [Public]: log handler that writes to next and also counts errors; use it before Init.
func (m *Module) Logs(next slog.Handler) slog.Handler {
	if fmt.Sprintf("%T", next) == "*slog.defaultHandler" { // writes to the default logger, that would be itself
		next = slog.NewTextHandler(os.Stderr, nil)
	}
	return logs{next, m, nil}
}

// Enabled [Public]: errors always count, the rest is decided by the next handler.
func (l logs) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= slog.LevelError || l.Handler.Enabled(ctx, level)
}

// Handle [Public]: writes the log line and counts errors.
func (l logs) Handle(ctx context.Context, record slog.Record) error {
	if record.Level >= slog.LevelError {
		var detail strings.Builder
		for _, attr := range l.more {
			fmt.Fprintf(&detail, "%s: %v\n", attr.Key, attr.Value)
		}
		record.Attrs(func(attr slog.Attr) bool {
			fmt.Fprintf(&detail, "%s: %v\n", attr.Key, attr.Value)
			return true
		})
		at := record.Time
		if at.IsZero() {
			at = time.Now()
		}
		message := cut(record.Message, 300)
		sum := sha256.Sum256([]byte(message))
		l.m.mu.Lock()
		l.m.addProblem(Problem{hex.EncodeToString(sum[:16]), message, cut(detail.String(), 4000), 1, at.UnixMilli(), at.UnixMilli()})
		l.m.mu.Unlock()
	}
	if !l.Handler.Enabled(ctx, record.Level) {
		return nil
	}
	return l.Handler.Handle(ctx, record)
}

// WithAttrs [Public]: keeps counting on loggers with extra values.
func (l logs) WithAttrs(attrs []slog.Attr) slog.Handler {
	return logs{l.Handler.WithAttrs(attrs), l.m, append(slices.Clip(l.more), attrs...)}
}

// WithGroup [Public]: keeps counting on loggers with a group.
func (l logs) WithGroup(name string) slog.Handler {
	return logs{l.Handler.WithGroup(name), l.m, l.more}
}

// cut [Private]: a text that every database can save, with this many letters at most.
func cut(text string, letters int) string {
	text = strings.ReplaceAll(strings.ToValidUTF8(text, "?"), "\x00", "")
	if len(text) <= letters {
		return text
	}
	all := []rune(text)
	return string(all[:min(len(all), letters)])
}
