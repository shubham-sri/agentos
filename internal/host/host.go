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
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/gateway"
	"github.com/shubham-sri/agentos/internal/store"
)

//go:embed web
var web embed.FS

const defaultPort = 7080

type server struct {
	sb    *config.Sandbox
	st    *store.Store
	hub   *gateway.Hub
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
func Serve(ctx context.Context, dir string, sb *config.Sandbox, st *store.Store, hub *gateway.Hub) (string, func(), error) {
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
	srv := &http.Server{Handler: Handler(ctx, token, sb, st, hub), ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(l)
	url := fmt.Sprintf("http://%s/#%s", l.Addr(), token)
	file := filepath.Join(dir, "address")
	err = os.WriteFile(file, []byte(url), 0o600)
	return url, func() { os.Remove(file); cancel(); srv.Close() }, err
}

func Handler(ctx context.Context, token string, sb *config.Sandbox, st *store.Store, hub *gateway.Hub) http.Handler {
	s := &server{sb, st, hub, token, ctx.Done()}
	mux := http.NewServeMux()
	files, _ := fs.Sub(web, "web")
	mux.Handle("GET /", http.FileServerFS(files)) // the page itself holds nothing private
	for pattern, h := range map[string]http.HandlerFunc{
		"GET /v1/stream": s.stream, "GET /v1/agents/{agent}/stream": s.stream, "GET /v1/log": s.log,
		"GET /v1/status": s.status, "POST /v1/messages": s.message, "POST /v1/goal": s.goal,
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
		goal = g.Sandbox
		models := []string{}
		for _, m := range a.Models {
			models = append(models, m.Provider+"/"+m.Name)
		}
		agents = append(agents, map[string]any{"name": a.Name, "goal": g.Agent, "network": a.Access.Network,
			"can_message": a.Access.CanMessage, "models": models, "max_spend_usd": a.MaxSpendUSD, "framework": a.Framework})
	}
	reply(w, map[string]any{"sandbox": s.sb.Name, "goal": goal, "agents": agents, "usage": usage}, err)
}

// message and goal do what "agentos send" and "agentos goal set" do.
func (s *server) message(w http.ResponseWriter, r *http.Request) {
	var in struct{ To, Text, Priority string }
	if json.NewDecoder(r.Body).Decode(&in) != nil || strings.TrimSpace(in.Text) == "" || !s.known(in.To) {
		http.Error(w, "needs the name of an agent and some text", http.StatusBadRequest)
		return
	}
	if in.Priority == "" {
		in.Priority = "normal"
	}
	id, err := s.st.Send(store.Message{Source: store.Human, From: store.Human, To: in.To, Priority: in.Priority, Text: in.Text})
	if err == nil {
		err = s.st.Log(in.To, "message", "from you ("+in.Priority+"): "+in.Text)
	}
	reply(w, map[string]int64{"id": id}, err)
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
