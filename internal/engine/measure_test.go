package engine

import (
	"bufio"
	"context"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shubham-sri/agentos/internal/podman"
	"github.com/shubham-sri/agentos/internal/seccomp"
)

// Start time and memory of a container and of a micro-VM, 30 times each and in turn, so
// that other work on the machine disturbs both alike: make measure
func TestMeasureIsolation(t *testing.T) {
	if os.Getenv("AGENTOS_MEASURE") == "" {
		t.Skip("set AGENTOS_MEASURE=1 to compare containers with micro-VMs")
	}
	const runs = 30
	ctx := context.Background()
	filter, err := seccomp.Write(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	image, err := ensurePipeImage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	about, err := podman.Run(ctx, "info", "--format", "{{.Host.Arch}}, {{.Host.CPUs}} CPUs, kernel {{.Host.Kernel}}, podman {{.Version.Version}}, {{.Host.OCIRuntime.Package}}")
	if err != nil {
		t.Fatal(err)
	}
	t.Log(about)
	for _, c := range []struct {
		name     string
		cpus     float64
		memoryMB int
	}{{"minimal agent", 0.5, 256}, {"run_code box", 1, 512}} {
		start, memory := map[bool][]float64{}, map[bool][]float64{}
		for i := range 2 * runs {
			vm := i%2 == 1
			name := "agentos.measure." + strconv.Itoa(os.Getpid()) + "-" + strconv.Itoa(i)
			args := append([]string{"run", "--name", name, "--network=none", "--user=1000:1000"}, harden(filter)...)
			args = append(args, limits(vm, image, c.cpus, c.memoryMB, 64, 64)...)
			args = append(args, "--entrypoint=", "docker.io/library/python:3.13-slim")
			cmd := podman.Command(ctx, append(args, launch(vm, 64, c.memoryMB, "python", "-u", "-c", "import time; print('READY'); time.sleep(60)")...)...)
			cmd.Stderr = os.Stderr
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			line, _ := bufio.NewReader(out).ReadString('\n')
			took := time.Since(began).Seconds()
			var used float64
			if strings.TrimSpace(line) == "READY" {
				text, err := podman.Run(ctx, "stats", "--no-stream", "--format", "{{.MemUsageBytes}}", name)
				if err != nil {
					t.Error(err)
				}
				used = parseMemory(t, text)
			}
			podman.Run(ctx, "kill", name)
			cmd.Wait()
			if strings.TrimSpace(line) != "READY" {
				t.Fatalf("it did not start: %q", line)
			}
			start[vm], memory[vm] = append(start[vm], took), append(memory[vm], used)
		}
		for _, vm := range []bool{false, true} {
			s, m := start[vm], memory[vm]
			slices.Sort(s)
			slices.Sort(m)
			t.Logf("%s, micro-VM %v: start median %.2f s (%.2f to %.2f), memory median %.0f MB (%.0f to %.0f), %d runs",
				c.name, vm, s[runs/2], s[0], s[runs-1], m[runs/2], m[0], m[runs-1], runs)
		}
	}
}

// parseMemory reads the first size in text such as "7.9MiB / 256MiB".
func parseMemory(t *testing.T, text string) float64 {
	t.Helper()
	first, _, _ := strings.Cut(text, " / ")
	for unit, mb := range map[string]float64{"KiB": 1.0 / 1024, "MiB": 1, "GiB": 1024} {
		if n, ok := strings.CutSuffix(first, unit); ok {
			v, err := strconv.ParseFloat(n, 64)
			if err == nil {
				return v * mb
			}
		}
	}
	t.Fatalf("cannot read %q", text)
	return 0
}
