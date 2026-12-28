// Command agentos runs AI agents in locked containers.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/engine"
	"github.com/shubham-sri/agentos/internal/project"
	"github.com/shubham-sri/agentos/internal/store"
)

// version is set when a release is built.
var version = "development"

const usage = `AgentOS runs AI agents in locked containers.

  agentos init [folder] [--template python|typescript]
                      create a project, or wrap the agent already in a folder
  agentos build       build the agents' images again
  agentos dev         run, and restart whenever you save a file
  agentos run         run until every agent finishes, or Ctrl+C
  agentos status      show what is running
  agentos stop        stop every agent in this sandbox

  agentos send "text" [--to agent] [--priority low|normal|high|urgent]
                      message one agent, or all of them
  agentos inbox       show what agents have sent you
  agentos goal        show the current goals
  agentos goal set "text" [--agent name]
                      change the goal of the sandbox, or of one agent
  agentos goal history
  agentos logs [--follow] [--agent name]
  agentos ui          show the address of the page to watch and steer a running sandbox

  agentos simulate [--port 7090]
                      run a pretend model provider, to try things without a real key
  agentos version

Messages and goals can be sent while a sandbox is stopped; agents get them when it runs.
Every command except init and simulate reads ./sandbox.toml; use -f to name another file.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := command(ctx, os.Args[1:]); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "agentos:", err)
		os.Exit(1)
	}
}

func command(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(usage)
		return nil
	}
	if args[0] == "version" || args[0] == "--version" {
		fmt.Println("agentos", version)
		return nil
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	file := fs.String("f", config.FileName, "sandbox file")
	var template, to, priority, agent string
	var follow bool
	var port int
	switch args[0] {
	case "init":
		fs.StringVar(&template, "template", "", "python or typescript")
	case "send":
		fs.StringVar(&to, "to", "", "agent to message; default all")
		fs.StringVar(&priority, "priority", "normal", "low, normal, high or urgent")
	case "goal":
		fs.StringVar(&agent, "agent", "", "change one agent's goal instead of the sandbox's")
	case "simulate":
		fs.IntVar(&port, "port", 7090, "port on this machine")
	case "logs":
		fs.StringVar(&agent, "agent", "", "show one agent only")
		fs.BoolVar(&follow, "follow", false, "keep showing new lines")
	}
	// Allow flags after the folder: agentos init my-agent --template python
	var rest []string
	for left := args[1:]; ; {
		if err := fs.Parse(left); errors.Is(err, flag.ErrHelp) {
			return nil
		} else if err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		rest, left = append(rest, fs.Arg(0)), fs.Args()[1:]
	}
	if args[0] == "init" {
		return initProject(rest, template)
	}
	out := engine.NewOutput(os.Stdout)
	talk := map[string]func(*config.Sandbox, *store.Store) error{
		"send":  func(sb *config.Sandbox, st *store.Store) error { return send(sb, st, rest, to, priority) },
		"goal":  func(sb *config.Sandbox, st *store.Store) error { return goal(sb, st, out, rest, agent) },
		"inbox": func(_ *config.Sandbox, st *store.Store) error { return inbox(st, out) },
		"logs":  func(sb *config.Sandbox, st *store.Store) error { return logs(ctx, sb, st, out, agent, follow) },
	}[args[0]]
	if len(rest) > 0 && args[0] != "send" && args[0] != "goal" {
		return fmt.Errorf("unexpected argument %q", rest[0])
	}
	if args[0] == "simulate" {
		return runSimulator(ctx, port)
	}
	if talk != nil {
		sb, err := config.Load(*file)
		if err != nil {
			return err
		}
		st, err := engine.OpenStore(sb)
		if err != nil {
			return err
		}
		defer st.Close()
		return talk(sb, st)
	}
	if args[0] == "dev" {
		return dev(ctx, *file, out)
	}
	run := map[string]func(*config.Sandbox) error{
		"build": func(sb *config.Sandbox) error {
			for _, a := range sb.Agents {
				image, err := project.EnsureImage(ctx, sb.Name, a, true, out)
				if err != nil {
					return fmt.Errorf("agent %s: %w", a.Name, err)
				}
				for _, w := range project.Warnings(sb, a) {
					out.Line("warning", a.Name+": "+w)
				}
				out.Line(a.Name, "ready: "+image)
			}
			return nil
		},
		"run": func(sb *config.Sandbox) error { return engine.Run(ctx, sb, out) },
		"status": func(sb *config.Sandbox) error {
			running, err := engine.Agents(ctx, sb.Name)
			if err != nil {
				return err
			}
			for _, a := range sb.Agents {
				state := "stopped"
				if slices.Contains(running, a.Name) {
					state = "running"
				}
				fmt.Printf("%-32s %-8s network: %s\n", a.Name, state, a.Access.Network)
			}
			return nil
		},
		"ui": func(sb *config.Sandbox) error {
			url, err := engine.Page(sb)
			if err == nil {
				fmt.Println(url)
			}
			return err
		},
		"stop": func(sb *config.Sandbox) error { return engine.Kill(ctx, sb.Name) },
	}[args[0]]
	if run == nil {
		return fmt.Errorf("unknown command %q; try agentos help", args[0])
	}
	sb, err := config.Load(*file)
	if err != nil {
		return err
	}
	return run(sb)
}

func initProject(rest []string, template string) error {
	if len(rest) > 1 {
		return errors.New("init takes one folder")
	}
	dir := "."
	if len(rest) == 1 {
		dir = rest[0]
	}
	files, err := project.Init(dir, template)
	if err != nil {
		return err
	}
	for _, f := range files {
		fmt.Println("created", filepath.Join(dir, f))
	}
	fmt.Println("\nNext: set the goal and command in sandbox.toml, then run: agentos dev")
	return nil
}

// dev runs the sandbox and starts it again after every change.
func dev(ctx context.Context, file string, out *engine.Output) error {
	var dirs []string
	for ctx.Err() == nil {
		sb, err := config.Load(file)
		if err == nil {
			dirs = nil
			for _, a := range sb.Agents {
				dirs = append(dirs, a.Code)
			}
		}
		before := project.Fingerprint(file, dirs)
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			if err == nil {
				err = engine.Run(runCtx, sb, out)
			}
			if err != nil && runCtx.Err() == nil {
				out.Line("kernel", strings.ReplaceAll(err.Error(), "\n", "; "))
			}
			if runCtx.Err() == nil {
				out.Line("kernel", "waiting for changes; Ctrl+C to quit")
			}
		}()
		pause := func() {
			select {
			case <-ctx.Done():
			case <-time.After(400 * time.Millisecond):
			}
		}
		for ctx.Err() == nil && project.Fingerprint(file, dirs) == before {
			pause()
		}
		cancel()
		<-done
		// Editors save in several steps; wait until the files stop changing.
		for last := ""; ctx.Err() == nil; pause() {
			now := project.Fingerprint(file, dirs)
			if now == last {
				break
			}
			last = now
		}
		if ctx.Err() == nil {
			out.Line("kernel", "change detected, restarting")
		}
	}
	return nil
}
