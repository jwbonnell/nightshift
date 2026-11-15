//go:build !linux

package main

import "syscall"

const detachSupported = false

func detachSysProcAttr() *syscall.SysProcAttr { return nil }
