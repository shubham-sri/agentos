package engine

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/podman"
)

// A micro-VM is a container like any other, in which crun starts a small virtual machine
// with libkrun instead of the program. The machine's connections are made by the process
// that runs it, in the container's network, so it too can reach nothing but the pipe.

const (
	vmTools = "/opt/agentos-vm"
	vmExtra = 128 // MB for the process that runs the machine
	vmPIDs  = 256 // threads of that process; the agent's own limit is set inside
)

// limits are the options for what a container may use.
func limits(vm bool, pipeImage string, cpus float64, memoryMB, tmpMB, pids int) []string {
	total := memoryMB
	var args []string
	if vm {
		// The machine never gives back memory it has used, so /tmp, which is outside it,
		// is counted on top. An image cannot choose the machine's settings itself.
		total += tmpMB + vmExtra
		args = []string{"--annotation=run.oci.handler=krun",
			"--annotation=krun.cpus=" + strconv.Itoa(min(16, int(math.Ceil(cpus)))), "--annotation=krun.ram_mib=" + strconv.Itoa(memoryMB),
			"--annotation=krun.use_passt=0", "--annotation=krun.nested_virt=0", "--annotation=krun.gpu_flags=0",
			"--mount=type=image,source=" + pipeImage + ",destination=" + vmTools}
		pids = vmPIDs
	}
	mem := strconv.Itoa(total) + "m"
	return append(args, "--cpus="+strconv.FormatFloat(cpus, 'f', -1, 64), "--memory="+mem, "--memory-swap="+mem,
		"--pids-limit="+strconv.Itoa(pids), "--tmpfs=/tmp:rw,nosuid,nodev,size="+strconv.Itoa(tmpMB)+"m")
}

// launch is the command to start: in a micro-VM, by way of a program that checks that it
// is one and sets the locks that the container cannot set from outside.
func launch(vm bool, pids, memoryMB int, command ...string) []string {
	if !vm {
		return command
	}
	return append([]string{vmTools + "/pipe", "guest", strconv.Itoa(pids), strconv.Itoa(memoryMB)}, command...)
}

// tryMicroVM starts one that does nothing, with every lock an agent would have.
func (r *runner) tryMicroVM(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	args := append([]string{"run", "--name", r.newName("microvm-test"), "--label", label + "=" + r.sb.Name}, harden(r.seccomp)...)
	args = append(append(args, "--network=none", "--user=1000:1000"), limits(true, r.localPipe, 1, config.MinVMMemory, 16, 64)...)
	_, err := podman.Run(ctx, append(append(args, r.localPipe), "/pipe", "guest", "64", strconv.Itoa(config.MinVMMemory))...)
	if err != nil {
		text := err.Error()
		if strings.Contains(text, "libkrun") {
			text = "libkrun is not installed where Podman runs"
		}
		return fmt.Errorf("micro-VMs do not work here: %s", text)
	}
	return nil
}

func (r *runner) microVMs(ctx context.Context) error {
	r.vmMu.Lock()
	defer r.vmMu.Unlock()
	if !r.vmTried {
		err := r.tryMicroVM(ctx)
		if ctx.Err() != nil {
			return ctx.Err() // says nothing about this machine
		}
		r.vmTried, r.vmErr = true, err
	}
	return r.vmErr
}

// codeInVM decides where an agent's run_code runs, and says so the first time.
func (r *runner) codeInVM(ctx context.Context, agent string, c config.CodeExecution) (bool, error) {
	var err error
	switch {
	case c.Isolation == "container":
	case c.Isolation == "" && c.MemoryMB < config.MinVMMemory:
		err = fmt.Errorf("a micro-VM needs memory_mb of at least %d", config.MinVMMemory)
	default:
		err = r.microVMs(ctx)
	}
	if c.Isolation == "microvm" && err != nil {
		return false, err
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	vm := c.Isolation != "container" && err == nil
	if _, told := r.vmTold.LoadOrStore(agent, true); !told {
		text := "run_code runs in micro-VMs"
		if !vm {
			text = "run_code runs in containers, which share a Linux kernel"
			if err != nil {
				text += " (" + err.Error() + ")"
			}
		}
		r.event(agent, "kernel", text)
	}
	return vm, nil
}
