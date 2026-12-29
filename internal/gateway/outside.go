package gateway

import (
	"context"
	"fmt"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/store"
)

// holdConnection is how long a connection waits for the human before it is refused for
// now. Without anyone there, an agent therefore goes on instead of hanging.
var holdConnection = 20 * time.Second

// Rules mark one agent when it is about to get text from outside, and limit what it may
// do afterwards. They are fixed: they need no guard and ask no model.
type Rules struct {
	Agent  config.Agent
	Store  *store.Store
	Log    func(kind, text string)
	Held   func(agent, text string) // tells the human that something waits for them; may be nil
	Marked func(reason string)      // called once, when the agent is first marked; may be nil

	forCode bool
}

// ForCode is for the connections of code the agent wrote. That has its own list of
// hosts and its own rule, so each host is not decided on again.
func (r *Rules) ForCode() *Rules {
	c := *r
	c.forCode = true
	return &c
}

// Mark must be called, and must succeed, before the agent gets the text.
func (r *Rules) Mark(reason string) error {
	if r == nil {
		return nil
	}
	first, err := r.Store.Mark(r.Agent.Name, reason)
	if err == nil && first {
		r.Log("outside", "may have read text from outside from now on: "+reason)
		if r.Marked != nil {
			r.Marked(reason)
		}
	}
	return err
}

// strict reads a setting. One that was never set must not allow anything.
func strict(setting, otherwise string) string {
	if setting == "" {
		return otherwise
	}
	return setting
}

// message says what to do with a message to another agent: allow, ask or block.
func (r *Rules) message(to string) (string, error) {
	known, err := r.Store.Contact(r.Agent.Name, store.ToAgent, to)
	if err != nil || known {
		return "allow", err
	}
	return strict(r.Agent.AfterOutside.NewAgents, "ask"), nil
}

// code says what to do with code that can reach the internet.
func (r *Rules) code(level string) (string, error) {
	if level != "workspace+network" {
		return "allow", nil
	}
	m, err := r.Store.Marked(r.Agent.Name)
	if err != nil || m == nil {
		return "allow", err
	}
	return strict(r.Agent.AfterOutside.CodeWithNetwork, "block"), nil
}

type hostAnswer int

const (
	hostAllowed hostAnswer = iota
	hostRefused            // by the settings or the human
	hostWaits              // for the human
)

// host decides on a connection to host:port, and waits a while for the human if it has
// to ask. An approval counts for this agent and this host:port only.
func (r *Rules) host(ctx context.Context, addr string) (hostAnswer, error) {
	if r == nil || r.forCode {
		return hostAllowed, nil
	}
	known, err := r.Store.Contact(r.Agent.Name, store.ToHost, addr)
	if err != nil {
		return hostRefused, err
	}
	if known {
		return hostAllowed, nil
	}
	return r.askHost(ctx, addr, "a new place, after it may have read text from outside")
}

func (r *Rules) askHost(ctx context.Context, addr, why string) (hostAnswer, error) {
	switch strict(r.Agent.AfterOutside.NewHosts, "ask") {
	case "allow":
		return hostAllowed, nil
	case "block":
		return hostRefused, nil
	}
	name := r.Agent.Name
	id, status, err := r.Store.AskHost(store.Approval{Agent: name, To: addr, Text: "connect to " + addr, Reason: why})
	if err != nil {
		return hostRefused, err
	}
	if status == "done" {
		return hostAllowed, nil
	}
	if status == "new" {
		r.Log("network", fmt.Sprintf("held a connection to %s until you decide: agentos approve %d", addr, id))
		if r.Held != nil {
			r.Held(name, fmt.Sprintf("wants to connect to %s. Approve or refuse number %d.", addr, id))
		}
	}
	limit := time.NewTimer(holdConnection)
	defer limit.Stop()
	for {
		changed := r.Store.Changed()
		a, err := r.Store.Approval(id)
		switch {
		case err != nil:
			return hostRefused, err
		case a.Status == "done":
			return hostAllowed, nil
		case a.Status != "waiting":
			return hostRefused, nil
		}
		select {
		case <-changed:
		case <-limit.C:
			return hostWaits, nil
		case <-ctx.Done():
			return hostWaits, nil
		}
	}
}

// providerTools decides on a model call whose provider would use the internet itself.
// Nobody can see which hosts it turns to, so for a marked agent they count as new,
// even if it used such tools before.
func (r *Rules) providerTools(ctx context.Context, provider string) (hostAnswer, error) {
	m, err := r.Store.Marked(r.Agent.Name)
	if err != nil {
		return hostRefused, err
	}
	if m == nil {
		return hostAllowed, nil
	}
	target := "internet tools of " + provider
	if known, err := r.Store.Contact(r.Agent.Name, store.ToHost, target); err != nil {
		return hostRefused, err
	} else if known {
		return hostAllowed, nil
	}
	return r.askHost(ctx, target, "the provider can turn to any host, after the agent may have read text from outside")
}
