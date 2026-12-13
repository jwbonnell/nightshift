# nightshift

Guidance for Claude Code (or any agent) working on this repo.

## What this is

A Go CLI, `nightshift`, that hands one ready design spec to Claude Code and
drives it through a Ralph loop inside Docker Sandboxes (`sbx`): fresh
context every iteration, memory only via `PROGRESS.md` and git history. The
*runner* enforces everything — the verify command, red-reset-to-last-green,
iteration caps, timeouts, stall detection, the `--until` window — never the
agent. See [`SPEC.md`](SPEC.md) for the authoritative spec this was built
from and [`docs/nightshift.md`](docs/nightshift.md) for user-facing docs.
`SPEC.md` records the deliberate changes from the original tools
(their design docs aren't published here) — never edit `SPEC.md`.

`nightshift pr` is a second, independent feature on the same binary: a
read-only pre-reviewer for GitLab merge requests and GitHub pull requests.
It was built from its own design spec (not `SPEC.md`), carried entirely in
`internal/review`/`internal/forge`/`internal/usagelimit` — see
[`docs/pr.md`](docs/pr.md) for user-facing docs. It shares `internal/home`,
`internal/lock`, `internal/gitx`, `internal/notify`, and `internal/agent`
with the runner, but never the runner itself.

## Architecture

```
cmd/nightshift/        CLI dispatch, flag parsing, exit-code mapping;
                        complete.go holds the completion table and hidden
                        `__complete` — a new flag or subcommand needs an
                        entry there (TestCompleteCoversEveryFlag enforces it)
internal/home/         Home resolution, D2 layout, config file, init/new/ready/done
internal/runner/       Everything else: spec resolution, state, the sandbox
                        interface + real sbx implementation, the loop itself,
                        locking/concurrency, notifications, result notes, signals
internal/agent/        Selector parsing (claude/<model>, opencode/<provider>/<model>)
                        and the Agent interface (claude, opencode): Argv/Parse/
                        RateLimited/Transient, plus opencode config loading
internal/gitx/         Host git operations (Run/IsRepo/GitDir/RunRetry/Commit)
internal/lock/         Cross-process file locks (std-lib only, no deps on
                        anything else in this module)
internal/notify/       Desktop notifications (notify-send) + a no-op
internal/interview/    `new`/`refine`'s host claude session: settings.json
                        (Edit allowed only on the draft) and prompt.md
                        generation, argv building. The one place nightshift
                        launches a *host* claude — no shell in its tool set,
                        no bypass-permissions flag, ever.
internal/forge/        Kind/Change/Repo/Listed/Client + shared read-only HTTP
                        (same-host redirect check, getJSON); forge/gitlab and
                        forge/github implement Client against each API
internal/usagelimit/   Usage-limit marker + limit-message parsing, shared by
                        internal/runner and internal/review
internal/review/       `nightshift pr`: target parsing, the persistent bare
                        clone + export, the read-only review sandbox, note
                        writing/mirroring, --pending across both forges —
                        see docs/pr.md
deploy/                systemd units, shipped disabled — never install/enable these
vendor/                github.com/jwbonnell/go-libs/pkg/logx and the MCP Go SDK
                        (github.com/modelcontextprotocol/go-sdk) with its deps only
```

`internal/lock` has zero internal dependencies so `internal/gitx` can import
it without a cycle. `internal/agent` and `internal/usagelimit` import only
the std-lib, same constraint as `internal/lock`. Everything else may import
`home`/`gitx`/`lock`/`notify`/`agent`/`usagelimit` freely; `runner` is the
only package that imports all of them. `runner` and `internal/review`/
`internal/forge/...` may both import `agent` and `usagelimit`, but
`internal/review`/`internal/forge/...` must never import `runner` and vice
versa — see `TestPackageBoundaries` in `internal/agent` and in
`internal/review`.

`internal/runner`'s own files roughly mirror the original tool's runner package
split (`spec.go`/`base.go` resolution, `state.go` setup
and clone management, `sandbox.go`/`prompt.go` the sbx backend and prompts,
`loop.go` the Ralph loop, `result.go` the result note, `locks.go`/`next.go`/
`run.go` the top-level `Run`/concurrency, `signal.go` D8 interrupts,
`status.go` the `status` command (one unified table of runs/ready/drafts/done),
`logs.go`/`follow.go`/`logview.go` the `logs` command, the `run -f`
follower, and the agent.log renderer, `lint.go` the `lint` checks and the
`BaseVerifier` interface behind check 9's sandboxed verify-on-base,
`screenshots.go` the optional `screenshots:` line of `.nightshift.md`, which adds a
screenshots paragraph to iteration, planning and review prompts;
`internal/review/prompt.go` has its own copy for `nightshift pr`, no shared helper
because of package boundaries) — see
`PROGRESS.md` (local, gitignored) for exactly how each piece arrived,
including a few deliberate forward-declarations that got relocated once
their target file existed. nightshift-deps added `deps.go` (the dependency
graph and satisfaction) and `integrate.go` (the integrated base) to that
same split, plus `owns.go` (path-ownership checking) and
`scheduler.go`/`jobs.go` (the `--jobs` scheduler and its config
resolution) on top; `--jobs` children are separate `nightshift run`
processes, never goroutines, so each keeps its own lock, signal handling,
and exit code. `run --next` always goes through the scheduler in
`scheduler.go`, at every `--jobs` count including the default of 1 —
there is no separate single-spec `--next` path.

`agent.log` is the agent's raw stream and is never rewritten or reformatted;
formatting happens only at display time (`logview.go`).

`runner.log` (built in `state.go` via `logx.NewText`) is plain-text lines,
`<date> <time> <LEVEL> <message>`, with no attrs and no source location —
see `docs/nightshift.md` for the level mapping and a sample line.

One Ctrl+C ends a run `interrupted` and resumable (state saved, agent
stopped); a second force-quits with no cleanup, and any leftover sandboxes
it left behind are removed automatically on the next run of that spec —
see `docs/nightshift.md`'s Interrupts section. A usage limit that resets
inside the run's `--until` window waits and resumes automatically instead
of stopping `rate-limited` — see the `run` subcommand section there.
`run --plan-only` (and `ready --plan`) runs just the planning pass and ends
`planned` (exit 0) or `blocked`; a later run skips planning unless the spec
changed, and a usage limit never waits under `--plan-only`.

## Trust model — read this before touching sandbox.go or loop.go

- **The agent never runs on the host.** It runs only inside the `agent`
  sbx sandbox, via `claude -p` with the prompt on stdin.
- **Three sandboxes, three trust levels**, all mounting the same clone:
  `agent` (untrusted, runs `claude`), `-ctl` (every git op on the clone —
  the clone's own `.git/config`/hooks are agent-writable and must never
  execute on the host or in the agent sandbox), `-verify` (the spec's
  `verify:` command — recreated from a clean image before *every* verify,
  so nothing from a prior iteration or from verify itself persists).
- **The agent is always stopped before verify or any git op**, in the same
  iteration, even a timed-out one — see `TestAgentKilledBeforeVerify`.
- **Scaffold files** (`PROGRESS.md`, `QUESTION.md`, `.spec-complete`,
  `REVIEW.md`) are read/written on the host but only via `Lstat` +
  `O_NOFOLLOW` — an agent that symlinks one of these to a host path gets
  the link itself ignored or removed, never the target followed. See
  `TestScaffoldSymlinkRejected`. `REVIEW.md` is written only by a
  rejecting fix round (`review_rounds > 0`), to hand blocking findings
  back to the agent — see `docs/nightshift.md`'s Review section.
- **The gate workspace** (`gate.go`, `<state dir>/gate-ws/`) is like the
  `-review` workspace: a `--no-local` clone of the *source* repo at the
  published review ref, never the agent's clone, deleted after every gate
  attempt. The `nightshift-<slug>-gate` sandbox runs agent-written code like
  verify. **Holdout rule:** holdout file names, contents and output
  (`<Home>/holdout/<slug>/`) may appear only under `<state dir>/gate/` and in
  the result note — never in the clone, PROGRESS.md, REVIEW.md, prompts,
  agent.log or runner.log. See `docs/nightshift.md`'s Acceptance gates section.
- **The clone has no remotes.** The only way work reaches the source repo
  is the runner's own `syncBranchBack`, under a repo lock, from the host,
  fetching *out of* the clone — never the reverse.
- Never add a fourth trust boundary or let the agent sandbox touch git
  directly; that's the one invariant most of the test suite is built to
  protect. (`review.go`'s `-review` sandbox doesn't count: it never mounts
  the agent's clone at all — only a fresh `--no-local` workspace built from
  the *source* repo, read-only `Read,Grep,Glob` tools, no permission-bypass
  flag — and its verdict can never change a run's status, exit code, or
  history. An opencode reviewer's read-only tools are enforced the same
  way via `OPENCODE_PERMISSION`, just with `bash` as a deny-all map
  (`{"*":"deny"}`) rather than the bare string `"deny"`, so OpenCode's
  free-tier check still accepts the request. See `docs/nightshift.md`'s
  Review section.)
- `nightshift pr` is entirely outside this trust model — it has no agent
  sandbox, no `-ctl` sandbox, and the bare clones it works from have no
  credentials in the remote URL or git config, and never get a git op run
  inside the agent's reach. Its one sandbox
  (`nightshift-pr-<RunID>`) runs a read-only reviewer (claude with
  `--tools Read,Grep,Glob`, or opencode's read-only invocation) against an
  exported tree with no `.git`, and every forge API call from the host is a
  `GET`. See `docs/pr.md`.

## Running tests

```sh
test -z "$(gofmt -l cmd internal)" && go vet ./... && go test ./...
```

That's the exact verify command from `SPEC.md`'s frontmatter — run it,
green, before any commit.

`UPDATE_GOLDEN=1 go test -run TestRenderAgentLog ./internal/runner`
rewrites `testdata/logview/agent.golden`; review the diff before committing.

Also run `make test-hermetic` before any commit that touches a test
spawning git: it re-runs the suite with a throwaway `$HOME` and
`GIT_CONFIG_GLOBAL`/`GIT_CONFIG_NOSYSTEM` pointed at nothing, catching
tests that only pass because the host's `~/.gitconfig` happens to supply
a commit identity — exactly the gap a real sbx verify sandbox's clean
`$HOME` would expose. Every test package that shells out to git sets this
up itself via `internal/testenv.HermeticGit()` in a `TestMain`.

**Tests must never call the real `sbx`, `claude`, `notify-send`, or
systemd, and must never touch your real `$HOME`.** Use:

- `t.TempDir()` for every home/state/repo directory a test needs, and
  `t.Setenv("NIGHTSHIFT_HOME", ...)` (or pass `Home`/`StateRoot` directly
  in `runner.Options`) rather than relying on the real `~/.nightshift`.
- The `stubSandbox` in `internal/runner/harness_test.go` for anything that
  exercises the Ralph loop — it implements `Sandbox` entirely in-process,
  with `agent`/`verify` hook functions tests use to script "what the agent
  does this iteration." Its `Git` method shells out to a *real* clone on
  disk (not a fake), so `captureDirty`/`resetHard`/`resetTo`/
  `syncBranchBack` all exercise real git behavior — only the
  `claude`/`sbx` boundary itself is faked.
- A fake binary on a temp `PATH` (or an injected absolute path, e.g.
  `sbxSandbox{bin: ...}` or `notify.Desktop{Bin: ...}`) for anything that
  tests the *real* `sbxSandbox`/`Desktop` implementations' argv — see
  `internal/runner/sandbox_test.go` and `internal/notify/notify_test.go`
  for the pattern (a tiny `sh` script logging `$*` to a file, controlled
  entirely via env vars).
- If you need a slow/hanging subprocess in a fake script, `exec` the thing
  that should actually block (e.g. `exec sleep "$N"`), don't just call it
  as a plain subcommand — otherwise a context-cancel `SIGKILL` on the
  wrapper shell leaves the real blocking process orphaned, holding the
  output pipe open, and your test "passes" after the full sleep duration
  instead of promptly. This bit a test in Task 8; see `PROGRESS.md`.
- For anything that needs real concurrent processes racing a lock (only
  `internal/lock`'s `TestReclaimRace` needs this), re-exec
  `os.Args[0]` with `-test.run=...` and an env-var protocol — and gate
  every child's *exit*, not just its start, behind a shared barrier, or a
  child that finishes early can get reaped while siblings still hold
  (now-stale) PID references to it.

## Things that look like bugs but aren't

SPEC.md's D11 lists nine deliberate fixes to the original tool's known
quirks (planner-commit reset target, resume repo-change detection, frontmatter
quote-stripping, `--until` validation, `--fresh`-with-no-state-dir ref
cleanup, case-insensitive `.md` matching, git-output trimming, `-ctl`
create-failure cleanup, wall-clock progress stamps). Don't reintroduce
any of them: several of those quirks look like reasonable behavior.

QUESTION.md is cleared only when the spec changed since the last planning
pass (`spec_hash` mismatch), never otherwise: an unanswered question must
survive a rerun, and the only way to answer it is to edit the spec.
