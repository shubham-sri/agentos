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
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/gateway"
	"github.com/shubham-sri/agentos/internal/host"
	"github.com/shubham-sri/agentos/internal/pipe"
	"github.com/shubham-sri/agentos/internal/podman"
	"github.com/shubham-sri/agentos/internal/project"
	"github.com/shubham-sri/agentos/internal/store"
)

//go:embed all:pipebin
var pipeBinaries embed.FS

// Podman's default system-call filter, minus calls an agent never needs and kernel
// exploits often do: new namespaces, mounts, keyrings, io_uring, bpf.
//
//go:embed seccomp.json
var seccompProfile []byte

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
		return "", nil, fmt.Errorf("sandbox %q is already running", sb.Name)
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

func agentArgs(sandbox string, a config.Agent, name, pipeName, image, seccomp, sdk string, models map[string]string) ([]string, error) {
	x := a.Access
	mem := strconv.Itoa(x.MemoryMB) + "m"
	args := append([]string{"run", "--name", name, "--label", label + "=" + sandbox, "--label", agentLabel + "=" + a.Name}, harden(seccomp)...)
	args = append(args, "--network=container:"+pipeName, "--user=1000:1000",
		"--cpus="+strconv.FormatFloat(x.CPUs, 'f', -1, 64), "--memory="+mem, "--memory-swap="+mem,
		"--pids-limit="+strconv.Itoa(x.PIDs),
		"--tmpfs=/tmp:rw,nosuid,nodev,size="+strconv.Itoa(x.TmpMB)+"m",
		"--workdir=/agent", "-v", a.Code+":/agent:ro", "-v", workspace(sandbox, a.Name)+":/workspace:U",
		"-v", sdk+":/opt/agentos:ro")
	for _, m := range x.Mounts {
		mode := "ro"
		if m.Writable {
			mode = "rw"
		}
		args = append(args, "-v", m.Source+":"+m.Target+":"+mode)
	}
	env := map[string]string{"HOME": "/workspace", "PYTHONUNBUFFERED": "1", "PYTHONDONTWRITEBYTECODE": "1", "NODE_USE_ENV_PROXY": "1"}
	for k, v := range models {
		env[k] = v
	}
	for k, v := range a.Env {
		env[k] = v
	}
	for _, k := range x.EnvFromHost {
		if _, ok := os.LookupEnv(k); !ok {
			return nil, fmt.Errorf("agent %s: env_from_host names %s, which is not set", a.Name, k)
		}
		delete(env, k)
		args = append(args, "--env", k) // by name, so the value stays out of the process list
	}
	proxy := fmt.Sprintf("http://127.0.0.1:%d", pipe.ProxyPort)
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		env[k] = proxy
	}
	env["NO_PROXY"], env["no_proxy"] = "127.0.0.1,localhost", "127.0.0.1,localhost"
	env["AGENTOS_URL"] = fmt.Sprintf("http://127.0.0.1:%d", pipe.APIPort)
	env["AGENTOS_AGENT"] = a.Name
	env["PYTHONPATH"] = strings.TrimSuffix("/opt/agentos:"+a.Env["PYTHONPATH"], ":")
	for k, v := range env {
		args = append(args, "--env", k+"="+v)
	}
	return append(append(args, "--entrypoint=", image), a.Command...), nil
}

// Containers lists what is running for a sandbox.
func Containers(ctx context.Context, sandbox string) ([]string, error) {
	return podmanNames(ctx, sandbox)
}

func podmanNames(ctx context.Context, sandbox string, filter ...string) ([]string, error) {
	args := []string{"ps", "--filter", "label=" + label + "=" + sandbox, "--format", "{{.Names}}"}
	out, err := podman.Run(ctx, append(args, filter...)...)
	return strings.Fields(out), err
}

// Agents lists the names of the agents that are running.
func Agents(ctx context.Context, sandbox string) ([]string, error) {
	out, err := podman.Run(ctx, "ps", "--filter", "label="+label+"="+sandbox, "--filter", "label="+agentLabel,
		"--format", `{{.Label "`+agentLabel+`"}}`)
	return strings.Fields(out), err
}

// Kill ends every container of a sandbox and confirms that none is left. Agents go
// first, because Podman cannot remove a pipe while an agent still depends on it.
func Kill(ctx context.Context, sandbox string) error {
	var last error
	for range 20 {
		names, err := podmanNames(ctx, sandbox, "--filter", "label="+agentLabel)
		if err == nil && len(names) == 0 {
			names, err = Containers(ctx, sandbox)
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

// Run starts every agent and waits until all exit or ctx ends. Whatever happens,
// no container of this sandbox is left running when it returns.
func Run(ctx context.Context, sb *config.Sandbox, out *Output) (err error) {
	dir, release, err := lockState(sb)
	if err != nil {
		return err
	}
	defer release()
	seccomp := filepath.Join(dir, "seccomp.json")
	if err := os.WriteFile(seccomp, seccompProfile, 0o600); err != nil {
		return err
	}
	// Holding the lock means anything still running was left by a crash.
	if err := Kill(ctx, sb.Name); err != nil {
		return err
	}
	keys := map[string]string{} // held by this process only
	envs := make([]map[string]string, len(sb.Agents))
	for i, a := range sb.Agents {
		if envs[i], err = project.ModelEnv(sb, a); err != nil {
			return fmt.Errorf("agent %s: %w", a.Name, err)
		}
		for _, m := range a.Models {
			p := sb.Providers[m.Provider]
			if keys[p.Name] = os.Getenv(p.KeyEnv); p.KeyEnv != "" && keys[p.Name] == "" {
				return fmt.Errorf("agent %s: the provider %s needs its key in the environment variable %s", a.Name, p.Name, p.KeyEnv)
			}
		}
		for _, w := range project.Warnings(sb, a) {
			out.Line("warning", a.Name+": "+w)
		}
	}
	st, err := OpenStore(sb)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.Recover(); err != nil {
		return err
	}
	sdk, err := installSDK()
	if err != nil {
		return err
	}
	pipeImage, err := ensurePipeImage(ctx)
	if err != nil {
		return err
	}
	// Each run's private copies of the code. The folder itself is never replaced:
	// Podman's VM on macOS caches it, and would not see a new one for a while.
	codeDir := filepath.Join(dir, "code")
	if err := os.MkdirAll(codeDir, 0o700); err != nil {
		return err
	}
	clearCode := func() error {
		old, err := os.ReadDir(codeDir)
		for _, e := range old {
			err = errors.Join(err, os.RemoveAll(filepath.Join(codeDir, e.Name())))
		}
		return err
	}
	if err := clearCode(); err != nil {
		return err
	}
	defer clearCode()
	images := make([]string, len(sb.Agents))
	for i, a := range sb.Agents {
		if images[i], err = project.EnsureImage(ctx, sb.Name, a, false, out); err != nil {
			return fmt.Errorf("agent %s: %w", a.Name, err)
		}
	}
	defer func() {
		clean, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		err = errors.Join(err, Kill(clean, sb.Name))
	}()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	hub := gateway.NewHub()
	url, stopHost, err := host.Serve(ctx, dir, sb, st, hub)
	if err != nil {
		return err
	}
	defer stopHost()
	out.Line("kernel", "watch and steer it here: "+url)
	r := &runner{sb.Name, pipeImage, seccomp, codeDir, sdk, st, out, sb.Providers, keys, hub}
	errs := make([]error, len(sb.Agents))
	var wg sync.WaitGroup
	for i, a := range sb.Agents {
		wg.Go(func() {
			if e := r.run(ctx, a, images[i], envs[i]); e != nil && ctx.Err() == nil {
				errs[i] = fmt.Errorf("agent %s: %w", a.Name, e)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

type runner struct {
	sandbox, pipeImage, seccomp, codeDir, sdk string
	store                                     *store.Store
	out                                       *Output
	providers                                 map[string]config.Provider
	keys                                      map[string]string
	hub                                       *gateway.Hub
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

func (r *runner) save(agent, kind, text string) {
	if err := r.store.Log(agent, kind, text); err != nil {
		r.out.Line("kernel", "could not write the log: "+err.Error())
	}
}

func (r *runner) run(ctx context.Context, a config.Agent, image string, env map[string]string) error {
	// Unique per run: after a crash, an old container may still be on its way out.
	name := fmt.Sprintf("agentos.%s.%s.%s", r.sandbox, a.Name, strings.ToLower(rand.Text()[:8]))
	pipeName := name + ".pipe"

	copied := filepath.Join(r.codeDir, name)
	if err := project.CopyCode(a.Code, copied); err != nil {
		return fmt.Errorf("copying its code: %w", err)
	}
	a.Code = copied

	pc := podman.Command(context.Background(), pipeArgs(r.sandbox, pipeName, r.pipeImage, r.seccomp)...)
	stdin, err := pc.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := pc.StdoutPipe()
	if err != nil {
		return err
	}
	pc.Stderr = os.Stderr
	if err := pc.Start(); err != nil {
		return err
	}
	k, err := pipe.NewKernel(stdout, stdin)
	if err != nil {
		pc.Process.Kill()
		pc.Wait()
		return err
	}
	defer func() { // by now the agent is gone, so the pipe may go too
		k.Close()
		stdin.Close()
		t := time.AfterFunc(5*time.Second, func() { pc.Process.Kill() })
		pc.Wait()
		t.Stop()
	}()

	log := func(kind, text string) { r.event(a.Name, kind, text) }
	handler := gateway.API(r.sandbox, a, r.store, gateway.NewModels(a, r.providers, r.keys, r.store, r.hub, log), log,
		func(text string) {
			r.out.Line(a.Name+" to you", text)
			r.save(a.Name, "message", "to you: "+text)
		})
	api := gateway.Server(handler)
	egress := gateway.Server(gateway.Proxy(a.Access, handler, func(f string, v ...any) { r.event(a.Name, "network", fmt.Sprintf(f, v...)) }))
	go api.Serve(k.API)
	go egress.Serve(k.Proxy)
	defer api.Close()
	defer egress.Close()

	select {
	case <-k.Ready:
	case <-k.Done():
		return errors.New("its pipe container stopped before it was ready")
	case <-time.After(30 * time.Second):
		return errors.New("its pipe container did not start in 30s")
	case <-ctx.Done():
		return ctx.Err()
	}

	args, err := agentArgs(r.sandbox, a, name, pipeName, image, r.seccomp, r.sdk, env)
	if err != nil {
		return err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	defer pr.Close()
	ac := podman.Command(context.Background(), args...)
	ac.Stdout, ac.Stderr = pw, pw
	if err := ac.Start(); err != nil {
		pw.Close()
		return err
	}
	pw.Close()
	r.event(a.Name, "kernel", "started (network: "+a.Access.Network+")")

	exited, finished := make(chan struct{}), make(chan struct{})
	go func() { // stop the agent if we are cancelled or it loses its pipe
		defer close(finished)
		select {
		case <-exited:
			return
		case <-ctx.Done():
		case <-k.Done():
		}
		for { // it may still be starting, so keep going until it is gone
			clean, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			podman.Run(clean, "kill", name)
			cancel()
			select {
			case <-exited:
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
	}()
	copyLines(pr, func(s string) {
		r.out.Line(a.Name, s)
		r.save(a.Name, "output", s)
	})
	err = ac.Wait()
	close(exited)
	<-finished
	if ctx.Err() != nil {
		return ctx.Err()
	}
	select {
	case <-k.Done():
		return errors.New("stopped because its pipe container ended")
	default:
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if exit.ExitCode() == 137 {
				return errors.New("was killed, by agentos stop or for using more memory than its limit")
			}
			return fmt.Errorf("exited with code %d", exit.ExitCode())
		}
		return err
	}
	r.event(a.Name, "kernel", "finished")
	return r.store.Finish(a.Name) // a clean exit means its last message was handled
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
