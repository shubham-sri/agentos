package remote

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/a2aproject/a2a-go/v2/a2a"
	a2agrpc "github.com/a2aproject/a2a-go/v2/a2agrpc/v1"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"google.golang.org/grpc"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/guard"
	"github.com/shubham-sri/agentos/internal/store"
)

const (
	maxText    = 64 << 10
	maxRequest = 1 << 20
	maxWait    = 10 * time.Minute // for callers that wait for the answer
)

// Border is the traffic of one sandbox with agents elsewhere.
type Border struct {
	Sandbox *config.Sandbox
	Store   *store.Store
	Guard   *guard.Panel
	Tokens  map[string]string // by caller
	Keys    map[string]string // by peer
	Log     func(agent, text string)
	Held    func(agent, text string)
	Shut    func() bool // nothing may pass any more

	collected sync.Map // ids of ended tasks whose caller has seen the result
}

// Uncollected counts answers given since a time that their caller has yet to pick up.
func (b *Border) Uncollected(since time.Time) (n int) {
	for caller := range b.Tokens {
		tasks, _ := b.Store.Tasks(true, caller, "", "")
		for _, t := range tasks {
			if _, seen := b.collected.Load(t.ID); !seen && !t.Open() && t.Updated.After(since) {
				n++
			}
		}
	}
	return n
}

// Listen opens the port. It is separate from Run so that a port in use is an error at once.
func (b *Border) Listen() (net.Listener, error) {
	if b.Sandbox.Serve.Listen == "" {
		return nil, nil
	}
	return net.Listen("tcp", b.Sandbox.Serve.Listen)
}

type ctxKey int

const (
	callerKey ctxKey = iota
	agentKey
)

// Handler answers every way of speaking A2A on one port.
func (b *Border) Handler() http.Handler {
	h := &handler{b}
	rpc := grpc.NewServer(grpc.MaxRecvMsgSize(maxRequest))
	a2agrpc.NewHandler(h).RegisterWith(rpc)
	rest, jsonrpc := a2asrv.NewRESTHandler(h), a2asrv.NewJSONRPCHandler(h)
	cards := map[string][]byte{}
	for _, a := range b.served() {
		cards[a.Name], _ = json.Marshal(Card(b.Sandbox.Serve, a))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b.Shut != nil && b.Shut() {
			http.Error(w, "the sandbox is stopped", http.StatusServiceUnavailable)
			return
		}
		isRPC := r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc")
		agent, path := "", ""
		if rest, ok := strings.CutPrefix(r.URL.Path, "/a2a/"); ok {
			agent, path, _ = strings.Cut(rest, "/")
			path = "/" + path
		}
		// Cards are public; they say how to ask for more.
		if r.Method == "GET" && !isRPC && (path == wellKnow || r.URL.Path == wellKnow && len(cards) == 1) {
			card := cards[agent]
			if path == "" {
				for _, card = range cards {
				}
			}
			if card == nil {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write(card)
			return
		}
		caller := b.caller(r)
		if caller == "" {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "wrong or missing token", http.StatusUnauthorized)
			return
		}
		ctx := context.WithValue(r.Context(), callerKey, caller)
		if isRPC {
			rpc.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		if cards[agent] == nil {
			http.NotFound(w, r)
			return
		}
		r = r.WithContext(context.WithValue(ctx, agentKey, agent))
		r.Body = http.MaxBytesReader(w, r.Body, maxRequest)
		if path == "/" {
			jsonrpc.ServeHTTP(w, r)
			return
		}
		u := *r.URL
		u.Path, u.RawPath = path, ""
		r.URL = &u
		rest.ServeHTTP(w, r)
	})
}

// caller is who the token belongs to. Every token is compared, in the same time.
func (b *Border) caller(r *http.Request) (who string) {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	have := sha256.Sum256([]byte(got))
	for name, token := range b.Tokens {
		want := sha256.Sum256([]byte(token))
		if subtle.ConstantTimeCompare(have[:], want[:]) == 1 {
			who = name
		}
	}
	return who
}

func (b *Border) served() (out []config.Agent) {
	for _, a := range b.Sandbox.Agents {
		if slices.Contains(b.Sandbox.Serve.Agents, a.Name) {
			out = append(out, a)
		}
	}
	return out
}

type handler struct{ b *Border }

// who works out the caller and the agent it wants. Nothing else in a request,
// such as its role or metadata, says who sent it.
func (h *handler) who(ctx context.Context, tenant string) (caller, agent string, err error) {
	caller, _ = ctx.Value(callerKey).(string)
	if caller == "" {
		return "", "", a2a.ErrUnauthenticated
	}
	if agent, _ = ctx.Value(agentKey).(string); agent != "" {
		return caller, agent, nil
	}
	names := h.b.Sandbox.Serve.Agents
	if tenant == "" && len(names) == 1 {
		return caller, names[0], nil
	}
	if !slices.Contains(names, tenant) {
		return "", "", a2a.NewError(a2a.ErrInvalidParams, "set tenant to the name of the agent")
	}
	return caller, tenant, nil
}

func (h *handler) SendMessage(ctx context.Context, r *a2a.SendMessageRequest) (a2a.SendMessageResult, error) {
	b := h.b
	caller, agent, err := h.who(ctx, r.Tenant)
	if err != nil {
		return nil, err
	}
	if r.Message == nil || r.Message.ID == "" || len(r.Message.ID) > 200 {
		return nil, a2a.NewError(a2a.ErrInvalidParams, "the message needs a messageId")
	}
	if r.Config != nil && r.Config.PushConfig != nil {
		return nil, a2a.ErrPushNotificationNotSupported
	}
	var text []string
	for _, p := range r.Message.Parts {
		s, ok := p.Content.(a2a.Text)
		if !ok {
			return nil, a2a.NewError(a2a.ErrUnsupportedContentType, "only text is accepted")
		}
		text = append(text, string(s))
	}
	said := strings.Join(text, "\n")
	if strings.TrimSpace(said) == "" || len(said) > maxText || !utf8.ValidString(said) {
		return nil, a2a.NewError(a2a.ErrInvalidParams, "the message must be 1 byte to 64 KB of text")
	}
	t, err := b.Store.TaskByKey(true, caller, agent, r.Message.ID)
	if err != nil {
		return nil, b.internal(agent, err)
	}
	if t == nil {
		if t, err = b.receive(caller, agent, r.Message, said); err != nil {
			return nil, err
		}
	}
	if r.Config == nil || !r.Config.ReturnImmediately {
		if t, err = b.wait(ctx, *t); err != nil {
			return nil, b.internal(agent, err)
		}
	}
	return h.b.hand(*t), nil
}

func (b *Border) receive(caller, agent string, m *a2a.Message, said string) (*store.Task, error) {
	var old *store.Task
	if m.TaskID != "" {
		var err error
		if old, err = b.Store.Task(true, caller, string(m.TaskID)); err != nil {
			return nil, b.internal(agent, err)
		}
		if old == nil || old.Agent != agent {
			return nil, a2a.ErrTaskNotFound
		}
		if old.State != store.TaskWorking {
			return nil, a2a.NewError(a2a.ErrUnsupportedOperation, "this task takes no more messages; start a new one")
		}
	}
	msg := store.Message{From: caller, To: agent, Text: said}
	t := store.Task{Incoming: true, Remote: caller, ID: string(a2a.NewTaskID()), Agent: agent, Key: m.ID, Context: m.ContextID, State: store.TaskWorking, Question: said}
	if t.Context == "" || len(t.Context) > 200 {
		t.Context = a2a.NewContextID()
	}
	deliver := &msg
	d := b.Guard.Check(guard.Event{Kind: "agent_message", Agent: caller, To: agent, Content: said})
	switch {
	case d.Action == "ask":
		id, err := b.Store.Hold(store.Approval{Agent: caller, Kind: "message", To: agent, Priority: "normal", Text: said, Outside: true, Guard: d.Guard, Reason: d.Reason})
		if errors.Is(err, store.ErrTooManyHeld) {
			return nil, a2a.NewError(a2a.ErrServerError, err.Error())
		} else if err != nil {
			return nil, b.internal(agent, err)
		}
		b.Log(agent, fmt.Sprintf("held a message from %s until you decide: agentos approve %d", caller, id))
		b.Held(agent, fmt.Sprintf("%s wants to send it a message. Approve or refuse number %d.", caller, id))
		t.State, t.Approval, deliver = store.TaskHeld, id, nil
	case !d.Allowed():
		t.State, deliver = store.TaskRejected, nil // why is for the human only
		b.Log(agent, "refused a message from "+caller)
	default:
		b.Log(agent, "from "+caller+": "+clip(said, 200))
	}
	if old != nil && deliver != nil {
		return old, b.internal(agent, b.Store.ContinueTask(*old, msg))
	}
	out, err := b.Store.OpenTask(t, deliver)
	if errors.Is(err, store.ErrTooManyTasks) {
		return nil, a2a.NewError(a2a.ErrServerError, err.Error())
	}
	return &out, b.internal(agent, err)
}

// internal logs what went wrong for the human and tells the caller nothing about it.
func (b *Border) internal(agent string, err error) error {
	if err == nil {
		return nil
	}
	b.Log(agent, "internal error: "+err.Error())
	return a2a.ErrInternalError
}

// wait returns the task when it has ended, or as it is when the caller gives up.
func (b *Border) wait(ctx context.Context, t store.Task) (*store.Task, error) {
	limit := time.NewTimer(maxWait)
	defer limit.Stop()
	for {
		changed := b.Store.Changed()
		now, err := b.task(t.Remote, t.ID)
		if err != nil || now == nil || !now.Open() {
			return now, err
		}
		select {
		case <-changed:
		case <-limit.C:
			return now, nil
		case <-ctx.Done():
			return now, nil
		}
	}
}

func (b *Border) task(caller, id string) (*store.Task, error) {
	if err := b.Store.SettleHeld(); err != nil {
		return nil, err
	}
	return b.Store.Task(true, caller, id)
}

func (b *Border) hand(t store.Task) *a2a.Task {
	if !t.Open() {
		b.collected.Store(t.ID, true)
	}
	return render(t)
}

func render(t store.Task) *a2a.Task {
	id, at := a2a.TaskID(t.ID), t.Updated
	out := &a2a.Task{ID: id, ContextID: t.Context, Status: a2a.TaskStatus{Timestamp: &at,
		State: map[string]a2a.TaskState{store.TaskHeld: a2a.TaskStateSubmitted, store.TaskWorking: a2a.TaskStateWorking, store.TaskDone: a2a.TaskStateCompleted,
			store.TaskFailed: a2a.TaskStateFailed, store.TaskRejected: a2a.TaskStateRejected, store.TaskCanceled: a2a.TaskStateCanceled}[t.State]},
		History: []*a2a.Message{{ID: t.Key, Role: a2a.MessageRoleUser, TaskID: id, ContextID: t.Context, Parts: a2a.ContentParts{a2a.NewTextPart(t.Question)}}}}
	if t.State == store.TaskDone {
		out.Artifacts = []*a2a.Artifact{{ID: "answer", Parts: a2a.ContentParts{a2a.NewTextPart(t.Answer)}}}
	}
	return out
}

func (h *handler) find(ctx context.Context, tenant string, id a2a.TaskID) (*store.Task, error) {
	caller, agent, err := h.who(ctx, tenant)
	if err != nil {
		return nil, err
	}
	t, err := h.b.task(caller, string(id))
	if err != nil {
		return nil, h.b.internal(agent, err)
	}
	if t == nil || t.Agent != agent {
		return nil, a2a.ErrTaskNotFound
	}
	return t, nil
}

func (h *handler) GetTask(ctx context.Context, r *a2a.GetTaskRequest) (*a2a.Task, error) {
	t, err := h.find(ctx, r.Tenant, r.ID)
	if err != nil {
		return nil, err
	}
	out := h.b.hand(*t)
	if r.HistoryLength != nil && *r.HistoryLength == 0 {
		out.History = nil
	}
	return out, nil
}

func (h *handler) ListTasks(ctx context.Context, r *a2a.ListTasksRequest) (*a2a.ListTasksResponse, error) {
	caller, agent, err := h.who(ctx, r.Tenant)
	if err != nil {
		return nil, err
	}
	size, from := r.PageSize, 0
	if size == 0 {
		size = 50
	}
	if r.PageToken != "" {
		if from, err = strconv.Atoi(r.PageToken); err != nil {
			from = -1
		}
	}
	if size < 1 || size > 100 || from < 0 {
		return nil, a2a.NewError(a2a.ErrInvalidParams, "bad pageSize or pageToken")
	}
	if err := h.b.Store.SettleHeld(); err != nil {
		return nil, h.b.internal(agent, err)
	}
	all, err := h.b.Store.Tasks(true, caller, agent, "")
	if err != nil {
		return nil, h.b.internal(agent, err)
	}
	out := &a2a.ListTasksResponse{Tasks: []*a2a.Task{}, PageSize: size}
	for _, t := range all {
		x := render(t)
		if r.ContextID != "" && x.ContextID != r.ContextID || r.Status != "" && x.Status.State != r.Status ||
			r.StatusTimestampAfter != nil && !t.Updated.After(*r.StatusTimestampAfter) {
			continue
		}
		if out.TotalSize++; out.TotalSize <= from || len(out.Tasks) == size {
			continue
		}
		if x.History = nil; !r.IncludeArtifacts {
			x.Artifacts = nil
		}
		out.Tasks = append(out.Tasks, x)
	}
	if n := from + len(out.Tasks); n < out.TotalSize {
		out.NextPageToken = strconv.Itoa(n)
	}
	return out, nil
}

func (h *handler) CancelTask(ctx context.Context, r *a2a.CancelTaskRequest) (*a2a.Task, error) {
	t, err := h.find(ctx, r.Tenant, r.ID)
	if err != nil {
		return nil, err
	}
	notice := &store.Message{From: t.Remote, To: t.Agent, Text: "Never mind my earlier request: " + clip(t.Question, 200)}
	if t.State == store.TaskHeld {
		notice = nil
	}
	ended, err := h.b.Store.EndTask(*t, store.TaskCanceled, "", notice)
	if err != nil {
		return nil, h.b.internal(t.Agent, err)
	}
	if !ended {
		return nil, a2a.ErrTaskNotCancelable
	}
	return h.GetTask(ctx, &a2a.GetTaskRequest{Tenant: r.Tenant, ID: r.ID})
}

func none(yield func(a2a.Event, error) bool) { yield(nil, a2a.ErrUnsupportedOperation) }

func (h *handler) SubscribeToTask(context.Context, *a2a.SubscribeToTaskRequest) iter.Seq2[a2a.Event, error] {
	return none
}
func (h *handler) SendStreamingMessage(context.Context, *a2a.SendMessageRequest) iter.Seq2[a2a.Event, error] {
	return none
}
func (h *handler) GetTaskPushConfig(context.Context, *a2a.GetTaskPushConfigRequest) (*a2a.PushConfig, error) {
	return nil, a2a.ErrPushNotificationNotSupported
}
func (h *handler) ListTaskPushConfigs(context.Context, *a2a.ListTaskPushConfigRequest) (*a2a.ListTaskPushConfigResponse, error) {
	return nil, a2a.ErrPushNotificationNotSupported
}
func (h *handler) CreateTaskPushConfig(context.Context, *a2a.PushConfig) (*a2a.PushConfig, error) {
	return nil, a2a.ErrPushNotificationNotSupported
}
func (h *handler) DeleteTaskPushConfig(context.Context, *a2a.DeleteTaskPushConfigRequest) error {
	return a2a.ErrPushNotificationNotSupported
}
func (h *handler) GetExtendedAgentCard(context.Context, *a2a.GetExtendedAgentCardRequest) (*a2a.AgentCard, error) {
	return nil, a2a.ErrUnsupportedOperation
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
