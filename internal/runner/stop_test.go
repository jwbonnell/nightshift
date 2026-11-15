package runner

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jwbonnell/nightshift/internal/home"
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
