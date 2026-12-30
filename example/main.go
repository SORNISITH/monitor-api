// Demo of monitor-api: go run ./example, then open http://127.0.0.1:8158
package main

import (
	"context"
	"database/sql"
	_ "embed"
	"html/template"
	"log"
	"log/slog"
	"net/http"
	"time"

	monitorapi "github.com/SORNISITH/monitor-api"
	themeui "github.com/SORNISITH/theme-ui"
	"github.com/gin-gonic/gin"
	_ "modernc.org/sqlite"
)

//go:embed index.html
var pageText string

var page = template.Must(template.New("page").Parse(pageText))

// check [Private]: stops the demo on a setup error.
func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	db, err := sql.Open("sqlite", ":memory:")
	check(err)
	db.SetMaxOpenConns(1)

	r := gin.New()
	check(themeui.New(themeui.Config{Router: r, Pick: func(c *gin.Context) themeui.Theme {
		name, _ := c.Cookie("theme")
		theme, _ := themeui.Find(name)
		return theme
	}}).Init())

	monitor := monitorapi.New(monitorapi.Config{
		Router: r, DB: db, Dialect: "sqlite", Admin: func(*gin.Context) {},
		Slow: 50 * time.Millisecond, Every: 100 * time.Millisecond,
	})
	slog.SetDefault(slog.New(monitor.Logs(slog.Default().Handler())))
	check(monitor.Init())

	r.GET("/", func(c *gin.Context) {
		if name, set := c.GetQuery("theme"); set {
			if theme, ok := themeui.Find(name); ok {
				c.SetCookie("theme", theme.Name, 0, "/", "", false, true)
			} else {
				c.SetCookie("theme", "", -1, "/", "", false, true)
			}
			c.Redirect(http.StatusSeeOther, "/")
			return
		}
		name, _ := c.Cookie("theme")
		theme, _ := themeui.Find(name)
		c.Header("Content-Type", "text/html; charset=utf-8")
		if err := page.Execute(c.Writer, gin.H{"Themes": themeui.Themes, "Theme": theme}); err != nil {
			log.Print(err)
		}
	})
	r.GET("/demo/slow", func(c *gin.Context) {
		time.Sleep(120 * time.Millisecond)
		c.String(http.StatusOK, "slow page")
	})
	r.GET("/demo/fail", func(c *gin.Context) {
		c.String(http.StatusInternalServerError, "failed page")
	})
	slog.Error("demo: payment failed", "order", "A-1001")

	err = r.Run("127.0.0.1:8158")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	check(monitor.Close(ctx))
	check(err)
}
