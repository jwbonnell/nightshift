//go:build linux

package main

import "syscall"

const detachSupported = true

// detachSysProcAttr puts the child in its own session so closing the
// terminal doesn't SIGHUP it.
func detachSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
