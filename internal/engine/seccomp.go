package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
)

// The size limit of a workspace is a quota that follows a number stored on each file,
// and Linux lets a file's owner change that number. These two requests do it: the
// last 16 bits of FS_IOC_FSSETXATTR and FS_IOC_SETFLAGS.
const setXattr, setFlags = 0x5820, 0x6602

// writeSeccomp puts the system-call filter where Podman can read it.
func writeSeccomp(dir string) (string, error) {
	file := filepath.Join(dir, "seccomp.json")
	data, err := withoutQuotaEscape(seccompProfile)
	if err != nil {
		return "", err
	}
	return file, os.WriteFile(file, data, 0o600)
}

type maskedRule struct{ mask, value uint64 }

// neither returns rules that together match every number except a and b in the last 16
// bits. A filter can only list what it allows, and cannot say "not equal" for part of a
// number. The kernel ignores the upper half, so comparing all of it could be tricked.
func neither(a, b uint64) (out []maskedRule) {
	var differ []uint64
	for bit := uint64(1); bit < 1<<16; bit <<= 1 {
		if a&bit == b&bit {
			out = append(out, maskedRule{bit, ^a & bit}) // unlike both
		} else {
			differ = append(differ, bit)
		}
	}
	first := differ[0]
	for _, bit := range differ[1:] {
		for _, x := range []uint64{a, b} { // like x in the first bit, so not the other one, and unlike x in this one
			out = append(out, maskedRule{first | bit, x&first | ^x&bit})
		}
	}
	return out
}

func withoutQuotaEscape(profile []byte) ([]byte, error) {
	var p map[string]any
	if err := json.Unmarshal(profile, &p); err != nil {
		return nil, err
	}
	calls := p["syscalls"].([]any)
	for _, c := range calls {
		c := c.(map[string]any)
		c["names"] = slices.DeleteFunc(c["names"].([]any), func(n any) bool { return n == "ioctl" })
	}
	for _, r := range neither(setXattr, setFlags) {
		calls = append(calls, map[string]any{"names": []string{"ioctl"}, "action": "SCMP_ACT_ALLOW",
			"args": []any{map[string]any{"index": 1, "value": r.mask, "valueTwo": r.value, "op": "SCMP_CMP_MASKED_EQ"}}})
	}
	p["syscalls"] = calls
	return json.Marshal(p)
}
