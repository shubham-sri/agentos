package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/engine"
	"github.com/shubham-sri/agentos/internal/host"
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
	if err := host.Say(sb, st, to, names, priority, args[0]); err != nil {
		return err
	}
	if sb.GoalKeeper() {
		fmt.Printf("sent to %s; the guard changes the goal if your message does\n", strings.Join(names, ", "))
	} else {
		fmt.Printf("sent to %s; the goal is unchanged\n", strings.Join(names, ", "))
	}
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
		if m.Outside {
			at += " (outside content)"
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

func status(ctx context.Context, sb *config.Sandbox, st *store.Store, out *engine.Output) error {
	running, err := engine.Agents(ctx, sb)
	if err != nil {
		return err
	}
	for _, a := range sb.Agents {
		state := "stopped"
		if slices.Contains(running, a.Name) {
			state = "running"
		}
		fmt.Printf("%-32s %-8s network: %-10s code: %s\n", a.Name, state, a.Access.Network, engine.CodeLevel(a, st))
		m, err := st.Marked(a.Name)
		if err != nil {
			return err
		}
		if m != nil {
			out.Line(a.Name, "outside content since "+m.At.Format("2006-01-02 15:04")+": "+m.Reason)
		}
	}
	waiting, err := st.Waiting()
	if err != nil {
		return err
	}
	if len(waiting) > 0 {
		fmt.Printf("\n%d waiting for your decision: agentos approvals\n", len(waiting))
	}
	stopped, err := st.Stopped()
	if stopped != nil {
		out.Line("sandbox", engine.StoppedError{Stop: *stopped}.Error())
	}
	return err
}

func approvals(st *store.Store, out *engine.Output) error {
	list, err := st.Waiting()
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Println("nothing is waiting for you")
	}
	for _, a := range list {
		what := "a message to " + a.To
		switch a.Kind {
		case "code":
			what = "wants to run code"
		case "host":
			what = "wants a connection"
		}
		who := fmt.Sprintf("%d %s %s", a.ID, a.Agent, what)
		if a.Reason != "" {
			out.Line(who, "why it was held: "+a.Reason)
		}
		if a.Outside {
			out.Line(who, "it may have read text from outside, and may be doing what that said")
		}
		if a.Kind != "code" {
			out.Line(who, "if you approve, it may turn to "+a.To+" from now on")
		}
		out.Line(who, a.Text) // all of it: you decide on what you see
	}
	return nil
}

func decide(st *store.Store, args []string, approve bool) error {
	if len(args) != 1 {
		return errors.New("give the number shown by agentos approvals")
	}
	id, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil {
		return fmt.Errorf("%q is not a number", args[0])
	}
	a, err := st.Decide(id, approve)
	if err != nil {
		return err
	}
	fmt.Println(host.DecisionText(a, approve))
	return st.Log(a.Agent, a.Kind, host.DecisionText(a, approve))
}

func access(sb *config.Sandbox, st *store.Store, args []string) error {
	if len(args) == 0 {
		for _, a := range sb.Agents {
			fmt.Printf("%-32s code_execution=%s network=%s\n", a.Name, engine.CodeLevel(a, st), a.Access.Network)
		}
		return nil
	}
	if len(args) == 3 && args[0] == "set" {
		if level, ok := strings.CutPrefix(args[2], "code_execution="); ok {
			if err := engine.SetCodeLevel(sb, st, args[1], level); err != nil {
				return err
			}
			fmt.Printf("%s: code_execution is %s until the sandbox stops\n", args[1], level)
			return nil
		}
	}
	return errors.New("use: agentos access, or agentos access set <agent> code_execution=<level>; anything else is set in sandbox.toml")
}

func reset(ctx context.Context, sb *config.Sandbox, st *store.Store, yes bool) error {
	if !yes {
		names, err := agentNames(sb, "")
		if err != nil {
			return err
		}
		return fmt.Errorf("this deletes the workspace files, messages, saved state and approvals of %s; goals, logs and snapshots stay. To go ahead: agentos reset --yes", strings.Join(names, ", "))
	}
	if err := engine.Reset(ctx, sb, st); err != nil {
		return err
	}
	fmt.Println("reset; agents start with empty workspaces and no outside content")
	return nil
}

func snapshots(sb *config.Sandbox, out *engine.Output) error {
	list, err := engine.Snapshots(sb)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Println("no snapshots yet")
	}
	for _, s := range list {
		who := s.Guard + " stopped " + s.Agent
		if s.Auto {
			who = "automatic"
		} else if s.Guard == "" {
			who = "you"
		}
		out.Line(s.ID+" "+who, s.Reason)
	}
	return nil
}

func rollback(ctx context.Context, sb *config.Sandbox, st *store.Store, args []string) error {
	if len(args) > 1 {
		return errors.New(`rollback takes one snapshot or time; put a date with a time in quotes`)
	}
	what := "latest"
	if len(args) == 1 {
		what = args[0]
	}
	id, undo, err := engine.Rollback(ctx, sb, st, what)
	if undo != "" {
		fmt.Println("the state until now is saved as snapshot " + undo + "; to take this back: agentos rollback " + undo)
	}
	if err != nil {
		return err
	}
	fmt.Println("everything is back at snapshot " + id + " and stopped. To go on: agentos resume")
	return nil
}
