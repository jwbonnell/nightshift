package runner

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jwbonnell/nightshift/internal/agent"
)

var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// transientDelays are the backoff waits between transient-error retries
// within a single iteration (spec Task 4): 1m, 5m, 15m.
var transientDelays = [3]time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}

// validSHA reports an error if s does not look like a full commit id.
func validSHA(what, s string) error {
	if !fullSHA.MatchString(s) {
		return fmt.Errorf("%s returned %q, which is not a commit id — refusing to record it", what, s)
	}
	return nil
}

// fail records err as the run's failure and returns StatusError.
func (r *run) fail(err error) Status {
	r.err = err
	r.logf("error: %v", err)
	return StatusError
}

// stopRequested reports whether `nightshift stop` left a marker for this
// spec. It is consulted only at iteration boundaries, never mid-iteration.
func (r *run) stopRequested() bool {
	_, err := os.Lstat(stopRequestPath(r.opts.StateRoot, r.spec.Slug))
	return err == nil
}

func (r *run) logStopRequest(msg string) {
	r.logf("%s", msg)
	r.appendProgress(msg)
}

// appendProgress appends one dated line to PROGRESS.md, stamped with the
// live wall clock at write time (D11.9) rather than the run's frozen
// start time.
func (r *run) appendProgress(line string) {
	r.scaffoldAppend(r.progressPath(), fmt.Sprintf("\n- %s %s\n", r.opts.clockFn()().Format("2006-01-02 15:04"), line))
}

// readFile returns path's contents, or "" on any error.
func readFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

// tailLines keeps the last n lines of s (after trimming any trailing
// newlines), always ending in exactly one newline.
func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n") + "\n"
}

// parseUntil parses "HH:MM" (24h, local to ref) into the next occurrence
// of that time at or after ref. An empty or unparsable string yields the
// zero time.
func parseUntil(hhmm string, ref time.Time) time.Time {
	hhmm = strings.TrimSpace(hhmm)
	if hhmm == "" {
		return time.Time{}
	}
	t, err := time.ParseInLocation("15:04", hhmm, ref.Location())
	if err != nil {
		return time.Time{}
	}
	d := time.Date(ref.Year(), ref.Month(), ref.Day(), t.Hour(), t.Minute(), 0, 0, ref.Location())
	if !d.After(ref) {
		d = d.Add(24 * time.Hour)
	}
	return d
}

// iterCtx bounds one iteration's agent or verify step: the spec's
// iter_timeout, clamped to whatever remains of the --until window.
func (r *run) iterCtx(deadline time.Time, clock func() time.Time) (context.Context, context.CancelFunc) {
	d := r.spec.IterTimeout
	if !deadline.IsZero() {
		if remaining := deadline.Sub(clock()); remaining < d {
			d = remaining
		}
	}
	if d <= 0 {
		d = time.Millisecond
	}
	// D8: derive from Options.Ctx so a signal-driven cancellation cuts the
	// current agent or verify call short immediately, not just at the
	// next checkpoint.
	base := r.opts.Ctx
	if base == nil {
		base = context.Background()
	}
	return context.WithTimeout(base, d)
}

// sleep waits for d via Options.Sleep if injected, else a real timer. See
// sleepFor (limit.go).
func (r *run) sleep(d time.Duration) error {
	return sleepFor(r.opts, d)
}

func (r *run) headSHA() (string, error) {
	out, err := r.git("rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD: %w", err)
	}
	sha := strings.TrimSpace(out)
	if err := validSHA("git rev-parse HEAD", sha); err != nil {
		return "", err
	}
	return sha, nil
}

// plannerChangedPaths lists the non-scaffold paths a planning iteration
// changed: committed since last_green plus anything in status (a porcelain
// listing taken before captureDirty). Sorted and deduplicated.
func (r *run) plannerChangedPaths(status string) []string {
	paths := porcelainPaths(status)
	if out, err := r.git("diff", "--name-only", r.st.LastGreen+"..HEAD"); err == nil {
		for _, l := range strings.Split(out, "\n") {
			if l = strings.TrimSpace(l); l != "" {
				paths = append(paths, l)
			}
		}
	}
	seen := map[string]bool{"PROGRESS.md": true, "QUESTION.md": true}
	var res []string
	for _, p := range paths {
		if !seen[p] {
			seen[p] = true
			res = append(res, p)
		}
	}
	sort.Strings(res)
	return res
}

func (r *run) commitCount() (int, error) {
	out, err := r.git("rev-list", "--count", r.st.Base+"..HEAD")
	if err != nil {
		return 0, fmt.Errorf("git rev-list --count: %w", err)
	}
	trimmed := strings.TrimSpace(out)
	n, err := strconv.Atoi(trimmed)
	if err != nil {
		return 0, fmt.Errorf("git rev-list --count returned %q, which is not an integer — refusing to record it", trimmed)
	}
	return n, nil
}

// nonScaffoldDirty reports whether a `git status --porcelain` listing has
// any entry other than the scaffold files, which the agent is expected to
// write and which don't count as "the agent changed something."
func nonScaffoldDirty(status string) bool {
	for _, line := range strings.Split(status, "\n") {
		if len(line) < 4 {
			continue
		}
		switch strings.TrimSpace(line[3:]) {
		case "PROGRESS.md", "QUESTION.md", ".spec-complete", "REVIEW.md":
			continue
		}
		return true
	}
	return false
}

// captureDirty saves any uncommitted changes as attempts/iter-<iter>.dirty.patch,
// then always resets the tree hard (clean -fd preserves excluded scaffold
// files).
func (r *run) captureDirty(iter int) {
	status, _ := r.git("status", "--porcelain")
	if strings.TrimSpace(status) != "" {
		_, _ = r.git("add", "-A")
		diff, _ := r.git("diff", "--cached")
		if strings.TrimSpace(diff) != "" {
			path := filepath.Join(r.attemptsDir(), fmt.Sprintf("iter-%d.dirty.patch", iter))
			_ = os.WriteFile(path, []byte(diff+"\n"), 0o644)
		}
	}
	r.resetHard()
}

func (r *run) resetHard() {
	_, _ = r.git("reset", "--hard", "HEAD")
	_, _ = r.git("clean", "-fd")
}

func (r *run) resetTo(sha string) error {
	if err := validSHA("resetTo", sha); err != nil {
		return err
	}
	if out, err := r.git("reset", "--hard", sha); err != nil {
		return fmt.Errorf("git reset --hard %s: %v: %s", short(sha), err, out)
	}
	if out, err := r.git("clean", "-fd"); err != nil {
		return fmt.Errorf("git clean -fd: %v: %s", err, out)
	}
	return nil
}

func (r *run) saveRed(iter int, verifyOutput string) {
	diff, _ := r.git("diff", r.st.LastGreen+"..HEAD")
	_ = os.WriteFile(filepath.Join(r.attemptsDir(), fmt.Sprintf("iter-%d.patch", iter)), []byte(diff+"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(r.attemptsDir(), fmt.Sprintf("iter-%d.log", iter)), []byte(tailLines(verifyOutput, 200)), 0o644)
}

// writeAgentHeader writes one header line to agent.log before an
// iteration's raw agent stream, per D5.
func (r *run) writeAgentHeader(iter, session int, model string, planning bool, clock func() time.Time) {
	if r.agentLog == nil {
		return
	}
	fmt.Fprintf(r.agentLog, "=== iter %d (session %d) model=%s planning=%v %s ===\n",
		iter, session, model, planning, clock().Format(time.RFC3339))
}

// loop drives the Ralph loop for one invocation, returning a terminal
// status. It is reference §3.5.8's loop(), with D11.1 (a planning
// iteration that commits resets to last_green, not base) and D11.9
// (PROGRESS.md/history use the live wall clock, applied in
// appendProgress above and by the caller for history entries).
func (r *run) loop() Status {
	sp := r.spec
	st := r.st
	clock := r.opts.clockFn()

	needPlan := st.SpecHash != sp.ContentHash || !st.Planned
	deadline := parseUntil(r.opts.Until, clock())
	st.StopReason = ""
	st.WaitingUntil = ""
	st.LimitReset = ""
	r.deadline = deadline

	// A QUESTION.md is answered by editing the spec, so one asked about an
	// older spec is stale; an unchanged spec keeps its question.
	if st.SpecHash != sp.ContentHash && r.scaffoldRemove(r.questionPath()) {
		r.logf("resume: cleared QUESTION.md — the spec changed since it was asked")
		r.appendProgress("Runner: the spec was edited after QUESTION.md was written, so the question was cleared. The answer should be in the spec.")
	}

	// codeAg/planAg are built once per run from the selectors resolveSpecFile
	// already parsed and validated.
	settings := agent.Settings{ClaudeBin: r.opts.ClaudeBin, OpencodeBin: r.opts.OpencodeBin, OpencodeConfig: sp.OpencodeCfg}
	codeSel := sp.ModelSel
	codeAg, err := agent.New(codeSel, settings)
	if err != nil {
		return r.fail(err)
	}
	planSel := sp.PlannerSel
	planAg, err := agent.New(planSel, settings)
	if err != nil {
		return r.fail(err)
	}

	redStreak, noProgress, session, charged, limitHits := 0, 0, 0, 0, 0

	r.extended = 0
	granted, earned, handedBack := 0, false, false

	for {
		atCap := charged >= sp.MaxIter+granted
		if atCap && !(earned && granted < sp.ExtendIter) {
			break
		}
		if r.interrupted() { // D8: checked before each iteration
			return StatusInterrupted
		}
		if r.stopRequested() {
			r.logStopRequest(fmt.Sprintf("stop requested — stopping before iteration %d", st.Iterations+1))
			_ = r.saveState()
			return StatusInterrupted
		}
		if !deadline.IsZero() && !clock().Before(deadline) {
			r.logf("window closed before iteration")
			return StatusWindowClosed
		}
		if atCap {
			granted++
			r.extended = granted
			why := "last iteration was green with a new commit"
			if handedBack {
				why = "last iteration handed back review findings"
			}
			msg := fmt.Sprintf("iter %d: past max_iter — granting extra iteration %d of %d (%s)",
				st.Iterations+1, granted, sp.ExtendIter, why)
			r.logf("%s", msg)
			r.appendProgress(msg)
		}
		earned, handedBack = false, false
		session++
		charged++
		st.Iterations++
		planning := needPlan
		model := sp.Model
		ag, sel, role := codeAg, codeSel, agent.RoleCode
		if planning {
			model = sp.Planner
			ag, sel, role = planAg, planSel, agent.RolePlan
		}

		progressBefore := r.scaffoldRead(r.progressPath())
		commitsBefore, err := r.commitCount()
		if err != nil {
			return r.fail(err)
		}

		r.logf("iter %d (session %d) model=%s planning=%v", st.Iterations, session, model, planning)

		var agentErr error
		var res agent.Result
		transientRetries := 0
		for {
			ctx, cancel := r.iterCtx(deadline, clock)
			r.writeAgentHeader(st.Iterations, session, model, planning, clock)
			tail := &tailBuffer{max: 1 << 20}
			var w io.Writer = tail
			if r.agentLog != nil {
				w = io.MultiWriter(r.agentLog, tail)
			}
			inv := agent.Invocation{Role: role, Model: sel.Model}
			agentErr = r.sb.RunAgent(ctx, ag, inv, buildPrompt(sp, planning), w)
			cancel()
			res = ag.Parse(tail.String())
			switch {
			case agentErr == context.DeadlineExceeded:
				r.logf("iter %d timed out after %s", st.Iterations, sp.IterTimeout)
			case agentErr != nil:
				r.logf("iter %d agent exited: %v", st.Iterations, agentErr)
			}
			if res.IsError {
				r.logf("iter %d agent error: %s", st.Iterations, res.Message)
			}
			if stopErr := r.sb.StopAgent(); stopErr != nil {
				r.logf("iter %d stop agent: %v", st.Iterations, stopErr)
			}

			if r.interrupted() { // D8: the agent/verify ctx was just cut short by a signal
				r.captureDirty(st.Iterations)
				_ = r.saveState()
				return StatusInterrupted
			}
			if !deadline.IsZero() && !clock().Before(deadline) {
				r.captureDirty(st.Iterations)
				_ = r.saveState()
				return StatusWindowClosed
			}
			if ag.RateLimited(res) || !ag.Transient(res) || transientRetries >= 3 {
				break
			}

			now := clock()
			d := transientDelays[transientRetries]
			if !deadline.IsZero() && !now.Add(d).Before(deadline) {
				r.logf("iter %d transient API error (%s); window closes before retry", st.Iterations, res.Message)
				r.captureDirty(st.Iterations)
				_ = r.saveState()
				return StatusWindowClosed
			}
			transientRetries++
			r.logf("iter %d transient API error (%s); retry %d in %s", st.Iterations, res.Message, transientRetries, d)
			if err := r.sleep(d); err != nil || r.interrupted() {
				r.captureDirty(st.Iterations)
				_ = r.saveState()
				return StatusInterrupted
			}
		}

		if ag.RateLimited(res) {
			r.logf("iter %d rate-limited: %s", st.Iterations, res.Message)
			r.captureDirty(st.Iterations)
			charged-- // this iteration doesn't count toward max_iter

			now := clock()
			hit := parseLimit(res.Message, now)
			limitHits++

			resetStr := ""
			if !hit.ResetAt.IsZero() {
				resetStr = hit.ResetAt.Format(time.RFC3339)
			}
			st.History = append(st.History, now.Format("2006-01-02 15:04")+fmt.Sprintf(" iter %d rate-limited limit_reset=%s", st.Iterations, resetStr))

			cfg := r.opts.limitCfg()
			if err := writeLimitMarker(r.opts.StateRoot, hit, now, sp.Slug, cfg.Fallback); err != nil {
				r.logf("write usage-limit marker: %v", err)
			}

			wake := limitWake(hit.ResetAt, now, cfg.Fallback)

			stop := r.opts.PlanOnly || // an interactive command never sleeps for a limit
				limitWaitExceedsWindow(wake, now, deadline, cfg.MaxWait) ||
				limitHits >= cfg.MaxHits
			if stop {
				if charged >= sp.MaxIter && granted > 0 {
					// The rate-limited iteration was a granted extra one that
					// never ran; take the grant back so extended stays exact.
					granted--
					r.extended = granted
				}
				st.StopReason = res.Message
				st.LimitReset = resetStr
				commits, err := r.commitCount()
				if err != nil {
					return r.fail(err)
				}
				st.Commits = commits
				_ = r.saveState()
				return StatusRateLimited
			}

			r.logf("iter %d rate-limited; waiting until %s", st.Iterations, wake.Local().Format("15:04 Mon"))
			st.WaitingUntil = wake.Format(time.RFC3339)
			_ = r.saveState()
			if err := r.sleep(wake.Sub(now)); err != nil || r.interrupted() {
				st.WaitingUntil = ""
				_ = r.saveState()
				return StatusInterrupted
			}
			st.WaitingUntil = ""
			_ = r.saveState()
			continue
		}
		statusBeforeCapture, _ := r.git("status", "--porcelain", "--untracked-files=all")
		commitsAfterAgent, err := r.commitCount()
		if err != nil {
			return r.fail(err)
		}
		changed := commitsAfterAgent != commitsBefore || nonScaffoldDirty(statusBeforeCapture)
		var plannerPaths []string
		if planning {
			plannerPaths = r.plannerChangedPaths(statusBeforeCapture)
		}
		r.captureDirty(st.Iterations)

		if planning {
			commitsNow, err := r.commitCount()
			if err != nil {
				return r.fail(err)
			}
			if commitsNow > commitsBefore {
				r.logf("planner committed — resetting to last green, logging violation")
				if err := r.resetTo(st.LastGreen); err != nil { // D11.1: last_green, not base
					return r.fail(err)
				}
				r.appendProgress("Runner: planning iteration committed code; reset to last green. The planner must only write PROGRESS.md.")
			}
			// Read before appending the new line below so it can't make a
			// code-only plan look like it wrote PROGRESS.md.
			progressAfter := r.scaffoldRead(r.progressPath())
			if len(plannerPaths) > 0 {
				msg := "planning iteration changed " + formatPathList(plannerPaths, 5) + " — discarded (planners only write PROGRESS.md)"
				r.logf("%s", msg)
				r.appendProgress(msg)
			}
			agentOK := agentErr == nil && !res.IsError
			progressChanged := progressAfter != progressBefore
			asked := r.scaffoldExists(r.questionPath())
			planSucceeded := agentOK && progressChanged && !asked
			if asked || (agentOK && progressChanged) {
				st.SpecHash = sp.ContentHash
			}
			if planSucceeded {
				st.Planned = true
				needPlan = false
				noProgress = 0
			} else if asked {
				st.Planned = false
			} else {
				reason := res.Message
				if reason == "" && agentErr != nil {
					reason = agentErr.Error()
				}
				if reason == "" {
					reason = "no PROGRESS.md change"
				}
				r.logf("planning iteration failed (%s) — will plan again", reason)
				noProgress++
			}
			_ = r.saveState()
			if asked {
				return StatusBlocked
			}
			if !planSucceeded && noProgress >= 2 {
				return StatusStalled
			}
			if r.opts.PlanOnly && planSucceeded {
				return StatusPlanned
			}
			if planSucceeded && r.stopRequested() {
				r.logStopRequest("stop requested — stopping after planning")
				return StatusInterrupted
			}
			continue
		}

		agentFailed := agentErr != nil || res.IsError
		var green bool
		if agentFailed && !changed {
			r.logf("iter %d verify skipped (agent failed, no changes)", st.Iterations)
		} else {
			if err := r.sb.ResetVerify(); err != nil {
				r.logf("iter %d reset verify sandbox: %v", st.Iterations, err)
			}
			vctx, vcancel := r.iterCtx(deadline, clock)
			vout, verr := r.sb.RunVerify(vctx, sp.Verify)
			vcancel()
			green = verr == nil

			var ownsViolated []string
			if green && len(sp.Owns) > 0 {
				ov, err := r.ownsViolations(sp, statusBeforeCapture)
				if err != nil {
					return r.fail(err)
				}
				if len(ov) > 0 {
					ownsViolated = ov
					green = false
				}
			}

			if green {
				sha, err := r.headSHA()
				if err != nil {
					return r.fail(err)
				}
				st.LastGreen = sha
				r.logf("iter %d verify GREEN at %s", st.Iterations, short(st.LastGreen))
				if err := r.syncBranchBack(); err != nil {
					r.logf("iter %d sync to %s failed (will retry after the next green iteration): %v", st.Iterations, sp.Repo, err)
					st.SyncOwed = true
				} else {
					st.SyncOwed = false
				}
				redStreak = 0
				limitHits = 0 // Task 3: MaxHits counts limits with no green iteration in between
			} else if len(ownsViolated) > 0 {
				r.logf("iter %d changed paths outside owns: %s", st.Iterations, formatPathList(ownsViolated, 5))
				r.appendProgress(fmt.Sprintf("iteration %d changed %s outside owns (%s) — it was reset; stay inside owns or stop and ask",
					st.Iterations, strings.Join(ownsViolated, ", "), strings.Join(sp.Owns, ", ")))
				if err := r.resetTo(st.LastGreen); err != nil {
					return r.fail(err)
				}
				redStreak++
			} else {
				r.logf("iter %d verify RED (streak %d)", st.Iterations, redStreak+1)
				r.saveRed(st.Iterations, vout)
				if err := r.resetTo(st.LastGreen); err != nil {
					return r.fail(err)
				}
				r.appendProgress(fmt.Sprintf("Runner: iteration %d verify FAILED and was reset to last green %s. See attempts/iter-%d.patch and attempts/iter-%d.log.",
					st.Iterations, short(st.LastGreen), st.Iterations, st.Iterations))
				redStreak++
			}
		}

		if r.scaffoldExists(r.completePath()) {
			commits, err := r.commitCount()
			if err != nil {
				return r.fail(err)
			}
			if green && commits >= 1 {
				st.Commits = commits
				gateBack, gateIntr := r.runGates()
				if gateIntr {
					_ = r.saveState()
					return StatusInterrupted
				}
				if !gateBack {
					roundDue := sp.Review && sp.ReviewRounds > 0 && !r.interrupted() && (deadline.IsZero() || clock().Before(deadline))
					if roundDue && r.stopRequested() {
						r.logStopRequest(fmt.Sprintf("stop requested — stopping before review round %d", st.ReviewRound+1))
						_ = r.saveState()
						return StatusInterrupted
					}
					if !roundDue || !r.reviewRound() {
						_ = r.saveState()
						return StatusComplete
					}
				}
				r.gate = nil
				handedBack = true
				// Handed back: reviewRound already wrote REVIEW.md, removed
				// .spec-complete, appended to PROGRESS.md and saved state.
				// Fall through to the usual question/progress accounting
				// below instead of returning, so this iteration counts as
				// progress.
			} else {
				r.logf("rejected .spec-complete (green=%v commits=%d)", green, commits)
				r.scaffoldRemove(r.completePath())
				r.appendProgress("Runner: rejected .spec-complete — verify was not green or there were no commits since base.")
			}
		}

		if !green && redStreak >= 2 {
			commits, err := r.commitCount()
			if err != nil {
				return r.fail(err)
			}
			st.Commits = commits
			_ = r.saveState()
			return StatusRed
		}

		if r.scaffoldExists(r.questionPath()) {
			commits, err := r.commitCount()
			if err != nil {
				return r.fail(err)
			}
			st.Commits = commits
			_ = r.saveState()
			return StatusBlocked
		}

		progressAfter := r.scaffoldRead(r.progressPath())
		commitsAfter, err := r.commitCount()
		if err != nil {
			return r.fail(err)
		}
		earned = (green && commitsAfter > commitsBefore) || handedBack
		progressed := earned || progressAfter != progressBefore
		if progressed {
			noProgress = 0
		} else {
			noProgress++
		}
		st.Commits = commitsAfter
		_ = r.saveState()
		if noProgress >= 2 {
			return StatusStalled
		}
	}

	commits, err := r.commitCount()
	if err != nil {
		return r.fail(err)
	}
	st.Commits = commits
	_ = r.saveState()
	return StatusCapped
}
