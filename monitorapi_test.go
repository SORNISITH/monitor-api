package monitorapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dbconnector "github.com/SORNISITH/db-connector"
	"github.com/gin-gonic/gin"
)

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func eachDatabase(t *testing.T, test func(t *testing.T, config Config)) {
	gin.SetMode(gin.TestMode)
	for name, dsn := range map[string]string{
		"sqlite":   filepath.Join(t.TempDir(), "test.db"),
		"postgres": env("DB_TEST_POSTGRES_DSN", "postgres://nzshare:nzshare@127.0.0.1:5432/nzshare?sslmode=disable"),
		"mysql":    env("DB_TEST_MYSQL_DSN", "nzshare:nzshare@tcp(127.0.0.1:3306)/nzshare?parseTime=true"),
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			db, err := dbconnector.Open(ctx, dbconnector.Config{Dialect: dbconnector.Dialect(name), DSN: dsn})
			if err != nil {
				if name == "sqlite" {
					t.Fatal(err)
				}
				t.Skip("no server: ", err)
			}
			table := fmt.Sprintf("nz_test_%d", time.Now().UnixNano()%1e10)
			t.Cleanup(func() {
				for _, name := range []string{table, table + "_pages"} {
					if _, err := db.DB.Exec("DROP TABLE IF EXISTS " + name); err != nil {
						t.Error(err)
					}
				}
				db.Close()
			})
			test(t, Config{DB: db.DB, Dialect: name, Table: table, Every: time.Hour})
		})
	}
}

func start(t *testing.T, config Config) (*Module, *gin.Engine, *slog.Logger) {
	t.Helper()
	r := gin.New()
	r.Use(gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, _ any) { c.AbortWithStatus(500) }))
	config.Router = r
	config.Logger = slog.New(slog.DiscardHandler)
	config.Admin = func(c *gin.Context) {
		if c.GetHeader("X-Boss") == "" {
			c.AbortWithStatus(401)
		}
	}
	m := New(config)
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close(context.Background()) })
	return m, r, slog.New(m.Logs(slog.DiscardHandler))
}

func get(r http.Handler, path string, boss bool) *httptest.ResponseRecorder {
	request := httptest.NewRequest("GET", path, nil)
	if boss {
		request.Header.Set("X-Boss", "yes")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, request)
	return w
}

func TestMonitor(t *testing.T) {
	eachDatabase(t, func(t *testing.T, config Config) {
		config.Slow, config.Skip = 20*time.Millisecond, []string{"/art/"}
		m, r, log := start(t, config)
		r.GET("/p/:slug", func(c *gin.Context) { c.String(200, "ok") })
		r.GET("/slow", func(*gin.Context) { time.Sleep(30 * time.Millisecond) })
		r.GET("/panic", func(*gin.Context) { panic("no") })
		r.GET("/live", func(c *gin.Context) { c.Header("Content-Type", "text/event-stream"); c.String(200, "") })
		r.GET("/art/:name", func(*gin.Context) {})
		for range 2 { // the second round changes the saved rows
			for _, path := range []string{"/p/a", "/p/b", "/slow", "/panic", "/live", "/art/x", "/nothing"} {
				get(r, path, false)
			}
			log.With("module", "pay").Error("payment <b>failed</b>", "error", errors.New("bad \x00 card \xff"))
			log.Info("not an error")
			if err := m.save(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		if get(r, "/api/monitor", false).Code != 401 || get(r, "/admin/monitor", false).Code != 401 {
			t.Error("open for everybody")
		}
		var report Report
		if err := json.Unmarshal(get(r, "/api/monitor", true).Body.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		pages := map[string]Page{}
		for _, p := range report.Pages {
			pages[p.Route] = p
		}
		if p := pages["GET /p/:slug"]; p.Hits != 4 || p.Failed != 0 || p.Slow != 0 {
			t.Error(p)
		}
		if p := pages["GET /slow"]; p.Hits != 2 || p.Slow != 2 || p.MaxMS < 30 || report.Pages[0].Route != "GET /slow" {
			t.Error(p, report.Pages)
		}
		if p := pages["GET /panic"]; p.Failed != 2 || report.Failed != 2 {
			t.Error(p, report.Failed)
		}
		if len(pages) != 5 { // and the two pages of the module
			t.Error(report.Pages)
		}
		if len(report.Problems) != 1 || report.Problems[0].Hits != 2 || report.Problems[0].Detail != "module: pay\nerror: bad  card ?\n" {
			t.Errorf("%+v", report.Problems)
		}
		w := get(r, "/admin/monitor?days=30", true)
		if body := w.Body.String(); w.Code != 200 || !strings.Contains(body, "payment &lt;b&gt;failed&lt;/b&gt;") || !strings.Contains(body, "GET /slow") {
			t.Error(w.Code, body)
		}

		// Old data goes away.
		if _, err := m.problems.Exec(t.Context(), "UPDATE {t} SET last_at = 1"); err != nil {
			t.Fatal(err)
		}
		m.cleaned = time.Time{}
		if err := m.save(t.Context()); err != nil {
			t.Fatal(err)
		}
		if left, err := m.problems.Find(t.Context(), ""); err != nil || len(left) != 0 {
			t.Error(left, err)
		}
	})
}

func TestTwoServersAndClose(t *testing.T) {
	eachDatabase(t, func(t *testing.T, config Config) {
		a, _, logA := start(t, config)
		b, _, logB := start(t, config)
		for range 50 {
			logA.Error("same")
			logB.Error("same")
		}
		done := make(chan error, 2)
		for _, m := range []*Module{a, b} {
			go func() { done <- m.Close(context.Background()) }()
		}
		if err := errors.Join(<-done, <-done); err != nil {
			t.Fatal(err)
		}
		if all, err := a.problems.Find(t.Context(), ""); err != nil || len(all) != 1 || all[0].Hits != 100 {
			t.Error(all, err)
		}
	})
}

func TestNothingIsLostWithoutDatabase(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m, r, log := start(t, Config{DB: db, Every: time.Hour})
	r.GET("/a", func(*gin.Context) {})
	get(r, "/a", false)
	log.Error("one")
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	if m.save(stopped) == nil {
		t.Fatal("no error")
	}
	log.Error("one")
	for i := range 2 * most {
		log.Error(fmt.Sprint("other ", i))
	}
	if len(m.newProblems) != most {
		t.Error("memory grows: ", len(m.newProblems))
	}
	report, err := m.Report(t.Context(), 1)
	if err != nil || report.Hits != 1 {
		t.Error(report.Hits, err)
	}
	if one, err := m.problems.Find(t.Context(), "WHERE message = ?", "one"); err != nil || len(one) != 1 || one[0].Hits != 2 {
		t.Error(one, err)
	}
}

func TestWrongConfig(t *testing.T) {
	if New(Config{}).Init() == nil {
		t.Error("works without Router and DB")
	}
}

func TestDefaultLogger(t *testing.T) {
	before := slog.Default()
	defer slog.SetDefault(before)
	m := New(Config{})
	slog.SetDefault(slog.New(m.Logs(slog.Default().Handler())))
	done := make(chan bool)
	go func() { slog.Error("test error, all is fine"); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the log waits for itself")
	}
	if len(m.newProblems) != 1 {
		t.Error(m.newProblems)
	}
}
