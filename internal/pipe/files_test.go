package pipe

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestPackAndUnpack(t *testing.T) {
	a, b, outside := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "secret")
	os.WriteFile(outside, []byte("secret"), 0o600)
	os.MkdirAll(filepath.Join(a, "d/e"), 0o755)
	os.WriteFile(filepath.Join(a, "d/e/f"), []byte("hello"), 0o640)
	os.Symlink(outside, filepath.Join(a, "link"))
	os.WriteFile(filepath.Join(b, "old"), nil, 0o600)
	var buf bytes.Buffer
	if err := Pack(a, &buf); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(buf.Bytes(), []byte("secret\x00")) && bytes.Contains(buf.Bytes(), []byte("\x00secret\x00\x00")) {
		t.Error("a link was followed")
	}
	if err := Unpack(b, &buf); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(b, "d/e/f")); string(got) != "hello" {
		t.Errorf("%q", got)
	}
	if to, _ := os.Readlink(filepath.Join(b, "link")); to != outside {
		t.Error(to)
	}
	if _, err := os.Lstat(filepath.Join(b, "old")); err == nil {
		t.Error("an old file stayed")
	}

	for _, hs := range [][]tar.Header{
		{{Name: "../x", Typeflag: tar.TypeReg, Mode: 0o600}},
		{{Name: "l", Typeflag: tar.TypeSymlink, Linkname: filepath.Dir(outside)}, {Name: "l/x", Typeflag: tar.TypeReg, Mode: 0o600}},
	} {
		var evil bytes.Buffer
		w := tar.NewWriter(&evil)
		for _, h := range hs {
			w.WriteHeader(&h)
		}
		w.Close()
		if err := Unpack(t.TempDir(), &evil); err == nil {
			t.Errorf("%s left the folder", hs[len(hs)-1].Name)
		}
	}
}
