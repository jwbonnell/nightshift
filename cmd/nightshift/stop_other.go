//go:build !linux

package main

var isNightshiftProc = func(pid int) bool { return true }

var parentPID = func(pid int) int { return 0 }
