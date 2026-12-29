package engine

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
)

func TestMicroVMOptions(t *testing.T) {
	x := config.Access{CPUs: 0.5, MemoryMB: 256, TmpMB: 64, PIDs: 64, Isolation: "container"}
	a := config.Agent{Name: "a", Command: []string{"python", "main.py"}, Access: x}
	plain, err := agentArgs("s", a, "n", "p", "img", "pipeimg", "sec", "sdk", nil)
	if err != nil {
		t.Fatal(err)
	}
	if text := strings.Join(plain, " "); strings.Contains(text, "krun") || !strings.HasSuffix(text, "img python main.py") || !slices.Contains(plain, "--memory=256m") || !slices.Contains(plain, "--pids-limit=64") {
		t.Errorf("%s", text)
	}
	a.Access.Isolation = "microvm"
	vm, err := agentArgs("s", a, "n", "p", "img", "pipeimg", "sec", "sdk", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--annotation=run.oci.handler=krun", "--annotation=krun.ram_mib=256", "--annotation=krun.cpus=1", "--memory=448m",
		"--network=container:p", "--cap-drop=all", "--read-only", "--security-opt=no-new-privileges", "--security-opt=seccomp=sec", "--user=1000:1000"} {
		if !slices.Contains(vm, want) {
			t.Errorf("missing %s", want)
		}
	}
	// Only this way in is it checked that there is a micro-VM at all.
	if text := strings.Join(vm, " "); !strings.HasSuffix(text, "img /opt/agentos-vm/pipe guest 64 256 python main.py") {
		t.Errorf("%s", text)
	}
}

// Podman is asked for a micro-VM here whether or not this machine can run one. Either
// it can, or the sandbox says why not and starts nothing.
func TestMicroVMOrNothing(t *testing.T) {
	sb := setup(t, "e2e-microvm-or", `
[agents.a]
code='DATA/victim'
command=['python','-c','print("INIT", "init=/init.krun" in open("/proc/cmdline").read())']
access={isolation='microvm'}
[agents.b]
code='DATA/victim'
command=['python','-c','print("B RAN")']
`)
	out, err := run(t, sb, time.Minute)
	if err == nil {
		want(t, out, "INIT True", "a: started in a micro-VM", "B RAN")
		return
	}
	if inMicroVMs() || !strings.Contains(err.Error(), "agent a: micro-VMs do not work here: ") || strings.Contains(out, "started") {
		t.Errorf("%v", err)
	}
}
