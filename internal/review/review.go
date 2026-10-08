// Package review serves the human-in-the-loop review pages at /review/ inside the ADK web launcher.
package review

import (
	"embed"
	"html/template"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/mux"
	"google.golang.org/adk/v2/cmd/launcher"

	"ingestion-adk/internal/store"
)

//go:embed templates/*.html
var templatesFS embed.FS

// Sublauncher plugs the review pages into the ADK web launcher (`web ... review`).
type Sublauncher struct {
	Store       *store.Store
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
	router.PathPrefix("/review/").Handler(g)
	return nil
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
