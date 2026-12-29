// Package host serves the human: the live stream, and a page to watch and steer a
// running sandbox. It listens on this machine only and needs a token, because it
// shows every agent's model answers and speaks to agents with the human's authority.
package host

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/gateway"
	"github.com/shubham-sri/agentos/internal/remote"
	"github.com/shubham-sri/agentos/internal/store"
)

//go:embed web
var web embed.FS

const defaultPort = 7080

// Controls are what the page can do to a running sandbox.
type Controls struct {
	Stop      func()
	Resume    func(ctx context.Context, snapshot, goal string) error
	Snapshots func() ([]Snapshot, error)
}

// Snapshot is a saved state that can be resumed, and why it was saved.
type Snapshot struct {
	ID   string `json:"id"`
	Auto bool   `json:"auto"` // saved because something changed, not at a stop
	store.Stop
}

type server struct {
	sb    *config.Sandbox
	st    *store.Store
	hub   *gateway.Hub
	ctl   Controls
	token string
	done  <-chan struct{}
}

// Token returns the sandbox's token, made on first use.
func Token(dir string) (string, error) {
	file := filepath.Join(dir, "token")
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		data = []byte(rand.Text())
		err = os.WriteFile(file, data, 0o600)
	}
	return string(data), err
}

// Address reads where a running sandbox's page is. Serve writes it.
func Address(dir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, "address"))
	return string(data), err
}

// Serve starts the server and returns the page's address, token included. The usual
// port is used unless another sandbox has it.
func Serve(ctx context.Context, dir string, sb *config.Sandbox, st *store.Store, hub *gateway.Hub, ctl Controls) (string, func(), error) {
	token, err := Token(dir)
	if err != nil {
		return "", nil, err
	}
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", defaultPort))
	if err != nil {
		if l, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			return "", nil, err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	srv := &http.Server{Handler: Handler(ctx, token, sb, st, hub, ctl), ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(l)
	url := fmt.Sprintf("http://%s/#%s", l.Addr(), token)
	file := filepath.Join(dir, "address")
	err = os.WriteFile(file, []byte(url), 0o600)
	return url, func() { os.Remove(file); cancel(); srv.Close() }, err
}

func Handler(ctx context.Context, token string, sb *config.Sandbox, st *store.Store, hub *gateway.Hub, ctl Controls) http.Handler {
	s := &server{sb, st, hub, ctl, token, ctx.Done()}
	mux := http.NewServeMux()
	files, _ := fs.Sub(web, "web")
	mux.Handle("GET /", http.FileServerFS(files)) // the page itself holds nothing private
	for pattern, h := range map[string]http.HandlerFunc{
		"GET /v1/stream": s.stream, "GET /v1/agents/{agent}/stream": s.stream, "GET /v1/log": s.log,
		"GET /v1/status": s.status, "POST /v1/messages": s.message, "POST /v1/goal": s.goal,
		"POST /v1/approvals/{id}": s.decide, "POST /v1/stop": s.stop, "POST /v1/resume": s.resume, "GET /v1/snapshots": s.snapshots,
		"GET /v1/agents/{agent}/card": s.card, "GET /v1/cards": s.cards,
	} {
		mux.HandleFunc(pattern, s.guarded(h))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A web page elsewhere could point its own name at this address.
		if h, _, _ := net.SplitHostPort(r.Host); h != "127.0.0.1" && h != "localhost" {
			http.Error(w, "use 127.0.0.1", http.StatusForbidden)
			return
		}
		for k, v := range map[string]string{"Content-Security-Policy": "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'",
			"X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer", "Cache-Control": "no-store"} {
			w.Header().Set(k, v)
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *server) guarded(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
			http.Error(w, "wrong or missing token", http.StatusUnauthorized)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		h(w, r)
	}
}

func (s *server) known(agent string) bool {
	for _, a := range s.sb.Agents {
		if a.Name == agent {
			return true
		}
	}
	return false
}

func reply(w http.ResponseWriter, v any, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// feed writes server-sent events until the viewer leaves. pull returns what is new
// and a channel that closes when there may be more.
func (s *server) feed(w http.ResponseWriter, r *http.Request, pull func() (string, <-chan struct{}, error)) {
	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	for {
		text, more, err := pull()
		if err != nil {
			return
		}
		if text == "" {
			text = ": waiting\n\n"
		}
		rc.SetWriteDeadline(time.Now().Add(20 * time.Second)) // drop a viewer that stopped reading
		if _, err := w.Write([]byte(text)); err != nil || rc.Flush() != nil {
			return
		}
		select {
		case <-more:
		case <-time.After(15 * time.Second):
		case <-r.Context().Done():
			return
		case <-s.done:
			return
		}
	}
}

// position reads where to go on from: Last-Event-ID, or ?from=start for all that is
// still kept. The number before the first colon is the position.
func position(r *http.Request) int64 {
	id, _, _ := strings.Cut(r.Header.Get("Last-Event-ID"), ":")
	if n, err := strconv.ParseInt(id, 10, 64); err == nil && n >= 0 {
		return n
	}
	if r.FormValue("from") == "start" {
		return 0
	}
	return -1
}

func (s *server) stream(w http.ResponseWriter, r *http.Request) {
	agent, pos := r.PathValue("agent"), position(r)
	if agent != "" && !s.known(agent) {
		http.Error(w, "no such agent", http.StatusNotFound)
		return
	}
	s.feed(w, r, func() (string, <-chan struct{}, error) {
		events, next, more := s.hub.Since(pos, agent)
		pos = next
		var b strings.Builder
		for _, e := range events {
			fmt.Fprintf(&b, "id: %d:%s:%d\nevent: %s\ndata: %s\n\n", e.Pos, e.Agent, e.Turn, e.Kind, e.Data)
		}
		return b.String(), more, nil
	})
}

func (s *server) log(w http.ResponseWriter, r *http.Request) {
	pos := position(r)
	s.feed(w, r, func() (string, <-chan struct{}, error) {
		more := s.st.Changed()
		events, err := s.st.Events(pos, "", 300)
		var b strings.Builder
		pos = max(pos, 0)
		for _, e := range events {
			data, _ := json.Marshal(map[string]any{"at": e.At.UnixMilli(), "agent": e.Agent, "kind": e.Kind, "text": e.Text})
			fmt.Fprintf(&b, "id: %d\nevent: log\ndata: %s\n\n", e.ID, data)
			pos = e.ID
		}
		if len(events) == 300 {
			again := make(chan struct{})
			close(again)
			more = again
		}
		return b.String(), more, err
	})
}

func (s *server) status(w http.ResponseWriter, _ *http.Request) {
	usage, err := s.st.Usage()
	agents := []any{}
	goal := ""
	for _, a := range s.sb.Agents {
		g, e := s.st.Goal(a.Name)
		err = errors.Join(err, e)
		mark, e := s.st.Marked(a.Name)
		err = errors.Join(err, e)
		goal = g.Sandbox
		models := []string{}
		for _, m := range a.Models {
			models = append(models, m.Provider+"/"+m.Name)
		}
		agents = append(agents, map[string]any{"name": a.Name, "goal": g.Agent, "network": a.Access.Network,
			"can_message": a.Access.CanMessage, "models": models, "max_spend_usd": a.MaxSpendUSD, "framework": a.Framework, "code_execution": s.codeLevel(a),
			"outside_content": mark, "after_outside_content": a.AfterOutside})
	}
	guards := []any{}
	for _, g := range s.sb.Guards {
		guards = append(guards, map[string]any{"name": g.Name, "type": g.Type, "model": g.Model, "watches": g.Watches, "advisory": g.Advisory, "goal_keeper": g.GoalKeeper})
	}
	stopped, e := s.st.Stopped()
	waiting, e2 := s.st.Waiting()
	if waiting == nil {
		waiting = []store.Approval{}
	}
	reply(w, map[string]any{"sandbox": s.sb.Name, "goal": goal, "agents": agents, "usage": usage, "guards": guards,
		"stopped": stopped, "approvals": waiting}, errors.Join(err, e, e2))
}

func (s *server) codeLevel(a config.Agent) string {
	if level, _ := s.st.Get("code:" + a.Name); level != "" {
		return level
	}
	return a.CodeExecution.Level
}

func (s *server) decide(w http.ResponseWriter, r *http.Request) {
	var in struct{ Approve *bool }
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.Approve == nil || err != nil {
		http.Error(w, "needs approve: true or false", http.StatusBadRequest)
		return
	}
	a, err := s.st.Decide(id, *in.Approve)
	if err == nil {
		err = s.st.Log(a.Agent, a.Kind, DecisionText(a, *in.Approve))
	}
	reply(w, map[string]bool{"ok": true}, err)
}

// DecisionText is how the log records what the human decided.
func DecisionText(a store.Approval, approve bool) string {
	what := "a message to " + a.To
	switch a.Kind {
	case "code":
		what = a.To + " code"
	case "host":
		what = "connections to " + a.To
	}
	if approve {
		return "you approved " + what
	}
	return "you refused " + what
}

func (s *server) stop(w http.ResponseWriter, _ *http.Request) {
	s.ctl.Stop()
	reply(w, map[string]bool{"ok": true}, nil)
}

func (s *server) resume(w http.ResponseWriter, r *http.Request) {
	var in struct{ Snapshot, Goal string }
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		http.Error(w, "needs JSON", http.StatusBadRequest)
		return
	}
	reply(w, map[string]bool{"ok": true}, s.ctl.Resume(context.WithoutCancel(r.Context()), in.Snapshot, in.Goal))
}

func (s *server) snapshots(w http.ResponseWriter, _ *http.Request) {
	list, err := s.ctl.Snapshots()
	reply(w, list, err)
}

func (s *server) card(w http.ResponseWriter, r *http.Request) {
	for _, a := range s.sb.Agents {
		if a.Name == r.PathValue("agent") && slices.Contains(s.sb.Serve.Agents, a.Name) {
			reply(w, remote.Card(s.sb.Serve, a), nil)
			return
		}
	}
	http.Error(w, "no such agent under [serve]", http.StatusNotFound)
}

func (s *server) cards(w http.ResponseWriter, r *http.Request) {
	if r.FormValue("format") == "toml" {
		text, err := remote.CardsTOML(s.sb)
		if err != nil {
			reply(w, nil, err)
			return
		}
		w.Header().Set("Content-Type", "application/toml")
		io.WriteString(w, text)
		return
	}
	cards := []any{}
	for _, a := range s.sb.Agents {
		if slices.Contains(s.sb.Serve.Agents, a.Name) {
			cards = append(cards, remote.Card(s.sb.Serve, a))
		}
	}
	reply(w, cards, nil)
}

// message and goal do what "agentos send" and "agentos goal set" do.
func (s *server) message(w http.ResponseWriter, r *http.Request) {
	var in struct{ To, Text, Priority string }
	if json.NewDecoder(r.Body).Decode(&in) != nil || strings.TrimSpace(in.Text) == "" || (in.To != "" && !s.known(in.To)) {
		http.Error(w, "needs some text, and the name of an agent or none for all of them", http.StatusBadRequest)
		return
	}
	if in.Priority == "" {
		in.Priority = "normal"
	}
	var names []string
	for _, a := range s.sb.Agents {
		if in.To == "" || a.Name == in.To {
			names = append(names, a.Name)
		}
	}
	reply(w, map[string]bool{"ok": true}, Say(s.sb, s.st, in.To, names, in.Priority, in.Text))
}

// Say sends the human's message, by way of the goal keeper if there is one.
func Say(sb *config.Sandbox, st *store.Store, scope string, names []string, priority, text string) error {
	if err := st.FromHuman(scope, names, priority, text, sb.GoalKeeper()); err != nil {
		return err
	}
	for _, n := range names {
		if err := st.Log(n, "message", "from you ("+priority+"): "+text); err != nil {
			return err
		}
	}
	return nil
}

func (s *server) goal(w http.ResponseWriter, r *http.Request) {
	var in struct{ Text string }
	if json.NewDecoder(r.Body).Decode(&in) != nil || strings.TrimSpace(in.Text) == "" {
		http.Error(w, "needs some text", http.StatusBadRequest)
		return
	}
	var names []string
	for _, a := range s.sb.Agents {
		names = append(names, a.Name)
	}
	err := s.st.SetGoal("", in.Text, names)
	for _, n := range names {
		err = errors.Join(err, s.st.Log(n, "goal", "you changed the goal: "+in.Text))
	}
	reply(w, map[string]bool{"ok": true}, err)
}
