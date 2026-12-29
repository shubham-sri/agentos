// Package seccomp holds the system-call filter that agents run under. Podman applies it
// to containers. In a micro-VM that would only hold the machine, so there the filter is
// built here and set again inside.
package seccomp

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/elastic/go-seccomp-bpf/arch"
	"golang.org/x/net/bpf"
)

// Podman's default system-call filter, minus calls an agent never needs and kernel
// exploits often do: new namespaces, mounts, keyrings, io_uring, bpf.
//
//go:embed profile.json
var profile []byte

// Write puts the filter where Podman can read it.
func Write(dir string) (string, error) {
	file := filepath.Join(dir, "seccomp.json")
	data, err := withoutQuotaEscape(profile)
	if err != nil {
		return "", err
	}
	return file, os.WriteFile(file, data, 0o600)
}

type rule struct {
	Names    []string
	Action   string
	ErrnoRet uint32
	Args     []arg
	Includes struct{ Arches, Caps []string }
	// Excludes only ever names capabilities, and agents have none.
}

type arg struct {
	Index           uint32
	Value, ValueTwo uint64
	Op              string
}

const retAllow, retErrno, retKill = 0x7fff0000, 0x00050000, 0x80000000

// Filter turns the profile into the program the kernel runs on each system call, for a
// process without capabilities. The first rule that fits decides.
func Filter(goarch string) ([]bpf.Instruction, error) {
	table, err := arch.GetInfo(goarch)
	if err != nil {
		return nil, err
	}
	var p struct {
		DefaultErrnoRet uint32
		Syscalls        []rule
	}
	data, err := withoutQuotaEscape(profile)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, err
	}
	// The kernel gives the call's number, its architecture, an address, then the arguments.
	number := bpf.LoadAbsolute{Off: 0, Size: 4}
	out := []bpf.Instruction{bpf.LoadAbsolute{Off: 4, Size: 4},
		bpf.JumpIf{Cond: bpf.JumpEqual, Val: uint32(table.ID), SkipTrue: 1}, bpf.RetConstant{Val: retKill}, number}
	for _, r := range p.Syscalls {
		if len(r.Includes.Caps) > 0 || len(r.Includes.Arches) > 0 && !slices.Contains(r.Includes.Arches, goarch) {
			continue
		}
		var ret bpf.RetConstant
		switch r.Action {
		case "SCMP_ACT_ALLOW":
			ret.Val = retAllow
		case "SCMP_ACT_ERRNO":
			ret.Val = retErrno | r.ErrnoRet
		default:
			return nil, fmt.Errorf("action %s is not supported", r.Action)
		}
		body, err := conditions(r.Args)
		if err != nil {
			return nil, err
		}
		body = append(body, ret)
		if len(r.Args) > 0 {
			body = append(body, number) // for the next rule, as an argument took its place
		}
		for _, name := range r.Names {
			n, ok := table.SyscallNames[name]
			if !ok && name == "newfstatat" { // what the profile calls it on every architecture
				n, ok = table.SyscallNames["fstatat"]
			}
			if ok { // others get the default: refused
				out = append(append(out, bpf.JumpIf{Cond: bpf.JumpEqual, Val: uint32(n), SkipFalse: uint8(len(body))}), body...)
			}
		}
	}
	return append(out, bpf.RetConstant{Val: retErrno | p.DefaultErrnoRet}), nil
}

// conditions skips the rule's answer unless every argument fits. The profile looks only
// at arguments of which the kernel itself uses no more than 32 bits.
func conditions(args []arg) (out []bpf.Instruction, err error) {
	left := 0
	for i := len(args) - 1; i >= 0; i-- { // from the back, to know how far to skip
		a := args[i]
		load := bpf.LoadAbsolute{Off: 16 + 8*a.Index, Size: 4} // its low half: both architectures are little-endian
		var test []bpf.Instruction
		skip := uint8(left + 1) // the conditions after this one, and the answer
		switch a.Op {
		case "SCMP_CMP_EQ":
			test = []bpf.Instruction{load, bpf.JumpIf{Cond: bpf.JumpEqual, Val: uint32(a.Value), SkipFalse: skip}}
		case "SCMP_CMP_NE":
			test = []bpf.Instruction{load, bpf.JumpIf{Cond: bpf.JumpEqual, Val: uint32(a.Value), SkipTrue: skip}}
		case "SCMP_CMP_MASKED_EQ":
			test = []bpf.Instruction{load, bpf.ALUOpConstant{Op: bpf.ALUOpAnd, Val: uint32(a.Value)},
				bpf.JumpIf{Cond: bpf.JumpEqual, Val: uint32(a.ValueTwo), SkipFalse: skip}}
		default:
			return nil, fmt.Errorf("comparison %s is not supported", a.Op)
		}
		out = append(test, out...)
		left += len(test)
	}
	return out, nil
}
