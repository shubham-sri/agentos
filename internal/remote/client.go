package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	a2agrpc "github.com/a2aproject/a2a-go/v2/a2agrpc/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/guard"
	"github.com/shubham-sri/agentos/internal/store"
)

var (
	sendTime   = 10 * time.Minute // some agents answer in the same request
	giveUp     = 24 * time.Hour
	retryPause = time.Second // doubled each time
	pollPause  = time.Second // grows with a task's age
	cardPause  = time.Minute // between looks at a peer's card
)

// Run serves callers and carries messages to and from peers until ctx ends.
func (b *Border) Run(ctx context.Context, l net.Listener) error {
	var wg sync.WaitGroup
	remotes := map[string]*config.Peer{}
	for name := range b.Tokens {
		remotes[name] = nil
	}
	for i, p := range b.Sandbox.Peers {
		remotes[p.Name] = &b.Sandbox.Peers[i]
	}
	for name, p := range remotes {
		wg.Go(func() { b.carry(ctx, name, p) })
	}
	var err error
	if l != nil {
		s := b.Sandbox.Serve
		srv := &http.Server{Handler: b.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10, Protocols: &http.Protocols{}}
		srv.Protocols.SetHTTP1(true)
		srv.Protocols.SetHTTP2(true)
		srv.Protocols.SetUnencryptedHTTP2(s.TLSCert == "")
		stop := context.AfterFunc(ctx, func() { srv.Close() })
		defer stop()
		if s.TLSCert != "" {
			err = srv.ServeTLS(l, s.TLSCert, s.TLSKey)
		} else {
			err = srv.Serve(l)
		}
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
	}
	wg.Wait()
	return err
}

type link struct {
	*Border
	peer    config.Peer
	client  *a2aclient.Client
	checked time.Time
	warned  bool
}

// carry takes what agents send to one remote. An answer to its request ends that
// request; anything else is a request of our own.
func (b *Border) carry(ctx context.Context, name string, p *config.Peer) {
	l := &link{Border: b}
	if p != nil {
		l.peer = *p
		var err error
		if l.client, err = connect(ctx, *p, b.Keys[name]); err != nil {
			b.Log("", "peer "+name+": "+err.Error())
		} else {
			defer l.client.Destroy()
			var polling sync.WaitGroup
			defer polling.Wait()
			polling.Go(func() { l.poll(ctx) })
		}
	}
	for ctx.Err() == nil {
		m, err := b.Store.Receive(ctx, name, false, time.Minute)
		if err != nil {
			if ctx.Err() == nil {
				b.Log("", "internal error: "+err.Error())
				pause(ctx, time.Second)
			}
			continue
		}
		if m == nil {
			continue
		}
		err = b.Store.SettleHeld()
		t, e := b.Store.OldestTask(name, m.From)
		err = errors.Join(err, e)
		switch {
		case err != nil:
			b.Log(m.From, "internal error: "+err.Error())
		case t != nil:
			if _, err := b.Store.EndTask(*t, store.TaskDone, m.Text, nil); err != nil {
				b.Log(m.From, "internal error: "+err.Error())
			}
		case l.client != nil:
			l.send(ctx, *m)
		default:
			b.notice(m.From, name, "has no open request, so your message was not delivered")
		}
	}
}

func pause(ctx context.Context, d time.Duration) {
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}

// notice tells an agent what became of its message. It comes from AgentOS.
func (b *Border) notice(agent, remote, what string) {
	b.Log(agent, remote+" "+what)
	b.Store.Send(store.Message{Source: store.Agent, From: "agentos", To: agent, Priority: "normal", Text: remote + " " + what + "."})
}

func connect(ctx context.Context, p config.Peer, token string) (*a2aclient.Client, error) {
	h, err := httpClient(p.CAFile, token)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(p.URL)
	if err != nil {
		return nil, err
	}
	x := a2a.NewAgentInterface(p.URL, map[string]a2a.TransportProtocol{"grpc": a2a.TransportProtocolGRPC, "http+json": a2a.TransportProtocolHTTPJSON, "jsonrpc": a2a.TransportProtocolJSONRPC}[p.Transport])
	x.Tenant = p.Tenant
	dial := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	if p.Transport == "grpc" {
		if x.URL = u.Host; u.Port() == "" {
			x.URL += map[string]string{"https": ":443", "http": ":80"}[u.Scheme]
		}
		if u.Scheme == "https" {
			t, err := tlsFor(p.CAFile)
			if err != nil {
				return nil, err
			}
			dial = []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(t))}
		}
		if token != "" {
			dial = append(dial, grpc.WithPerRPCCredentials(bearer{token, u.Scheme == "https"}))
		}
	}
	return a2aclient.NewFromEndpoints(ctx, []*a2a.AgentInterface{x}, a2aclient.WithDefaultsDisabled(),
		a2agrpc.WithGRPCTransport(dial...), a2aclient.WithRESTTransport(h), a2aclient.WithJSONRPCTransport(h))
}

type bearer struct {
	token  string
	secure bool
}

func (b bearer) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + b.token}, nil
}
func (b bearer) RequireTransportSecurity() bool { return b.secure }

// CardKey is where the fingerprint of a changed card is kept once you approve it.
func CardKey(peer string) string { return "card:" + peer }

// trusted waits until the peer's card is one you approved.
func (l *link) trusted(ctx context.Context) error {
	p := l.peer
	for wait := retryPause; p.CardURL != "" && time.Since(l.checked) > cardPause; wait = min(2*wait, 30*time.Second) {
		card, err := Fetch(ctx, p.CardURL, p.CAFile)
		if err != nil {
			if wait > 16*retryPause {
				return fmt.Errorf("its card could not be read: %w", err)
			}
			pause(ctx, wait)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}
		approved, err := l.Store.Get(CardKey(p.Name))
		if err != nil {
			return err
		}
		if approved == "" {
			approved = p.CardSHA256
		}
		if card.SHA256 == approved {
			l.checked, l.warned = time.Now(), false
			break
		}
		if !l.warned {
			l.warned = true
			l.Log("", fmt.Sprintf("the card of %s has changed, so messages to it wait. Look at it with: agentos peers approve %s", p.Name, p.Name))
			l.Held(p.Name, "its card has changed. Messages to it wait until you approve the new one.")
		}
		changed := l.Store.Changed()
		select {
		case <-changed:
		case <-time.After(time.Minute):
		case <-ctx.Done():
			return ctx.Err()
		}
		pause(ctx, retryPause) // changes can come in quick succession
		wait = retryPause / 2
	}
	return ctx.Err()
}

func (l *link) send(ctx context.Context, m store.Message) {
	name := l.peer.Name
	if err := l.trusted(ctx); err != nil {
		if ctx.Err() == nil {
			l.notice(m.From, name, "could not be reached")
			l.Log(m.From, name+": "+err.Error())
		}
		return
	}
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(m.Text))
	msg.ID = fmt.Sprintf("%s-%s-%d", l.Sandbox.Name, m.From, m.ID) // the same if it is sent again
	msg.ContextID, _ = l.Store.Get("context:" + m.From + ":" + name)
	if id, _ := l.Store.Get("task:" + m.From + ":" + name); id != "" { // it asked for this
		msg.TaskID = a2a.TaskID(id)
		l.Store.Set("task:"+m.From+":"+name, "")
	}
	for wait := retryPause; ; wait *= 2 {
		once, cancel := context.WithTimeout(ctx, sendTime)
		res, err := l.client.SendMessage(once, &a2a.SendMessageRequest{Tenant: l.peer.Tenant, Message: msg, Config: &a2a.SendMessageConfig{ReturnImmediately: true, AcceptedOutputModes: []string{"text/plain"}}})
		late := once.Err() != nil
		cancel()
		if ctx.Err() != nil {
			return // sent again next time, under the same id
		}
		if err == nil {
			l.sent(m, msg.ID, res)
			return
		}
		if late || permanent(err) || wait > 16*retryPause {
			l.Log(m.From, fmt.Sprintf("could not send to %s: %s", name, clip(err.Error(), 300)))
			l.notice(m.From, name, "could not take your message")
			return
		}
		pause(ctx, wait)
	}
}

func permanent(err error) bool {
	for _, e := range []error{a2a.ErrUnauthenticated, a2a.ErrUnauthorized, a2a.ErrInvalidParams, a2a.ErrInvalidRequest, a2a.ErrMethodNotFound, a2a.ErrTaskNotFound,
		a2a.ErrUnsupportedOperation, a2a.ErrUnsupportedContentType} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

func (l *link) sent(m store.Message, key string, res a2a.SendMessageResult) {
	t := store.Task{Remote: l.peer.Name, Agent: m.From, Key: key, State: store.TaskWorking, Question: m.Text}
	switch x := res.(type) {
	case *a2a.Message:
		t.ID, t.Context = "message-"+key, x.ContextID
		if l.record(&t) {
			l.answer(t, store.TaskDone, words(x.Parts))
		}
	case *a2a.Task:
		t.ID, t.Context = string(x.ID), x.ContextID
		if l.record(&t) {
			l.update(t, x)
		}
	}
	l.Store.Set("context:"+m.From+":"+l.peer.Name, clip(t.Context, 200))
}

// record keeps the task so that its answer finds its way even after a restart.
func (l *link) record(t *store.Task) bool {
	have, err := l.Store.OpenTask(*t, nil)
	if err != nil {
		l.Log(t.Agent, "internal error: "+err.Error())
		return false
	}
	*t = have
	return t.Open()
}

// update acts on how far the other side says a task is.
func (l *link) update(t store.Task, x *a2a.Task) {
	said := []string{}
	for _, a := range x.Artifacts {
		if a != nil {
			said = append(said, words(a.Parts))
		}
	}
	if m := x.Status.Message; m != nil {
		said = append(said, words(m.Parts))
	}
	text := strings.TrimSpace(strings.Join(said, "\n"))
	switch x.Status.State {
	case a2a.TaskStateCompleted:
		l.answer(t, store.TaskDone, text)
	case a2a.TaskStateInputRequired:
		l.Store.Set("task:"+t.Agent+":"+t.Remote, t.ID)
		l.answer(t, store.TaskDone, text)
	case a2a.TaskStateFailed, a2a.TaskStateCanceled, a2a.TaskStateRejected, a2a.TaskStateAuthRequired:
		if text != "" {
			l.answer(t, store.TaskFailed, text)
			return
		}
		if ended, _ := l.Store.EndTask(t, store.TaskFailed, "", nil); ended {
			l.notice(t.Agent, t.Remote, "did not do what you asked: "+strings.ToLower(strings.TrimPrefix(string(x.Status.State), "TASK_STATE_")))
		}
	}
}

// answer hands what the peer said to the agent, after the same checks as any message.
func (l *link) answer(t store.Task, state, text string) {
	if text == "" {
		text = "(done, without any text)"
	}
	if len(text) > maxText {
		text = strings.ToValidUTF8(text[:maxText], "") + "\n[cut at 64 KB]"
	}
	d := l.Guard.Check(guard.Event{Kind: "agent_message", Agent: t.Remote, To: t.Agent, Content: text})
	msg := &store.Message{From: t.Remote, To: t.Agent, Text: text}
	what := "from " + t.Remote + ": " + clip(text, 200)
	switch {
	case d.Action == "ask":
		id, err := l.Store.Hold(store.Approval{Agent: t.Remote, Kind: "message", To: t.Agent, Priority: "normal", Text: text, Outside: true, Guard: d.Guard, Reason: d.Reason})
		if err != nil {
			l.Log(t.Agent, "internal error: "+err.Error())
			return // tried again at the next poll
		}
		msg, what = nil, fmt.Sprintf("held a message from %s until you decide: agentos approve %d", t.Remote, id)
		l.Held(t.Agent, fmt.Sprintf("%s has answered it. Approve or refuse number %d.", t.Remote, id))
	case !d.Allowed():
		msg, what = nil, "refused a message from "+t.Remote
	}
	ended, err := l.Store.EndTask(t, state, text, msg)
	if err != nil {
		what = "internal error: " + err.Error()
	}
	if ended || err != nil {
		l.Log(t.Agent, what)
	}
}

// poll asks after open tasks, less often the longer they take.
func (l *link) poll(ctx context.Context) {
	asked := map[string]time.Time{}
	for ctx.Err() == nil {
		changed := l.Store.Changed()
		open, err := l.Store.Tasks(false, l.peer.Name, "", store.TaskWorking)
		if err != nil || len(open) == 0 {
			select {
			case <-changed:
			case <-time.After(time.Minute):
			case <-ctx.Done():
			}
			continue
		}
		for _, t := range open {
			age := time.Since(t.At)
			if time.Since(asked[t.ID]) < min(max(age/10, pollPause), 30*time.Second) {
				continue
			}
			asked[t.ID] = time.Now()
			once, cancel := context.WithTimeout(ctx, 30*time.Second)
			x, err := l.client.GetTask(once, &a2a.GetTaskRequest{Tenant: l.peer.Tenant, ID: a2a.TaskID(t.ID)})
			cancel()
			switch {
			case ctx.Err() != nil:
				return
			case err == nil:
				l.update(t, x)
			case permanent(err) || age > giveUp:
				if ended, _ := l.Store.EndTask(t, store.TaskFailed, "", nil); ended {
					l.notice(t.Agent, t.Remote, "no longer answers about what you asked")
				}
			}
		}
		pause(ctx, pollPause/2)
	}
}

// words takes the text out of a message. Agents have no use for the rest yet.
func words(parts a2a.ContentParts) string {
	var out []string
	for _, p := range parts {
		if p == nil {
			continue
		}
		switch x := p.Content.(type) {
		case a2a.Text:
			out = append(out, string(x))
		case a2a.Data:
			b, _ := json.Marshal(x.Value)
			out = append(out, string(b))
		default:
			out = append(out, "[a file was left out]")
		}
	}
	return strings.Join(out, "\n")
}
