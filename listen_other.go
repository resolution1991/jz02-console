//go:build !linux

package main

import "syscall"

func listenControl(_, _ string, _ syscall.RawConn) error { return nil }
