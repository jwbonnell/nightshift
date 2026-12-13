package runner

import (
	"fmt"
	"path/filepath"

	"github.com/jwbonnell/nightshift/internal/home"
	"github.com/jwbonnell/nightshift/internal/lock"
)

// NextStep returns the one-line "what to do next" for a run in the given
// status, with real paths filled in, or "" when there is nothing to say.
// A held spec lock always wins: the run is still going.
func NextStep(homeDir, stateRoot, slug string, status Status) string {
	if _, held := lock.Probe(specLockPath(stateRoot, slug)); held {
		return fmt.Sprintf("wait, or watch: nightshift logs %s -f", slug)
	}
	runnerLog := filepath.Join(stateRoot, slug, "runner.log")
	switch status {
	case StatusPlanned:
		return fmt.Sprintf("nightshift run %s, or leave it for run --next", slug)
	case StatusBlocked:
		return fmt.Sprintf("answer %s by editing %s, then: nightshift run %s --plan-only",
			filepath.Join(CloneDir(stateRoot, slug), "QUESTION.md"), nextSpecPath(homeDir, slug), slug)
	case StatusComplete:
		return fmt.Sprintf("read the result and review notes, merge spec/%s and push, then: nightshift done %s", slug, slug)
	case StatusRed:
		return fmt.Sprintf("read %s/ for the failing verify, fix the cause, then: nightshift run %s (add --fresh if main moved)",
			filepath.Join(stateRoot, slug, "attempts"), slug)
	case StatusStalled:
		return fmt.Sprintf("read %s for why iterations made no progress, edit the spec, then: nightshift run %s", runnerLog, slug)
	case StatusError:
		return fmt.Sprintf("read %s, fix the cause, then: nightshift run %s", runnerLog, slug)
	case StatusCapped, StatusInterrupted, StatusWindowClosed, StatusRateLimited:
		return fmt.Sprintf("nightshift run %s to resume", slug)
	}
	return ""
}

// nextSpecPath is the spec's current file: ready, else draft, else where a
// ready spec would live.
func nextSpecPath(homeDir, slug string) string {
	if p, ok := home.FindFold(home.ReadyDir(homeDir), slug+".md"); ok {
		return p
	}
	if p, ok := home.FindFold(home.DraftDir(homeDir), slug+".md"); ok {
		return p
	}
	return filepath.Join(home.ReadyDir(homeDir), slug+".md")
}
