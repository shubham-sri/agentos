package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/store"
)

const (
	maxText = 64 << 10
	maxBody = 1 << 20
	maxWait = 60 * time.Second
)

type api struct {
	sandbox string
	agent   config.Agent
	store   *store.Store
	log     func(kind, text string)
	toUser  func(text string)
}

// API is the handler for one agent. The agent's name comes from here, never from a
// request. log records what the agent did; toUser shows its messages to the human.
// models makes its model calls; nil means it has none.
func API(sandbox string, agent config.Agent, st *store.Store, models http.Handler, log func(kind, text string), toUser func(string)) http.Handler {
	a := &api{sandbox, agent, st, log, toUser}
	mux := http.NewServeMux()
	for pattern, h := range map[string]func(http.ResponseWriter, *http.Request) error{
		"GET /v1/me":              a.me,
		"GET /v1/goal":            a.goal,
		"GET /v1/messages/next":   a.receive,
		"POST /v1/messages":       a.send,
		"GET /v1/state/{key...}":  a.loadState,
		"PUT /v1/state/{key...}":  a.saveState,
		"POST /v1/state/{key...}": a.saveState, // for clients that cannot send PUT
	} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, maxBody)
			err := h(w, r)
			if err == nil {
				return
			}
			var known apiError
			var tooBig *http.MaxBytesError
			switch {
			case errors.As(err, &known):
			case errors.As(err, &tooBig):
				known = apiError{http.StatusRequestEntityTooLarge, "request is too large"}
			case errors.Is(err, store.ErrQueueFull):
				known = apiError{http.StatusTooManyRequests, err.Error()}
			case errors.Is(err, store.ErrStateFull):
				known = apiError{http.StatusRequestEntityTooLarge, err.Error()}
			case r.Context().Err() != nil:
				return // the agent hung up
			default:
				log("kernel", "internal error: "+err.Error())
				known = apiError{http.StatusInternalServerError, "internal error"}
			}
			reply(w, known.status, map[string]string{"error": known.text})
		})
	}
	mux.Handle("POST /mcp", mcp(mux))
	if models != nil {
		mux.Handle("/model/", models)
	}
	return mux
}

type apiError struct {
	status int
	text   string
}

func (e apiError) Error() string { return e.text }

func reply(w http.ResponseWriter, status int, v any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(v)
}

func (a *api) me(w http.ResponseWriter, _ *http.Request) error {
	can := append([]string{store.User}, a.agent.Access.CanMessage...)
	return reply(w, 200, map[string]any{"sandbox": a.sandbox, "agent": a.agent.Name,
		"network": a.agent.Access.Network, "can_message": can})
}

func (a *api) goal(w http.ResponseWriter, _ *http.Request) error {
	g, err := a.store.Goal(a.agent.Name)
	if err != nil {
		return err
	}
	return reply(w, 200, g)
}

func (a *api) receive(w http.ResponseWriter, r *http.Request) error {
	var wait time.Duration
	if s := r.FormValue("wait"); s != "" {
		sec, err := strconv.ParseFloat(s, 64)
		if err != nil || !(sec >= 0) {
			return apiError{400, "wait must be a number of seconds"}
		}
		wait = time.Duration(min(sec, maxWait.Seconds()) * float64(time.Second))
	}
	from := r.FormValue("from")
	if from != "" && from != store.Human {
		return apiError{400, `from can only be "human"`}
	}
	m, err := a.store.Receive(r.Context(), a.agent.Name, from == store.Human, wait)
	if err != nil {
		return err
	}
	if m == nil {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	if reply(w, 200, m) != nil || r.Context().Err() != nil {
		return a.store.Requeue(m.ID)
	}
	return nil
}

func (a *api) send(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		To       string `json:"to"`
		Text     string `json:"text"`
		Priority string `json:"priority"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields() // so "source": "human" is an error, not silently dropped
	if err := dec.Decode(&in); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return err
		}
		return apiError{400, `send JSON with "to", "text" and optionally "priority": ` + err.Error()}
	}
	if _, err := dec.Token(); err != io.EOF {
		return apiError{400, "send one JSON object"}
	}
	if in.Priority == "" {
		in.Priority = "normal"
	}
	switch {
	case strings.TrimSpace(in.Text) == "":
		return apiError{400, "text is empty"}
	case len(in.Text) > maxText:
		return apiError{http.StatusRequestEntityTooLarge, "text is limited to 64 KB; share large data as files"}
	case in.Priority == "urgent":
		return apiError{403, "only the human can send urgent messages"}
	case !slices.Contains([]string{"low", "normal", "high"}, in.Priority):
		return apiError{400, "priority must be low, normal or high"}
	case in.To != store.User && !slices.Contains(a.agent.Access.CanMessage, in.To):
		a.log("message", fmt.Sprintf("refused a message to %q: not in can_message", clip(in.To, 40)))
		return apiError{403, "this agent may not message that recipient"}
	}
	id, err := a.store.Send(store.Message{Source: store.Agent, From: a.agent.Name, To: in.To, Priority: in.Priority, Text: in.Text})
	if err != nil {
		return err
	}
	if in.To == store.User {
		a.toUser(in.Text)
	} else {
		a.log("message", fmt.Sprintf("to %s (%s): %s", in.To, in.Priority, clip(in.Text, 200)))
	}
	return reply(w, 200, map[string]any{"id": id, "status": "queued"})
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

func stateKey(r *http.Request) (string, error) {
	key := r.PathValue("key")
	if key == "" || len(key) > 200 || !utf8.ValidString(key) {
		return "", apiError{400, "the key must be 1 to 200 bytes of text"}
	}
	return key, nil
}

func (a *api) loadState(w http.ResponseWriter, r *http.Request) error {
	key, err := stateKey(r)
	if err != nil {
		return err
	}
	value, ok, err := a.store.LoadState(a.agent.Name, key)
	if err != nil {
		return err
	}
	if !ok {
		return apiError{404, "nothing is saved under that key"}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, err = io.WriteString(w, value)
	return err
}

func (a *api) saveState(w http.ResponseWriter, r *http.Request) error {
	key, err := stateKey(r)
	if err != nil {
		return err
	}
	value, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if !utf8.Valid(value) {
		return apiError{400, "state must be UTF-8 text; use /workspace for binary files"}
	}
	if err := a.store.SaveState(a.agent.Name, key, string(value)); err != nil {
		return err
	}
	return reply(w, 200, map[string]string{"status": "saved"})
}
