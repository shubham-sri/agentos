package pipe

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSumNoticesChanges(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sub", "f")
	os.Mkdir(filepath.Dir(file), 0o700)
	os.WriteFile(file, []byte("one"), 0o600)
	os.Symlink("/etc/passwd", filepath.Join(dir, "link"))
	last, n, err := Sum(dir)
	if err != nil || n != 3 {
		t.Fatal(n, err)
	}
	for _, c := range []struct {
		name   string
		change func()
	}{
		{"nothing", func() { os.ReadFile(file) }},
		{"content", func() { time.Sleep(10 * time.Millisecond); os.WriteFile(file, []byte("two"), 0o600) }},
		{"mode", func() { os.Chmod(file, 0o644) }},
		{"new", func() { os.WriteFile(filepath.Join(dir, "g"), nil, 0o600) }},
	} {
		c.change()
		sum, _, err := Sum(dir)
		if err != nil || (sum == last) != (c.name == "nothing") {
			t.Errorf("%s: noticed: %v, %v", c.name, sum != last, err)
		}
		last = sum
	}
}
