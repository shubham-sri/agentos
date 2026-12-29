package engine

import (
	"bytes"
	"context"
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
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/gateway"
	"github.com/shubham-sri/agentos/internal/guard"
	"github.com/shubham-sri/agentos/internal/podman"
	"github.com/shubham-sri/agentos/internal/project"
	"github.com/shubham-sri/agentos/internal/store"
)

const (
	maxOutput = 64 << 10
	codePIDs  = 128
)

func accessKey(agent string) string { return "code:" + agent }

// SetCodeLevel changes what an agent may do with run_code, from its next call until
// the sandbox stops.
func SetCodeLevel(sb *config.Sandbox, st *store.Store, agent, level string) error {
	i := slices.IndexFunc(sb.Agents, func(a config.Agent) bool { return a.Name == agent })
	switch {
	case i < 0:
		return fmt.Errorf("there is no agent named %q", agent)
	case !slices.Contains(config.CodeLevels, level):
		return errors.New("code_execution: use " + strings.Join(config.CodeLevels, ", "))
	case sb.Kubernetes != nil && strings.HasPrefix(level, "workspace"):
		return errors.New("on Kubernetes use off or isolated; code runs on this machine, away from the workspace")
	case level == "workspace+network" && len(sb.Agents[i].CodeExecution.AllowHosts) == 0:
		return fmt.Errorf("workspace+network needs allow_hosts under [agents.%s.code_execution]", agent)
	}
	return errors.Join(st.Set(accessKey(agent), level), st.Log(agent, "kernel", "you set code_execution to "+level))
}

// CodeLevel is what applies now.
func CodeLevel(a config.Agent, st *store.Store) string {
	if level, err := st.Get(accessKey(a.Name)); err != nil {
		return "off"
	} else if level != "" {
		return level
	}
	return a.CodeExecution.Level
}

func (r *runner) codeFor(ctx context.Context, a config.Agent, rules *gateway.Rules) *gateway.Code {
	return &gateway.Code{Ctx: ctx,
		Policy: func() config.CodeExecution {
			c := a.CodeExecution
			c.Level = CodeLevel(a, r.store)
			return c
		},
		Run: func(ctx context.Context, req gateway.CodeRequest, c config.CodeExecution) (gateway.CodeResult, error) {
			return r.runCode(ctx, a.Name, req, c, rules)
		}}
}

// runCode runs code in a container of its own that is deleted afterwards. It gets no
// keys, no model and no way to message anyone, whatever its level.
func (r *runner) runCode(ctx context.Context, agent string, req gateway.CodeRequest, c config.CodeExecution, rules *gateway.Rules) (res gateway.CodeResult, err error) {
	if err := project.EnsureLanguage(ctx, req.Language, r.out); err != nil {
		return res, err
	}
	name := r.newName(agent + ".code")
	dir := filepath.Join(r.codeDir, name)
	defer os.RemoveAll(dir)
	files := map[string]string{gateway.MainFile[req.Language]: req.Code}
	for k, v := range req.Files {
		files[k] = v
	}
	for k, v := range files { // names were checked by the gateway
		p := filepath.Join(dir, k)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return res, err
		}
		if err := os.WriteFile(p, []byte(v), 0o644); err != nil {
			return res, err
		}
	}

	vm, err := r.codeInVM(ctx, agent, c)
	if err != nil {
		return res, err
	}
	args := append([]string{"run", "--name", name, "--label", label + "=" + r.sb.Name, "--label", agentLabel + "=" + agent}, harden(r.seccomp)...)
	args = append(args, limits(vm, r.localPipe, 1, c.MemoryMB, 64, codePIDs)...)
	args = append(args, "--user=1000:1000", "-v", dir+":/code:ro", "--env", "HOME=/tmp", "--env", "PYTHONUNBUFFERED=1", "--env", "PYTHONDONTWRITEBYTECODE=1")
	if c.Level == "isolated" {
		args = append(args, "--workdir=/code")
	} else {
		r.files.RLock() // snapshots wait for it to end, and it for them
		defer r.files.RUnlock()
		args = append(args, "--workdir=/workspace", "-v", workspace(r.sb.Name, agent)+":/workspace")
	}
	if c.Level == "workspace+network" {
		none := http.NotFoundHandler()
		proxy := gateway.Proxy(config.Access{Network: "allowlist", AllowHosts: c.AllowHosts}, none,
			func(f string, v ...any) { r.event(agent, "network", "code "+fmt.Sprintf(f, v...)) },
			func(addr string) { r.guard.Check(guard.Event{Kind: "network", Agent: agent, Content: addr}) }, rules)
		_, shut, err := r.openPipe(ctx, name+".pipe", none, proxy)
		if err != nil {
			return res, err
		}
		defer shut()
		args = append(args, "--network=container:"+name+".pipe")
		for k, v := range proxyEnv() {
			args = append(args, "--env", k+"="+v)
		}
	} else {
		args = append(args, "--network=none")
	}
	program := map[string]string{"python": "python", "bash": "bash", "javascript": "node"}[req.Language]
	args = append(args, "--entrypoint=", project.LanguageImage(req.Language))
	args = append(args, launch(vm, codePIDs, c.MemoryMB, program, "/code/"+gateway.MainFile[req.Language])...)

	var out head
	cmd := podman.Command(context.Background(), args...)
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		return res, err
	}
	limit, cancel := context.WithTimeout(ctx, time.Duration(c.TimeoutSec)*time.Second)
	defer cancel()
	gone, killed := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(killed)
		select {
		case <-gone:
		case <-limit.Done():
			killUntil(name, gone)
		}
	}()
	err = cmd.Wait()
	close(gone)
	<-killed
	res.Output = out.String()
	res.TimedOut = errors.Is(limit.Err(), context.DeadlineExceeded)
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		res.ExitCode, err = exit.ExitCode(), nil
		if res.ExitCode == 125 && strings.HasPrefix(res.Output, "Error: ") { // Podman's own failure
			return res, errors.New(res.Output)
		}
	}
	return res, err
}

// head keeps the start of what is written and counts the rest.
type head struct {
	mu   sync.Mutex
	b    bytes.Buffer
	lost int
}

func (h *head) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := min(len(p), maxOutput-h.b.Len())
	h.b.Write(p[:n])
	h.lost += len(p) - n
	return len(p), nil
}

func (h *head) String() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := strings.ToValidUTF8(h.b.String(), "\uFFFD")
	if h.lost > 0 {
		s += fmt.Sprintf("\n[%d more bytes left out]", h.lost)
	}
	return s
}

// guardAgent lets a guard's own program be built like an agent's.
func guardAgent(g config.Guard) config.Agent {
	return config.Agent{Name: "guard-" + g.Name, Code: g.Code, Image: g.Image, Command: g.Command}
}

// judges makes what the guards of a round ask. Rule guards ask nobody.
func (r *runner) judges(ctx context.Context) (map[string]guard.Judge, func()) {
	out := map[string]guard.Judge{}
	var programs []*guard.Program
	for _, g := range r.sb.Guards {
		switch g.Type {
		case "llm":
			p := r.sb.Providers[g.Provider]
			out[g.Name] = &guard.Model{Guard: g, Provider: p, Key: r.keys[p.Name], Used: func(in, tokens int64) {
				price := p.Prices[g.Model]
				r.store.AddUsage(store.Usage{Agent: "guard", Provider: p.Name, Model: g.Model, Input: in, Output: tokens,
					USD: (float64(in)*price.Input + float64(tokens)*price.Output) / 1e6})
			}}
		case "process":
			p := &guard.Program{Start: func(context.Context) (io.Writer, io.Reader, func(), error) { return r.startGuard(ctx, g) }}
			programs = append(programs, p)
			out[g.Name] = p
		}
	}
	return out, func() {
		for _, p := range programs {
			p.Close()
		}
	}
}

// startGuard runs a guard program as locked up as an agent, apart from the pipe it
// answers on. Agents cannot reach it.
func (r *runner) startGuard(ctx context.Context, g config.Guard) (io.Writer, io.Reader, func(), error) {
	who := "guard-" + g.Name
	name := r.newName(who)
	copied := filepath.Join(r.codeDir, name)
	if err := project.CopyCode(g.Code, copied); err != nil {
		return nil, nil, nil, err
	}
	args := append([]string{"run", "-i", "--name", name, "--label", label + "=" + r.sb.Name, "--label", agentLabel + "=" + who}, harden(r.seccomp)...)
	args = append(args, "--user=1000:1000", "--cpus=1", "--memory=512m", "--memory-swap=512m", "--pids-limit=128",
		"--tmpfs=/tmp:rw,nosuid,nodev,size=64m", "-v", copied+":/agent:ro", "--workdir=/agent", "--env", "HOME=/tmp", "--env", "PYTHONUNBUFFERED=1", "--env", "PYTHONDONTWRITEBYTECODE=1")
	shut := func() {}
	if len(g.AllowHosts) > 0 {
		none := http.NotFoundHandler()
		proxy := gateway.Proxy(config.Access{Network: "allowlist", AllowHosts: g.AllowHosts}, none,
			func(f string, v ...any) { r.out.Line("kernel", who+": "+fmt.Sprintf(f, v...)) }, func(string) {}, nil)
		_, s, err := r.openPipe(ctx, name+".pipe", none, proxy)
		if err != nil {
			return nil, nil, nil, err
		}
		shut = s
		args = append(args, "--network=container:"+name+".pipe")
		for k, v := range proxyEnv() {
			args = append(args, "--env", k+"="+v)
		}
	} else {
		args = append(args, "--network=none")
	}
	cmd := podman.Command(context.Background(), append(append(args, "--entrypoint=", r.images[who]), g.Command...)...)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	pr, pw := io.Pipe()
	cmd.Stderr = pw
	go copyLines(pr, func(s string) { r.out.Line(who, s) })
	if err := cmd.Start(); err != nil {
		shut()
		return nil, nil, nil, err
	}
	var once sync.Once
	return in, out, func() {
		once.Do(func() {
			in.Close()
			gone := make(chan struct{})
			go func() { cmd.Wait(); pw.Close(); close(gone) }()
			killUntil(name, gone)
			shut()
		})
	}, nil
}
