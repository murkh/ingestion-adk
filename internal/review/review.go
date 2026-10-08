// Package review serves the human-in-the-loop review pages at /review/ inside the ADK web launcher.
package review

import (
	"context"
	"embed"
	"errors"
	"html/template"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/mux"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
	"google.golang.org/adk/v2/agent"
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
	Describer   agent.Agent
	LLMModel    string
	LangfuseURL string

	running sync.Map // table name → true while a describe run is queued or running
	failed  sync.Map // table name → error of its last describe run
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
	g.POST("/review/describe-pending", s.describePending)
	g.POST("/review/tables/:name/describe", s.describeTable)
	g.POST("/review/tables/:name/doc", s.saveDoc)
	g.POST("/review/tables/:name/approve", s.approve)
	router.PathPrefix("/review/").Handler(g)
	return nil
}

// describe queues describe runs for tables not already running and returns at once; at most 4 run
// concurrently. Progress and failures show on refresh.
func (s *Sublauncher) describe(names ...string) {
	var queued []string
	for _, n := range names {
		if _, busy := s.running.LoadOrStore(n, true); !busy {
			s.failed.Delete(n)
			queued = append(queued, n)
		}
	}
	go func() {
		var g errgroup.Group
		g.SetLimit(4)
		for _, n := range queued {
			g.Go(func() error {
				defer s.running.Delete(n)
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
				defer cancel()
				if err := sqlingest.Describe(ctx, s.Describer, s.Store, n); err != nil {
					log.Printf("describe %s: %v", n, err)
					s.failed.Store(n, err.Error())
				}
				return nil
			})
		}
		g.Wait()
	}()
}

func isRunning(m *sync.Map, name string) bool {
	_, ok := m.Load(name)
	return ok
}

func (s *Sublauncher) describePending(c *gin.Context) {
	ts, err := s.Store.Tables(c)
	if err != nil {
		s.renderTables(c, http.StatusInternalServerError, err.Error())
		return
	}
	var pending []string
	for _, t := range ts {
		if t.Included && t.Status == "new" {
			pending = append(pending, t.Name)
		}
	}
	s.describe(pending...)
	c.Redirect(http.StatusSeeOther, "/review/tables")
}

func (s *Sublauncher) renderTables(c *gin.Context, status int, errMsg string) {
	ts, err := s.Store.Tables(c)
	if err != nil {
		errMsg = err.Error()
	}
	running, failed := map[string]bool{}, map[string]string{}
	s.running.Range(func(k, _ any) bool { running[k.(string)] = true; return true })
	s.failed.Range(func(k, v any) bool { failed[k.(string)] = v.(string); return true })
	c.HTML(status, "tables.html", gin.H{"Title": "Tables", "Tables": ts, "Error": errMsg, "Running": running, "Failed": failed})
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

func (s *Sublauncher) table(c *gin.Context) { s.renderTable(c, http.StatusOK, "") }

// loadTable fetches the :name table or writes a 404/500 and returns false.
func (s *Sublauncher) loadTable(c *gin.Context) (store.Table, bool) {
	t, err := s.Store.Table(c, c.Param("name"))
	if errors.Is(err, pgx.ErrNoRows) {
		c.String(http.StatusNotFound, "table %q not introspected", c.Param("name"))
		return t, false
	}
	if err != nil {
		c.String(http.StatusInternalServerError, err.Error())
		return t, false
	}
	return t, true
}

func (s *Sublauncher) renderTable(c *gin.Context, status int, errMsg string) {
	t, ok := s.loadTable(c)
	if !ok {
		return
	}
	gl, err := s.Store.Glossary(c, t.Name)
	if err != nil {
		errMsg = err.Error()
	}
	failed, _ := s.failed.Load(t.Name)
	c.HTML(status, "table.html", gin.H{"Title": t.Name, "T": t, "Glossary": gl, "Error": errMsg,
		"Running": isRunning(&s.running, t.Name), "Failed": failed})
}

func (s *Sublauncher) redirectTable(c *gin.Context) {
	c.Redirect(http.StatusSeeOther, "/review/tables/"+c.Param("name"))
}

func (s *Sublauncher) describeTable(c *gin.Context) {
	t, ok := s.loadTable(c)
	if !ok {
		return
	}
	if !t.Included {
		s.renderTable(c, http.StatusBadRequest, "Table is excluded; include it before describing.")
		return
	}
	s.describe(t.Name)
	s.redirectTable(c)
}

// saveDoc stores the edited description, column descriptions and answers (answers also go to the glossary).
func (s *Sublauncher) saveDoc(c *gin.Context) {
	t, ok := s.loadTable(c)
	if !ok {
		return
	}
	cols, answers := c.PostFormArray("col"), c.PostFormArray("answer")
	switch {
	case isRunning(&s.running, t.Name):
		s.renderTable(c, http.StatusConflict, "A describe run is in progress; wait for it to finish.")
		return
	case t.Doc == nil || len(cols) != len(t.Doc.Columns) || len(answers) != len(t.Doc.Questions):
		s.renderTable(c, http.StatusConflict, "The doc changed since this page was loaded; nothing saved, re-enter your edits.")
		return
	}
	doc := *t.Doc
	doc.Description = strings.TrimSpace(c.PostForm("description"))
	for i := range doc.Columns {
		doc.Columns[i].Description = strings.TrimSpace(cols[i])
	}
	for i := range doc.Questions {
		doc.Questions[i].Answer = strings.TrimSpace(answers[i])
	}
	if err := s.Store.SaveDoc(c, t.Name, doc); err != nil {
		s.renderTable(c, http.StatusInternalServerError, err.Error())
		return
	}
	s.redirectTable(c)
}

// approve sets doc_approved; blocked while a run is in progress or any question is unanswered.
func (s *Sublauncher) approve(c *gin.Context) {
	t, ok := s.loadTable(c)
	if !ok {
		return
	}
	msg := ""
	switch {
	case isRunning(&s.running, t.Name):
		msg = "A describe run is in progress."
	case t.Doc == nil || t.Doc.Description == "":
		msg = "Nothing to approve: describe the table first."
	default:
		for _, q := range t.Doc.Questions {
			if q.Answer == "" {
				msg = "Answer every question (and Save) before approving."
				break
			}
		}
	}
	if msg == "" {
		if err := s.Store.SetStatus(c, t.Name, "doc_approved"); err != nil {
			msg = err.Error()
		}
	}
	if msg != "" {
		s.renderTable(c, http.StatusBadRequest, "Not approved: "+msg)
		return
	}
	s.redirectTable(c)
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
