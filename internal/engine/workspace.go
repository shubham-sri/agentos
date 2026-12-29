package engine

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/podman"
	"github.com/shubham-sri/agentos/internal/seccomp"
	"github.com/shubham-sri/agentos/internal/store"
)

// A workspace is a Podman volume. Its limit is a quota of the file system, so a full
// one is an ordinary "no space left" for the agent. Podman offers that only on some
// machines, and some versions accept the setting without applying it, so what counts
// is the size a container then sees.

// Files an agent may have per MB. Empty files take space too, outside the quota.
const filesPerMB = 256

// look runs one of the pipe program's commands on volumes, in a locked container.
func look(ctx context.Context, dir, sandbox string, args ...string) (string, error) {
	filter, err := seccomp.Write(dir)
	if err != nil {
		return "", err
	}
	name := "agentos." + sandbox + ".look." + strings.ToLower(rand.Text()[:8])
	run := append([]string{"run", "--name", name, "--label", label + "=" + sandbox}, harden(filter)...)
	run = append(run, "--network=none", "--user=1000:1000", "--memory=256m", "--memory-swap=256m", "--pids-limit=64")
	out, err := podman.Run(ctx, append(run, args...)...)
	if err != nil && ctx.Err() != nil { // the container does not end with the command
		clean, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		podman.Run(clean, "kill", name)
	}
	return out, err
}

// room is how large a volume looks from inside a container, in bytes and files.
func room(ctx context.Context, dir, sandbox, vol string) (bytes, files int64, err error) {
	image, err := ensurePipeImage(ctx)
	if err != nil {
		return 0, 0, err
	}
	out, err := look(ctx, dir, sandbox, "-v", vol+":/w:ro", image, "/pipe", "room")
	if err == nil {
		_, err = fmt.Sscan(out, &bytes, &files)
	}
	return bytes, files, err
}

func volumeExists(ctx context.Context, vol string) (bool, error) {
	out, err := podman.Run(ctx, "volume", "ls", "--filter", "name=^"+strings.ReplaceAll(vol, ".", "[.]")+"$", "--format", "{{.Name}}")
	return out != "", err
}

// createVolume makes a volume with a limit, and checks that the limit is there. It
// removes what it made if not. all says whether the number of files is limited too.
func createVolume(ctx context.Context, dir, sandbox, vol string, mb int) (all bool, err error) {
	if mb == 0 {
		_, err := podman.Run(ctx, "volume", "create", vol)
		return true, err
	}
	want := int64(mb) << 20
	size := fmt.Sprintf("size=%d", want)
	// Podman 6.0 cannot mount a volume that has an inode limit in its options, though it
	// sets the limit, and that outlives the volume. So the second try gets both.
	for _, opt := range []string{fmt.Sprintf("%s,inodes=%d,uid=1000,gid=1000", size, mb*filesPerMB), size + ",uid=1000,gid=1000"} {
		if _, err = podman.Run(ctx, "volume", "create", "--opt", "o="+opt, vol); err != nil {
			break
		}
		var bytes, files int64
		bytes, files, err = room(ctx, dir, sandbox, vol)
		if err == nil && bytes == want {
			return files > 0 && files <= int64(mb*filesPerMB), nil
		}
		if err == nil {
			err = errors.New("it accepted the limit but did not apply it")
		}
		if _, e := podman.Run(ctx, "volume", "rm", vol); e != nil {
			return false, errors.Join(err, e)
		}
	}
	return false, fmt.Errorf("this Podman cannot limit the size of a workspace, so nothing was started. "+
		"It needs to run as root, with its storage on XFS with project quotas; on a Mac: podman machine set --rootful. "+
		"Or leave workspace_mb out. Podman said: %w", err)
}

// limitWorkspaces gives workspaces the size their settings ask for, keeping the files.
func limitWorkspaces(ctx context.Context, dir string, sb *config.Sandbox, st *store.Store, out *Output) error {
	for _, a := range sb.Agents {
		vol, mb := workspace(sb.Name, a.Name), a.Access.WorkspaceMB
		where := "agents." + a.Name + ".access.workspace_mb"
		exists, err := volumeExists(ctx, vol)
		if err != nil {
			return err
		}
		if !exists {
			if mb == 0 {
				continue // Podman makes it when the agent starts
			}
			all, err := createVolume(ctx, dir, sb.Name, vol, mb)
			if err != nil {
				return fmt.Errorf("%s: %w", where, err)
			}
			if !all {
				out.Line("warning", a.Name+": the size of its workspace is limited, but not the number of files")
			}
			continue
		}
		if mb == 0 {
			options, err := podman.Run(ctx, "volume", "inspect", "--format", `{{index .Options "SIZE"}}`, vol)
			if err != nil {
				return err
			}
			if options == "" || options == "<no value>" {
				continue
			}
		} else {
			if bytes, _, err := room(ctx, dir, sb.Name, vol); err != nil {
				return fmt.Errorf("%s: %w", where, err)
			} else if bytes == int64(mb)<<20 {
				continue
			}
			// Find out if this machine can do it before touching the files.
			test := vol + ".test"
			if _, err := createVolume(ctx, dir, sb.Name, test, mb); err != nil {
				return fmt.Errorf("%s: %w", where, err)
			}
			if _, err := podman.Run(ctx, "volume", "rm", test); err != nil {
				return err
			}
		}
		// Podman cannot change the size of a volume, so it is made again from a copy.
		part, err := newPart(dir)
		if err != nil {
			return err
		}
		defer os.RemoveAll(part)
		if _, err := podman.Run(ctx, "volume", "export", vol, "--output", filepath.Join(part, a.Name+".tar")); err != nil {
			return err
		}
		if err := fits(filepath.Join(part, a.Name+".tar"), mb); err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
		if err := replace(ctx, dir, part, sb, st); err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
		limit := "no limit"
		if mb > 0 {
			limit = strconv.Itoa(mb) + " MB"
		}
		out.Line("kernel", a.Name+": its workspace now has "+limit+"; the files were kept")
	}
	return nil
}

// fits reads a saved workspace to its end, and checks that it is whole and not larger
// than the limit. 0 means there is none.
func fits(file string, mb int) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	var bytes, files int64
	for t := tar.NewReader(f); ; {
		h, err := t.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("the saved files cannot be read: %w", err)
		}
		n, err := io.Copy(io.Discard, t)
		if err != nil {
			return fmt.Errorf("the saved files cannot be read: %w", err)
		}
		bytes, files = bytes+(n+4095)/4096*4096, files+1
		if h.Typeflag == tar.TypeDir {
			bytes += 4096
		}
	}
	if mb > 0 && (bytes > int64(mb)<<20 || files > int64(mb*filesPerMB)) {
		return fmt.Errorf("the workspace holds %d MB in %d files, which does not fit; nothing was changed", (bytes+1<<20-1)>>20, files)
	}
	return nil
}

// Replacing workspaces, and with them the state, takes several steps. So everything
// needed is first put into one folder, which gets its final name in a single step.
// While it is there the work is unfinished, and doing all of it again is safe.

func replacing(dir string) string { return filepath.Join(dir, "replacing") }

func newPart(dir string) (string, error) { return os.MkdirTemp(dir, "replacing-*.part") }

func replace(ctx context.Context, dir, part string, sb *config.Sandbox, st *store.Store) error {
	if err := os.Rename(part, replacing(dir)); err != nil {
		return err
	}
	return finishReplacing(ctx, dir, sb, st)
}

// finishReplacing also completes what a crash, or a full disk, interrupted.
func finishReplacing(ctx context.Context, dir string, sb *config.Sandbox, st *store.Store) error {
	from := replacing(dir)
	entries, err := os.ReadDir(from)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	fail := func(err error) error {
		return fmt.Errorf("putting back saved files is not finished: %w. They are safe in %s, and the next command goes on with it", err, from)
	}
	if err != nil {
		return fail(err)
	}
	var restored []string // whose marks go back too, as their files do
	for _, e := range entries {
		agent, ok := strings.CutSuffix(e.Name(), ".tar")
		if !ok {
			continue
		}
		file, vol, mb := filepath.Join(from, e.Name()), workspace(sb.Name, agent), 0
		for _, a := range sb.Agents {
			if a.Name == agent {
				mb = a.Access.WorkspaceMB
			}
		}
		if k := kubeOf(sb); k != nil {
			restored = append(restored, agent)
			if err := k.restore(ctx, agent, file); err != nil {
				return fail(err)
			}
			continue
		}
		exists, err := volumeExists(ctx, vol)
		if err == nil && exists {
			_, err = podman.Run(ctx, "volume", "rm", vol)
		}
		if err == nil {
			_, err = createVolume(ctx, dir, sb.Name, vol, mb)
		}
		if err == nil {
			_, err = podman.Run(ctx, "volume", "import", vol, file)
			restored = append(restored, agent)
		}
		if err != nil {
			return fail(err)
		}
	}
	db := filepath.Join(from, "state.db")
	if _, err := os.Stat(db); err == nil {
		if err := st.Restore(db, restored...); err != nil {
			return fail(err)
		}
	}
	return os.RemoveAll(from)
}
