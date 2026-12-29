package pipe

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"
)

// Sum describes everything in a folder without reading any file, so it is cheap. The
// time a file last changed is part of it, and a program without root cannot set that.
func Sum(dir string) (sum string, bytes int64, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", 0, err
	}
	defer root.Close()
	h := sha256.New()
	fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if p == "lost+found" {
			return fs.SkipDir
		}
		if err != nil { // a folder the agent closed even to itself
			fmt.Fprintf(h, "%q closed\n", p)
			return nil
		}
		info, err := root.Lstat(p)
		if err != nil {
			fmt.Fprintf(h, "%q gone\n", p)
			return nil
		}
		if p == "." { // starting a container touches the folder itself
			fmt.Fprintf(h, "%v\n", info.ModTime().UnixNano())
			return nil
		}
		if info.Mode().IsRegular() {
			bytes += info.Size()
		}
		fmt.Fprintf(h, "%q %v %d %d %d\n", p, info.Mode(), info.Size(), info.ModTime().UnixNano(), changed(info))
		return nil
	})
	return hex.EncodeToString(h.Sum(nil)), bytes, nil
}

// Sums prints a line for each folder in dir.
func Sums(dir string, w io.Writer) error {
	all, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range all {
		sum, n, err := Sum(dir + "/" + e.Name())
		if err != nil {
			return err
		}
		fmt.Fprintln(w, e.Name(), sum, n)
	}
	return nil
}

// Room prints the size of the file system a folder is on, in bytes and in files. For
// a folder with a limit of its own, that is the limit.
func Room(dir string, w io.Writer) error {
	var s syscall.Statfs_t
	if err := syscall.Statfs(dir, &s); err != nil {
		return err
	}
	_, err := fmt.Fprintln(w, s.Blocks*uint64(s.Bsize), s.Files)
	return err
}
