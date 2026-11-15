package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jwbonnell/nightshift/internal/home"
	"github.com/jwbonnell/nightshift/internal/lock"
	"github.com/jwbonnell/nightshift/internal/runner"
)

// detachedChild is the started background process, seen through the start
// check.
type detachedChild interface {
	Pid() int
	Exited() (code int, done bool)
}

// Seams for tests.
var (
	detachSettle = 5 * time.Second
	detachPoll   = 100 * time.Millisecond
	detachSleep  = time.Sleep
	detachStart  = startDetached
)

type execChild struct {
	cmd  *exec.Cmd
	mu   sync.Mutex
	code int
	done bool
}

func (c *execChild) Pid() int { return c.cmd.Process.Pid }

func (c *execChild) Exited() (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.code, c.done
}

func startDetached(exe string, args, env []string, log *os.File) (detachedChild, error) {
	cmd := exec.Command(exe, args...)
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.Env = env
	cmd.SysProcAttr = detachSysProcAttr()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &execChild{cmd: cmd}
	go func() {
		err := cmd.Wait()
		c.mu.Lock()
		c.done = true
		c.code = cmd.ProcessState.ExitCode()
		if c.code < 0 && err != nil {
			c.code = 1
		}
		c.mu.Unlock()
	}()
	return c, nil
}

// detachLogName is the <name> part of the detached log file name.
func detachLogName(next bool, specArg string) string {
	if next {
		return "next"
	}
	name := filepath.Base(specArg)
	if len(name) >= 3 && strings.EqualFold(name[len(name)-3:], ".md") {
		name = name[:len(name)-3]
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return b.String()
}

// childHoldsLock reports whether any lock under locksDir names pid.
func childHoldsLock(locksDir string, pid int) bool {
	ents, err := os.ReadDir(locksDir)
	if err != nil {
		return false
	}
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".lock") {
			continue
		}
		info, _, err := lock.Read(filepath.Join(locksDir, e.Name()))
		if err == nil && info.PID == pid {
			return true
		}
	}
	return false
}

// tailLines returns the last n lines of the file at path.
func tailLines(path string, n int) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > n {
			lines = lines[1:]
		}
	}
	return lines
}

// detachRun starts `nightshift run args...` in the background (args are
// cmdRun's args, i.e. everything after `run`) and waits for the start check.
func detachRun(h string, args []string, next bool, positional []string, stdout, stderr io.Writer) int {
	if !detachSupported {
		fmt.Fprintln(stderr, "nightshift: -d isn't supported on this platform")
		return 2
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(stderr, "nightshift: %v\n", err)
		return 1
	}
	specArg := ""
	if len(positional) > 0 {
		specArg = positional[0]
	}
	name := detachLogName(next, specArg)
	runs := home.RunsDir(h)
	dir := filepath.Join(runs, ".detached")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Fprintf(stderr, "nightshift: %v\n", err)
		return 1
	}
	logPath := filepath.Join(dir, time.Now().Format("20060102-150405")+"-"+name+".log")
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fmt.Fprintf(stderr, "nightshift: %v\n", err)
		return 1
	}
	defer logf.Close()

	fmt.Fprintf(logf, "== nightshift run %s (detached) at %s ==\n",
		strings.Join(args, " "), time.Now().Format(time.RFC3339))

	childArgs := append([]string{"run"}, args...)
	env := append(os.Environ(), "NIGHTSHIFT_DETACHED=1")
	child, err := detachStart(exe, childArgs, env, logf)
	if err != nil {
		fmt.Fprintf(stderr, "nightshift: starting detached run: %v\n", err)
		return 1
	}
	pid := child.Pid()
	fmt.Fprintf(logf, "== pid %d ==\n", pid)

	locksDir := filepath.Join(runs, ".locks")
	var elapsed time.Duration
	for {
		if code, done := child.Exited(); done {
			fmt.Fprintf(stderr, "nightshift: detached run exited with code %d:\n", code)
			for _, l := range tailLines(logPath, 20) {
				fmt.Fprintln(stderr, l)
			}
			return code
		}
		if childHoldsLock(locksDir, pid) || elapsed >= detachSettle {
			break
		}
		detachSleep(detachPoll)
		elapsed += detachPoll
	}

	slug := name
	if !next {
		if s, err := runner.ResolveSlug(h, specArg); err == nil {
			slug = s
		}
	}
	watch, stop := "nightshift logs "+slug+" -f", "nightshift stop "+slug
	if next {
		watch, stop = "nightshift status -w", "nightshift stop --all"
	}
	fmt.Fprintf(stdout, "nightshift: %s running in the background (pid %d)\n", name, pid)
	fmt.Fprintf(stdout, "  log:   %s\n", logPath)
	fmt.Fprintf(stdout, "  watch: %s\n", watch)
	fmt.Fprintf(stdout, "  stop:  %s\n", stop)
	return 0
}
