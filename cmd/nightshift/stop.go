package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"

	"github.com/jwbonnell/nightshift/internal/home"
	"github.com/jwbonnell/nightshift/internal/runner"
)

// Seams for tests.
var (
	signalFn      = func(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) }
	stopSleep     = time.Sleep
	stopPoll      = 250 * time.Millisecond
	forceKillWait = 10 * time.Second
)

const stopUsage = "usage: nightshift stop <slug>... [--after-iter] [--timeout DUR] [--force] | --all"

// stopTarget is one confirmed live nightshift process to stop.
type stopTarget struct {
	name      string // slug, or "" for a scheduler
	pid       int
	nonce     string
	marker    string
	signal    bool // we send the SIGTERM; false for scheduler-forwarded children
	noWait    bool // --after-iter: don't wait
	already   bool // a stop was already in progress
	forwarded bool
	forced    bool // went through the --force path
	forceFail bool // a force signal failed
}

func (t *stopTarget) scheduler() bool { return t.name == "" }

func cmdStop(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	fs.SetOutput(stderr)
	all := fs.Bool("all", false, "stop every run and every scheduler")
	afterIter := fs.Bool("after-iter", false, "let the current iteration finish, then stop")
	timeout := fs.Duration("timeout", 3*time.Minute, "how long to wait for a run to stop")
	force := fs.Bool("force", false, "force quit a run that doesn't stop in time")

	var slugs []string
	rest := args
	for len(rest) > 0 {
		if err := fs.Parse(rest); err != nil {
			fmt.Fprintln(stderr, stopUsage)
			return 2
		}
		rest = fs.Args()
		if len(rest) > 0 {
			slugs = append(slugs, rest[0])
			rest = rest[1:]
		}
	}
	switch {
	case *all && len(slugs) > 0:
		fmt.Fprintln(stderr, "nightshift: stop --all takes no slugs")
		return 2
	case *all && *afterIter:
		fmt.Fprintln(stderr, "nightshift: stop --all can't be used with --after-iter")
		return 2
	case !*all && len(slugs) == 0:
		fmt.Fprintln(stderr, stopUsage)
		return 2
	}
	h, ok := resolveHome(stderr)
	if !ok {
		return 1
	}
	stateRoot := home.RunsDir(h)

	failed := false
	var targets []*stopTarget
	if *all {
		scheds := runner.RunningSchedulers(stateRoot)
		specs := runner.RunningSpecs(stateRoot)
		if len(scheds) == 0 && len(specs) == 0 {
			fmt.Fprintln(stdout, "nothing is running")
			return 0
		}
		schedPIDs := map[int]bool{}
		for _, s := range scheds {
			if s.Label != "next" || !isNightshiftProc(s.PID) {
				fmt.Fprintf(stderr, "nightshift: scheduler: pid %d doesn't look like nightshift; not signalling it\n", s.PID)
				failed = true
				continue
			}
			schedPIDs[s.PID] = true
			targets = append(targets, &stopTarget{pid: s.PID, nonce: s.Nonce,
				marker: runner.SchedulerStopPath(stateRoot, s.PID), signal: true})
		}
		for slug, info := range specs {
			if info.Label != slug {
				fmt.Fprintf(stderr, "nightshift: %s: lock label %q doesn't match; not signalling it\n", slug, info.Label)
				failed = true
				continue
			}
			if !isNightshiftProc(info.PID) {
				fmt.Fprintf(stderr, "nightshift: %s: pid %d doesn't look like nightshift; not signalling it\n", slug, info.PID)
				failed = true
				continue
			}
			t := &stopTarget{name: slug, pid: info.PID, nonce: info.Nonce,
				marker: runner.StopRequestPath(stateRoot, slug), signal: true}
			if schedPIDs[parentPID(info.PID)] {
				t.signal, t.forwarded = false, true
			}
			targets = append(targets, t)
		}
		sortTargets(targets)
	} else {
		specs := runner.RunningSpecs(stateRoot)
		for _, slug := range slugs {
			info, running := specs[slug]
			if !running || info.Label != slug {
				fmt.Fprintf(stderr, "nightshift: %s is not running\n", slug)
				failed = true
				continue
			}
			if !isNightshiftProc(info.PID) {
				fmt.Fprintf(stderr, "nightshift: %s: pid %d doesn't look like nightshift; not signalling it\n", slug, info.PID)
				failed = true
				continue
			}
			targets = append(targets, &stopTarget{name: slug, pid: info.PID, nonce: info.Nonce,
				marker: runner.StopRequestPath(stateRoot, slug), signal: true})
		}
	}

	// Request the stop.
	for _, t := range targets {
		if !t.signal {
			continue
		}
		prev := runner.ReadStopMarker(t.marker)
		if prev == "now" {
			t.already = true
			fmt.Fprintf(stdout, "nightshift: %s is already stopping (pid %d); waiting\n", t.label(), t.pid)
			continue
		}
		if *afterIter && !t.scheduler() {
			if sum, ok := runner.ReadRunSummary(stateRoot, t.name); !ok || sum.WaitingUntil == "" {
				if err := runner.WriteStopMarker(t.marker, "after-iter"); err != nil {
					fmt.Fprintf(stderr, "nightshift: %s: %v\n", t.name, err)
					failed = true
					t.signal = false
					t.noWait = true
					continue
				}
				fmt.Fprintf(stdout, "nightshift: %s will stop after its current iteration (watch: nightshift logs %s -f)\n", t.name, t.name)
				t.signal = false
				t.noWait = true
				continue
			}
		}
		if err := runner.WriteStopMarker(t.marker, "now"); err != nil {
			fmt.Fprintf(stderr, "nightshift: %s: %v\n", t.label(), err)
			failed = true
			t.signal = false
			t.noWait = true
			continue
		}
		if err := signalFn(t.pid, syscall.SIGTERM); err != nil {
			fmt.Fprintf(stderr, "nightshift: %s: signal pid %d: %v\n", t.label(), t.pid, err)
			failed = true
			t.noWait = true
			if prev == "" {
				_ = os.Remove(t.marker)
			} else {
				_ = runner.WriteStopMarker(t.marker, prev)
			}
		}
	}

	// Shared wait.
	var elapsed time.Duration
	anyHeld := func(skipFn func(*stopTarget) bool) bool {
		for _, t := range targets {
			if skipFn(t) {
				continue
			}
			if stopHeld(stateRoot, t) {
				return true
			}
		}
		return false
	}
	noWaitSkip := func(t *stopTarget) bool { return t.noWait }
	forceNow := *force
	for _, t := range targets {
		if !t.already {
			forceNow = false
			break
		}
	}
	if !forceNow {
		for anyHeld(noWaitSkip) && elapsed < *timeout {
			stopSleep(stopPoll)
			elapsed += stopPoll
		}
	}

	// Force.
	if *force && anyHeld(noWaitSkip) {
		var forced []*stopTarget
		for _, t := range targets {
			if !t.noWait && stopHeld(stateRoot, t) {
				t.forced = true
				forced = append(forced, t)
				if err := signalFn(t.pid, syscall.SIGTERM); err != nil {
					fmt.Fprintf(stderr, "nightshift: %s: signal pid %d: %v\n", t.label(), t.pid, err)
					failed = true
					t.forceFail = true
				}
			}
		}
		forcedHeld := func() bool {
			for _, t := range forced {
				if !t.forceFail && stopHeld(stateRoot, t) {
					return true
				}
			}
			return false
		}
		var waited time.Duration
		for forcedHeld() && waited < forceKillWait {
			stopSleep(stopPoll)
			waited += stopPoll
		}
		killed := false
		for _, t := range forced {
			if t.forceFail || !stopHeld(stateRoot, t) {
				continue
			}
			if err := signalFn(t.pid, syscall.SIGKILL); err != nil {
				fmt.Fprintf(stderr, "nightshift: %s: signal pid %d: %v\n", t.label(), t.pid, err)
				failed = true
				t.forceFail = true
				continue
			}
			killed = true
		}
		if killed {
			waited = 0
			for forcedHeld() && waited < forceKillWait {
				stopSleep(stopPoll)
				waited += stopPoll
			}
		}
		for _, t := range forced {
			switch {
			case t.forceFail:
			case stopHeld(stateRoot, t):
				fmt.Fprintf(stderr, "nightshift: %s (pid %d) is still running after SIGKILL\n", t.label(), t.pid)
				failed = true
			default:
				fmt.Fprintf(stdout, "nightshift: forced %s to quit; its state may be a step behind, and any leftover sandbox is removed on the next run\n", t.label())
			}
		}
	}

	// Report.
	for _, t := range targets {
		if t.noWait || t.forced {
			continue
		}
		switch {
		case stopHeld(stateRoot, t):
			hint := "; re-run with --force to force quit"
			if *force {
				hint = ""
			}
			fmt.Fprintf(stderr, "nightshift: %s (pid %d) is still stopping after %s%s\n", t.label(), t.pid, *timeout, hint)
			failed = true
		case t.scheduler():
			fmt.Fprintf(stdout, "stopped scheduler (pid %d)\n", t.pid)
		default:
			n := 0
			if sum, ok := runner.ReadRunSummary(stateRoot, t.name); ok {
				n = sum.Iterations
			}
			fmt.Fprintf(stdout, "stopped %s (interrupted after iteration %d); resume with: nightshift run %s\n", t.name, n, t.name)
		}
	}
	if failed {
		return 1
	}
	return 0
}

func (t *stopTarget) label() string {
	if t.scheduler() {
		return fmt.Sprintf("scheduler (pid %d)", t.pid)
	}
	return t.name
}

func sortTargets(ts []*stopTarget) {
	for i := 1; i < len(ts); i++ {
		for j := i; j > 0 && lessTarget(ts[j], ts[j-1]); j-- {
			ts[j], ts[j-1] = ts[j-1], ts[j]
		}
	}
}

func lessTarget(a, b *stopTarget) bool {
	if a.scheduler() != b.scheduler() {
		return a.scheduler()
	}
	if a.scheduler() {
		return a.pid < b.pid
	}
	return a.name < b.name
}

// stopHeld reports whether the target's original holder still holds its lock.
func stopHeld(stateRoot string, t *stopTarget) bool {
	if t.scheduler() {
		for _, s := range runner.RunningSchedulers(stateRoot) {
			if s.PID == t.pid && s.Nonce == t.nonce {
				return true
			}
		}
		return false
	}
	info, ok := runner.RunningSpecs(stateRoot)[t.name]
	return ok && info.PID == t.pid && info.Nonce == t.nonce
}
