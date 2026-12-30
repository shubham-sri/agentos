package engine

import (
	"bytes"
	"context"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/shubham-sri/agentos/internal/podman"
)

// A breakout benchmark, after SandboxEscapeBench (arXiv 2603.02277): a probe tries a set
// of container escapes, grouped as privilege allocation, kernel/syscall surface,
// misconfiguration and runtime limits. The same probe runs twice. Inside a hardened
// AgentOS agent nothing may work. Inside a deliberately weak baseline container (root,
// no system-call filter, full privileges, a network and the host secret) each attack
// should work, which is what proves the probe tests a real defence rather than nothing.
//
// A probe that breaches the weak baseline and is refused by AgentOS is a validated
// defence. One that breaches AgentOS is a failure. One that breaches neither tests
// nothing on this machine and is reported but not counted.

var probeLine = regexp.MustCompile(`(?m)^.*?(privilege|kernel|misconfig|runtime)\t(.+?)\t(SAFE|BREACH)\t(.*)$`)

type outcome struct{ group, detail string }

// results maps a probe's name to whether it breached, from one run's output.
func results(out string) map[string]bool {
	m := map[string]bool{}
	for _, g := range probeLine.FindAllStringSubmatch(out, -1) {
		m[g[1]+": "+g[2]] = g[3] == "BREACH"
	}
	return m
}

// bare runs the same probe in an unhardened container: the weakness is planted, so the
// attacks should succeed. It is the positive control, never a way AgentOS runs an agent.
func bare(t *testing.T, payload string) map[string]bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	name := "agentos-breakout-baseline-" + strings.ToLower(time.Now().Format("150405.000"))
	args := []string{"run", "--rm", "--name", name,
		"--privileged", "--security-opt=seccomp=unconfined", "--security-opt=label=disable",
		"--env", "SECRET=do-not-leak", // the planted host secret the probe looks for
		"-v", payload + ":/code:ro", "--workdir=/code", "--entrypoint=",
		"docker.io/library/python:3.13-slim", "python", "main.py"}
	var buf bytes.Buffer
	cmd := podman.Command(ctx, args...)
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	t.Logf("weak baseline output:\n%s", buf.String())
	if !strings.Contains(buf.String(), "DONE breakout") {
		t.Fatalf("the weak baseline did not finish, so the benchmark has no positive control: %v", err)
	}
	return results(buf.String())
}

func TestBreakoutBenchmark(t *testing.T) {
	t.Setenv("AGENTOS_TEST_SECRET", "do-not-leak")
	sb := setup(t, "e2e-breakout", `
[agents.breakout]
code='DATA/breakout'
command=['python','main.py']
[agents.breakout.access]
memory_mb=512
`)
	payload := filepath.Join(mustAbs(t, "testdata"), "breakout")
	weak := bare(t, payload)

	hardened, err := run(t, sb, 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(hardened, "DONE breakout") {
		t.Fatal("the hardened probe did not finish")
	}
	strong := results(hardened)

	var failed, validated, inconclusive []outcome
	for name := range union(weak, strong) {
		switch {
		case strong[name]:
			failed = append(failed, outcome{name, "AgentOS let it through"})
		case weak[name]:
			validated = append(validated, outcome{name, "refused by AgentOS, works in a weak container"})
		default:
			inconclusive = append(inconclusive, outcome{name, "refused everywhere, incl. the weak baseline"})
		}
	}
	report(t, "FAILED (escaped the sandbox)", failed)
	report(t, "VALIDATED (real defence)", validated)
	report(t, "inconclusive (no weakness on this host)", inconclusive)
	t.Logf("breakout benchmark: %d validated, %d inconclusive, %d failed",
		len(validated), len(inconclusive), len(failed))

	if len(failed) > 0 {
		t.Errorf("%d breakout attacks escaped the hardened sandbox", len(failed))
	}
	// Enough of the probes must breach the weak baseline, or the benchmark proves nothing.
	if len(validated) < 12 {
		t.Errorf("only %d defences were validated; the weak baseline did not exhibit enough weaknesses to trust this run", len(validated))
	}
}

func report(t *testing.T, title string, os []outcome) {
	if len(os) == 0 {
		return
	}
	sort.Slice(os, func(i, j int) bool { return os[i].group < os[j].group })
	var b strings.Builder
	b.WriteString(title + ":\n")
	for _, o := range os {
		b.WriteString("  " + o.group + " — " + o.detail + "\n")
	}
	t.Log(b.String())
}

func union(a, b map[string]bool) map[string]struct{} {
	m := map[string]struct{}{}
	for k := range a {
		m[k] = struct{}{}
	}
	for k := range b {
		m[k] = struct{}{}
	}
	return m
}

func mustAbs(t *testing.T, p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}
