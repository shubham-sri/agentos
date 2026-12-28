// Package podman wraps the few Podman commands AgentOS needs.
package podman

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// Command prepares podman in its own process group, so Ctrl+C in the terminal
// reaches only AgentOS, which then stops containers in order.
func Command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "podman", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// Run executes podman and returns trimmed stdout.
func Run(ctx context.Context, args ...string) (string, error) {
	var out, errb bytes.Buffer
	cmd := Command(ctx, args...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", errors.New("podman is not installed; see https://podman.io")
		}
		return "", fmt.Errorf("podman %s: %w: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// Stream executes podman, sending all its output to w.
func Stream(ctx context.Context, w io.Writer, args ...string) error {
	cmd := Command(ctx, args...)
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("podman %s: %w", args[0], err)
	}
	return nil
}

func ImageExists(ctx context.Context, image string) (bool, error) {
	_, err := Run(ctx, "image", "exists", image)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}
