package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/shubham-sri/agentos/internal/seccomp"
	"golang.org/x/sys/unix"
)

// guest is the first of our programs to run in a micro-VM: guest PIDS MEMORY_MB [COMMAND...].
// A container's locks hold the virtual machine, not what runs in it, so those that a
// program without rights can set are set again here: no new privileges, the number of
// processes and the system-call filter. Without a command it only checks.
func guest(args []string) error {
	if len(args) < 2 {
		return errors.New("guest: needs a process limit and a memory size")
	}
	pids, err := strconv.ParseUint(args[0], 10, 32)
	if err != nil {
		return err
	}
	mb, err := strconv.ParseUint(args[1], 10, 32)
	if err != nil {
		return err
	}
	if err := inVM(mb); err != nil {
		return err
	}
	runtime.LockOSThread() // two of these settings are per thread, and must reach the command
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	if err := unix.Setrlimit(unix.RLIMIT_NPROC, &unix.Rlimit{Cur: pids, Max: pids}); err != nil {
		return err
	}
	if err := seccomp.Load(); err != nil {
		return err
	}
	if len(args) == 2 {
		return nil
	}
	program, err := exec.LookPath(args[2])
	if err != nil {
		return err
	}
	return syscall.Exec(program, args[2:], os.Environ())
}

// inVM refuses to go on in a plain container: a runtime that knows no micro-VMs ignores
// the request for one and says nothing.
func inVM(mb uint64) error {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil {
		return err
	}
	mounts, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return err
	}
	if !isGuest(string(cmdline), string(mounts)) {
		return errors.New("this is a plain container, not a micro-VM: the container runtime ignored the request for one")
	}
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err != nil {
		return err
	}
	if have := uint64(info.Totalram) * uint64(info.Unit) >> 20; have > mb {
		return fmt.Errorf("the micro-VM has %d MB of memory instead of %d; crun 1.28 or later is needed", have, mb)
	}
	return nil
}

func isGuest(cmdline, mounts string) bool {
	root := false
	for line := range strings.Lines(mounts) {
		if f := strings.Fields(line); len(f) > 2 && f[1] == "/" {
			root = f[2] == "virtiofs"
		}
	}
	return root && strings.Contains(cmdline, "init=/init.krun")
}
