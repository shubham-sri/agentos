package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/host"
	"github.com/shubham-sri/agentos/internal/podman"
	"github.com/shubham-sri/agentos/internal/store"
)

const keepSnapshots = 10

// halt stops everything: freeze, save, then kill. Only the first call in a round counts.
func (r *runner) halt(s store.Stop) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stop != nil && r.halted == nil {
		r.stop(s)
	}
}

// freezeAndSave leaves the containers paused; the caller kills them, whether or not
// saving worked.
func (r *runner) freezeAndSave(s *store.Stop) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	r.out.Line("kernel", "STOPPING: "+StoppedError{*s}.Error())
	// Recorded first: even if this process dies now, nothing starts again by itself.
	fail := func(what string, err error) {
		if err != nil {
			r.out.Line("kernel", what+": "+err.Error())
		}
	}
	fail("could not record the stop", r.store.SetStopped(s))
	names, err := podmanNames(ctx, r.sb.Name)
	if r.kube != nil { // Kubernetes cannot freeze a pod, so end them now
		err = errors.Join(err, r.kube.kill(ctx))
	}
	if err == nil && len(names) > 0 {
		_, err = podman.Run(ctx, append([]string{"pause"}, names...)...)
	}
	if err != nil { // one may just have ended by itself; those that run are killed next
		r.out.Line("kernel", "could not freeze every container: "+err.Error())
	}
	id, err := saveSnapshot(ctx, r.sb, r.store, s)
	if err != nil {
		fail("could not save a snapshot", err)
	} else {
		s.Snapshot = id
		r.out.Line("kernel", "saved as snapshot "+id)
	}
	fail("could not record the stop", r.store.SetStopped(s))
	who := s.Agent
	if who != "" {
		r.save(who, "guard", "stopped everything: "+s.Reason)
	}
	if s.Guard != "" {
		r.alerts.stopped(*s)
	}
}

func snapshotDir(sb *config.Sandbox) (string, error) {
	dir, err := stateFor(sb)
	return filepath.Join(dir, "snapshots"), err
}

func saveSnapshot(ctx context.Context, sb *config.Sandbox, st *store.Store, s *store.Stop) (string, error) {
	all, err := snapshotDir(sb)
	if err != nil {
		return "", err
	}
	id := s.At.Format("20060102-150405.000")
	tmp := filepath.Join(all, id+".part") // renamed when complete, so half a snapshot is never offered
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return "", err
	}
	if err := st.Copy(filepath.Join(tmp, "state.db")); err != nil {
		return "", err
	}
	for _, a := range sb.Agents {
		if k := kubeOf(sb); k != nil {
			if err := k.export(ctx, a.Name, filepath.Join(tmp, a.Name+".tar")); err != nil {
				return "", err
			}
			continue
		}
		vol := workspace(sb.Name, a.Name)
		if _, err := podman.Run(ctx, "volume", "inspect", vol); err != nil {
			continue // it never started
		}
		if _, err := podman.Run(ctx, "volume", "export", vol, "--output", filepath.Join(tmp, a.Name+".tar")); err != nil {
			return "", err
		}
	}
	about, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(tmp, "about.json"), about, 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, filepath.Join(all, id)); err != nil {
		return "", err
	}
	list, err := Snapshots(sb)
	for len(list) > keepSnapshots {
		err = errors.Join(err, os.RemoveAll(filepath.Join(all, list[0].ID)))
		list = list[1:]
	}
	return id, err
}

// Snapshots lists what can be resumed, oldest first.
func Snapshots(sb *config.Sandbox) ([]host.Snapshot, error) {
	dir, err := snapshotDir(sb)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir) // sorted by name, which starts with the time
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	out := []host.Snapshot{}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".part") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name(), "about.json"))
		if err != nil {
			continue
		}
		s := host.Snapshot{ID: e.Name()}
		if json.Unmarshal(data, &s.Stop) == nil {
			out = append(out, s)
		}
	}
	return out, nil
}

// Resume makes a stopped sandbox ready to run again, from its latest state or from an
// older snapshot, with a new goal if one is given. It does not start it.
func Resume(ctx context.Context, sb *config.Sandbox, st *store.Store, id, goal string) error {
	stopped, err := st.Stopped()
	if err != nil {
		return err
	}
	running, err := Containers(ctx, sb)
	if err != nil {
		return err
	}
	if len(running) > 0 {
		if stopped != nil {
			return errors.New("it is still being stopped; try again in a moment")
		}
		return errors.New("it is running; stop it first with agentos stop")
	}
	list, err := Snapshots(sb)
	if err != nil {
		return err
	}
	if id == "" || id == "latest" {
		switch {
		case stopped != nil:
			id = stopped.Snapshot
		case len(list) > 0:
			id = list[len(list)-1].ID
		default:
			return errors.New("there is no snapshot, and nothing is stopped; use agentos run")
		}
	} else if !slices.ContainsFunc(list, func(s host.Snapshot) bool { return s.ID == id }) {
		return fmt.Errorf("there is no snapshot %q; see agentos snapshots", id)
	}
	// Nothing ran since the stop, so its own snapshot is what is already there.
	if stopped == nil || id != stopped.Snapshot {
		if err := restore(ctx, sb, st, id); err != nil {
			return fmt.Errorf("going back to %s: %w", id, err)
		}
	}
	if strings.TrimSpace(goal) != "" {
		var names []string
		for _, a := range sb.Agents {
			names = append(names, a.Name)
		}
		if err := st.SetGoal("", goal, names); err != nil {
			return err
		}
		for _, n := range names {
			if err := st.Log(n, "goal", "you changed the goal: "+goal); err != nil {
				return err
			}
		}
	}
	return st.SetStopped(nil)
}

// ResumeOrTell resumes a sandbox. waiting reports that another agentos process has it
// open and goes on by itself; otherwise the caller runs it.
func ResumeOrTell(ctx context.Context, sb *config.Sandbox, st *store.Store, id, goal string) (waiting bool, err error) {
	_, release, err := lockState(sb)
	if err == nil {
		defer release()
	} else if !errors.Is(err, ErrRunning) {
		return false, err
	} else if stopped, e := st.Stopped(); e != nil || stopped == nil {
		return true, errors.Join(e, errors.New("it is running, not stopped"))
	} else {
		waiting = true
	}
	return waiting, Resume(ctx, sb, st, id, goal)
}

func restore(ctx context.Context, sb *config.Sandbox, st *store.Store, id string) error {
	all, err := snapshotDir(sb)
	if err != nil {
		return err
	}
	var restored []string // the agents whose files go back, and with them their mark
	for _, a := range sb.Agents {
		file, vol := filepath.Join(all, id, a.Name+".tar"), workspace(sb.Name, a.Name)
		if _, err := os.Stat(file); err != nil {
			continue // it had no workspace yet
		}
		restored = append(restored, a.Name)
		if k := kubeOf(sb); k != nil {
			if err := k.restore(ctx, a.Name, file); err != nil {
				return err
			}
			continue
		}
		if _, err := podman.Run(ctx, "volume", "inspect", vol); err == nil {
			if _, err := podman.Run(ctx, "volume", "rm", vol); err != nil {
				return err
			}
		}
		if _, err := podman.Run(ctx, "volume", "create", vol); err != nil {
			return err
		}
		if _, err := podman.Run(ctx, "volume", "import", vol, file); err != nil {
			return err
		}
	}
	return st.Restore(filepath.Join(all, id, "state.db"), restored...)
}
