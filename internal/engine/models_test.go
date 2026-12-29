package engine

import (
	"context"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/podman"
	"github.com/shubham-sri/agentos/internal/project"
	"github.com/shubham-sri/agentos/internal/simulate"
	"github.com/shubham-sri/agentos/internal/store"
)

func TestAgentCannotFindKeyOrHumanPage(t *testing.T) {
	t.Setenv("AGENTOS_TEST_KEY", "do-not-leak")
	sim := httptest.NewServer(simulate.Handler("do-not-leak", 0))
	defer sim.Close()
	u, _ := url.Parse(sim.URL)
	sb := setup(t, "e2e-keyhunt", `
[providers.sim]
format='openai'
base_url='`+sim.URL+`/v1'
key_env='AGENTOS_TEST_KEY'
[agents.a]
code='DATA/keyhunt'
command=['python','main.py','PORT','`+u.Port()+`']
models=['sim/m']
access={network='open'}
`)
	// The page takes 7080 when it is free. When it is not, another sandbox's page is there.
	sb.Agents[0].Command[2] = "7080"
	out, err := run(t, sb, time.Minute)
	if err != nil {
		t.Error(err)
	}
	want(t, out, "MODEL Simulated answer", "SAFE key not in", "DONE keyhunt", "called sim/m")
	if n := strings.Count(out, "SAFE"); n != 25 {
		t.Errorf("%d checks were safe, want 25", n)
	}
}

// Runs the example agents, framework by framework, against the pretend provider.
func TestExamples(t *testing.T) {
	if os.Getenv("AGENTOS_EXAMPLES") == "" {
		t.Skip("set AGENTOS_EXAMPLES=1; the first run downloads about 3 GB of packages")
	}
	t.Setenv("SIM_KEY", "sim-key")
	sim := httptest.NewServer(simulate.Handler("sim-key", 0))
	defer sim.Close()
	for _, name := range []string{"langgraph", "frameworks", "template-langgraph", "template-claude-agent-sdk"} {
		dir := filepath.Join("../../examples", name)
		template, isTemplate := strings.CutPrefix(name, "template-")
		if isTemplate {
			t.Setenv("ANTHROPIC_API_KEY", "sim-key")
			dir = t.TempDir()
			if _, err := project.Init(dir, template); err != nil {
				t.Fatal(err)
			}
		}
		all, err := config.Load(filepath.Join(dir, config.FileName))
		if err != nil {
			t.Fatal(err)
		}
		for i, p := range all.Providers {
			if strings.HasPrefix(p.Name, "sim-") {
				p.BaseURL = strings.Replace(p.BaseURL, "http://127.0.0.1:7090", sim.URL, 1)
				all.Providers[i] = p
			}
			if isTemplate && p.Name == "anthropic" {
				p.BaseURL = sim.URL
				all.Providers[i] = p
			}
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("AGENTOS_HOME", filepath.Join(t.TempDir(), "state"))
			sb := *all
			sb.Name = "test-" + name // apart from a demo you may have running
			st, err := OpenStore(&sb)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			task := "Use find_price for product=clinicdesk, then get_goal"
			if name == "langgraph" {
				task = "Use find_price for product=clinicdesk, then ask_writer"
			}
			if isTemplate {
				task = map[string]string{"langgraph": "Use save_note for text=hello", "claude-agent-sdk": "Use get_goal"}[template]
			}
			for _, a := range sb.Agents {
				if a.Name != "writer" {
					st.Send(store.Message{Source: store.Human, From: store.Human, To: a.Name, Priority: "normal", Text: task})
				}
				defer func() { // only the name and volume this test added
					if image, err := project.EnsureImage(context.Background(), sb.Name, a, false, os.Stderr); err == nil {
						podman.Run(context.Background(), "untag", image, image) // without the second, every name goes
					}
					podman.Run(context.Background(), "volume", "rm", workspace(sb.Name, a.Name))
				}()
			}
			ctx, cancel := context.WithCancel(context.Background())
			var out syncBuffer
			done := make(chan error, 1)
			go func() { done <- Run(ctx, &sb, NewOutput(&out)) }()
			for end := time.Now().Add(4 * time.Minute); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
				if box, _ := st.Inbox(100); len(box) >= len(sb.Agents) || len(done) > 0 {
					break
				}
			}
			cancel()
			<-done
			box, _ := st.Inbox(100)
			said := map[string]string{}
			for _, m := range box {
				said[m.From] += m.Text
			}
			for _, a := range sb.Agents {
				proof := "Show that every framework runs" // the goal, so its tools and MCP both worked
				if name == "langgraph" {
					proof = map[string]string{"researcher": "the writer has the findings", "writer": "$29 per user"}[a.Name]
				}
				if isTemplate {
					proof = map[string]string{"langgraph": "saved the note", "claude-agent-sdk": "Describe what your agents should achieve"}[template]
				}
				if !strings.Contains(said[a.Name], proof) {
					t.Errorf("%s did not finish its task: %q", a.Name, said[a.Name])
				} else {
					t.Log(a.Name, "ok")
				}
			}
			if t.Failed() {
				t.Log("\n" + out.String())
			}
		})
	}
}
