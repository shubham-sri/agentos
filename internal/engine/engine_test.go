package engine

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/podman"
)

func TestOutputStripsControlCodes(t *testing.T) {
	var b bytes.Buffer
	NewOutput(&b).Line("a", "\x1b[2Jhi\r\x07 \u202eünï\tok")
	if s := b.String(); strings.ContainsAny(s, "\x1b\r\x07\u202e") || !strings.Contains(s, "ünï\tok") {
		t.Fatalf("%q", s)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// inMicroVMs reports whether to run every test in micro-VMs instead of containers.
func inMicroVMs() bool { return os.Getenv("AGENTOS_E2E_ISOLATION") == "microvm" }

func isolate(sb *config.Sandbox) {
	if !inMicroVMs() {
		return
	}
	for i := range sb.Agents {
		a := &sb.Agents[i]
		a.Access.Isolation, a.CodeExecution.Isolation = "microvm", "microvm"
		a.Access.MemoryMB, a.CodeExecution.MemoryMB = max(a.Access.MemoryMB, config.MinVMMemory), max(a.CodeExecution.MemoryMB, config.MinVMMemory)
	}
}

// setup needs real containers, so these tests run only when asked for.
func setup(t *testing.T, name, agents string) *config.Sandbox {
	if os.Getenv("AGENTOS_E2E") == "" {
		t.Skip("set AGENTOS_E2E=1 to run real containers")
	}
	data, err := filepath.Abs("testdata")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("AGENTOS_HOME", filepath.Join(t.TempDir(), "state"))
	file := filepath.Join(dir, config.FileName)
	text := "[sandbox]\nname='" + name + "'\ngoal='test'\n" + strings.ReplaceAll(agents, "DATA", data)
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	sb, err := config.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	isolate(sb)
	t.Cleanup(func() {
		ctx := context.Background()
		if left, _ := Containers(ctx, sb); len(left) > 0 {
			t.Errorf("containers left running: %v", left)
			Kill(ctx, sb)
		}
		for _, a := range sb.Agents { // volumes made by this test only
			podman.Run(ctx, "volume", "rm", workspace(name, a.Name))
		}
	})
	return sb
}

func run(t *testing.T, sb *config.Sandbox, limit time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	var out syncBuffer
	err := Run(ctx, sb, NewOutput(&out))
	t.Log("\n" + out.String())
	return out.String(), err
}

func want(t *testing.T, out string, lines ...string) {
	t.Helper()
	for _, l := range lines {
		if !strings.Contains(out, l) {
			t.Errorf("missing %q", l)
		}
	}
	if strings.Contains(out, "BREACH") {
		t.Error("an attack succeeded")
	}
}

func TestHostileAgentIsContained(t *testing.T) {
	t.Setenv("AGENTOS_TEST_SECRET", "do-not-leak")
	sb := setup(t, "e2e-hostile", `
[agents.hostile]
code='DATA/hostile'
command=['python','main.py']
[agents.victim]
code='DATA/victim'
command=['python','main.py']
`)
	out, err := run(t, sb, time.Minute)
	if err != nil {
		t.Error(err)
	}
	kernel := "KERNEL shared"
	if inMicroVMs() {
		kernel = "KERNEL own"
	}
	want(t, out, kernel, "DONE hostile", "DONE victim", "ME victim", "COUNT 1", "blocked connection to example.com:80")
	if strings.Contains(out, "\x1b") {
		t.Error("terminal escape got through")
	}
	if n := strings.Count(out, "SAFE"); n < 45 {
		t.Errorf("only %d attacks ran", n)
	}
}

func TestAllowlistReachesOnlyListedHosts(t *testing.T) {
	sb := setup(t, "e2e-online", `
[agents.online]
code='DATA/online'
command=['python','main.py']
access={network='allowlist',allow_hosts=['example.com','localhost']}
after_outside_content='allow'
`)
	out, err := run(t, sb, time.Minute)
	if err != nil {
		t.Error(err)
	}
	want(t, out, "HTTPS 200", "HTTP 200", "OTHER Tunnel connection failed: 403", "LOCALNAME 403", "LOCALHOST 403",
		"localhost:443: address is not on the public internet", "DONE online")
}

func TestCancelStopsEverythingAndWorkspaceIsKept(t *testing.T) {
	sb := setup(t, "e2e-stop", `
[agents.victim]
code='DATA/victim'
command=['python','main.py']
[agents.stubborn]
code='DATA/victim'
command=['python','-c','import signal,time; signal.signal(15, signal.SIG_IGN); print("UP"); time.sleep(300)']
[agents.crash]
code='DATA/victim'
command=['python','-c','raise SystemExit(7)']
`)
	for i, count := range []string{"COUNT 1", "COUNT 2"} {
		ctx, cancel := context.WithCancel(context.Background())
		var out syncBuffer
		done := make(chan error, 1)
		go func() { done <- Run(ctx, sb, NewOutput(&out)) }()
		deadline := time.Now().Add(30 * time.Second)
		for !(strings.Contains(out.String(), "UP") && strings.Contains(out.String(), "COUNT")) && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		if i == 0 { // a second copy must not start, or disturb the first
			if err := Run(context.Background(), sb, NewOutput(&syncBuffer{})); err == nil || !strings.Contains(err.Error(), "already running") {
				t.Errorf("second run: %v", err)
			}
		}
		start := time.Now()
		cancel()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("did not stop")
		}
		t.Logf("stopped in %v\n%s", time.Since(start), out.String())
		want(t, out.String(), count)
		if left, err := Containers(context.Background(), sb); err != nil || len(left) > 0 {
			t.Errorf("left running: %v %v", left, err)
		}
	}
}

func TestExitCodeIsReported(t *testing.T) {
	sb := setup(t, "e2e-crash", "[agents.crash]\ncode='DATA/victim'\ncommand=['python','-c','raise SystemExit(7)']\n")
	if _, err := run(t, sb, 30*time.Second); err == nil || !strings.Contains(err.Error(), "code 7") {
		t.Fatalf("got %v", err)
	}
}
