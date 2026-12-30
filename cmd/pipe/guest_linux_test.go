package main

import "testing"

func TestIsGuest(t *testing.T) {
	const vm, own = "reboot=k rootfstype=virtiofs init=/init.krun tsi_hijack --", "BOOT_IMAGE=/vmlinuz root=UUID=1"
	for _, c := range []struct {
		cmdline, mounts string
		want            bool
	}{
		{vm, "/dev/root / virtiofs rw 0 0\nproc /proc proc rw 0 0\n", true},
		{own, "overlay / overlay rw 0 0\n", false},
		{own, "share / virtiofs rw 0 0\n", false}, // storage on a shared folder
		{vm, "overlay / overlay rw 0 0\n", false}, // a container inside a micro-VM
		{vm, "", false},
	} {
		if got := isGuest(c.cmdline, c.mounts); got != c.want {
			t.Errorf("%q %q: %v", c.cmdline, c.mounts, got)
		}
	}
}
