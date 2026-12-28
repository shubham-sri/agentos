package project

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shubham-sri/agentos/internal/config"
)

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCopyCode(t *testing.T) {
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "out")
	write(t, src, map[string]string{"main.py": "x", "sub/run.sh": "y", ".git/config": "z", "node_modules/a.js": "z"})
	os.Chmod(filepath.Join(src, "sub/run.sh"), 0o700)
	os.Symlink("/etc/passwd", filepath.Join(src, "link"))
	if err := CopyCode(src, dst); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(dst, "sub/run.sh")); err != nil || info.Mode().Perm()&0o100 == 0 {
		t.Errorf("run.sh should stay executable: %v", err)
	}
	if info, err := os.Stat(filepath.Join(dst, "main.py")); err != nil || info.Mode().Perm()&0o004 == 0 {
		t.Errorf("the agent's user must be able to read main.py: %v", err)
	}
	if link, err := os.Readlink(filepath.Join(dst, "link")); err != nil || link != "/etc/passwd" {
		t.Errorf("a link must stay a link, not copy the host file: %q %v", link, err)
	}
	for _, skipped := range []string{".git", "node_modules"} {
		if _, err := os.Stat(filepath.Join(dst, skipped)); err == nil {
			t.Errorf("%s was copied", skipped)
		}
	}
}

func TestImageTagFollowsPackagesNotCode(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"main.py": "1", "requirements.txt": "a==1"})
	a := config.Agent{Name: "a", Code: dir}
	sum := func() string {
		s, err := planFor(a).hash(a)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	first := sum()
	write(t, dir, map[string]string{"main.py": "2"})
	if sum() != first {
		t.Error("a code edit should not need a rebuild")
	}
	write(t, dir, map[string]string{"requirements.txt": "a==2"})
	if sum() == first {
		t.Error("a package change must rebuild")
	}
}

func TestInit(t *testing.T) {
	t.Setenv("AGENTOS_HOME", t.TempDir())
	for _, tmpl := range []string{"python", "typescript"} {
		dir := filepath.Join(t.TempDir(), "9 My Agent!")
		if _, err := Init(dir, tmpl); err != nil {
			t.Fatal(err)
		}
		sb, err := config.Load(filepath.Join(dir, config.FileName))
		if err != nil {
			t.Fatal(err)
		}
		if sb.Name != "sandbox-9-my-agent" || sb.Agents[0].Access.Network != "none" {
			t.Errorf("%+v", sb)
		}
		if _, err := Init(dir, tmpl); err == nil {
			t.Error("must not overwrite an existing project")
		}
	}
	dir := t.TempDir()
	write(t, dir, map[string]string{"agent/main.py": "mine"})
	if _, err := Init(dir, "python"); err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, config.FileName)); err == nil {
		t.Error("a refused init left files behind")
	}
}
