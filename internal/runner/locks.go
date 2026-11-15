package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/jwbonnell/nightshift/internal/gitx"
	"github.com/jwbonnell/nightshift/internal/lock"
)

func specLockPath(stateRoot, slug string) string {
	return filepath.Join(stateRoot, ".locks", "spec-"+slug+".lock")
}

// stopRequestPath is the marker `nightshift stop` writes ("after-iter" or
// "now"); the runner only checks that it exists.
func stopRequestPath(stateRoot, slug string) string {
	return filepath.Join(stateRoot, slug, "stop-request")
}

// StopRequestPath is the exported form for the stop command.
func StopRequestPath(stateRoot, slug string) string { return stopRequestPath(stateRoot, slug) }

// writeStopMarker writes word (plus a newline) to a stop marker, creating its
// directory if needed. The marker is opened O_NOFOLLOW with mode 0600, so a
// symlink planted at the path is an error rather than followed.
func writeStopMarker(path, word string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(word + "\n"); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// readStopMarker returns a stop marker's trimmed contents, or "" if it is
// absent, unreadable or a symlink.
func readStopMarker(path string) string {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 64))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// WriteStopMarker and ReadStopMarker are the exported forms for the stop command.
func WriteStopMarker(path, word string) error { return writeStopMarker(path, word) }
func ReadStopMarker(path string) string       { return readStopMarker(path) }

// schedulerLockPath is the lock a --next scheduler holds for its lifetime.
func schedulerLockPath(stateRoot string, pid int) string {
	return filepath.Join(stateRoot, ".locks", fmt.Sprintf("next-%d.lock", pid))
}

// schedulerStopPath is the stop marker for the scheduler with this pid.
func schedulerStopPath(stateRoot string, pid int) string {
	return filepath.Join(stateRoot, ".locks", fmt.Sprintf("next-%d.stop", pid))
}

// SchedulerStopPath is the exported form for the stop command.
func SchedulerStopPath(stateRoot string, pid int) string { return schedulerStopPath(stateRoot, pid) }

// heldLocks probes every <prefix>*.lock under <stateRoot>/.locks and returns
// name-without-prefix/suffix -> holder for those still held. Read-only.
func heldLocks(stateRoot, prefix string) map[string]lock.Info {
	out := map[string]lock.Info{}
	entries, err := os.ReadDir(filepath.Join(stateRoot, ".locks"))
	if err != nil {
		return out
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".lock") {
			continue
		}
		if info, held := lock.Probe(filepath.Join(stateRoot, ".locks", name)); held {
			out[strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".lock")] = info
		}
	}
	return out
}

// RunningSchedulers lists live --next schedulers, sorted by pid.
func RunningSchedulers(stateRoot string) []lock.Info {
	var out []lock.Info
	for _, info := range heldLocks(stateRoot, "next-") {
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out
}

// RunningSpecs maps slug -> holder for every spec lock held by a live process.
func RunningSpecs(stateRoot string) map[string]lock.Info {
	return heldLocks(stateRoot, "spec-")
}

// RunSummary is the slice of run.json the stop command needs.
type RunSummary struct {
	Status       string
	Iterations   int
	WaitingUntil string
}

// ReadRunSummary reads <stateRoot>/<slug>/run.json; ok is false if absent or bad.
func ReadRunSummary(stateRoot, slug string) (RunSummary, bool) {
	b, err := os.ReadFile(filepath.Join(stateRoot, slug, "run.json"))
	if err != nil {
		return RunSummary{}, false
	}
	var st runState
	if err := json.Unmarshal(b, &st); err != nil {
		return RunSummary{}, false
	}
	return RunSummary{Status: st.Status, Iterations: st.Iterations, WaitingUntil: st.WaitingUntil}, true
}

func slotLockPath(stateRoot string, n int) string {
	return filepath.Join(stateRoot, ".locks", fmt.Sprintf("slot-%d.lock", n))
}

// repoHash is a stable 12-hex-char id for repoPath's git-common-dir, used
// to name its repo lock file. Worktrees and symlinked repo paths that
// share a git dir canonicalize to the same hash.
func repoHash(repoPath string) (string, error) {
	gitDir, err := gitx.GitDir(repoPath, "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("resolve git common dir for %s: %w", repoPath, err)
	}
	sum := sha256.Sum256([]byte(gitDir))
	return hex.EncodeToString(sum[:])[:12], nil
}

var repoLockWait = 2 * time.Minute

// withRepoLock serializes local ref writes against repoPath across
// concurrent nightshift processes.
func withRepoLock(stateRoot, repoPath, label string, fn func() error) error {
	hash, err := repoHash(repoPath)
	if err != nil {
		return err
	}
	lockPath := filepath.Join(stateRoot, ".locks", "repo-"+hash+".lock")
	ctx, cancel := context.WithTimeout(context.Background(), repoLockWait)
	defer cancel()
	l, err := lock.Acquire(ctx, lockPath, label)
	if err != nil {
		return fmt.Errorf("repo lock for %s: %w", repoPath, err)
	}
	defer l.Release()
	return fn()
}

// acquireSlot tries each of the limit concurrency slots in order,
// returning the first it holds. A held slot is skipped; nil, nil means
// every slot is currently held.
func acquireSlot(stateRoot string, limit int, slug string) (*lock.Lock, error) {
	for i := 1; i <= limit; i++ {
		l, err := lock.TryAcquire(slotLockPath(stateRoot, i), slug)
		if err == nil {
			return l, nil
		}
		var held *lock.HeldError
		if errors.As(err, &held) {
			continue
		}
		return nil, err
	}
	return nil, nil
}

// runningSlots returns the labels of every currently-held slot, in slot
// order.
func runningSlots(stateRoot string, limit int) []string {
	var labels []string
	for i := 1; i <= limit; i++ {
		info, held := lock.Probe(slotLockPath(stateRoot, i))
		if held {
			labels = append(labels, info.Label)
		}
	}
	return labels
}

func joinOrNone(list []string) string {
	if len(list) == 0 {
		return "(none? race)"
	}
	return strings.Join(list, ", ")
}

// printHeldLocks is read-only and never creates <stateRoot>/.locks.
func printHeldLocks(w io.Writer, stateRoot string) {
	entries, err := os.ReadDir(filepath.Join(stateRoot, ".locks"))
	if err != nil {
		fmt.Fprint(w, "held locks:  none\n")
		return
	}
	var lines []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if (!strings.HasPrefix(name, "spec-") && !strings.HasPrefix(name, "slot-") && !strings.HasPrefix(name, "next-")) || !strings.HasSuffix(name, ".lock") {
			continue
		}
		info, held := lock.Probe(filepath.Join(stateRoot, ".locks", name))
		if !held {
			continue
		}
		lines = append(lines, fmt.Sprintf("  %s: pid %d (%s, since %s)", name, info.PID, info.Label, info.Start.Format(time.RFC3339)))
	}
	if len(lines) == 0 {
		fmt.Fprint(w, "held locks:  none\n")
		return
	}
	fmt.Fprint(w, "held locks:\n"+strings.Join(lines, "\n")+"\n")
}
