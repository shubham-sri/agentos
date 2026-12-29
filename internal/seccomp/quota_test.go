package seccomp

import "testing"

func TestFilterLeavesOutExactlyTwoRequests(t *testing.T) {
	rules := neither(setXattr, setFlags)
	for n := range uint64(1 << 16) {
		allowed := false
		for _, r := range rules {
			allowed = allowed || n&r.mask == r.value
		}
		if allowed == (n == setXattr || n == setFlags) {
			t.Fatalf("%#x allowed: %v", n, allowed)
		}
	}
}
