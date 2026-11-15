//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// isNightshiftProc reports whether pid's executable has the same base name
// as this one.
var isNightshiftProc = func(pid int) bool {
	exe, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
	if err != nil {
		return false
	}
	self, err := os.Executable()
	if err != nil {
		return false
	}
	exe = strings.TrimSuffix(exe, " (deleted)")
	self = strings.TrimSuffix(self, " (deleted)")
	return filepath.Base(exe) == filepath.Base(self)
}

// parentPID reads the ppid (field 4) from /proc/<pid>/stat; 0 on error.
var parentPID = func(pid int) int {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	s := string(b)
	i := strings.LastIndex(s, ")")
	if i < 0 {
		return 0
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 2 {
		return 0
	}
	n, err := strconv.Atoi(f[1])
	if err != nil {
		return 0
	}
	return n
}
