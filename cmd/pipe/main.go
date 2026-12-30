// Command pipe is the only program in the pipe container. See internal/pipe. The
// other commands look at workspaces, start agents in micro-VMs, and prepare and look
// after pods on Kubernetes.
package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/shubham-sri/agentos/internal/pipe"
)

func main() {
	run := func() error { return pipe.Serve(os.Stdin, os.Stdout) }
	if len(os.Args) > 1 {
		args := os.Args[2:]
		run = map[string]func() error{
			"down":   down,
			"wait":   wait,
			"check":  check,
			"guest":  func() error { return guest(args) },
			"pack":   func() error { return pipe.Pack("/workspace", os.Stdout) },
			"unpack": func() error { return pipe.Unpack("/workspace", os.Stdin) },
			"sums":   func() error { return pipe.Sums("/w", os.Stdout) },
			"room":   func() error { return pipe.Room("/w", os.Stdout) },
		}[os.Args[1]]
	}
	if run == nil {
		fmt.Fprintln(os.Stderr, "pipe: unknown command")
		os.Exit(2)
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "pipe:", err)
		os.Exit(1)
	}
}

// wait keeps the container there for the kernel to connect to.
func wait() error {
	if err := onlyLoopback(); err != nil {
		return err
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, os.Interrupt)
	<-stop
	return nil
}

// check succeeds once the kernel is connected; the agent starts after that.
func check() error {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", pipe.APIPort), time.Second)
	if err == nil {
		c.Close()
	}
	return err
}

func onlyLoopback() error {
	all, err := net.Interfaces()
	if err != nil {
		return err
	}
	for _, i := range all {
		if i.Flags&net.FlagLoopback == 0 && i.Flags&net.FlagUp != 0 {
			return errors.New("the pod still has a network: " + i.Name)
		}
	}
	return nil
}
