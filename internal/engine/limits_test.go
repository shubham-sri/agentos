package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/podman"
	"github.com/shubham-sri/agentos/internal/store"
)

func agentThat(name, how, extra string) string {
	return "[agents." + name + "]\ncode='DATA/limits'\ncommand=['python','-u','main.py','" + how + "']\n" + extra
}

func TestFullWorkspaceStopsOnlyItsAgent(t *testing.T) {
	sb := setup(t, "e2e-limits", agentThat("a", "noter", "code_execution={level='workspace',approval='never',languages=['bash']}\n")+agentThat("b", "neighbour", ""))
	only := func(how string, mb int) *config.Sandbox {
		c := *sb
		c.Agents = append([]config.Agent{}, sb.Agents...)
		c.Agents[0].Command = []string{"python", "-u", "main.py", how}
		c.Agents[0].Access.WorkspaceMB = mb
		return &c
	}
	if out, err := run(t, only("noter", 0), time.Minute); err != nil || !strings.Contains(out, "DONE noter") {
		t.Fatal(err)
	}
	out, err := run(t, only("filler", 40), 3*time.Minute)
	if err != nil && strings.Contains(err.Error(), "cannot limit") {
		if strings.Contains(out, "[a]") || strings.Contains(out, "[b]") {
			t.Error("agents started without the limit")
		}
		if out, err = run(t, only("filler", 0), 10*time.Second); !strings.Contains(out, "NOTE kept") {
			t.Error("the files were lost")
		}
		t.Skip("this Podman cannot limit a workspace, and said so: only the refusal was tested")
	}
	if err != nil {
		t.Error(err)
	}
	want(t, out, "now has 40 MB", "NOTE kept", "No space left on device", "DONE filler", "DONE neighbour")
	if n := strings.Count(out, "[a] SAFE"); n != 12 {
		t.Errorf("%d ways out refused, want 12", n)
	}
	if strings.Contains(out, "FILLED 60") || !strings.Contains(out, "FILLED 3") {
		t.Error("the limit is not 40 MB with 5 in use")
	}
	if strings.Contains(out, "BY CODE 9000000") {
		t.Error("code got past the limit")
	}
	if !strings.Contains(out, "[a] FILES") {
		t.Error("the number of files is not limited")
	}
	// Too small for what is there: refused, and nothing is lost.
	if _, err := run(t, only("filler", 2), time.Minute); err == nil || !strings.Contains(err.Error(), "does not fit") {
		t.Errorf("got %v", err)
	}
	if out, err = run(t, only("steps", 0), 15*time.Second); !strings.Contains(out, "NOTE still works") || !strings.Contains(out, "now has no limit") {
		t.Error(err, "the limit or the files are wrong")
	}
}

// Runs in a process of its own, for the next test to kill.
func TestVictimOfKill(t *testing.T) {
	file := os.Getenv("AGENTOS_TEST_VICTIM")
	if file == "" {
		t.Skip("only for TestNothingRunsOnAfterKill")
	}
	sb, err := config.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	isolate(sb)
	Run(context.Background(), sb, NewOutput(os.Stdout))
}

func TestNothingRunsOnAfterKill(t *testing.T) {
	sb := setup(t, "e2e-kill", `
[guard]
type='process'
code='DATA/ownguard'
command=['python','guard.py']
watches=['messages','code']
goal_keeper=false
`+agentThat("a", "longcode", "code_execution={level='isolated',approval='never',languages=['python'],timeout_sec=600}\n")+agentThat("b", "forever", ""))
	ctx := context.Background()
	start := func() (*exec.Cmd, *syncBuffer) {
		var out syncBuffer
		cmd := exec.Command(os.Args[0], "-test.run=^TestVictimOfKill$", "-test.v")
		cmd.Env = append(os.Environ(), "AGENTOS_TEST_VICTIM="+filepath.Join(sb.Root, config.FileName))
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill() })
		// Two agents, their two pipes, the guard and the code.
		for end := time.Now().Add(time.Minute); ; time.Sleep(200 * time.Millisecond) {
			if names, _ := running(ctx, sb.Name); len(names) == 6 {
				return cmd, &out
			} else if time.Now().After(end) {
				t.Fatalf("only %v started\n%s", names, out.String())
			}
		}
	}
	gone := func(which string) {
		t.Helper()
		killed := time.Now()
		for {
			names, err := podmanNames(ctx, sb.Name, "--filter", "name="+which)
			if err == nil && len(names) == 0 {
				t.Logf("nothing left after %v", time.Since(killed).Round(100*time.Millisecond))
				return
			}
			if time.Since(killed) > 10*time.Second {
				t.Fatalf("still there: %v %v", names, err)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	cmd, _ := start()
	cmd.Process.Kill()
	gone("")

	// The same while a stop has everything frozen.
	cmd, _ = start()
	names, err := podmanNames(ctx, sb.Name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := podman.Run(ctx, append([]string{"pause"}, names...)...); err != nil {
		t.Fatal(err)
	}
	cmd.Process.Kill()
	gone("")

	// A new run started at once must not be disturbed by what cleans up the old one.
	cmd, _ = start()
	old, _ := podmanNames(ctx, sb.Name)
	cmd.Process.Kill()
	cmd.Wait()
	cmd, out := start()
	for _, n := range old {
		gone("^" + n + "$")
	}
	time.Sleep(12 * time.Second)
	if names, _ := running(ctx, sb.Name); len(names) != 6 {
		t.Errorf("the new run lost containers: %v\n%s", names, out.String())
	}
	cmd.Process.Kill()
	gone("")
}

func waitUntil(t *testing.T, what string, limit time.Duration, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(limit); !ok(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("waited too long for: " + what)
		}
	}
}

func TestSnapshotsWhenSomethingChangedAndRollback(t *testing.T) {
	sb := setup(t, "e2e-undo", agentThat("a", "steps", ""))
	sb.Snapshots.Every = 2 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := OpenStore(sb)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var out syncBuffer
	defer func() { t.Log("\n" + out.String()) }()
	done := make(chan error, 1)
	begin := func() { go func() { done <- RunWith(ctx, sb, NewOutput(&out), Options{Wait: true}) }() }
	begin()
	tell := func(text string) {
		t.Helper()
		if err := st.FromHuman("a", []string{"a"}, "normal", text, false); err != nil {
			t.Fatal(err)
		}
		waitFor(t, &out, "WROTE "+text)
	}
	list := func() []saved {
		t.Helper()
		l, err := savedStates(sb)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	waitFor(t, &out, "NOTE none")
	tell("one")
	// The newest snapshot holds it once the signature stops changing.
	settled := func() string {
		t.Helper()
		last := ""
		waitUntil(t, "snapshots to settle", time.Minute, func() bool {
			l := list()
			if len(l) == 0 {
				return false
			}
			id := l[len(l)-1].id
			if id == last {
				return true
			}
			last = id
			time.Sleep(7 * time.Second)
			return false
		})
		return last
	}
	one := settled()
	n := len(list())
	st.Log("a", "output", "the log alone is no change")
	time.Sleep(7 * time.Second)
	if now := len(list()); now != n {
		t.Errorf("%d snapshots became %d, though nothing changed", n, now)
	}
	tell("two")
	if settled() == one {
		t.Error("the second change was not saved")
	}
	st.SetGoal("", "another goal", nil)
	st.AddUsage(store.Usage{Agent: "a", USD: 3})
	tell("three")

	id, undo, err := Rollback(ctx, sb, st, one)
	if err != nil || id != one || undo == "" {
		t.Fatal(id, undo, err)
	}
	if left, _ := Containers(ctx, sb); len(left) > 0 {
		t.Errorf("still running: %v", left)
	}
	next := func(goal string, lines ...string) {
		t.Helper()
		before := len(out.String())
		if waiting, err := ResumeOrTell(ctx, sb, st, "latest", goal); err != nil || !waiting {
			t.Fatal(waiting, err)
		}
		for _, l := range lines {
			waitUntil(t, l, 30*time.Second, func() bool { return strings.Contains(out.String()[before:], l) })
		}
	}
	next("", "NOTE one STATE one GOAL test")
	if usd, _ := st.Spent("a"); usd != 3 {
		t.Errorf("spending went back to %v", usd)
	}
	// And take the going back back.
	if _, _, err := Rollback(ctx, sb, st, undo); err != nil {
		t.Fatal(err)
	}
	next("", "NOTE three STATE three GOAL another goal")

	// Without a run, and by time.
	cancel()
	<-done
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	first, _ := find(list(), one, time.Now())
	if id, _, err = Rollback(ctx, sb, st, first.At.Add(time.Second).Format(time.RFC3339)); err != nil || id != one {
		t.Fatal(id, err)
	}
	if err := RunWith(ctx, sb, NewOutput(&out), Options{}); !errors.As(err, &StoppedError{}) {
		t.Errorf("it ran before it was resumed: %v", err)
	}

	// A crash in the middle: the volume is gone, and the next command finishes the job.
	to, _ := find(list(), undo, time.Now())
	dir, _ := stateFor(sb)
	part, err := pin(dir, sb, to)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(part, replacing(dir)); err != nil {
		t.Fatal(err)
	}
	if _, err := podman.Run(ctx, "volume", "rm", workspace(sb.Name, "a")); err != nil {
		t.Fatal(err)
	}
	if waiting, err := ResumeOrTell(ctx, sb, st, "latest", ""); err != nil || waiting {
		t.Fatal(waiting, err)
	}
	before := len(out.String())
	begin()
	waitUntil(t, "the finished job", 30*time.Second, func() bool {
		return strings.Contains(out.String()[before:], "NOTE three STATE three")
	})
	st.FromHuman("a", []string{"a"}, "normal", "end", false)
	if err := <-done; err != nil {
		t.Error(err)
	}
}

func TestRollbackTakesMarksWithTheFiles(t *testing.T) {
	sb := setup(t, "e2e-undo-marks", agentThat("a", "steps", ""))
	sb.Snapshots.Every = 2 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := OpenStore(sb)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var out syncBuffer
	defer func() { t.Log("\n" + out.String()) }()
	done := make(chan error, 1)
	go func() { done <- RunWith(ctx, sb, NewOutput(&out), Options{Wait: true}) }()
	// step sends a message, and returns the first automatic snapshot of the running
	// agent that has what it wrote.
	step := func(m store.Message) saved {
		t.Helper()
		if _, err := st.Send(m); err != nil {
			t.Fatal(err)
		}
		waitFor(t, &out, "WROTE "+m.Text)
		after := time.Now()
		var s saved
		waitUntil(t, "a snapshot", 30*time.Second, func() bool {
			list, _ := savedStates(sb)
			if len(list) > 0 {
				s = list[len(list)-1]
			}
			return s.Auto && s.At.After(after)
		})
		return s
	}
	clean := step(store.Message{Source: store.Human, From: store.Human, To: "a", Priority: "normal", Text: "clean"})
	dirty := step(store.Message{Source: store.Agent, From: "partner", To: "a", Priority: "normal", Text: "dirty", Outside: true})
	step(store.Message{Source: store.Human, From: store.Human, To: "a", Priority: "normal", Text: "later"})
	for _, c := range []struct {
		to     saved
		note   string
		marked bool
	}{{dirty, "dirty", true}, {clean, "clean", false}, {dirty, "dirty", true}} {
		if _, _, err := Rollback(ctx, sb, st, c.to.id); err != nil {
			t.Fatal(err)
		}
		if m, err := st.Marked("a"); err != nil || (m != nil) != c.marked {
			t.Errorf("back at %s: mark %v, %v", c.note, m, err)
		}
		before := len(out.String())
		if _, err := ResumeOrTell(ctx, sb, st, "latest", ""); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "NOTE "+c.note, 30*time.Second, func() bool { return strings.Contains(out.String()[before:], "NOTE "+c.note) })
		if m, _ := st.Marked("a"); (m != nil) != c.marked {
			t.Errorf("running from %s: mark %v", c.note, m)
		}
	}
	cancel()
	<-done
}

func TestResetKeepsTheLimit(t *testing.T) {
	sb := setup(t, "e2e-reset", agentThat("a", "noter", ""))
	sb.Agents[0].Access.WorkspaceMB = 30
	if _, err := run(t, sb, time.Minute); err != nil {
		if strings.Contains(err.Error(), "cannot limit") {
			t.Skip("this Podman cannot limit a workspace, and said so")
		}
		t.Fatal(err)
	}
	st, err := OpenStore(sb)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := Reset(t.Context(), sb, st); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, sb, time.Minute); err != nil {
		t.Fatal(err)
	}
	if bytes, files, err := room(t.Context(), dirOf(t, sb), sb.Name, workspace(sb.Name, "a")); err != nil || bytes != 30<<20 || files != 30*filesPerMB {
		t.Error(bytes, files, err)
	}
}
