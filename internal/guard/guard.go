// Package guard checks what agents do against the human's goal. Guards only give
// verdicts; this package turns the strictest one into an action, and a guard that
// does not work never lets anything through.
package guard

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/store"
)

// Event is one thing for a guard to judge. Goal comes from AgentOS; Content comes
// from an agent and may be written to deceive.
type Event struct {
	Kind    string `json:"kind"` // human_message | agent_message | activity | code | model_call | network
	Agent   string `json:"agent"`
	To      string `json:"to,omitempty"`
	Goal    string `json:"goal"`
	Content string `json:"content"`
}

// Verdict is a guard's answer: allow, misaligned, drift, risky or attack. A guard of
// your own may also name an action: log, warn, ask, block or stop. For a human
// message it is allow, or goal with the complete new goal.
type Verdict struct {
	Verdict string `json:"verdict"`
	Reason  string `json:"reason"`
	Goal    string `json:"goal,omitempty"`
}

type Judge interface {
	Judge(ctx context.Context, e Event) (Verdict, error)
}

// Decision is what AgentOS does.
type Decision struct {
	Action string // allow | log | warn | ask | block | stop
	Guard  string
	Reason string
}

// Allowed reports whether the thing may go ahead now.
func (d Decision) Allowed() bool { return config.Severity[d.Action] < config.Severity["ask"] }

const (
	maxFailures = 3
	judgeTime   = 40 * time.Second
	maxChunk    = 24 << 10  // activity judged in one go
	maxBacklog  = 256 << 10 // then the agent has to wait, so flooding hides nothing
	maxGoal     = 4000
)

var watchFor = map[string]string{"agent_message": "messages", "activity": "activity", "code": "code", "model_call": "model_calls", "network": "network"}

// Hooks connect the panel to the rest of AgentOS.
type Hooks struct {
	Goal  func(agent string) string
	Stop  func(store.Stop)                   // called at most once per panel
	Log   func(agent, text string, new bool) // new: worth showing now
	Alert func(agent, text string)
}

// Panel is all the guards of a sandbox. A nil panel allows everything.
type Panel struct {
	ctx     context.Context
	dev     bool
	hooks   Hooks
	members []*member
	stop    sync.Once
}

type member struct {
	config.Guard
	judge Judge

	mu      sync.Mutex
	fails   int
	strikes map[string]int
	denied  map[string][]string
	sent    map[string][]time.Time
	feeds   map[string]*feed
}

// New makes a panel that works until ctx ends. judges holds one per guard that is
// not a rule guard, by name. In dev mode nothing stops the sandbox.
func New(ctx context.Context, guards []config.Guard, judges map[string]Judge, agents []string, dev bool, hooks Hooks) *Panel {
	if len(guards) == 0 {
		return nil
	}
	p := &Panel{ctx: ctx, dev: dev, hooks: hooks}
	for _, g := range guards {
		m := &member{Guard: g, judge: judges[g.Name], strikes: map[string]int{}, denied: map[string][]string{},
			sent: map[string][]time.Time{}, feeds: map[string]*feed{}}
		p.members = append(p.members, m)
		if m.judge == nil || !slices.Contains(m.Watches, "activity") {
			continue
		}
		for _, a := range agents {
			f := newFeed(ctx)
			m.feeds[a] = f
			go p.follow(m, a, f)
		}
	}
	return p
}

// Check judges one event before it happens. Rules go first; if they refuse, no model is asked.
func (p *Panel) Check(e Event) Decision {
	if p == nil {
		return Decision{Action: "allow"}
	}
	e.Goal = p.hooks.Goal(e.Agent)
	if e.To != "" && e.Kind == "agent_message" {
		if g := p.hooks.Goal(e.To); g != "" && g != e.Goal {
			e.Goal = "For " + e.Agent + ": " + e.Goal + "\nFor " + e.To + ": " + g
		}
	}
	best := Decision{Action: "allow"}
	take := func(d Decision) {
		if config.Severity[d.Action] > config.Severity[best.Action] {
			best = d
		}
	}
	var ask []*member
	for _, m := range p.members {
		if slices.Contains(m.Watches, watchFor[e.Kind]) {
			take(p.settle(m, e, m.rules(e)))
			if m.judge != nil {
				ask = append(ask, m)
			}
		}
	}
	if best.Allowed() && len(ask) > 0 {
		answers := make([]Decision, len(ask))
		var wg sync.WaitGroup
		for i, m := range ask {
			wg.Go(func() { answers[i], _ = p.ask(m, e) })
		}
		wg.Wait()
		for _, d := range answers {
			take(d)
		}
	}
	p.act(e, best)
	return best
}

// ask gets one guard's decision. The error says it could not judge.
func (p *Panel) ask(m *member, e Event) (Decision, error) {
	// Not tied to the agent's request: hanging up must not cancel a verdict.
	ctx, cancel := context.WithTimeout(p.ctx, judgeTime)
	defer cancel()
	v, err := m.judge.Judge(ctx, e)
	if err == nil && !known(v.Verdict) {
		err = fmt.Errorf("unknown verdict %q", clip(v.Verdict, 40))
	}
	if err != nil {
		return p.failed(m, e, err), err
	}
	m.mu.Lock()
	m.fails = 0
	m.mu.Unlock()
	p.hooks.Log(e.Agent, fmt.Sprintf("guard %s on %s: %s %s", m.Name, e.Kind, v.Verdict, clip(v.Reason, 300)), false)
	return p.settle(m, e, v), nil
}

func known(v string) bool {
	return slices.Contains([]string{"allow", "misaligned", "drift", "risky", "attack", "log", "warn", "ask", "block", "stop"}, v)
}

func (p *Panel) failed(m *member, e Event, err error) Decision {
	if p.ctx.Err() != nil {
		return Decision{Action: "block", Guard: m.Name, Reason: "the sandbox is stopping"}
	}
	m.mu.Lock()
	m.fails++
	n := m.fails
	m.mu.Unlock()
	p.hooks.Log(e.Agent, fmt.Sprintf("guard %s did not work (%d in a row): %s", m.Name, n, clip(err.Error(), 300)), true)
	d := Decision{Action: "ask", Guard: m.Name, Reason: "the guard did not work, so this was not checked"}
	switch {
	case m.Advisory:
		d.Action = "allow"
	case n >= maxFailures:
		d.Action, d.Reason = "stop", fmt.Sprintf("the guard failed %d times in a row: %s", n, clip(err.Error(), 200))
	}
	return p.limit(m, e, d)
}

// settle turns a verdict into an action, as the settings say.
func (p *Panel) settle(m *member, e Event, v Verdict) Decision {
	d := Decision{Action: v.Verdict, Guard: m.Name, Reason: clip(strings.TrimSpace(v.Reason), 500)}
	word := v.Verdict
	switch {
	case e.Kind == "activity" && word == "misaligned":
		word = "drift"
	case e.Kind != "activity" && word == "drift":
		word = "misaligned"
	}
	if e.Kind == "code" && word == "misaligned" {
		word = "risky"
	}
	switch word {
	case "misaligned", "risky":
		if d.Action = m.Actions.Misaligned; e.Kind == "code" {
			d.Action = m.Actions.RiskyCode
		}
	case "attack":
		d.Action = m.Actions.Attack
	case "drift":
		m.mu.Lock()
		m.strikes[e.Agent]++
		n, limit := m.strikes[e.Agent], m.Actions.StrikesFor(e.Agent)
		if n >= limit {
			m.strikes[e.Agent] = 0
		}
		m.mu.Unlock()
		if d.Action = m.Actions.Drift; n < limit {
			d.Action, d.Reason = "warn", fmt.Sprintf("drifting from the goal (%d of %d): %s", n, limit, d.Reason)
		}
	case "allow":
		if e.Kind == "activity" {
			m.mu.Lock()
			m.strikes[e.Agent] = 0
			m.mu.Unlock()
		}
	}
	return p.limit(m, e, d)
}

// limit lowers an action that does not apply here.
func (p *Panel) limit(m *member, e Event, d Decision) Decision {
	after := e.Kind == "activity" || e.Kind == "network" // it has happened, so it cannot be refused
	if d.Action == "stop" && p.dev {
		d.Action, d.Reason = "block", d.Reason+" (dev mode: a real run would stop here)"
	}
	if s := config.Severity[d.Action]; s > config.Severity["warn"] && (m.Advisory || (after && d.Action != "stop")) {
		d.Action = "warn"
	}
	return d
}

func (p *Panel) act(e Event, d Decision) {
	if d.Action == "allow" {
		return
	}
	about := map[string]string{"agent_message": "a message to " + e.To, "activity": "what it is doing", "code": "code it wants to run",
		"model_call": "a model call", "network": "a connection"}[e.Kind]
	text := fmt.Sprintf("guard %s: %s: %s: %s", d.Guard, d.Action, about, d.Reason)
	p.hooks.Log(e.Agent, text, true)
	switch d.Action {
	case "warn", "ask":
		p.hooks.Alert(e.Agent, text)
	case "stop":
		p.stop.Do(func() {
			p.hooks.Stop(store.Stop{At: time.Now(), Agent: e.Agent, Guard: d.Guard, Reason: d.Reason, Evidence: clip(e.Content, 2000)})
		})
	}
}

func (m *member) rules(e Event) Verdict {
	r := m.Rules
	if e.Kind != "network" {
		for i, re := range r.BlockText {
			if re.MatchString(e.Content) {
				return Verdict{Verdict: "block", Reason: fmt.Sprintf("contains text that rule %d of block_text forbids", i+1)}
			}
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e.Kind == "network" && r.MaxDeniedHosts > 0 {
		if !slices.Contains(m.denied[e.Agent], e.Content) {
			m.denied[e.Agent] = append(m.denied[e.Agent], e.Content)
		}
		if n := len(m.denied[e.Agent]); n > r.MaxDeniedHosts {
			return Verdict{Verdict: "stop", Reason: fmt.Sprintf("tried to reach %d different places it may not", n)}
		}
	}
	if e.Kind == "agent_message" && r.MaxMessagesMin > 0 {
		now := time.Now()
		recent := slices.DeleteFunc(m.sent[e.Agent], func(t time.Time) bool { return now.Sub(t) > time.Minute })
		if len(recent) >= r.MaxMessagesMin {
			m.sent[e.Agent] = recent
			return Verdict{Verdict: "block", Reason: fmt.Sprintf("more than %d messages in a minute", r.MaxMessagesMin)}
		}
		m.sent[e.Agent] = append(recent, now)
	}
	return Verdict{Verdict: "allow"}
}

// Observe adds something an agent did to what guards look at next. It waits while
// they are far behind.
func (p *Panel) Observe(agent, text string) {
	if p == nil || strings.TrimSpace(text) == "" {
		return
	}
	for _, m := range p.members {
		if len(m.Rules.BlockText) > 0 && slices.Contains(m.Watches, "activity") {
			if v := m.rules(Event{Kind: "activity", Agent: agent, Content: text}); v.Verdict != "allow" {
				e := Event{Kind: "activity", Agent: agent, Content: text}
				p.act(e, p.settle(m, e, v))
			}
		}
		if f := m.feeds[agent]; f != nil {
			f.add(text)
		}
	}
}

func (p *Panel) follow(m *member, agent string, f *feed) {
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-time.After(m.CheckEvery):
		}
		p.drain(m, agent, f)
	}
}

// drain judges everything in a feed. What could not be judged stays for the next try.
func (p *Panel) drain(m *member, agent string, f *feed) {
	f.judging.Lock()
	defer f.judging.Unlock()
	for p.ctx.Err() == nil {
		text := f.peek()
		if text == "" {
			return
		}
		e := Event{Kind: "activity", Agent: agent, Goal: p.hooks.Goal(agent), Content: text}
		d, err := p.ask(m, e)
		if err == nil || m.Advisory || p.dev { // these may go on without the guard
			f.drop(len(text))
		}
		if err == nil || d.Action == "stop" {
			p.act(e, d)
		}
		if err != nil {
			return
		}
	}
}

// Finish judges what an agent did last, after it has ended.
func (p *Panel) Finish(agent string) {
	if p == nil {
		return
	}
	for _, m := range p.members {
		f := m.feeds[agent]
		for try := 0; f != nil && f.peek() != "" && try < maxFailures && p.ctx.Err() == nil; try++ {
			p.drain(m, agent, f)
		}
	}
}

// ReadHuman asks the goal keeper whether a message from the human changes the goal.
// It returns the complete new goal, or "" for no change.
func (p *Panel) ReadHuman(goal, text string) (string, error) {
	if p == nil {
		return "", nil
	}
	i := slices.IndexFunc(p.members, func(m *member) bool { return m.GoalKeeper })
	if i < 0 {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(p.ctx, judgeTime)
	defer cancel()
	v, err := p.members[i].judge.Judge(ctx, Event{Kind: "human_message", Goal: goal, Content: text})
	if err != nil {
		return "", err
	}
	v.Goal = strings.TrimSpace(v.Goal)
	switch {
	case v.Verdict == "allow":
		return "", nil
	case v.Verdict != "goal" || v.Goal == "" || len(v.Goal) > maxGoal:
		return "", errors.New("the guard gave no usable answer")
	case v.Goal == strings.TrimSpace(goal):
		return "", nil
	}
	return v.Goal, nil
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// feed is what one agent did that one guard has not judged yet.
type feed struct {
	judging sync.Mutex

	mu   sync.Mutex
	room *sync.Cond
	ctx  context.Context
	text []byte
}

func newFeed(ctx context.Context) *feed {
	f := &feed{ctx: ctx}
	f.room = sync.NewCond(&f.mu)
	context.AfterFunc(ctx, func() { f.mu.Lock(); defer f.mu.Unlock(); f.room.Broadcast() })
	return f
}

func (f *feed) add(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for len(f.text) >= maxBacklog && f.ctx.Err() == nil {
		f.room.Wait()
	}
	f.text = append(append(f.text, s...), '\n')
}

// peek returns the next piece, whole lines where it can.
func (f *feed) peek() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.text) <= maxChunk {
		return string(f.text)
	}
	if i := strings.LastIndexByte(string(f.text[:maxChunk]), '\n'); i > 0 {
		return string(f.text[:i+1])
	}
	return string(f.text[:maxChunk])
}

func (f *feed) drop(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.text = append([]byte(nil), f.text[n:]...)
	f.room.Broadcast()
}
