// Package review serves the human-in-the-loop review pages at /review/ inside the ADK web launcher.
package review

import (
	"context"
	"embed"
	"errors"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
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

	"ingestion-adk/internal/docingest"
	"ingestion-adk/internal/sqlingest"
	"ingestion-adk/internal/store"
)

//go:embed templates/*.html
var templatesFS embed.FS

// Sublauncher plugs the review pages into the ADK web launcher (`web ... review`).
type Sublauncher struct {
	Store       *store.Store
	Src         *pgxpool.Pool // source DB, introspected read-only
	Tools       *sqlingest.Tools
	Describer   agent.Agent
	QAGenerator agent.Agent
	Repairer    agent.Agent
	LLMModel    string
	LangfuseURL string

	running sync.Map // table name → job name while a background job is queued or running
	failed  sync.Map // table name → "job: error" of its last failed job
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
	g.POST("/review/tables/:name/qa", s.generateQA)
	g.POST("/review/tables/:name/pairs", s.editPair)
	g.POST("/review/tables/:name/approve-qa", s.approveQA)
	g.POST("/review/load-approved", s.loadApproved)
	g.GET("/review/search", s.search)
	g.GET("/review/docs", s.docs)
	g.POST("/review/docs", s.ingestDoc)
	router.PathPrefix("/review/").Handler(g)
	return nil
}

// start queues fn as a background job for each table without one running and returns at once; at
// most 4 run concurrently. One job per table at a time; progress and failures show on refresh.
func (s *Sublauncher) start(job string, fn func(ctx context.Context, table string) error, names ...string) {
	var queued []string
	for _, n := range names {
		if _, busy := s.running.LoadOrStore(n, job); !busy {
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
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
				defer cancel()
				if err := fn(ctx, n); err != nil {
					log.Printf("%s %s: %v", job, n, err)
					s.failed.Store(n, job+": "+err.Error())
				}
				return nil
			})
		}
		g.Wait()
	}()
}

func (s *Sublauncher) describe(names ...string) {
	s.start("describe", func(ctx context.Context, n string) error {
		return sqlingest.Describe(ctx, s.Describer, s.Store, n)
	}, names...)
}

func isRunning(m *sync.Map, name string) bool {
	_, ok := m.Load(name)
	return ok
}

// qaOpen reports whether a table's doc is approved, so Q→SQL pairs may be generated and edited.
func qaOpen(status string) bool {
	return slices.Contains([]string{"doc_approved", "qa_ready", "approved", "loaded"}, status)
}

// qaBlocked returns why Q→SQL actions are refused for t, or "".
func (s *Sublauncher) qaBlocked(t store.Table) string {
	switch {
	case isRunning(&s.running, t.Name):
		return "A run is in progress; wait for it to finish."
	case !t.Included:
		return "Table is excluded; include it first."
	case !qaOpen(t.Status):
		return "Approve the doc first."
	}
	return ""
}

func (s *Sublauncher) generateQA(c *gin.Context) {
	t, ok := s.loadTable(c)
	if !ok {
		return
	}
	if msg := s.qaBlocked(t); msg != "" {
		s.renderTable(c, http.StatusBadRequest, msg)
		return
	}
	s.start("generate Q→SQL", func(ctx context.Context, n string) error {
		return sqlingest.GenerateQA(ctx, s.QAGenerator, s.Repairer, s.Tools, n)
	}, t.Name)
	s.redirectTable(c)
}

// editPair applies one per-pair action (op = add, save, approve, unapprove, delete, repair). Every
// change puts the table back to qa_ready; editing a pair re-validates it and clears its approval.
func (s *Sublauncher) editPair(c *gin.Context) {
	t, ok := s.loadTable(c)
	if !ok {
		return
	}
	if msg := s.qaBlocked(t); msg != "" {
		s.renderTable(c, http.StatusBadRequest, msg)
		return
	}
	pairs, op := t.QAPairs, c.PostForm("op")
	q, sql := strings.TrimSpace(c.PostForm("question")), strings.TrimSpace(c.PostForm("sql"))
	if op == "add" || op == "save" {
		if q == "" || sql == "" {
			s.renderTable(c, http.StatusBadRequest, "Question and SQL are both required.")
			return
		}
	}
	if op == "add" {
		p := store.QAPair{Question: q, SQL: sql}
		s.Tools.Validate(c, &p)
		pairs = append(pairs, p)
	} else {
		i, err := strconv.Atoi(c.PostForm("i"))
		if err != nil || i < 0 || i >= len(pairs) || pairs[i].Question != c.PostForm("orig") {
			s.renderTable(c, http.StatusConflict, "The pairs changed since this page was loaded; nothing saved.")
			return
		}
		p := &pairs[i]
		switch op {
		case "save":
			p.Question, p.SQL, p.Approved = q, sql, false
			s.Tools.Validate(c, p)
		case "approve":
			if !p.Valid {
				s.renderTable(c, http.StatusBadRequest, "Only valid pairs can be approved.")
				return
			}
			p.Approved = true
		case "unapprove":
			p.Approved = false
		case "delete":
			pairs = slices.Delete(pairs, i, i+1)
		case "repair":
			if p.Valid {
				s.renderTable(c, http.StatusBadRequest, "The pair is valid; nothing to repair.")
				return
			}
			s.start("repair", func(ctx context.Context, n string) error { return s.repairPair(ctx, n, i, p.Question) }, t.Name)
			s.redirectTable(c)
			return
		default:
			s.renderTable(c, http.StatusBadRequest, "Unknown action.")
			return
		}
	}
	if err := s.Store.SaveQAPairs(c, t.Name, "qa_ready", pairs); err != nil {
		s.renderTable(c, http.StatusInternalServerError, err.Error())
		return
	}
	s.redirectTable(c)
}

// repairPair runs one on-demand sql_repair attempt on pair i, if it still has question q.
func (s *Sublauncher) repairPair(ctx context.Context, table string, i int, q string) error {
	t, err := s.Store.Table(ctx, table)
	if err != nil {
		return err
	}
	if i >= len(t.QAPairs) || t.QAPairs[i].Question != q {
		return errors.New("the pair changed; repair skipped")
	}
	p := &t.QAPairs[i]
	s.Tools.Repair(ctx, s.Repairer, table, p)
	p.Approved = false
	return s.Store.SaveQAPairs(ctx, table, "qa_ready", t.QAPairs)
}

// approveQA keeps only the approved pairs (valid by construction) and sets status approved.
func (s *Sublauncher) approveQA(c *gin.Context) {
	t, ok := s.loadTable(c)
	if !ok {
		return
	}
	msg := s.qaBlocked(t)
	var keep []store.QAPair
	for _, p := range t.QAPairs {
		if p.Approved {
			keep = append(keep, p)
		}
	}
	if msg == "" && len(keep) == 0 {
		msg = "Approve at least one pair first."
	}
	if msg == "" {
		if err := s.Store.SaveQAPairs(c, t.Name, "approved", keep); err != nil {
			msg = err.Error()
		}
	}
	if msg != "" {
		s.renderTable(c, http.StatusBadRequest, "Not approved: "+msg)
		return
	}
	s.redirectTable(c)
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

// loadApproved embeds every included table with status approved (or loaded, to reload) in the background.
func (s *Sublauncher) loadApproved(c *gin.Context) {
	ts, err := s.Store.Tables(c)
	if err != nil {
		s.renderTables(c, http.StatusInternalServerError, err.Error())
		return
	}
	var names []string
	for _, t := range ts {
		if t.Included && (t.Status == "approved" || t.Status == "loaded") {
			names = append(names, t.Name)
		}
	}
	if len(names) == 0 {
		s.renderTables(c, http.StatusBadRequest, "No included table has status approved or loaded.")
		return
	}
	s.start("load", func(ctx context.Context, n string) error { return sqlingest.Load(ctx, s.Tools, n) }, names...)
	c.Redirect(http.StatusSeeOther, "/review/tables")
}

// bgeQueryPrefix is the query instruction BAAI/bge-*-en-v1.5 models expect on retrieval queries (not on passages).
const bgeQueryPrefix = "Represent this sentence for searching relevant passages: "

var kinds = []string{"table", "column", "value", "qa_pair", "doc_chunk"}

// search embeds the query and lists the k nearest rag.embeddings rows, optionally of one kind.
func (s *Sublauncher) search(c *gin.Context) {
	q, kind := strings.TrimSpace(c.Query("q")), c.Query("kind")
	k, err := strconv.Atoi(c.DefaultQuery("k", "10"))
	if err != nil || k < 1 || k > 100 {
		k = 10
	}
	data := gin.H{"Title": "Search", "Q": q, "Kind": kind, "K": k, "Kinds": kinds}
	counts, err := s.Store.KindCounts(c)
	data["Counts"] = counts
	if err == nil && q != "" {
		filter := kinds
		if slices.Contains(kinds, kind) {
			filter = []string{kind}
		}
		data["Hits"], err = s.Store.Search(c, bgeQueryPrefix+q, filter, k)
	}
	if err != nil {
		data["Error"] = err.Error()
	}
	c.HTML(http.StatusOK, "search.html", data)
}

func (s *Sublauncher) docs(c *gin.Context) { s.renderDocs(c, http.StatusOK, "") }

// renderDocs lists the ingested documents and, with ?source=, that document's chunks.
func (s *Sublauncher) renderDocs(c *gin.Context, status int, errMsg string) {
	data := gin.H{"Title": "Docs", "Error": errMsg}
	sources, err := s.Store.SourceCounts(c, "doc_chunk")
	data["Sources"] = sources
	if src := c.Query("source"); err == nil && src != "" {
		data["Source"] = src
		data["Chunks"], err = s.Store.SourceRecords(c, "doc_chunk", src)
	}
	if err != nil {
		data["Error"] = err.Error()
	}
	c.HTML(status, "docs.html", data)
}

// ingestDoc ingests an uploaded file (source = file name) or a URL (source = the URL), replacing
// that source's chunks.
// ponytail: runs in the request; fine for typical docs on CPU TEI. Move to s.start if big docs time out.
func (s *Sublauncher) ingestDoc(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, docingest.MaxBytes+1<<20)
	var source, format string
	var data []byte
	var err error
	if u := strings.TrimSpace(c.PostForm("url")); u != "" {
		source = u
		format, data, err = docingest.Fetch(c, u)
	} else if fh, ferr := c.FormFile("file"); ferr == nil {
		source, format = fh.Filename, docingest.FormatOf(fh.Filename, fh.Header.Get("Content-Type"))
		var f io.ReadCloser
		if f, err = fh.Open(); err == nil {
			data, err = io.ReadAll(f)
			f.Close()
		}
	} else if errors.Is(ferr, http.ErrMissingFile) {
		err = errors.New("choose a file or enter a URL")
	} else {
		err = ferr
	}
	if err == nil {
		_, err = docingest.Ingest(c, s.Store, source, format, data)
	}
	if err != nil {
		s.renderDocs(c, http.StatusBadRequest, "Ingest failed: "+err.Error())
		return
	}
	c.Redirect(http.StatusSeeOther, "/review/docs?source="+url.QueryEscape(source))
}

func (s *Sublauncher) renderTables(c *gin.Context, status int, errMsg string) {
	ts, err := s.Store.Tables(c)
	if err != nil {
		errMsg = err.Error()
	}
	running, failed := map[string]string{}, map[string]string{}
	s.running.Range(func(k, v any) bool { running[k.(string)] = v.(string); return true })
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
	running, _ := s.running.Load(t.Name)
	c.HTML(status, "table.html", gin.H{"Title": t.Name, "T": t, "Glossary": gl, "Error": errMsg,
		"Running": running, "Failed": failed, "QA": qaOpen(t.Status)})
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
