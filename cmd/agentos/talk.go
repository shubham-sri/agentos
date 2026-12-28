package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/engine"
	"github.com/shubham-sri/agentos/internal/store"
)

func agentNames(sb *config.Sandbox, only string) ([]string, error) {
	var names []string
	for _, a := range sb.Agents {
		if only == "" || a.Name == only {
			names = append(names, a.Name)
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("there is no agent named %q", only)
	}
	return names, nil
}

func send(sb *config.Sandbox, st *store.Store, args []string, to, priority string) error {
	if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
		return errors.New(`put the message in quotes: agentos send "text"`)
	}
	if _, ok := store.Priorities[priority]; !ok {
		return errors.New("priority must be low, normal, high or urgent")
	}
	names, err := agentNames(sb, to)
	if err != nil {
		return err
	}
	for _, name := range names {
		if _, err := st.Send(store.Message{Source: store.Human, From: store.Human, To: name, Priority: priority, Text: args[0]}); err != nil {
			return err
		}
		if err := st.Log(name, "message", "from you ("+priority+"): "+args[0]); err != nil {
			return err
		}
	}
	fmt.Printf("sent to %s; the goal is unchanged\n", strings.Join(names, ", "))
	return nil
}

func goal(sb *config.Sandbox, st *store.Store, out *engine.Output, args []string, agent string) error {
	names, err := agentNames(sb, agent)
	if err != nil {
		return err
	}
	switch {
	case len(args) == 0:
		for i, name := range names {
			g, err := st.Goal(name)
			if err != nil {
				return err
			}
			if i == 0 {
				out.Line("sandbox", g.Sandbox)
			}
			if g.Agent != "" {
				out.Line(name, g.Agent)
			}
		}
	case len(args) == 1 && args[0] == "history":
		all, err := st.GoalHistory()
		if err != nil {
			return err
		}
		for _, g := range all {
			who := g.Agent
			if who == "" {
				who = "sandbox"
			}
			if agent == "" || g.Agent == agent {
				out.Line(fmt.Sprintf("%d %s %s, set by %s", g.Version, g.At.Format("2006-01-02 15:04"), who, g.Origin), g.Text)
			}
		}
	case len(args) == 2 && args[0] == "set" && strings.TrimSpace(args[1]) != "":
		if err := st.SetGoal(agent, args[1], names); err != nil {
			return err
		}
		for _, name := range names {
			if err := st.Log(name, "goal", "you changed the goal: "+args[1]); err != nil {
				return err
			}
		}
		fmt.Printf("goal changed; told %s\n", strings.Join(names, ", "))
	default:
		return errors.New(`use: agentos goal, agentos goal set "text", or agentos goal history`)
	}
	return nil
}

func inbox(st *store.Store, out *engine.Output) error {
	list, err := st.Inbox(100)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Println("no messages yet")
	}
	for _, m := range list {
		at := m.SentAt
		if t, err := time.Parse(time.RFC3339, at); err == nil {
			at = t.Local().Format("2006-01-02 15:04")
		}
		out.Line(at+" "+m.From, m.Text)
	}
	return nil
}

func logs(ctx context.Context, sb *config.Sandbox, st *store.Store, out *engine.Output, agent string, follow bool) error {
	if agent != "" {
		if _, err := agentNames(sb, agent); err != nil {
			return err
		}
	}
	after := int64(-1)
	for {
		changed := st.Changed()
		list, err := st.Events(after, agent, 200)
		if err != nil {
			return err
		}
		after = max(after, 0)
		for _, e := range list {
			who := e.Agent
			if e.Kind != "output" {
				who = "kernel] [" + who
			}
			out.Line(e.At.Format("15:04:05")+" "+who, e.Text)
			after = e.ID
		}
		if len(list) == 200 {
			continue
		}
		if !follow {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil
		}
	}
}
