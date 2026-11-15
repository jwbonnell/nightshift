package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jwbonnell/nightshift/internal/home"
	"github.com/jwbonnell/nightshift/internal/runner"
)

func TestRunDetachUsageErrors(t *testing.T) {
	t.Setenv("NIGHTSHIFT_DETACHED", "")
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"run", "x", "-d", "-f"}, "nightshift: -d can't be used with -f; watch with nightshift logs -f\n"},
		{[]string{"run", "x", "-d", "--dry-run"}, "nightshift: -d can't be used with --dry-run\n"},
		{[]string{"run", "x", "-d", "--fresh"}, "nightshift: -d --fresh needs --yes (a detached run can't prompt)\n"},
	}
	for _, c := range cases {
		var out, errb bytes.Buffer
		if code := dispatch(c.args, &out, &errb, strings.NewReader("")); code != 2 {
			t.Errorf("%v: exit %d, want 2", c.args, code)
		}
		if errb.String() != c.want {
			t.Errorf("%v: stderr %q, want %q", c.args, errb.String(), c.want)
		}
	}
}

func TestRunDetachLogName(t *testing.T) {
	cases := []struct {
		next bool
		arg  string
		want string
	}{
		{false, "foo", "foo"},
		{false, "foo.md", "foo"},
		{false, "specs/ready/foo.md", "foo"},
		{false, "a b/c?.md", "c-"},
		{true, "", "next"},
	}
	for _, c := range cases {
		if got := detachLogName(c.next, c.arg); got != c.want {
			t.Errorf("detachLogName(%v,%q) = %q, want %q", c.next, c.arg, got, c.want)
		}
	}
}

func TestRunDetachChildIgnoresFlag(t *testing.T) {
	t.Setenv("NIGHTSHIFT_DETACHED", "1")
	t.Setenv("NIGHTSHIFT_HOME", t.TempDir())
	oldStart := detachStart
	detachStart = func(string, []string, []string, *os.File) (detachedChild, error) {
		t.Fatal("detachStart called by a detached child")
		return nil, nil
	}
	t.Cleanup(func() { detachStart = oldStart })
	called := false
	var got runner.Options
	oldRun := runFn
	runFn = func(opts runner.Options) (runner.Status, error) {
		called = true
		got = opts
		return runner.StatusComplete, nil
	}
	t.Cleanup(func() { runFn = oldRun })
	var out, errb bytes.Buffer
	dispatch([]string{"run", "x", "-d"}, &out, &errb, strings.NewReader(""))
	if !called {
		t.Errorf("runFn not called; stderr %q", errb.String())
	}
	if got.SpecArg != "x" || got.Next {
		t.Errorf("Options SpecArg=%q Next=%v, want x/false", got.SpecArg, got.Next)
	}
}

type fakeChild struct{ pid int }

func (f fakeChild) Pid() int            { return f.pid }
func (f fakeChild) Exited() (int, bool) { return 0, false }

func TestRunDetachSuccess(t *testing.T) {
	t.Setenv("NIGHTSHIFT_DETACHED", "")
	h := t.TempDir()
	t.Setenv("NIGHTSHIFT_HOME", h)
	oldStart, oldSettle := detachStart, detachSettle
	detachStart = func(string, []string, []string, *os.File) (detachedChild, error) {
		return fakeChild{pid: 4242}, nil
	}
	detachSettle = 0
	t.Cleanup(func() { detachStart, detachSettle = oldStart, oldSettle })

	var out, errb bytes.Buffer
	if code := dispatch([]string{"run", "foo", "-d"}, &out, &errb, strings.NewReader("")); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	logs, _ := filepath.Glob(filepath.Join(home.RunsDir(h), ".detached", "*-foo.log"))
	if len(logs) != 1 {
		t.Fatalf("log files: %v", logs)
	}
	want := fmt.Sprintf("nightshift: foo running in the background (pid 4242)\n  log:   %s\n  watch: nightshift logs foo -f\n  stop:  nightshift stop foo\n", logs[0])
	if out.String() != want {
		t.Errorf("stdout:\n%q\nwant:\n%q", out.String(), want)
	}
	b, _ := os.ReadFile(logs[0])
	if !regexp.MustCompile(`^== nightshift run foo -d \(detached\) at [^\n]+ ==\n== pid 4242 ==\n`).Match(b) {
		t.Errorf("log header: %q", b)
	}
}

func TestRunDetachEarlyExit(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a binary")
	}
	bin := buildNightshiftBinary(t)
	h := t.TempDir()
	env := append(os.Environ(), "NIGHTSHIFT_HOME="+h, "HOME="+h, "NIGHTSHIFT_DETACHED=")
	init := exec.Command(bin, "init")
	init.Env = env
	if out, err := init.CombinedOutput(); err != nil {
		t.Fatalf("init: %v: %s", err, out)
	}
	cmd := exec.Command(bin, "run", "no-such-spec", "-d")
	cmd.Env = env
	var errb bytes.Buffer
	cmd.Stderr = &errb
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("timed out")
	}
	code := cmd.ProcessState.ExitCode()
	if code == 0 {
		t.Fatalf("exit 0; stderr %q", errb.String())
	}
	if !strings.Contains(errb.String(), fmt.Sprintf("nightshift: detached run exited with code %d:", code)) {
		t.Errorf("stderr: %q", errb.String())
	}
	if !strings.Contains(errb.String(), "no such spec: no-such-spec") {
		t.Errorf("stderr lacks child's error: %q", errb.String())
	}
	logs, _ := filepath.Glob(filepath.Join(home.RunsDir(h), ".detached", "*-no-such-spec.log"))
	if len(logs) != 1 {
		t.Fatalf("log files: %v", logs)
	}
	b, _ := os.ReadFile(logs[0])
	if !strings.HasPrefix(string(b), "== nightshift run no-such-spec -d (detached) at ") {
		t.Errorf("log: %q", b)
	}
}

func TestRunDetachHintsUseSlug(t *testing.T) {
	t.Setenv("NIGHTSHIFT_DETACHED", "")
	h := t.TempDir()
	t.Setenv("NIGHTSHIFT_HOME", h)
	if err := os.MkdirAll(home.ReadyDir(h), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home.ReadyDir(h), "foo.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldStart, oldSettle := detachStart, detachSettle
	detachStart = func(string, []string, []string, *os.File) (detachedChild, error) {
		return fakeChild{pid: 4242}, nil
	}
	detachSettle = 0
	t.Cleanup(func() { detachStart, detachSettle = oldStart, oldSettle })

	var out, errb bytes.Buffer
	if code := dispatch([]string{"run", "FOO", "-d"}, &out, &errb, strings.NewReader("")); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	for _, w := range []string{"  watch: nightshift logs foo -f\n", "  stop:  nightshift stop foo\n"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("stdout lacks %q: %q", w, out.String())
		}
	}
}
