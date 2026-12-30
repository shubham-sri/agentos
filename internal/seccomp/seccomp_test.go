package seccomp

import (
	"encoding/binary"
	"testing"

	"github.com/elastic/go-seccomp-bpf/arch"
	"golang.org/x/net/bpf"
)

func TestFilter(t *testing.T) {
	const allow, eperm, enosys = retAllow, retErrno | 1, retErrno | 38
	for _, goarch := range []string{"arm64", "amd64"} {
		table, err := arch.GetInfo(goarch)
		if err != nil {
			t.Fatal(err)
		}
		program, err := Filter(goarch)
		if err != nil {
			t.Fatal(err)
		}
		if len(program) > 4096 {
			t.Fatalf("%d instructions; the kernel takes 4096", len(program))
		}
		vm, err := bpf.NewVM(program)
		if err != nil {
			t.Fatal(err)
		}
		run := func(id, number uint32, args ...uint64) int {
			data := make([]byte, 64) // big-endian words, as this machine reads packets
			binary.BigEndian.PutUint32(data, number)
			binary.BigEndian.PutUint32(data[4:], id)
			for i, a := range args {
				binary.BigEndian.PutUint32(data[16+8*i:], uint32(a))
			}
			got, err := vm.Run(data)
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		for _, c := range []struct {
			name string
			want int
			args []uint64
		}{
			{"read", allow, nil}, {"newfstatat", allow, nil}, {"execve", allow, nil}, {"futex", allow, nil},
			{"unshare", eperm, nil}, {"mount", eperm, nil}, {"keyctl", eperm, nil}, {"bpf", eperm, nil}, {"setns", eperm, nil},
			{"io_uring_setup", eperm, nil}, {"init_module", eperm, nil},
			{"ioctl", allow, []uint64{0, 0x5401}}, {"ioctl", enosys, []uint64{0, 0x401c5820}}, {"ioctl", enosys, []uint64{0, 0x40086602}},
			{"clone3", enosys, nil}, // so that programs fall back to clone, whose flags can be read
			{"clone", allow, []uint64{17}}, {"clone", enosys, []uint64{0x10000000 | 17}},
			{"personality", allow, []uint64{0}}, {"personality", enosys, []uint64{4}},
			{"socket", allow, []uint64{2, 1, 0}}, {"socket", eperm, []uint64{40, 1, 0}}, // vsock leads out of a machine
			{"socket", eperm, []uint64{1<<32 | 40, 1, 0}}, // the kernel ignores the upper half
			{"socket", allow, []uint64{16, 3, 0}}, {"socket", retErrno | 22, []uint64{16, 3, 9}},
		} {
			n, ok := table.SyscallNames[c.name]
			if c.name == "newfstatat" && goarch == "arm64" {
				n, ok = 79, true
			}
			if !ok {
				t.Fatalf("%s: no %s", goarch, c.name)
			}
			if got := run(uint32(table.ID), uint32(n), c.args...); got != c.want {
				t.Errorf("%s %s%v: got %#x, want %#x", goarch, c.name, c.args, got, c.want)
			}
		}
		if got := run(1, 0); uint32(got) != retKill {
			t.Errorf("%s: another architecture got %#x", goarch, got)
		}
	}
}
