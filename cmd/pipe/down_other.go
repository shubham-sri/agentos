//go:build !linux

package main

import "errors"

func down() error { return errors.New("only for Linux containers") }
