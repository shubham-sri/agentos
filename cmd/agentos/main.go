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

  agentos init [folder] [--template name]
                      create a project, or wrap the agent already in a folder.
                      Templates: python, typescript, langgraph, claude-agent-sdk
  agentos build       build the agents' images again
  agentos dev         run, and restart whenever you save a file
  agentos run [--exit-on-stop]
                      run until every agent finishes, or Ctrl+C. After an emergency
                      stop it waits to be resumed, unless told to exit
  agentos status      show what is running, and why it was stopped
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

  agentos approvals   show messages, connections and code that wait for your decision
  agentos approve <number>
  agentos refuse <number>
  agentos access      show what each agent may do
  agentos access set <agent> code_execution=<off|isolated|workspace|workspace+network>
                      change it until the sandbox stops
  agentos snapshots   show the saved states: by themselves, at a stop and before a rollback
  agentos resume [snapshot|latest] [--goal "text"]
                      go on after a stop, or go back to an older snapshot
  agentos rollback [snapshot|latest|time]
                      stop everything and go back: files, saved state, messages and
                      goals. A time is like 14:30, "2026-01-31 14:30", or 20m for that
                      long ago
  agentos reset --yes empty the workspaces and forget messages, saved state and approvals,
                      and with them the mark for outside content

  agentos cards [--toml]
                      show the cards of the agents under [serve], for others to use
  agentos peers       show the agents elsewhere that yours may message
  agentos peers add <address> --name <name> [--key-env VAR] [--ca-file file]
                      read an agent's card and add it to sandbox.toml
  agentos peers approve <name> [--card <sha256>]
                      look at a card that changed, then accept it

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
	var template, to, priority, agent, newGoal, name, keyEnv, caFile, card string
	var follow, exitOnStop, asTOML, yes bool
	var port int
	switch args[0] {
	case "init":
		fs.StringVar(&template, "template", "", "python or typescript")
	case "send":
		fs.StringVar(&to, "to", "", "agent to message; default all")
		fs.StringVar(&priority, "priority", "normal", "low, normal, high or urgent")
	case "run":
		fs.BoolVar(&exitOnStop, "exit-on-stop", false, "exit after an emergency stop instead of waiting to be resumed")
	case "reset":
		fs.BoolVar(&yes, "yes", false, "really delete")
	case "cards":
		fs.BoolVar(&asTOML, "toml", false, "as entries for someone else's sandbox.toml")
	case "peers":
		fs.StringVar(&name, "name", "", "what your agents call it")
		fs.StringVar(&keyEnv, "key-env", "", "environment variable with the token it gave you")
		fs.StringVar(&caFile, "ca-file", "", "certificate to trust, if it is not a public one")
		fs.StringVar(&card, "card", "", "fingerprint of the card you accept")
	case "resume":
		fs.StringVar(&newGoal, "goal", "", "give the sandbox a new goal")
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
		"send":      func(sb *config.Sandbox, st *store.Store) error { return send(sb, st, rest, to, priority) },
		"goal":      func(sb *config.Sandbox, st *store.Store) error { return goal(sb, st, out, rest, agent) },
		"inbox":     func(_ *config.Sandbox, st *store.Store) error { return inbox(st, out) },
		"logs":      func(sb *config.Sandbox, st *store.Store) error { return logs(ctx, sb, st, out, agent, follow) },
		"approvals": func(_ *config.Sandbox, st *store.Store) error { return approvals(st, out) },
		"approve":   func(_ *config.Sandbox, st *store.Store) error { return decide(st, rest, true) },
		"refuse":    func(_ *config.Sandbox, st *store.Store) error { return decide(st, rest, false) },
		"access":    func(sb *config.Sandbox, st *store.Store) error { return access(sb, st, rest) },
		"peers": func(sb *config.Sandbox, st *store.Store) error {
			return peers(ctx, sb, st, out, *file, rest, config.Peer{Name: name, KeyEnv: keyEnv, CAFile: caFile, CardSHA256: card})
		},
		"rollback":  func(sb *config.Sandbox, st *store.Store) error { return rollback(ctx, sb, st, rest) },
		"reset":     func(sb *config.Sandbox, st *store.Store) error { return reset(ctx, sb, st, yes) },
		"cards":     func(sb *config.Sandbox, _ *store.Store) error { return cards(sb, asTOML) },
		"snapshots": func(sb *config.Sandbox, _ *store.Store) error { return snapshots(sb, out) },
		"status":    func(sb *config.Sandbox, st *store.Store) error { return status(ctx, sb, st, out) },
	}[args[0]]
	if len(rest) > 0 && !slices.Contains([]string{"send", "goal", "approve", "refuse", "access", "resume", "rollback", "peers"}, args[0]) {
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
		"run": func(sb *config.Sandbox) error {
			return engine.RunWith(ctx, sb, out, engine.Options{Wait: !exitOnStop, Desktop: true})
		},
		"resume": func(sb *config.Sandbox) error { return resume(ctx, sb, out, rest, newGoal) },
		"ui": func(sb *config.Sandbox) error {
			url, err := engine.Page(sb)
			if err == nil {
				fmt.Println(url)
			}
			return err
		},
		"stop": func(sb *config.Sandbox) error { return engine.Kill(ctx, sb) },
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

func resume(ctx context.Context, sb *config.Sandbox, out *engine.Output, args []string, goal string) error {
	id := "latest"
	if len(args) == 1 {
		id = args[0]
	} else if len(args) > 1 {
		return errors.New("resume takes one snapshot")
	}
	st, err := engine.OpenStore(sb)
	if err != nil {
		return err
	}
	waiting, err := engine.ResumeOrTell(ctx, sb, st, id, goal)
	if err = errors.Join(err, st.Close()); err != nil {
		return err
	}
	if waiting {
		fmt.Println("resumed; it goes on where agentos run was started")
		return nil
	}
	return engine.RunWith(ctx, sb, out, engine.Options{Wait: true, Desktop: true})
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
	if template == "langgraph" || template == "claude-agent-sdk" {
		fmt.Println("\nNext: set the goal in sandbox.toml and your key in ANTHROPIC_API_KEY, then run: agentos dev")
		return nil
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
				err = engine.RunWith(runCtx, sb, out, engine.Options{Dev: true, Wait: true, Desktop: true})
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
