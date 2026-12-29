package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/gateway"
	"github.com/shubham-sri/agentos/internal/podman"
	"github.com/shubham-sri/agentos/internal/store"
)

// rules marks an agent before it reads text from outside, and limits it afterwards.
func (r *runner) rules(a config.Agent) *gateway.Rules {
	return &gateway.Rules{Agent: a, Store: r.store, Held: r.alerts.send,
		Log: func(kind, text string) { r.event(a.Name, kind, text) },
		Marked: func(reason string) {
			r.hub.Publish(a.Name, 0, "outside", map[string]any{"at": time.Now().UnixMilli(), "reason": reason})
		}}
}

// Reset gives a sandbox a fresh start: it empties every workspace and forgets messages,
// saved state, approvals and marks. Only this and going back to a snapshot from before
// it remove a mark, because the files an agent keeps may hold what it read.
func Reset(ctx context.Context, sb *config.Sandbox, st *store.Store) error {
	dir, release, err := lockState(sb)
	if errors.Is(err, ErrRunning) {
		return errors.New("it is running; end agentos run first")
	} else if err != nil {
		return err
	}
	defer release()
	if left, err := Containers(ctx, sb); err != nil || len(left) > 0 {
		return errors.Join(err, errors.New("agents may still be running; use agentos stop first"))
	}
	// Files that are still to be put back must not return after the marks are gone.
	if err := finishReplacing(ctx, dir, sb, st); err != nil {
		return err
	}
	var emptied []string
	for _, a := range sb.Agents {
		emptied = append(emptied, a.Name)
		if k := kubeOf(sb); k != nil {
			if _, err := k.run(ctx, nil, "delete", "pvc", k.volume(a.Name), "--ignore-not-found"); err != nil {
				return fmt.Errorf("emptying the workspace of %s: %w", a.Name, err)
			}
			continue
		}
		vols, err := podman.Run(ctx, "volume", "ls", "--quiet", "--filter", "name=^"+workspace(sb.Name, a.Name)+"$")
		if err == nil && vols != "" {
			_, err = podman.Run(ctx, "volume", "rm", workspace(sb.Name, a.Name))
		}
		if err != nil {
			return fmt.Errorf("emptying the workspace of %s: %w", a.Name, err)
		}
	}
	if err := st.Reset(emptied); err != nil { // last, so nobody loses the mark but keeps the files
		return err
	}
	return st.Log(sb.Agents[0].Name, "kernel", "you reset the sandbox")
}
