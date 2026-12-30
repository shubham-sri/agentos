package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
)

// Pretend podman and kubectl programs: two containers and two pods, one of each from
// this run. What is ended goes to a file, and is gone from the lists after that.
func pretend(t *testing.T) (ended func() string) {
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	for name, script := range map[string]string{
		"podman": `case "$1" in
ps) case "$*" in *"[.]run1-"*) grep -q kill "$LOG" || echo c1;; esac;;
kill) echo "$@" >> "$LOG";;
esac`,
		"kubectl": `case "$*" in
*" get "*) echo pod/agentos-s-a-run2-xx; grep -q delete "$LOG" || echo pod/agentos-s-a-run1-xx;;
*" delete "*) echo "$@" >> "$LOG";;
esac`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nLOG='"+log+"'\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(log, nil, 0o600)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return func() string { b, _ := os.ReadFile(log); return string(b) }
}

func TestWatchdogEndsOnlyItsRun(t *testing.T) {
	ended := pretend(t)
	k := &kube{config.Kubernetes{Context: "ctx", Namespace: "ns"}, "s"}
	leave, cmd, err := watchPipe("run1", "s", k)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { // before the pretend programs go, or it would turn to the real ones
		cmd.Process.Kill()
		cmd.Wait()
	}()
	leave.Close() // as when this process dies
	waitUntil(t, "both to end", 8*time.Second, func() bool { return strings.Contains(ended(), "delete") })
	time.Sleep(1500 * time.Millisecond)
	if got := ended(); got != "kill c1\n--context=ctx --namespace=ns delete --wait=false pod/agentos-s-a-run1-xx\n" {
		t.Errorf("%q", got)
	}
}

func TestWatchdogLeavesAfterACleanEnd(t *testing.T) {
	ended := pretend(t)
	dismiss, err := watch("run1", "s", nil)
	if err != nil {
		t.Fatal(err)
	}
	dismiss()
	time.Sleep(500 * time.Millisecond)
	if got := ended(); got != "" {
		t.Errorf("%q", got)
	}
}
