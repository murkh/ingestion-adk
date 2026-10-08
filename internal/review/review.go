// Package review serves the human-in-the-loop review pages at /review/ inside the ADK web launcher.
package review

import (
	"embed"
	"errors"
	"html/template"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/mux"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/adk/v2/cmd/launcher"

	"ingestion-adk/internal/sqlingest"
	"ingestion-adk/internal/store"
)

//go:embed templates/*.html
var templatesFS embed.FS

// Sublauncher plugs the review pages into the ADK web launcher (`web ... review`).
type Sublauncher struct {
	Store       *store.Store
	Src         *pgxpool.Pool // source DB, introspected read-only
	LLMModel    string
	LangfuseURL string
}

func (s *Sublauncher) Keyword() string                       { return "review" }
func (s *Sublauncher) Parse(args []string) ([]string, error) { return args, nil }
func (s *Sublauncher) CommandLineSyntax() string             { return "    (no flags)\n" }
func (s *Sublauncher) SimpleDescription() string {
	return "starts the ingestion review pages at /review/"
}
func (s *Sublauncher) UserMessage(webURL string, p func(v ...any)) {
	p("       review: " + webURL + "/review/")
}

func (s *Sublauncher) SetupSubrouters(router *mux.Router, _ *launcher.Config) error {
	gin.SetMode(gin.ReleaseMode)
	g := gin.New()
	g.Use(gin.Logger(), gin.Recovery())
	g.SetHTMLTemplate(template.Must(template.ParseFS(templatesFS, "templates/*.html")))
	g.GET("/review/", s.home)
	g.GET("/review/tables", s.tables)
	g.POST("/review/introspect", s.introspect)
	g.GET("/review/tables/:name", s.table)
	g.POST("/review/tables/:name/include", s.setIncluded)
	router.PathPrefix("/review/").Handler(g)
	return nil
}

func (s *Sublauncher) renderTables(c *gin.Context, status int, errMsg string) {
	ts, err := s.Store.Tables(c)
	if err != nil {
		errMsg = err.Error()
	}
	c.HTML(status, "tables.html", gin.H{"Title": "Tables", "Tables": ts, "Error": errMsg})
}

func (s *Sublauncher) tables(c *gin.Context) { s.renderTables(c, http.StatusOK, "") }

func (s *Sublauncher) introspect(c *gin.Context) {
	infos, err := sqlingest.Introspect(c, s.Src, c.PostForm("schema"))
	if err == nil {
		err = s.Store.UpsertTableInfos(c, infos)
	}
	if err != nil {
		s.renderTables(c, http.StatusBadRequest, "Introspection failed: "+err.Error())
		return
	}
	c.Redirect(http.StatusSeeOther, "/review/tables")
}

func (s *Sublauncher) setIncluded(c *gin.Context) {
	if err := s.Store.SetIncluded(c, c.Param("name"), c.PostForm("included") == "true"); err != nil {
		s.renderTables(c, http.StatusBadRequest, err.Error())
		return
	}
	c.Redirect(http.StatusSeeOther, "/review/tables")
}

func (s *Sublauncher) table(c *gin.Context) {
	t, err := s.Store.Table(c, c.Param("name"))
	if errors.Is(err, pgx.ErrNoRows) {
		c.String(http.StatusNotFound, "table %q not introspected", c.Param("name"))
		return
	}
	if err != nil {
		c.String(http.StatusInternalServerError, err.Error())
		return
	}
	c.HTML(http.StatusOK, "table.html", gin.H{"Title": t.Name, "T": t})
}

func (s *Sublauncher) home(c *gin.Context) {
	h, err := s.Store.Health(c)
	c.HTML(http.StatusOK, "home.html", gin.H{
		"Title":       "Home",
		"DBError":     err,
		"Counts":      h.TableCounts,
		"EmbedModel":  s.Store.Emb.Model,
		"Dim":         s.Store.Dim,
		"LLMModel":    s.LLMModel,
		"LangfuseURL": s.LangfuseURL,
	})
}
