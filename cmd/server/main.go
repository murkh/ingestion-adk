// Command server runs the ADK web launcher (web UI + REST API) plus the review pages.
//
//	go run ./cmd/server web api webui review
package main

import (
	"bufio"
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/cmd/launcher"
	"google.golang.org/adk/v2/cmd/launcher/console"
	"google.golang.org/adk/v2/cmd/launcher/universal"
	"google.golang.org/adk/v2/cmd/launcher/web"
	"google.golang.org/adk/v2/cmd/launcher/web/api"
	"google.golang.org/adk/v2/cmd/launcher/web/webui"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/model/openaimodel"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"ingestion-adk/internal/review"
	"ingestion-adk/internal/sqlingest"
	"ingestion-adk/internal/store"
)

func main() {
	ctx := context.Background()
	log.SetFlags(0)
	if err := loadDotEnv(".env"); err != nil {
		log.Fatal(err)
	}

	st, err := store.Open(ctx, mustEnv("VECTOR_DATABASE_URL"),
		store.NewEmbedder(mustEnv("EMBED_BASE_URL"), mustEnv("EMBED_API_KEY"), mustEnv("EMBED_MODEL")))
	if err != nil {
		log.Fatal(err)
	}
	defer st.Pool.Close()

	llmName := mustEnv("LLM_MODEL")
	llm, err := openaimodel.NewModel(ctx, llmName, &openaimodel.ClientConfig{
		APIKey:  mustEnv("LLM_API_KEY"),
		BaseURL: mustEnv("LLM_BASE_URL"),
		API:     openaimodel.APIChatCompletions,
	})
	if err != nil {
		log.Fatal(err)
	}

	src, err := pgxpool.New(ctx, mustEnv("SOURCE_DATABASE_URL"))
	if err != nil {
		log.Fatal(err)
	}
	defer src.Close()
	if err := src.Ping(ctx); err != nil {
		log.Fatalf("connect source db: %v", err)
	}

	ping, err := newPingAgent(llm)
	if err != nil {
		log.Fatal(err)
	}
	tools := &sqlingest.Tools{Src: src, Store: st}
	explorer, err := sqlingest.NewExplorer(llm, tools)
	if err != nil {
		log.Fatal(err)
	}
	describer, err := sqlingest.NewDescriber(llm, tools)
	if err != nil {
		log.Fatal(err)
	}
	qaGen, err := sqlingest.NewQAGenerator(llm, tools)
	if err != nil {
		log.Fatal(err)
	}
	repair, err := sqlingest.NewSQLRepair(llm, tools)
	if err != nil {
		log.Fatal(err)
	}
	assistant, err := sqlingest.NewAssistant(llm, tools)
	if err != nil {
		log.Fatal(err)
	}
	loader, err := agent.NewMultiLoader(assistant, explorer, describer, qaGen, repair, ping)
	if err != nil {
		log.Fatal(err)
	}

	cfg := &launcher.Config{
		SessionService: session.InMemoryService(),
		AgentLoader:    loader,
	}
	rv := &review.Sublauncher{Store: st, Src: src, Tools: tools, Describer: describer, QAGenerator: qaGen, Repairer: repair,
		LLMModel: llmName, LangfuseURL: os.Getenv("LANGFUSE_URL")} // optional: Langfuse is an opt-in compose profile
	l := universal.NewLauncher(console.NewLauncher(), web.NewLauncher(rv, api.NewLauncher(), webui.NewLauncher()))
	if err := l.Execute(ctx, cfg, os.Args[1:]); err != nil {
		log.Fatalf("run failed: %v\n\n%s", err, l.CommandLineSyntax())
	}
}

type timeArgs struct{}
type timeResult struct {
	ServerTime string `json:"server_time"`
}

// newPingAgent is a connectivity check: one tool call + structured output, end to end through tracing.
func newPingAgent(llm model.LLM) (agent.Agent, error) {
	timeTool, err := functiontool.New(functiontool.Config{
		Name:        "get_server_time",
		Description: "Returns the server's current time in RFC3339.",
	}, func(agent.Context, timeArgs) (timeResult, error) {
		return timeResult{ServerTime: time.Now().Format(time.RFC3339)}, nil
	})
	if err != nil {
		return nil, err
	}
	return llmagent.New(llmagent.Config{
		Name:        "ping",
		Description: "Connectivity check: calls a tool and answers in a fixed JSON schema.",
		Model:       llm,
		Instruction: "Always call get_server_time first, then reply briefly to the user and include the server time.",
		Tools:       []tool.Tool{timeTool},
		OutputSchema: &genai.Schema{
			Type: genai.TypeObject,
			Properties: map[string]*genai.Schema{
				"reply":       {Type: genai.TypeString},
				"server_time": {Type: genai.TypeString},
			},
			Required: []string{"reply", "server_time"},
		},
	})
}

func mustEnv(k string) string {
	v := os.Getenv(k)
	if v == "" {
		log.Fatalf("missing required env var %s (see .env.example)", k)
	}
	return v
}

// loadDotEnv sets KEY=VALUE lines from path without overriding variables already set.
// A missing file is fine; values are taken literally (no quotes or expansion).
func loadDotEnv(path string) error {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		k, v, ok := strings.Cut(line, "=")
		if line == "" || strings.HasPrefix(line, "#") || !ok {
			continue
		}
		if _, set := os.LookupEnv(strings.TrimSpace(k)); !set {
			os.Setenv(strings.TrimSpace(k), strings.TrimSpace(v))
		}
	}
	return sc.Err()
}
