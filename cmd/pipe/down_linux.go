package main

import (
	"net"

	"golang.org/x/sys/unix"
)

// down switches off every network interface but loopback. Only a process with
// NET_ADMIN could switch one on again, and nothing in the pod has that afterwards.
func down() error {
	all, err := net.Interfaces()
	if err != nil {
		return err
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	for _, i := range all {
		if i.Flags&net.FlagLoopback != 0 {
			continue
		}
		r, err := unix.NewIfreq(i.Name)
		if err != nil {
			return err
		}
		if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, r); err != nil {
			return err
		}
		r.SetUint16(r.Uint16() &^ unix.IFF_UP)
		if err := unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, r); err != nil {
			return err
		}
	}
	return onlyLoopback()
}
