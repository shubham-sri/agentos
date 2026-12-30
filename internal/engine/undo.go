package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/host"
	"github.com/shubham-sri/agentos/internal/podman"
	"github.com/shubham-sri/agentos/internal/store"
)

// Snapshots saved at a stop, or before going back, are kept apart from automatic ones,
// so that those never push them out.
const (
	keepSnapshots = 10
	spareDisk     = 1 << 30 // automatic snapshots leave this much of your disk free
)

var errNoRoom = errors.New("no room for an automatic snapshot")

// about is what a snapshot says about itself.
type about struct {
	store.Stop
	Auto  bool              `json:"auto,omitempty"`
	State string            `json:"state,omitempty"` // signature of the database
	Files map[string]string `json:"files,omitempty"` // of each agent's workspace
}

type saved struct {
	about
	id, dir string
}

func snapshotDir(sb *config.Sandbox) (string, error) {
	dir, err := stateFor(sb)
	return filepath.Join(dir, "snapshots"), err
}

// savedStates lists complete snapshots, oldest first.
func savedStates(sb *config.Sandbox) (out []saved, err error) {
	all, err := snapshotDir(sb)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(all) // sorted by name, which starts with the time
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, e := range entries {
		s := saved{id: e.Name(), dir: filepath.Join(all, e.Name())}
		if strings.HasSuffix(e.Name(), ".part") {
			continue
		}
		if data, err := os.ReadFile(filepath.Join(s.dir, "about.json")); err == nil && json.Unmarshal(data, &s.about) == nil {
			out = append(out, s)
		}
	}
	return out, nil
}

// Snapshots lists what can be resumed, oldest first.
func Snapshots(sb *config.Sandbox) ([]host.Snapshot, error) {
	list, err := savedStates(sb)
	out := []host.Snapshot{}
	for _, s := range list {
		out = append(out, host.Snapshot{ID: s.id, Auto: s.Auto, Stop: s.Stop})
	}
	return out, err
}

// lookAtFiles describes each workspace, and says how much is in it. An agent without
// one is left out.
func lookAtFiles(ctx context.Context, dir string, sb *config.Sandbox) (sums map[string]string, size map[string]int64, err error) {
	sums, size = map[string]string{}, map[string]int64{}
	var args []string
	for _, a := range sb.Agents {
		vol := workspace(sb.Name, a.Name)
		if exists, err := volumeExists(ctx, vol); err != nil {
			return nil, nil, err
		} else if exists {
			args = append(args, "-v", vol+":/w/"+a.Name+":ro")
		}
	}
	if len(args) == 0 {
		return sums, size, nil
	}
	image, err := ensurePipeImage(ctx)
	if err != nil {
		return nil, nil, err
	}
	out, err := look(ctx, dir, sb.Name, append(args, image, "/pipe", "sums")...)
	if err != nil {
		return nil, nil, err
	}
	for line := range strings.Lines(out) {
		var agent, sum string
		var n int64
		if _, err := fmt.Sscan(line, &agent, &sum, &n); err != nil {
			return nil, nil, err
		}
		sums[agent], size[agent] = sum, n
	}
	return sums, size, nil
}

// saveSnapshot saves everything. Nothing may change workspaces meanwhile. An automatic
// one is saved only if something is different from the newest snapshot; otherwise the
// returned id is empty.
func saveSnapshot(ctx context.Context, dir string, sb *config.Sandbox, st *store.Store, s store.Stop, auto bool) (id string, err error) {
	all, err := snapshotDir(sb)
	if err != nil {
		return "", err
	}
	list, err := savedStates(sb)
	if err != nil {
		return "", err
	}
	var last saved
	if len(list) > 0 {
		last = list[len(list)-1]
	}
	k := kubeOf(sb)
	me := about{Stop: s, Auto: auto, Files: map[string]string{}}
	if me.State, err = st.Signature(); err != nil {
		return "", err
	}
	var size map[string]int64
	if k == nil {
		files, n, err := lookAtFiles(ctx, dir, sb)
		if err == nil {
			me.Files, size = files, n
		} else if auto {
			return "", err
		} // a stop saves everything even if it cannot tell what changed
	}
	same := func() bool { return last.id != "" && me.State == last.State && equal(me.Files, last.Files) }
	if auto && k == nil {
		if same() {
			return "", nil
		}
		var need int64
		for a, n := range size {
			if me.Files[a] != last.Files[a] {
				need += n
			}
		}
		if err := enoughRoom(dir, need, sb.Snapshots.MaxMB); err != nil {
			return "", err
		}
	}

	id = s.At.Format("20060102-150405.000")
	tmp := filepath.Join(all, id+".part") // renamed when complete, so half a snapshot is never offered
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	for _, a := range sb.Agents {
		file := filepath.Join(tmp, a.Name+".tar")
		if k != nil {
			if err := k.export(ctx, a.Name, file); err != nil {
				return "", err
			}
			if me.Files[a.Name], err = fileSum(file); err != nil {
				return "", err
			}
			continue
		}
		if sum := me.Files[a.Name]; sum != "" && sum == last.Files[a.Name] && os.Link(filepath.Join(last.dir, a.Name+".tar"), file) == nil {
			continue // unchanged, so both snapshots share one file
		}
		vol := workspace(sb.Name, a.Name)
		if exists, err := volumeExists(ctx, vol); err != nil {
			return "", err
		} else if !exists {
			continue // it never started
		}
		if _, err := podman.Run(ctx, "volume", "export", vol, "--output", file); err != nil {
			return "", err
		}
	}
	if auto && same() {
		return "", nil
	}
	// Last, so that a mark for outside content is never missing beside files that have it.
	if err := st.Copy(filepath.Join(tmp, "state.db")); err != nil {
		return "", err
	}
	data, err := json.Marshal(me)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(tmp, "about.json"), data, 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, filepath.Join(all, id)); err != nil {
		return "", err
	}
	return id, prune(sb)
}

func equal(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if v == "" || b[k] != v {
			return false
		}
	}
	return true
}

func fileSum(file string) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), err
}

func enoughRoom(dir string, need int64, maxMB int) error {
	if need > int64(maxMB)<<20 {
		return fmt.Errorf("%w: the files take %d MB, and snapshots.max_mb is %d", errNoRoom, need>>20, maxMB)
	}
	var disk syscall.Statfs_t
	if err := syscall.Statfs(dir, &disk); err != nil {
		return err
	}
	if free := int64(disk.Bavail) * int64(disk.Bsize); free < need+spareDisk {
		return fmt.Errorf("%w: this machine's disk is nearly full", errNoRoom)
	}
	return nil
}

// prune deletes the oldest snapshots, counting each kind for itself. A file that two
// snapshots share takes space once.
func prune(sb *config.Sandbox) error {
	list, err := savedStates(sb)
	stops, autos := 0, 0
	var used int64
	seen := map[uint64]bool{}
	for i, s := range slices.Backward(list) { // newest first
		drop := false
		if s.Auto {
			autos++
			var own int64
			entries, _ := os.ReadDir(s.dir)
			for _, e := range entries {
				if info, err := e.Info(); err == nil {
					if sys, ok := info.Sys().(*syscall.Stat_t); ok && !seen[sys.Ino] {
						seen[sys.Ino] = true
						own += info.Size()
					}
				}
			}
			used += own
			drop = autos > sb.Snapshots.Keep || used > int64(sb.Snapshots.MaxMB)<<20
			if i == len(list)-1 {
				drop = false // just made
			}
		} else {
			stops++
			drop = stops > keepSnapshots
		}
		if drop {
			err = errors.Join(err, os.RemoveAll(s.dir))
		}
	}
	return err
}

// running lists containers that are not frozen.
func running(ctx context.Context, sandbox string, filter ...string) ([]string, error) {
	args := []string{"ps", "--filter", "status=running", "--filter", "label=" + label + "=" + sandbox, "--format", "{{.Names}}"}
	out, err := podman.Run(ctx, append(args, filter...)...)
	return strings.Fields(out), err
}

// saveRegularly saves what changed, until ctx ends. Pods cannot be frozen, and files
// that change while they are copied may not fit together, so on Kubernetes this
// happens only before the agents start.
func (r *runner) saveRegularly(ctx context.Context) {
	if r.sb.Snapshots.Every == 0 || r.kube != nil {
		return
	}
	t := time.NewTicker(r.sb.Snapshots.Every)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			r.autoSave(ctx, true)
		case <-ctx.Done():
			return
		}
	}
}

// autoSave saves a snapshot if something changed. With freeze, it holds the agents
// still for that long. Pipes and guards keep going, so nothing times out.
func (r *runner) autoSave(ctx context.Context, freeze bool) {
	if r.sb.Snapshots.Every == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	id, err := func() (string, error) {
		if !freeze {
			return saveSnapshot(ctx, r.dir, r.sb, r.store, automatic(), true)
		}
		// Look first without freezing anyone: most of the time nothing has changed.
		if changed, err := r.changed(ctx); err != nil || !changed {
			return "", err
		}
		r.files.Lock() // no code is writing to a workspace, or will start to
		defer r.files.Unlock()
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var names []string
		for _, a := range r.sb.Agents {
			n, err := running(ctx, r.sb.Name, "--filter", "label="+agentLabel+"="+a.Name)
			if err != nil {
				return "", err
			}
			names = append(names, n...)
		}
		defer r.thaw(names)
		for _, n := range names {
			if _, err := podman.Run(ctx, "pause", n); err != nil {
				// It may have ended by itself just now.
				if still, e := running(ctx, r.sb.Name, "--filter", "name=^"+strings.ReplaceAll(n, ".", "[.]")+"$"); e != nil || len(still) > 0 {
					return "", errors.Join(err, e)
				}
			}
		}
		return saveSnapshot(ctx, r.dir, r.sb, r.store, automatic(), true)
	}()
	switch {
	case ctx.Err() == context.Canceled:
	case err != nil:
		if err.Error() != r.cantSave { // once is enough
			r.cantSave = err.Error()
			r.out.Line("warning", "no automatic snapshot: "+err.Error())
		}
	case id != "":
		r.cantSave = ""
		r.out.Line("kernel", "something changed, so it was saved as snapshot "+id)
	}
}

func automatic() store.Stop { return store.Stop{At: time.Now(), Reason: "saved automatically"} }

// changed says whether something is different from the newest snapshot.
func (r *runner) changed(ctx context.Context) (bool, error) {
	list, err := savedStates(r.sb)
	if err != nil || len(list) == 0 {
		return err == nil, err
	}
	last := list[len(list)-1]
	if state, err := r.store.Signature(); err != nil || state != last.State {
		return err == nil, err
	}
	files, _, err := lookAtFiles(ctx, r.dir, r.sb)
	return err == nil && !equal(files, last.Files), err
}

// thaw lets agents go on, unless everything was stopped in the meantime.
func (r *runner) thaw(names []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.halted != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, n := range names {
		for {
			_, err := podman.Run(ctx, "unpause", n)
			if err == nil {
				break
			}
			frozen, e := podman.Run(ctx, "ps", "--filter", "status=paused", "--filter", "name=^"+strings.ReplaceAll(n, ".", "[.]")+"$", "--format", "{{.Names}}")
			if e == nil && frozen == "" {
				break // it was not frozen, or is gone
			}
			if ctx.Err() != nil { // it must not hang there unnoticed
				r.out.Line("kernel", "could not let "+n+" go on, so it is ended: "+err.Error())
				clean, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				podman.Run(clean, "kill", n)
				cancel()
				break
			}
			time.Sleep(300 * time.Millisecond)
		}
	}
}

// find turns what the human wrote into a snapshot: an id, "latest", a time, or how
// long ago. A time means the newest snapshot that is not later.
func find(list []saved, what string, now time.Time) (saved, error) {
	if what == "" || what == "latest" {
		if len(list) == 0 {
			return saved{}, errors.New("there is no snapshot")
		}
		return list[len(list)-1], nil
	}
	for _, s := range list {
		if s.id == what {
			return s, nil
		}
	}
	at, ok := time.Time{}, false
	if ago, err := time.ParseDuration(what); err == nil && ago > 0 {
		at, ok = now.Add(-ago), true
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04", time.RFC3339} {
		if t, err := time.ParseInLocation(layout, what, now.Location()); err == nil {
			at, ok = t, true
		}
	}
	for _, layout := range []string{"15:04:05", "15:04"} {
		if t, err := time.Parse(layout, what); err == nil {
			at, ok = time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), t.Second(), 0, now.Location()), true
			if at.After(now) { // the last time it was that late
				at = at.AddDate(0, 0, -1)
			}
		}
	}
	if !ok {
		return saved{}, fmt.Errorf("there is no snapshot %q; see agentos snapshots", what)
	}
	for _, s := range slices.Backward(list) {
		if !s.At.After(at) {
			return s, nil
		}
	}
	return saved{}, fmt.Errorf("there is no snapshot from %s or before; see agentos snapshots", at.Format("2006-01-02 15:04:05"))
}

// pin gathers what going back needs, so that no cleaning up can take it away.
func pin(dir string, sb *config.Sandbox, s saved) (part string, err error) {
	if part, err = newPart(dir); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(part)
		}
	}()
	for _, a := range sb.Agents {
		file := filepath.Join(s.dir, a.Name+".tar")
		if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) { // it had no files yet
			if err := os.WriteFile(filepath.Join(part, a.Name+".tar"), make([]byte, 1024), 0o600); err != nil {
				return "", err
			}
			continue
		}
		if kubeOf(sb) == nil {
			if err := fits(file, a.Access.WorkspaceMB); err != nil {
				return "", fmt.Errorf("%s: %w", a.Name, err)
			}
		}
		if err := os.Link(file, filepath.Join(part, a.Name+".tar")); err != nil {
			return "", err
		}
	}
	return part, os.Link(filepath.Join(s.dir, "state.db"), filepath.Join(part, "state.db"))
}

// alone makes sure that only one process at a time puts back saved states. The lock
// of a run is not enough: a run that waits after a stop keeps it.
func alone(dir string) (release func(), err error) {
	f, err := os.OpenFile(filepath.Join(dir, "restore.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("a saved state is being put back right now; try again in a moment")
	}
	return func() { f.Close() }, nil
}

// idle fails if containers are there.
func idle(ctx context.Context, sb *config.Sandbox, stopped *store.Stop) error {
	names, err := Containers(ctx, sb)
	if err != nil || len(names) == 0 {
		return err
	}
	if stopped != nil {
		return errors.New("it is still being stopped; try again in a moment")
	}
	return errors.New("it is running; stop it first with agentos stop")
}

// goBack replaces everything with a pinned snapshot, after saving what is there now if
// that is not saved yet. It leaves the sandbox stopped.
func goBack(ctx context.Context, dir, part string, sb *config.Sandbox, st *store.Store, to saved) (undo string, err error) {
	now := store.Stop{At: time.Now(), Reason: "before you went back to " + to.id}
	// Asking as for an automatic one leaves it out if nothing changed since the last.
	probe, err := unsaved(ctx, dir, sb, st)
	if err != nil {
		return "", fmt.Errorf("saving the present state first: %w", err)
	}
	if probe {
		if undo, err = saveSnapshot(ctx, dir, sb, st, now, false); err != nil {
			return "", fmt.Errorf("saving the present state first: %w", err)
		}
	}
	if err := st.SetStopped(&store.Stop{At: time.Now(), Reason: "you went back to " + to.id, Snapshot: to.id, Saved: true}); err != nil {
		return undo, err
	}
	if err := replace(ctx, dir, part, sb, st); err != nil {
		return undo, err
	}
	for _, a := range sb.Agents {
		err = errors.Join(err, st.Log(a.Name, "kernel", "you went back to snapshot "+to.id))
	}
	return undo, err
}

// unsaved says whether the present state is in no snapshot of the lasting kind.
func unsaved(ctx context.Context, dir string, sb *config.Sandbox, st *store.Store) (bool, error) {
	list, err := savedStates(sb)
	if err != nil || len(list) == 0 || kubeOf(sb) != nil {
		return err == nil, err
	}
	last := list[len(list)-1]
	state, err := st.Signature()
	if err != nil || last.Auto || state != last.State {
		return err == nil, err
	}
	files, _, err := lookAtFiles(ctx, dir, sb)
	return err == nil && !equal(files, last.Files), err
}

// Resume makes a stopped sandbox ready to run again, from its latest state or from an
// older snapshot, with a new goal if one is given. It does not start it.
func Resume(ctx context.Context, sb *config.Sandbox, st *store.Store, id, goal string) error {
	dir, err := stateFor(sb)
	if err != nil {
		return err
	}
	release, err := alone(dir)
	if err != nil {
		return err
	}
	defer release()
	stopped, err := st.Stopped()
	if err != nil {
		return err
	}
	if err := idle(ctx, sb, stopped); err != nil {
		return err
	}
	if err := finishReplacing(ctx, dir, sb, st); err != nil {
		return err
	}
	list, err := savedStates(sb)
	if err != nil {
		return err
	}
	if id == "" || id == "latest" {
		id = ""
		if stopped == nil {
			lasting := slices.DeleteFunc(slices.Clone(list), func(s saved) bool { return s.Auto })
			if len(lasting) == 0 {
				return errors.New("nothing is stopped; use agentos run, or agentos rollback to go back")
			}
			id = lasting[len(lasting)-1].id
		}
	}
	// Nothing ran since the stop, so its own snapshot is what is already there.
	if id != "" && (stopped == nil || id != stopped.Snapshot) {
		to, err := find(list, id, time.Now())
		if err != nil {
			return err
		}
		part, err := pin(dir, sb, to)
		if err != nil {
			return err
		}
		defer os.RemoveAll(part)
		if _, err := goBack(ctx, dir, part, sb, st, to); err != nil {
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

// Rollback goes back to a snapshot, whether or not the sandbox is running. It stops
// every agent, saves the present state, and leaves everything stopped at the older one,
// until the human resumes. undo is the snapshot that takes this back.
func Rollback(ctx context.Context, sb *config.Sandbox, st *store.Store, what string) (id, undo string, err error) {
	dir, release, err := lockState(sb)
	held := err == nil
	if held {
		defer func() { release() }()
	} else if !errors.Is(err, ErrRunning) {
		return "", "", err
	} else if dir, err = stateFor(sb); err != nil {
		return "", "", err
	}
	unlock, err := alone(dir)
	if err != nil {
		return "", "", err
	}
	defer unlock()
	if held {
		if err := Kill(ctx, sb); err != nil { // left by a crash
			return "", "", err
		}
		if err := finishReplacing(ctx, dir, sb, st); err != nil {
			return "", "", err
		}
	}
	list, err := savedStates(sb)
	if err != nil {
		return "", "", err
	}
	stopped, err := st.Stopped()
	if err != nil {
		return "", "", err
	}
	if stopped != nil && (what == "" || what == "latest") { // it is at that one already
		list = slices.DeleteFunc(list, func(s saved) bool { return s.id >= stopped.Snapshot && stopped.Snapshot != "" })
	}
	to, err := find(list, what, time.Now())
	if err != nil {
		return "", "", err
	}
	part, err := pin(dir, sb, to) // before the stop, which may push out the oldest snapshot
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(part) // does nothing once it is in use
	if !held && stopped == nil {
		if stopped, err = stopAndSave(ctx, sb, st); err != nil {
			return "", "", err
		}
		undo = stopped.Snapshot
	}
	for ; ; time.Sleep(200 * time.Millisecond) { // the stop is recorded before the last container is gone
		if err = idle(ctx, sb, stopped); err == nil || ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return "", "", err
	}
	more, err := goBack(ctx, dir, part, sb, st, to)
	if more != "" {
		undo = more
	} else if undo == "" && stopped != nil {
		undo = stopped.Snapshot
	}
	return to.id, undo, err
}

// stopAndSave asks the process that runs the sandbox to stop it as the page's button
// does, and waits until the state is saved.
func stopAndSave(ctx context.Context, sb *config.Sandbox, st *store.Store) (*store.Stop, error) {
	page, err := Page(sb)
	if err != nil {
		return nil, fmt.Errorf("it is starting or ending; try again in a moment: %w", err)
	}
	base, token, _ := strings.Cut(page, "/#")
	req, err := http.NewRequestWithContext(ctx, "POST", base+"/v1/stop", bytes.NewReader([]byte("{}")))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("asking it to stop: %w", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("asking it to stop: it answered with %d", res.StatusCode)
	}
	for end := time.Now().Add(6 * time.Minute); time.Now().Before(end); {
		changed := st.Changed()
		stopped, err := st.Stopped()
		if err != nil {
			return nil, err
		}
		if stopped != nil && stopped.Saved {
			if stopped.Snapshot == "" {
				return nil, errors.New("it is stopped, but its present state could not be saved, so nothing was changed")
			}
			return stopped, nil
		}
		select {
		case <-changed:
		case <-time.After(time.Second):
			if _, release, err := lockState(sb); err == nil {
				release()
				return nil, errors.New("it ended just now, so nothing was changed; try again")
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, errors.New("it did not stop in time, so nothing was changed")
}
