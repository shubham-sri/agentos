//go:build !linux

package main

import "errors"

func guest([]string) error { return errors.New("only for micro-VMs") }
