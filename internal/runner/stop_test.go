package runner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jwbonnell/nightshift/internal/home"
	"github.com/jwbonnell/nightshift/internal/lock"
)

func stopOpts(homeDir string, sb *stubSandbox) Options {
	return Options{
		SpecArg: "demo", Home: homeDir, StateRoot: home.RunsDir(homeDir), Sandbox: sb,
		Stdout: io.Discard, Stderr: io.Discard, Stdin: strings.NewReader(""), Notifier: noopNotifierForTest{},
	}
}

func writeStopMarker(t *testing.T, stateRoot, content string) {
	t.Helper()
	p := stopRequestPath(stateRoot, "demo")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readRunnerLog(t *testing.T, stateRoot string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(stateRoot, "demo", "runner.log"))
	if err != nil {
		t.Fatalf("read runner.log: %v", err)
	}
	return string(b)
}

func TestStopRequestBeforeIteration(t *testing.T) {
	repo := newSourceRepo(t)
	homeDir := t.TempDir()
	writeReadySpec(t, homeDir, "demo", "", repo)
	stateRoot := home.RunsDir(homeDir)

	sb := newStubSandbox()
	sb.agent = func(ctx context.Context, iter int, dir string) error {
		if iter == 2 { // iteration 1 is the planning pass
			commitFile(t, dir, "work.go", "package main\n", "work")
			writeStopMarker(t, stateRoot, "after-iter")
		}
		return nil
	}
	sb.verify = alwaysGreenVerify

	status, err := Run(stopOpts(homeDir, sb))
	if status != StatusInterrupted || err != nil {
		t.Fatalf("status=%v err=%v, want interrupted/nil", status, err)
	}
	if sb.agentN != 2 {
		t.Fatalf("agentN = %d, want 2 (iteration 3 must not start)", sb.agentN)
	}
	if !strings.Contains(readRunnerLog(t, stateRoot), "stop requested — stopping before iteration 3") {
		t.Fatalf("runner.log missing the stop line:\n%s", readRunnerLog(t, stateRoot))
	}
	if _, err := os.Lstat(stopRequestPath(stateRoot, "demo")); err == nil {
		t.Fatalf("marker still exists after the run")
	}
	st := loadPriorState(stopOpts(homeDir, sb), "demo")
	if st == nil || st.Commits < 1 {
		t.Fatalf("state = %+v, want the committed iteration saved", st)
	}
}

func TestStopRequestSkipsReviewRound(t *testing.T) {
	repo := newSourceRepo(t)
	sb := newStubSandbox()
	var markerDir string
	sb.agent = func(ctx context.Context, iter int, dir string) error {
		if iter == 2 {
			commitFile(t, dir, "work.go", "package main\n", "work")
			touchComplete(t, dir)
			writeStopMarker(t, markerDir, "after-iter")
		}
		return nil
	}
	sb.verify = alwaysGreenVerify
	rv := &seqReviewer{texts: []string{"VERDICT: approve\nSUMMARY: ok.\n"}}
	r := newTestRun(t, repo, "review: true\nreview_rounds: 1\n", Options{Stdout: &bytes.Buffer{}, Reviewer: rv}, sb)
	markerDir = r.opts.StateRoot

	if status := r.loop(); status != StatusInterrupted {
		t.Fatalf("status = %v, want interrupted", status)
	}
	if len(rv.prompts) != 0 {
		t.Fatalf("reviewer ran %d times, want 0", len(rv.prompts))
	}
	if !strings.Contains(readRunnerLog(t, r.opts.StateRoot), "stop requested — stopping before review round 1") {
		t.Fatalf("runner.log missing the stop line:\n%s", readRunnerLog(t, r.opts.StateRoot))
	}
}

func TestStopRequestAfterPlanning(t *testing.T) {
	repo := newSourceRepo(t)
	homeDir := t.TempDir()
	writeReadySpec(t, homeDir, "demo", "", repo)
	stateRoot := home.RunsDir(homeDir)

	sb := newStubSandbox()
	sb.agent = func(ctx context.Context, iter int, dir string) error {
		writeStopMarker(t, stateRoot, "after-iter")
		return nil
	}
	sb.verify = alwaysGreenVerify

	opts := stopOpts(homeDir, sb)
	status, err := Run(opts)
	if status != StatusInterrupted || err != nil {
		t.Fatalf("status=%v err=%v, want interrupted/nil", status, err)
	}
	if sb.agentN != 1 {
		t.Fatalf("agentN = %d, want 1", sb.agentN)
	}
	if st := loadPriorState(opts, "demo"); st == nil || !st.Planned {
		t.Fatalf("state = %+v, want planned", st)
	}
	if !strings.Contains(readRunnerLog(t, stateRoot), "stop requested — stopping after planning") {
		t.Fatalf("runner.log missing the stop line:\n%s", readRunnerLog(t, stateRoot))
	}
}

func TestStaleStopRequestCleared(t *testing.T) {
	repo := newSourceRepo(t)
	homeDir := t.TempDir()
	writeReadySpec(t, homeDir, "demo", "", repo)
	stateRoot := home.RunsDir(homeDir)
	writeStopMarker(t, stateRoot, "now")

	sb := newStubSandbox()
	sb.agent = completingAgent(t)
	sb.verify = alwaysGreenVerify
	status, err := Run(stopOpts(homeDir, sb))
	if status != StatusComplete || err != nil {
		t.Fatalf("status=%v err=%v, want complete/nil", status, err)
	}
	if _, err := os.Lstat(stopRequestPath(stateRoot, "demo")); err == nil {
		t.Fatalf("stale marker survived")
	}
}

func TestSchedulerHoldsLock(t *testing.T) {
	repo := newSourceRepo(t)
	homeDir := t.TempDir()
	writeReadySpec(t, homeDir, "a", "created: 2026-01-01T00:00:00Z\n", repo)
	stateRoot := home.RunsDir(homeDir)
	path := schedulerLockPath(stateRoot, os.Getpid())

	var calls []string
	var mu sync.Mutex
	inner := fakeSchedulerSpawner(t, stateRoot, nil, &calls, &mu)
	var held lock.Info
	var ok bool
	spawn := func(ctx context.Context, args []string, o, e *linePrefixWriter) (Waiter, error) {
		held, ok = lock.Probe(path)
		return inner(ctx, args, o, e)
	}
	_, err := Run(Options{
		Next: true, Home: homeDir, StateRoot: stateRoot,
		Stdout: io.Discard, Stderr: io.Discard, Stdin: strings.NewReader(""), Spawn: spawn,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ok || held.Label != "next" || held.PID != os.Getpid() {
		t.Fatalf("lock during run: ok=%v info=%+v", ok, held)
	}
	if _, err := os.Lstat(path); err == nil {
		t.Fatal("scheduler lock still present after return")
	}
}

func TestRunningSpecsAndSchedulers(t *testing.T) {
	stateRoot := t.TempDir()
	if got := RunningSpecs(stateRoot); len(got) != 0 {
		t.Fatalf("empty root: %v", got)
	}
	if _, err := os.Lstat(filepath.Join(stateRoot, ".locks")); err == nil {
		t.Fatal("read-only helpers created .locks")
	}
	a, err := lock.TryAcquire(specLockPath(stateRoot, "alpha"), "alpha")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Release()
	b, err := lock.TryAcquire(specLockPath(stateRoot, "beta"), "beta")
	if err != nil {
		t.Fatal(err)
	}
	b.Release()
	s, err := lock.TryAcquire(schedulerLockPath(stateRoot, os.Getpid()), "next")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Release()
	// stale: a reaped child's pid
	c := exec.Command("true")
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	stale := fmt.Sprintf("%d\ngamma\n%s\n0\nabc\n", c.Process.Pid, time.Now().Format(time.RFC3339Nano))
	if err := os.WriteFile(specLockPath(stateRoot, "gamma"), []byte(stale), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(schedulerLockPath(stateRoot, c.Process.Pid), []byte(stale), 0o644); err != nil {
		t.Fatal(err)
	}

	specs := RunningSpecs(stateRoot)
	if len(specs) != 1 || specs["alpha"].PID != os.Getpid() {
		t.Fatalf("specs = %v", specs)
	}
	sch := RunningSchedulers(stateRoot)
	if len(sch) != 1 || sch[0].PID != os.Getpid() || sch[0].Label != "next" {
		t.Fatalf("schedulers = %v", sch)
	}
}
