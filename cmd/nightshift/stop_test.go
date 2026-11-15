package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jwbonnell/nightshift/internal/home"
)

type sigRec struct {
	pid int
	sig syscall.Signal
}

type stopEnv struct {
	t     *testing.T
	root  string
	sigs  []sigRec
	onSig func(pid int, sig syscall.Signal)
}

func newStopEnv(t *testing.T) *stopEnv {
	t.Helper()
	h := t.TempDir()
	t.Setenv("NIGHTSHIFT_HOME", h)
	e := &stopEnv{t: t, root: home.RunsDir(h)}
	os.MkdirAll(filepath.Join(e.root, ".locks"), 0o755)
	oldSig, oldNS, oldPP, oldSl := signalFn, isNightshiftProc, parentPID, stopSleep
	signalFn = func(pid int, sig syscall.Signal) error {
		e.sigs = append(e.sigs, sigRec{pid, sig})
		if e.onSig != nil {
			e.onSig(pid, sig)
		}
		return nil
	}
	isNightshiftProc = func(int) bool { return true }
	parentPID = func(int) int { return 0 }
	stopSleep = func(time.Duration) {}
	t.Cleanup(func() { signalFn, isNightshiftProc, parentPID, stopSleep = oldSig, oldNS, oldPP, oldSl })
	return e
}

// livePID starts a sleeper the test owns (never signalled) and returns its pid.
func livePID(t *testing.T) int {
	t.Helper()
	c := exec.Command("sleep", "60")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Process.Kill(); c.Wait() })
	return c.Process.Pid
}

func (e *stopEnv) lockPath(name string) string {
	return filepath.Join(e.root, ".locks", name+".lock")
}

func (e *stopEnv) hold(name string, pid int, label string) {
	body := fmt.Sprintf("%d\n%s\n%s\n0\nnonce-%s\n", pid, label, time.Now().Format(time.RFC3339Nano), name)
	if err := os.WriteFile(e.lockPath(name), []byte(body), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *stopEnv) release(name string) { os.Remove(e.lockPath(name)) }

func (e *stopEnv) runJSON(slug, body string) {
	os.MkdirAll(filepath.Join(e.root, slug), 0o755)
	os.WriteFile(filepath.Join(e.root, slug, "run.json"), []byte(body), 0o644)
}

func (e *stopEnv) marker(slug string) string {
	b, _ := os.ReadFile(filepath.Join(e.root, slug, "stop-request"))
	return strings.TrimSpace(string(b))
}

func runStop(args ...string) (int, string, string) {
	var o, er bytes.Buffer
	code := dispatch(append([]string{"stop"}, args...), &o, &er, strings.NewReader(""))
	return code, o.String(), er.String()
}

func TestStopSignalsOnceAndWaits(t *testing.T) {
	e := newStopEnv(t)
	pid := livePID(t)
	e.hold("spec-foo", pid, "foo")
	e.runJSON("foo", `{"status":"interrupted","iterations":3}`)
	e.onSig = func(int, syscall.Signal) { e.release("spec-foo") }
	code, out, errs := runStop("foo")
	if code != 0 {
		t.Fatalf("code %d stderr %s", code, errs)
	}
	if len(e.sigs) != 1 || e.sigs[0] != (sigRec{pid, syscall.SIGTERM}) {
		t.Fatalf("sigs = %v", e.sigs)
	}
	if e.marker("foo") != "now" {
		t.Fatalf("marker = %q", e.marker("foo"))
	}
	want := "stopped foo (interrupted after iteration 3); resume with: nightshift run foo\n"
	if out != want {
		t.Fatalf("out = %q", out)
	}
}

func TestStopAlreadyStopping(t *testing.T) {
	e := newStopEnv(t)
	pid := livePID(t)
	e.hold("spec-foo", pid, "foo")
	e.runJSON("foo", `{"iterations":1}`)
	os.WriteFile(filepath.Join(e.root, "foo", "stop-request"), []byte("now\n"), 0o644)
	n := 0
	stopSleep = func(time.Duration) {
		if n++; n == 2 {
			e.release("spec-foo")
		}
	}
	code, out, _ := runStop("foo")
	if code != 0 || len(e.sigs) != 0 {
		t.Fatalf("code %d sigs %v", code, e.sigs)
	}
	if !strings.HasPrefix(out, fmt.Sprintf("nightshift: foo is already stopping (pid %d); waiting\n", pid)) {
		t.Fatalf("out = %q", out)
	}
}

func TestStopAfterIter(t *testing.T) {
	e := newStopEnv(t)
	pid := livePID(t)
	e.hold("spec-foo", pid, "foo")
	e.runJSON("foo", `{"iterations":1}`)
	code, out, _ := runStop("foo", "--after-iter")
	want := "nightshift: foo will stop after its current iteration (watch: nightshift logs foo -f)\n"
	if code != 0 || out != want || len(e.sigs) != 0 || e.marker("foo") != "after-iter" {
		t.Fatalf("code %d out %q sigs %v marker %q", code, out, e.sigs, e.marker("foo"))
	}

	// Waiting on a usage limit: falls through to SIGTERM.
	e2 := newStopEnv(t)
	pid2 := livePID(t)
	e2.hold("spec-bar", pid2, "bar")
	e2.runJSON("bar", `{"iterations":2,"waiting_until":"2030-01-01T00:00:00Z"}`)
	e2.onSig = func(int, syscall.Signal) { e2.release("spec-bar") }
	code, _, errs := runStop("bar", "--after-iter")
	if code != 0 || len(e2.sigs) != 1 || e2.marker("bar") != "now" {
		t.Fatalf("code %d sigs %v marker %q err %s", code, e2.sigs, e2.marker("bar"), errs)
	}
}

func TestStopNotRunning(t *testing.T) {
	e := newStopEnv(t)
	code, _, errs := runStop("ghost")
	if code != 1 || errs != "nightshift: ghost is not running\n" || len(e.sigs) != 0 {
		t.Fatalf("code %d err %q", code, errs)
	}
}

func TestStopNotNightshift(t *testing.T) {
	e := newStopEnv(t)
	pid := livePID(t)
	e.hold("spec-foo", pid, "foo")
	isNightshiftProc = func(int) bool { return false }
	code, _, errs := runStop("foo")
	want := fmt.Sprintf("nightshift: foo: pid %d doesn't look like nightshift; not signalling it\n", pid)
	if code != 1 || errs != want || len(e.sigs) != 0 {
		t.Fatalf("code %d err %q sigs %v", code, errs, e.sigs)
	}
}

func TestStopTimeoutAndForce(t *testing.T) {
	e := newStopEnv(t)
	pid := livePID(t)
	e.hold("spec-foo", pid, "foo")
	e.runJSON("foo", `{"iterations":1}`)
	code, _, errs := runStop("foo", "--timeout", "1s")
	want := fmt.Sprintf("nightshift: foo (pid %d) is still stopping after 1s; re-run with --force to force quit\n", pid)
	if code != 1 || errs != want || len(e.sigs) != 1 {
		t.Fatalf("code %d err %q sigs %v", code, errs, e.sigs)
	}

	e = newStopEnv(t)
	pid = livePID(t)
	e.hold("spec-foo", pid, "foo")
	e.runJSON("foo", `{"iterations":1}`)
	e.onSig = func(_ int, sig syscall.Signal) {
		if sig == syscall.SIGKILL {
			e.release("spec-foo")
		}
	}
	code, out, errs := runStop("foo", "--timeout", "1s", "--force")
	wantSigs := []sigRec{{pid, syscall.SIGTERM}, {pid, syscall.SIGTERM}, {pid, syscall.SIGKILL}}
	if fmt.Sprint(e.sigs) != fmt.Sprint(wantSigs) {
		t.Fatalf("sigs = %v", e.sigs)
	}
	wantOut := "nightshift: forced foo to quit; its state may be a step behind, and any leftover sandbox is removed on the next run\n"
	if code != 0 || out != wantOut || errs != "" {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}

	// Lock never released: still running after SIGKILL.
	e = newStopEnv(t)
	pid = livePID(t)
	e.hold("spec-foo", pid, "foo")
	e.runJSON("foo", `{"iterations":1}`)
	code, out, errs = runStop("foo", "--timeout", "1s", "--force")
	wantErr := fmt.Sprintf("nightshift: foo (pid %d) is still running after SIGKILL\n", pid)
	if code != 1 || errs != wantErr || strings.Contains(errs, "re-run with --force") || strings.Contains(out, "stopped foo") {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
}

func TestStopForceSignalError(t *testing.T) {
	e := newStopEnv(t)
	pid := livePID(t)
	e.hold("spec-foo", pid, "foo")
	e.runJSON("foo", `{"iterations":1}`)
	signalFn = func(p int, sig syscall.Signal) error {
		if sig == syscall.SIGKILL {
			return fmt.Errorf("boom")
		}
		return nil
	}
	code, out, errs := runStop("foo", "--timeout", "1s", "--force")
	want := fmt.Sprintf("nightshift: foo: signal pid %d: boom\n", pid)
	if code != 1 || errs != want || strings.Contains(out, "forced foo") {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
}

func TestStopAllChecksLabel(t *testing.T) {
	e := newStopEnv(t)
	e.hold("spec-foo", livePID(t), "bar")
	code, _, errs := runStop("--all")
	want := "nightshift: foo: lock label \"bar\" doesn't match; not signalling it\n"
	if code != 1 || errs != want || len(e.sigs) != 0 {
		t.Fatalf("code %d err %q sigs %v", code, errs, e.sigs)
	}
}

func TestStopSignalFailureRestoresMarker(t *testing.T) {
	e := newStopEnv(t)
	signalFn = func(int, syscall.Signal) error { return fmt.Errorf("nope") }
	e.hold("spec-foo", livePID(t), "foo")
	e.runJSON("foo", `{"iterations":1}`)
	if code, _, _ := runStop("foo"); code != 1 || e.marker("foo") != "" {
		t.Fatalf("code %d marker %q", code, e.marker("foo"))
	}
	mp := filepath.Join(e.root, "foo", "stop-request")
	if _, err := os.Lstat(mp); err == nil {
		t.Fatal("marker should be removed")
	}
	os.WriteFile(mp, []byte("after-iter\n"), 0o644)
	if code, _, _ := runStop("foo"); code != 1 || e.marker("foo") != "after-iter" {
		t.Fatalf("code %d marker %q", code, e.marker("foo"))
	}
}

func TestStopKidAfterStopAll(t *testing.T) {
	e := newStopEnv(t)
	sched, kid := livePID(t), livePID(t)
	e.hold("next-"+fmt.Sprint(sched), sched, "next")
	e.hold("spec-kid", kid, "kid")
	e.runJSON("kid", `{"iterations":1}`)
	parentPID = func(pid int) int {
		if pid == kid {
			return sched
		}
		return 0
	}
	e.onSig = func(pid int, _ syscall.Signal) {
		if pid == sched {
			e.release("next-" + fmt.Sprint(sched))
			os.WriteFile(filepath.Join(e.root, "kid", "stop-request"), []byte("now\n"), 0o600)
		}
	}
	runStop("--all", "--timeout", "1s") // kid lingers; times out
	stopSleep = func(time.Duration) { e.release("spec-kid") }
	code, out, errs := runStop("kid")
	for _, s := range e.sigs {
		if s.pid == kid {
			t.Fatalf("kid was signalled: %v", e.sigs)
		}
	}
	if code != 0 || !strings.Contains(out, fmt.Sprintf("nightshift: kid is already stopping (pid %d); waiting\n", kid)) {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
}

func TestStopAllNoDoubleSignal(t *testing.T) {
	e := newStopEnv(t)
	sched, child, indep := livePID(t), livePID(t), livePID(t)
	e.hold("next-"+fmt.Sprint(sched), sched, "next")
	e.hold("spec-kid", child, "kid")
	e.hold("spec-solo", indep, "solo")
	e.runJSON("kid", `{"iterations":1}`)
	e.runJSON("solo", `{"iterations":2}`)
	parentPID = func(pid int) int {
		if pid == child {
			return sched
		}
		return 0
	}
	e.onSig = func(pid int, _ syscall.Signal) {
		switch pid {
		case sched:
			e.release("next-" + fmt.Sprint(sched))
			e.release("spec-kid") // the scheduler's forwarding
		case indep:
			e.release("spec-solo")
		}
	}
	code, out, errs := runStop("--all")
	if code != 0 {
		t.Fatalf("code %d err %s", code, errs)
	}
	got := map[int]int{}
	for _, s := range e.sigs {
		got[s.pid]++
	}
	if len(e.sigs) != 2 || got[sched] != 1 || got[indep] != 1 || got[child] != 0 {
		t.Fatalf("sigs = %v", e.sigs)
	}
	for _, w := range []string{
		fmt.Sprintf("stopped scheduler (pid %d)\n", sched),
		"stopped kid (interrupted after iteration 1); resume with: nightshift run kid\n",
		"stopped solo (interrupted after iteration 2); resume with: nightshift run solo\n",
	} {
		if !strings.Contains(out, w) {
			t.Fatalf("missing %q in %q", w, out)
		}
	}
}

func TestStopAllNothing(t *testing.T) {
	newStopEnv(t)
	code, out, _ := runStop("--all")
	if code != 0 || out != "nothing is running\n" {
		t.Fatalf("code %d out %q", code, out)
	}
}

func TestStopUsageErrors(t *testing.T) {
	newStopEnv(t)
	for _, args := range [][]string{{}, {"--all", "foo"}, {"--all", "--after-iter"}} {
		if code, _, errs := runStop(args...); code != 2 || errs == "" {
			t.Fatalf("%v: code %d err %q", args, code, errs)
		}
	}
}

// A pending `now` stop must never be downgraded to after-iter, or a later
// plain stop would send a second (force-quit) SIGTERM.
func TestStopAfterIterKeepsNowMarker(t *testing.T) {
	e := newStopEnv(t)
	pid := livePID(t)
	e.hold("spec-foo", pid, "foo")
	e.runJSON("foo", `{"iterations":1}`)
	os.WriteFile(filepath.Join(e.root, "foo", "stop-request"), []byte("now\n"), 0o644)
	n := 0
	stopSleep = func(time.Duration) {
		if n++; n == 2 {
			e.release("spec-foo")
		}
	}
	code, out, _ := runStop("foo", "--after-iter")
	if code != 0 || len(e.sigs) != 0 || strings.TrimSpace(e.marker("foo")) != "now" {
		t.Fatalf("code %d sigs %v marker %q", code, e.sigs, e.marker("foo"))
	}
	if !strings.Contains(out, "is already stopping") {
		t.Fatalf("out = %q", out)
	}
}
