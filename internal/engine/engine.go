// Package engine runs a sandbox: for each agent, one locked container joined to
// one networkless pipe container whose only connection is to this process.
package engine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/gateway"
	"github.com/shubham-sri/agentos/internal/guard"
	"github.com/shubham-sri/agentos/internal/host"
	"github.com/shubham-sri/agentos/internal/pipe"
	"github.com/shubham-sri/agentos/internal/podman"
	"github.com/shubham-sri/agentos/internal/project"
	"github.com/shubham-sri/agentos/internal/remote"
	"github.com/shubham-sri/agentos/internal/seccomp"
	"github.com/shubham-sri/agentos/internal/store"
)

//go:embed all:pipebin
var pipeBinaries embed.FS

//go:embed sdk/agentos_sdk.py
var pythonSDK []byte

const (
	label      = "agentos.sandbox"
	agentLabel = "agentos.agent"
)

// Output serialises lines from many agents and strips terminal control codes,
// so an agent cannot rewrite what you see.
type Output struct {
	mu sync.Mutex
	w  io.Writer
}

func NewOutput(w io.Writer) *Output { return &Output{w: w} }

func (o *Output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.w.Write(p)
}

// Line prints one line, or one per line of text, each marked with who it is from.
func (o *Output) Line(who, text string) {
	for line := range strings.SplitSeq(strings.TrimRight(text, "\n"), "\n") {
		o.line(who, line)
	}
}

func (o *Output) line(who, text string) {
	text = strings.Map(func(r rune) rune {
		if r != '\t' && !unicode.IsPrint(r) {
			return '\uFFFD'
		}
		return r
	}, strings.TrimRight(text, "\r"))
	fmt.Fprintf(o, "[%s] %s\n", who, text)
}

func workspace(sandbox, agent string) string {
	return "agentos." + sandbox + "." + agent + ".workspace"
}

// stateFor returns a sandbox's private folder. Two projects cannot share a name, and
// with it a workspace and a message queue.
func stateFor(sb *config.Sandbox) (string, error) {
	home, err := config.StateDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, sb.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	owner := filepath.Join(dir, "project")
	data, err := os.ReadFile(owner)
	if errors.Is(err, os.ErrNotExist) {
		return dir, os.WriteFile(owner, []byte(sb.Root), 0o600)
	}
	if err == nil && string(data) != sb.Root {
		return "", fmt.Errorf("the name %q already belongs to %s; choose another sandbox.name, or delete %s if you moved that project", sb.Name, data, owner)
	}
	return dir, err
}

// OpenStore opens a sandbox's messages, goals and log, whether or not it is running.
func OpenStore(sb *config.Sandbox) (*store.Store, error) {
	dir, err := stateFor(sb)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		return nil, err
	}
	err = st.SeedGoal("", sb.Goal)
	for _, a := range sb.Agents {
		err = errors.Join(err, st.SeedGoal(a.Name, a.Goal))
	}
	if err != nil {
		st.Close()
		return nil, err
	}
	return st, nil
}

// installSDK writes the Python SDK once per version, and returns its folder.
func installSDK() (string, error) {
	home, err := config.StateDir()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(pythonSDK)
	dir := filepath.Join(home, "sdk", hex.EncodeToString(sum[:8]))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	file := filepath.Join(dir, "agentos_sdk.py")
	if data, err := os.ReadFile(file); err == nil && bytes.Equal(data, pythonSDK) {
		return dir, nil
	}
	return dir, os.WriteFile(file, pythonSDK, 0o644)
}

var ErrRunning = errors.New("already running")

// lockState makes sure only one process runs a sandbox.
func lockState(sb *config.Sandbox) (dir string, release func(), err error) {
	if dir, err = stateFor(sb); err != nil {
		return "", nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return "", nil, fmt.Errorf("%w: sandbox %q", ErrRunning, sb.Name)
	}
	return dir, func() { f.Close() }, nil
}

func ensurePipeImage(ctx context.Context) (string, error) {
	arch, err := podman.Run(ctx, "info", "--format", "{{.Host.Arch}}")
	if err != nil {
		return "", err
	}
	bin, err := pipeBinaries.ReadFile("pipebin/pipe-" + arch)
	if err != nil {
		return "", fmt.Errorf("this agentos program has no pipe for %s; build it with make", arch)
	}
	sum := sha256.Sum256(bin)
	tag := "localhost/agentos/pipe:" + hex.EncodeToString(sum[:8])
	if ok, err := podman.ImageExists(ctx, tag); err != nil || ok {
		return tag, err
	}
	dir, err := os.MkdirTemp("", "agentos-pipe-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "pipe"), bin, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "Containerfile"), []byte("FROM scratch\nCOPY pipe /pipe\n"), 0o644); err != nil {
		return "", err
	}
	_, err = podman.Run(ctx, "build", "-t", tag, dir)
	return tag, err
}

// harden applies to every container AgentOS starts.
func harden(seccomp string) []string {
	return []string{"--rm", "--read-only", "--read-only-tmpfs=false", "--cap-drop=all",
		"--security-opt=no-new-privileges", "--http-proxy=false", "--pull=never", "--log-driver=none",
		"--security-opt=seccomp=" + seccomp}
}

func pipeArgs(sandbox, name, image, seccomp string) []string {
	args := append([]string{"run", "-i", "--name", name, "--label", label + "=" + sandbox}, harden(seccomp)...)
	return append(args, "--network=none", "--user=65534:65534", "--memory=128m", "--memory-swap=128m",
		"--pids-limit=64", image, "/pipe")
}

// proxyEnv points programs at the only way out.
func proxyEnv() map[string]string {
	proxy, local := fmt.Sprintf("http://127.0.0.1:%d", pipe.ProxyPort), "127.0.0.1,localhost"
	return map[string]string{"HTTP_PROXY": proxy, "HTTPS_PROXY": proxy, "http_proxy": proxy, "https_proxy": proxy, "NO_PROXY": local, "no_proxy": local}
}

// ownEnv is set by AgentOS last, whatever the settings say.
var ownEnv = []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "NO_PROXY", "no_proxy", "AGENTOS_URL", "AGENTOS_AGENT", "PYTHONPATH"}

func agentEnv(a config.Agent, models map[string]string) map[string]string {
	env := map[string]string{"HOME": "/workspace", "PYTHONUNBUFFERED": "1", "PYTHONDONTWRITEBYTECODE": "1", "NODE_USE_ENV_PROXY": "1"}
	for _, from := range []map[string]string{models, a.Env, proxyEnv()} {
		for k, v := range from {
			env[k] = v
		}
	}
	env["AGENTOS_URL"] = fmt.Sprintf("http://127.0.0.1:%d", pipe.APIPort)
	env["AGENTOS_AGENT"] = a.Name
	env["PYTHONPATH"] = strings.TrimSuffix("/opt/agentos:"+a.Env["PYTHONPATH"], ":")
	return env
}

func agentArgs(sandbox string, a config.Agent, name, pipeName, image, pipeImage, seccomp, sdk string, models map[string]string) ([]string, error) {
	x := a.Access
	vm := x.Isolation == "microvm"
	args := append([]string{"run", "--name", name, "--label", label + "=" + sandbox, "--label", agentLabel + "=" + a.Name}, harden(seccomp)...)
	args = append(args, limits(vm, pipeImage, x.CPUs, x.MemoryMB, x.TmpMB, x.PIDs)...)
	args = append(args, "--network=container:"+pipeName, "--user=1000:1000",
		"--workdir=/agent", "-v", a.Code+":/agent:ro", "-v", workspace(sandbox, a.Name)+":/workspace:U",
		"-v", sdk+":/opt/agentos:ro")
	for _, m := range x.Mounts {
		mode := "ro"
		if m.Writable {
			mode = "rw"
		}
		args = append(args, "-v", m.Source+":"+m.Target+":"+mode)
	}
	env := agentEnv(a, models)
	for _, k := range x.EnvFromHost {
		if _, ok := os.LookupEnv(k); !ok {
			return nil, fmt.Errorf("agent %s: env_from_host names %s, which is not set", a.Name, k)
		}
		if !slices.Contains(ownEnv, k) {
			delete(env, k)
			args = append(args, "--env", k) // by name, so the value stays out of the process list
		}
	}
	for k, v := range env {
		args = append(args, "--env", k+"="+v)
	}
	return append(append(args, "--entrypoint=", image), launch(vm, x.PIDs, x.MemoryMB, a.Command...)...), nil
}

// Containers lists what is running or frozen for a sandbox.
func Containers(ctx context.Context, sb *config.Sandbox) ([]string, error) {
	names, err := podmanNames(ctx, sb.Name)
	if k := kubeOf(sb); k != nil && err == nil {
		var pods []string
		pods, err = k.pods(ctx)
		names = append(names, pods...)
	}
	return names, err
}

func podmanNames(ctx context.Context, sandbox string, filter ...string) ([]string, error) {
	// Podman leaves out frozen containers unless asked for them.
	args := []string{"ps", "--filter", "status=running", "--filter", "status=paused", "--filter", "label=" + label + "=" + sandbox, "--format", "{{.Names}}"}
	out, err := podman.Run(ctx, append(args, filter...)...)
	return strings.Fields(out), err
}

// Agents lists the names of the agents that are running.
func Agents(ctx context.Context, sb *config.Sandbox) ([]string, error) {
	if k := kubeOf(sb); k != nil {
		return k.agents(ctx)
	}
	out, err := podman.Run(ctx, "ps", "--filter", "label="+label+"="+sb.Name, "--filter", "label="+agentLabel,
		"--format", `{{.Label "`+agentLabel+`"}}`)
	return strings.Fields(out), err
}

// Kill ends every container of a sandbox and confirms that none is left. Agents go
// first, because Podman cannot remove a pipe while an agent still depends on it.
func Kill(ctx context.Context, sb *config.Sandbox) error {
	sandbox := sb.Name
	if k := kubeOf(sb); k != nil {
		if err := k.kill(ctx); err != nil {
			return err
		}
	}
	var last error
	for range 20 {
		names, err := podmanNames(ctx, sandbox, "--filter", "label="+agentLabel)
		if err == nil && len(names) == 0 {
			names, err = podmanNames(ctx, sandbox)
		}
		if err != nil {
			return err
		}
		if len(names) == 0 {
			return nil
		}
		_, last = podman.Run(ctx, append([]string{"kill"}, names...)...)
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("containers of %q are still running: %w", sandbox, last)
}

// Options are how a sandbox is run, as opposed to what it is.
type Options struct {
	Dev     bool // guards warn instead of stopping everything
	Wait    bool // after a stop, stay and wait to be resumed
	Desktop bool // allow desktop notifications
}

// StoppedError says that a guard, or the human, stopped the sandbox.
type StoppedError struct{ store.Stop }

func (e StoppedError) Error() string {
	who := "guard " + e.Guard + " stopped it because of " + e.Agent
	if e.Guard == "" {
		who = "you stopped it"
	}
	return fmt.Sprintf("this sandbox is stopped: %s (%s). To go on: agentos resume latest", who, e.Reason)
}

// Run starts every agent and waits until all exit or ctx ends.
func Run(ctx context.Context, sb *config.Sandbox, out *Output) error {
	return RunWith(ctx, sb, out, Options{})
}

// RunWith is Run with options. Whatever happens, no container of this sandbox is
// left running when it returns.
func RunWith(ctx context.Context, sb *config.Sandbox, out *Output, opt Options) (err error) {
	dir, release, err := lockState(sb)
	if err != nil {
		return err
	}
	defer release()
	filter, err := seccomp.Write(dir)
	if err != nil {
		return err
	}
	// Holding the lock means anything still running was left by a crash.
	if err := Kill(ctx, sb); err != nil {
		return err
	}
	st, err := OpenStore(sb)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := finishReplacing(ctx, dir, sb, st); err != nil {
		return err
	}
	stopped, err := st.Stopped()
	if err != nil {
		return err
	}
	if stopped != nil && !(opt.Wait && opt.Dev) {
		return StoppedError{*stopped}
	}
	r := &runner{sb: sb, dir: dir, seccomp: filter, codeDir: filepath.Join(dir, "code"), store: st, out: out, opt: opt,
		keys: map[string]string{}, hub: gateway.NewHub(), kube: kubeOf(sb), id: strings.ToLower(rand.Text()[:8])}
	if err := r.prepare(ctx); err != nil {
		return err
	}
	defer r.clearCode()
	dismiss, err := watch(r.id, sb.Name, r.kube)
	if err != nil {
		return fmt.Errorf("starting the watchdog: %w", err)
	}
	defer func() {
		clean, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		left := Kill(clean, sb)
		if left == nil {
			dismiss()
		}
		err = errors.Join(err, left)
	}()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	url, stopHost, err := host.Serve(ctx, dir, sb, st, r.hub, host.Controls{
		Stop:      func() { r.halt(store.Stop{At: time.Now(), Reason: "you pressed stop"}) },
		Resume:    func(ctx context.Context, id, goal string) error { return Resume(ctx, sb, st, id, goal) },
		Snapshots: func() ([]host.Snapshot, error) { return Snapshots(sb) },
	})
	if err != nil {
		return err
	}
	defer stopHost()
	out.Line("kernel", "watch and steer it here: "+url)
	if len(sb.Guards) == 0 {
		out.Line("warning", "there is no [guard], so nothing checks whether agents keep to the goal")
	}
	for {
		if stopped == nil {
			if stopped, err = r.round(ctx); stopped == nil {
				return err
			}
		}
		if !opt.Wait {
			return StoppedError{*stopped}
		}
		out.Line("kernel", "everything is stopped. To go on, use the page or run: agentos resume latest")
		if err := waitResumed(ctx, st); err != nil {
			return err
		}
		stopped = nil
		out.Line("kernel", "resumed")
	}
}

func waitResumed(ctx context.Context, st *store.Store) error {
	for {
		changed := st.Changed()
		if still, err := st.Stopped(); err != nil || still == nil {
			return err
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

type runner struct {
	sb                    *config.Sandbox
	dir, seccomp, codeDir string
	pipeImage, sdk        string
	localPipe             string                       // for throwaway code and guards, which always run here
	images                map[string]string            // by agent, or "guard-" and a guard's name
	envs                  map[string]map[string]string // by agent
	store                 *store.Store
	out                   *Output
	opt                   Options
	keys                  map[string]string // by provider; held by this process only
	hub                   *gateway.Hub
	tokens, peerKeys      map[string]string // by caller, and by peer
	alerts                alerter
	kube                  *kube        // nil: agents run in Podman
	arch                  string       // of the images, on Kubernetes
	id                    string       // of this run, in the name of each of its containers
	files                 sync.RWMutex // read-locked by code that can write to a workspace
	cantSave              string       // the last reason why no automatic snapshot was saved

	guard *guard.Panel // of this round
	shut  atomic.Bool  // nothing gets through to an agent or out of one any more

	vmMu    sync.Mutex
	vmTried bool // whether micro-VMs were tried; vmErr says why they do not work
	vmErr   error
	vmTold  sync.Map // agents whose run_code was explained

	mu     sync.Mutex
	stop   func(store.Stop) // set while a round is running
	halted *store.Stop
}

// prepare does everything that can fail before any agent starts.
func (r *runner) prepare(ctx context.Context) (err error) {
	sb := r.sb
	key := func(who, provider string) error {
		p := sb.Providers[provider]
		if r.keys[p.Name] = os.Getenv(p.KeyEnv); p.KeyEnv != "" && r.keys[p.Name] == "" {
			return fmt.Errorf("%s: the provider %s needs its key in the environment variable %s", who, p.Name, p.KeyEnv)
		}
		return nil
	}
	r.envs, r.images = map[string]map[string]string{}, map[string]string{}
	for _, a := range sb.Agents {
		if r.envs[a.Name], err = project.ModelEnv(sb, a); err != nil {
			return fmt.Errorf("agent %s: %w", a.Name, err)
		}
		for _, m := range a.Models {
			if err := key("agent "+a.Name, m.Provider); err != nil {
				return err
			}
		}
		for _, w := range project.Warnings(sb, a) {
			r.out.Line("warning", a.Name+": "+w)
		}
	}
	for _, g := range sb.Guards {
		if g.Type == "llm" {
			if err := key("guard "+g.Name, g.Provider); err != nil {
				return err
			}
		}
	}
	if r.tokens, err = sb.Serve.Tokens(); err != nil {
		return err
	}
	r.peerKeys = map[string]string{}
	for _, p := range sb.Peers {
		if r.peerKeys[p.Name] = os.Getenv(p.KeyEnv); p.KeyEnv != "" && r.peerKeys[p.Name] == "" {
			return fmt.Errorf("peers.%s: needs its token in the environment variable %s", p.Name, p.KeyEnv)
		}
	}
	if r.alerts, err = newAlerter(sb, r.opt, r.out); err != nil {
		return err
	}
	if r.sdk, err = installSDK(); err != nil {
		return err
	}
	if r.pipeImage, err = ensurePipeImage(ctx); err != nil {
		return err
	}
	r.localPipe = r.pipeImage
	// Each run's private copies of the code. The folder itself is never replaced:
	// Podman's VM on macOS caches it, and would not see a new one for a while.
	if err := os.MkdirAll(r.codeDir, 0o700); err != nil {
		return err
	}
	if err := r.clearCode(); err != nil {
		return err
	}
	for _, a := range sb.Agents { // before images are built, which can take long
		if a.Access.Isolation == "microvm" {
			if err := r.microVMs(ctx); err != nil {
				return fmt.Errorf("agent %s: %w", a.Name, err)
			}
		}
		if a.CodeExecution.Level != "off" || a.CodeExecution.Isolation == "microvm" {
			if _, err := r.codeInVM(ctx, a.Name, a.CodeExecution); err != nil {
				return fmt.Errorf("agent %s: code_execution: %w", a.Name, err)
			}
		}
	}
	for _, a := range sb.Agents {
		if r.images[a.Name], err = project.EnsureImage(ctx, sb.Name, a, false, r.out); err != nil {
			return fmt.Errorf("agent %s: %w", a.Name, err)
		}
		if err := r.store.Set(accessKey(a.Name), ""); err != nil { // changes made for one run end with it
			return err
		}
		if a.CodeExecution.Level != "off" {
			for _, l := range a.CodeExecution.Languages {
				if err := project.EnsureLanguage(ctx, l, r.out); err != nil {
					return err
				}
			}
		}
	}
	for _, g := range sb.Guards {
		if g.Type == "process" {
			if r.images["guard-"+g.Name], err = project.EnsureImage(ctx, sb.Name, guardAgent(g), false, r.out); err != nil {
				return fmt.Errorf("guard %s: %w", g.Name, err)
			}
		}
	}
	if r.kube != nil {
		return r.prepareKube(ctx)
	}
	return limitWorkspaces(ctx, r.dir, sb, r.store, r.out)
}

func (r *runner) clearCode() error {
	old, err := os.ReadDir(r.codeDir)
	for _, e := range old {
		err = errors.Join(err, os.RemoveAll(filepath.Join(r.codeDir, e.Name())))
	}
	return err
}

// round runs every agent once. It returns the reason if everything was stopped.
func (r *runner) round(ctx context.Context) (*store.Stop, error) {
	if err := errors.Join(r.store.Recover(), r.store.ExpireCode(), r.store.ForgetRefusals()); err != nil {
		return nil, err
	}
	started := time.Now()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r.autoSave(ctx, false) // what changed since the last run, before anything moves
	saving, stopSaving := context.WithCancel(ctx)
	defer stopSaving()
	saved := make(chan struct{})
	r.mu.Lock()
	r.halted = nil
	r.stop = func(s store.Stop) { // called once, with r.mu held
		r.halted = &s
		r.shut.Store(true)
		stopSaving()
		go func() {
			defer close(saved)
			r.freezeAndSave(&s)
			cancel()
			// Paused pipe containers never close by themselves, and the agents' goroutines
			// wait for them.
			clean, done := context.WithTimeout(context.Background(), time.Minute)
			defer done()
			if err := Kill(clean, r.sb); err != nil {
				r.out.Line("kernel", "could not end every container: "+err.Error())
			}
		}()
	}
	r.mu.Unlock()
	r.shut.Store(false)

	judges, closeJudges := r.judges(ctx)
	defer closeJudges()
	names := make([]string, len(r.sb.Agents))
	for i, a := range r.sb.Agents {
		names[i] = a.Name
	}
	r.guard = guard.New(ctx, r.sb.Guards, judges, names, r.opt.Dev, guard.Hooks{
		Goal: r.goal, Stop: r.halt, Alert: r.alerts.send,
		Log: func(agent, text string, show bool) {
			if show {
				r.out.Line("kernel", agent+": "+text)
			}
			r.save(agent, "guard", text)
		},
	})
	var reading sync.WaitGroup
	reading.Go(func() { r.readMessages(ctx) })
	reading.Go(func() { r.saveRegularly(saving) })
	border := &remote.Border{Sandbox: r.sb, Store: r.store, Guard: r.guard, Tokens: r.tokens, Keys: r.peerKeys, Held: r.alerts.send, Shut: r.shut.Load,
		Log: func(agent, text string) {
			if agent == "" {
				r.out.Line("kernel", text)
			} else {
				r.event(agent, "message", text)
			}
		}}
	l, err := border.Listen()
	if err != nil {
		cancel()
		reading.Wait()
		return nil, fmt.Errorf("serve.listen: %w", err)
	}
	if l != nil {
		r.out.Line("kernel", "others can reach "+strings.Join(r.sb.Serve.Agents, ", ")+" at "+r.sb.Serve.URL)
	}
	reading.Go(func() {
		if err := border.Run(ctx, l); err != nil && ctx.Err() == nil {
			r.out.Line("kernel", "others can no longer reach this sandbox: "+err.Error())
		}
	})
	errs := make([]error, len(r.sb.Agents))
	var wg sync.WaitGroup
	for i, a := range r.sb.Agents {
		wg.Go(func() {
			if e := r.run(ctx, a); e != nil && ctx.Err() == nil {
				errs[i] = fmt.Errorf("agent %s: %w", a.Name, e)
			}
		})
	}
	wg.Wait()
	r.sendLast(ctx, border, started)
	r.mu.Lock()
	r.stop = nil
	stopped := r.halted
	r.mu.Unlock()
	if stopped != nil {
		<-saved
	}
	cancel()
	reading.Wait()
	if stopped != nil {
		return stopped, nil
	}
	return nil, errors.Join(errs...)
}

// sendLast gives messages to agents elsewhere a moment to leave after the last agent
// ends, and callers a moment to pick up their answers.
func (r *runner) sendLast(ctx context.Context, b *remote.Border, started time.Time) {
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && ctx.Err() == nil && !r.shut.Load(); time.Sleep(100 * time.Millisecond) {
		left := b.Uncollected(started) + r.toCallers()
		for _, p := range r.sb.Peers {
			n, _ := r.store.Pending(p.Name)
			left += n
		}
		if left == 0 {
			return
		}
	}
}

// peers is what an agent is told about those elsewhere that it may message.
func (r *runner) peers(a config.Agent) (out []gateway.Peer) {
	for _, p := range r.sb.Peers {
		if slices.Contains(a.Access.CanMessage, p.Name) {
			out = append(out, gateway.Peer{Name: p.Name, Description: p.Description})
		}
	}
	return out
}

// goal is what an agent works towards, in one text.
func (r *runner) goal(agent string) string {
	g, err := r.store.Goal(agent)
	if err != nil {
		return ""
	}
	if g.Agent != "" {
		return g.Sandbox + "\nThe part of " + agent + ": " + g.Agent
	}
	return g.Sandbox
}

// readMessages lets the goal keeper read your messages before agents get them.
func (r *runner) readMessages(ctx context.Context) {
	for {
		changed := r.store.Changed()
		u, err := r.store.NextUnread()
		if err != nil {
			r.out.Line("kernel", "could not read your messages: "+err.Error())
		}
		if u == nil {
			select {
			case <-changed:
				continue
			case <-ctx.Done():
				return
			}
		}
		newGoal := ""
		if r.sb.GoalKeeper() {
			goal := ""
			if len(u.Recipients) > 0 {
				g, _ := r.store.Goal(u.Recipients[0])
				if goal = g.Sandbox; u.Scope != "" {
					if goal = g.Agent; goal == "" {
						goal = "(this agent has no goal of its own yet; all agents share this one: " + g.Sandbox + ")"
					}
				}
			}
			newGoal, err = r.guard.ReadHuman(goal, u.Text)
			if ctx.Err() != nil {
				return // it stays unread until the next run
			}
			if err != nil {
				r.out.Line("kernel", "could not tell whether your message changes the goal, so it does not: "+err.Error())
			}
		}
		if err := r.store.ReadDone(u, newGoal); err != nil {
			r.out.Line("kernel", "could not deliver your message: "+err.Error())
			return
		}
		if newGoal != "" {
			for _, to := range u.Recipients {
				r.save(to, "goal", "you changed the goal: "+newGoal)
			}
			who := u.Scope
			if who == "" {
				who = "everyone"
			}
			r.out.Line("kernel", "your message changed the goal for "+who+": "+newGoal)
		}
	}
}

// Page returns the address of a running sandbox's page.
func Page(sb *config.Sandbox) (string, error) {
	dir, err := stateFor(sb)
	if err != nil {
		return "", err
	}
	url, err := host.Address(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "", errors.New("this sandbox is not running")
	}
	return url, err
}

// event shows something the kernel saw an agent do, and keeps it in the log.
func (r *runner) event(agent, kind, text string) {
	r.out.Line("kernel", agent+": "+text)
	r.save(agent, kind, text)
}

// save logs something, and shows it to the guards unless it is about them.
func (r *runner) save(agent, kind, text string) {
	if err := r.store.Log(agent, kind, text); err != nil {
		r.out.Line("kernel", "could not write the log: "+err.Error())
	}
	if kind != "guard" && kind != "kernel" && kind != "goal" {
		r.guard.Observe(agent, "["+kind+"] "+text)
	}
}

// gated refuses everything once the sandbox is being stopped.
func (r *runner) gated(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if r.shut.Load() {
			http.Error(w, "the sandbox is stopping", http.StatusServiceUnavailable)
			return
		}
		h.ServeHTTP(w, q)
	})
}

// failTasks ends requests that an agent left unanswered, once its last message is through.
func (r *runner) failTasks(agent string) error {
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if r.toCallers() == 0 {
			break
		}
	}
	return r.store.FailTasks(agent)
}

// toCallers counts messages to callers that are not dealt with.
func (r *runner) toCallers() (left int) {
	for name := range r.tokens {
		n, _ := r.store.Pending(name)
		left += n
	}
	return left
}

// newName is unique per run: after a crash, an old container may still be on its way out.
func (r *runner) newName(who string) string {
	return fmt.Sprintf("agentos.%s.%s.%s-%s", r.sb.Name, who, r.id, strings.ToLower(rand.Text()[:8]))
}

// openPipe starts a pipe container, whose network another container can then join.
func (r *runner) openPipe(ctx context.Context, name string, api, proxy http.Handler) (k *pipe.Kernel, shut func(), err error) {
	return r.connectPipe(ctx, podman.Command(context.Background(), pipeArgs(r.sb.Name, name, r.localPipe, r.seccomp)...), api, proxy)
}

// connectPipe starts the command that leads to a pipe and serves what comes through.
func (r *runner) connectPipe(ctx context.Context, pc *exec.Cmd, api, proxy http.Handler) (k *pipe.Kernel, shut func(), err error) {
	stdin, err := pc.StdinPipe()
	if err != nil {
		return nil, nil, err
	}
	stdout, err := pc.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	pc.Stderr = os.Stderr
	if err := pc.Start(); err != nil {
		return nil, nil, err
	}
	if k, err = pipe.NewKernel(stdout, stdin); err != nil {
		pc.Process.Kill()
		pc.Wait()
		return nil, nil, err
	}
	apiServer, proxyServer := gateway.Server(r.gated(api)), gateway.Server(r.gated(proxy))
	go apiServer.Serve(k.API)
	go proxyServer.Serve(k.Proxy)
	shut = func() { // only once nothing uses its network any more
		apiServer.Close()
		proxyServer.Close()
		k.Close()
		stdin.Close()
		t := time.AfterFunc(5*time.Second, func() { pc.Process.Kill() })
		pc.Wait()
		t.Stop()
	}
	select {
	case <-k.Ready:
		return k, shut, nil
	case <-k.Done():
		err = errors.New("its pipe container stopped before it was ready")
	case <-time.After(30 * time.Second):
		err = errors.New("its pipe container did not start in 30s")
	case <-ctx.Done():
		err = ctx.Err()
	}
	shut()
	return nil, nil, err
}

// killUntil ends a container, which may still be starting, until gone closes.
func killUntil(name string, gone <-chan struct{}) {
	for {
		clean, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		podman.Run(clean, "kill", name)
		cancel()
		select {
		case <-gone:
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (r *runner) run(ctx context.Context, a config.Agent) error {
	name := r.newName(a.Name)
	log := func(kind, text string) { r.event(a.Name, kind, text) }
	rules := r.rules(a)
	if why := r.sb.SharesFolders(a); why != "" { // before it starts
		if err := rules.Mark(why); err != nil {
			return err
		}
	}
	models := gateway.NewModels(a, r.sb.Providers, r.keys, r.store, r.hub, log)
	models.Guard, models.Rules = r.guard, rules
	handler := gateway.API(r.sb.Name, a, r.store, models, log,
		func(text string, outside bool) {
			who, about := " to you", "to you: "
			if outside {
				who, about = " to you, outside content", "to you (outside content): "
			}
			r.out.Line(a.Name+who, text)
			r.save(a.Name, "message", about+text)
		},
		gateway.Extras{Guard: r.guard, Code: r.codeFor(ctx, a, rules.ForCode()), Rules: rules, Peers: r.peers(a), Held: r.alerts.send})
	proxy := gateway.Proxy(a.Access, handler, func(f string, v ...any) { r.event(a.Name, "network", fmt.Sprintf(f, v...)) },
		func(addr string) { r.guard.Check(guard.Event{Kind: "network", Agent: a.Name, Content: addr}) }, rules)
	start := r.runContainer
	if r.kube != nil {
		start = r.runPod
	}
	code, err := start(ctx, a, name, handler, proxy)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	r.guard.Finish(a.Name)
	switch {
	case err != nil:
		return err
	case code == 137:
		return errors.New("was killed, by agentos stop or for using more memory than its limit")
	case code != 0:
		return fmt.Errorf("exited with code %d", code)
	}
	r.event(a.Name, "kernel", "finished")
	// A clean exit means its last message was handled, and no more answers will come.
	return errors.Join(r.store.Finish(a.Name), r.failTasks(a.Name))
}

// runContainer runs an agent in Podman from start to end and returns its exit code.
func (r *runner) runContainer(ctx context.Context, a config.Agent, name string, api, proxy http.Handler) (code int, err error) {
	copied := filepath.Join(r.codeDir, name)
	if err := project.CopyCode(a.Code, copied); err != nil {
		return 0, fmt.Errorf("copying its code: %w", err)
	}
	a.Code = copied
	k, shut, err := r.openPipe(ctx, name+".pipe", api, proxy)
	if err != nil {
		return 0, err
	}
	defer shut() // by then the agent is gone

	args, err := agentArgs(r.sb.Name, a, name, name+".pipe", r.images[a.Name], r.localPipe, r.seccomp, r.sdk, r.envs[a.Name])
	if err != nil {
		return 0, err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return 0, err
	}
	defer pr.Close()
	ac := podman.Command(context.Background(), args...)
	ac.Stdout, ac.Stderr = pw, pw
	if err := ac.Start(); err != nil {
		pw.Close()
		return 0, err
	}
	pw.Close()
	where := ""
	if a.Access.Isolation == "microvm" {
		where = " in a micro-VM"
	}
	r.event(a.Name, "kernel", "started"+where+" (network: "+a.Access.Network+")")

	exited, finished := make(chan struct{}), make(chan struct{})
	go func() { // stop the agent if we are cancelled or it loses its pipe
		defer close(finished)
		select {
		case <-exited:
			return
		case <-ctx.Done():
		case <-k.Done():
		}
		killUntil(name, exited)
	}()
	copyLines(pr, func(s string) {
		r.out.Line(a.Name, s)
		r.save(a.Name, "output", s)
	})
	err = ac.Wait()
	close(exited)
	<-finished
	select {
	case <-k.Done():
		return 0, errors.New("stopped because its pipe container ended")
	default:
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	return 0, err
}

// copyLines splits output into lines. Very long lines come in pieces, so an agent
// cannot make us hold unlimited text.
func copyLines(r io.Reader, line func(string)) {
	br := bufio.NewReaderSize(r, 16<<10)
	for {
		b, more, err := br.ReadLine()
		if err != nil {
			return
		}
		if len(b) > 0 || !more {
			line(string(b))
		}
	}
}
