package main

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jwbonnell/nightshift/internal/home"
)

// mcpTool is one registry entry. The registry is the single source the
// server, the docs table and the sync tests all read.
type mcpTool struct {
	Name            string
	Description     string
	Profiles        []string          // profiles allowed to use the tool
	Mutates         bool              // changes files or starts a process
	CLI             string            // equivalent subcommand, or ""
	Flags           map[string]string // input field -> CLI flag name
	ReadsResultNote bool              // may return the result note (holdout output)

	bind func(s *mcp.Server, env *mcpEnv, t *mcpTool)
}

func (t *mcpTool) hasProfile(p string) bool { return slices.Contains(t.Profiles, p) }

// mcpOutputError is returned by a handler that wants a tool error whose
// text is more than a bare message (e.g. lint output plus a verdict).
type mcpOutputError struct{ text string }

func (e mcpOutputError) Error() string { return e.text }

// typedTool adapts a typed handler: it registers the tool, times it, writes
// the audit line and packs the text / tool-error result in one place.
func typedTool[In any](fn func(ctx context.Context, env *mcpEnv, in In) (string, error)) func(*mcp.Server, *mcpEnv, *mcpTool) {
	return func(s *mcp.Server, env *mcpEnv, t *mcpTool) {
		mcp.AddTool(s, &mcp.Tool{Name: t.Name, Description: t.Description},
			func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
				start := time.Now()
				text, err := fn(ctx, env, in)
				var raw []byte
				if req != nil && req.Params != nil {
					raw = req.Params.Arguments
				}
				env.audit(t.Name, raw, err == nil, time.Since(start))
				res := &mcp.CallToolResult{}
				if err != nil {
					res.IsError = true
					text = err.Error()
					var oe mcpOutputError
					if errors.As(err, &oe) {
						text = oe.text
					}
				}
				res.Content = []mcp.Content{&mcp.TextContent{Text: text}}
				return res, nil, nil
			})
	}
}

type mcpNoInput struct{}

var mcpTools = []mcpTool{
	{
		Name:        "guide",
		Description: "Return nightshift's usage guide for AI assistants: spec life cycle, which command to suggest, what each run status means.",
		Profiles:    []string{mcpProfile},
		CLI:         "guide",
		bind: typedTool(func(ctx context.Context, env *mcpEnv, in mcpNoInput) (string, error) {
			return home.Guide(), nil
		}),
	},
	{
		Name:        "status",
		Description: "Show nightshift status: the table of runs, ready specs, drafts and done specs, or with slug the detail of one run including its next: step.",
		Profiles:    []string{mcpProfile},
		CLI:         "status",
		Flags:       map[string]string{"all": "all", "repo": "repo"},
		bind:        typedTool(mcpStatus),
	},
	{
		Name:        "list_specs",
		Description: "List specs as JSON (slug, stage, created, repo, verify, depends_on) for draft, ready and done (newest 20).",
		Profiles:    []string{mcpProfile},
		bind:        typedTool(mcpListSpecs),
	},
	{
		Name:        "read_spec",
		Description: "Return a spec's text, looking in draft, then ready, then done.",
		Profiles:    []string{mcpProfile},
		bind:        typedTool(mcpReadSpec),
	},
	{
		Name:        "spec_template",
		Description: "Return the spec template to start a new draft from.",
		Profiles:    []string{mcpProfile},
		bind:        typedTool(mcpSpecTemplate),
	},
	{
		Name:            "show_run",
		Description:     "Show a run's files: run.json, the next step, PROGRESS.md, QUESTION.md, and the newest result and review notes (the result note may hold holdout output; owner profile only).",
		Profiles:        []string{mcpProfile},
		ReadsResultNote: true,
		bind:            typedTool(mcpShowRun),
	},
	{
		Name:        "logs",
		Description: "Return the tail of a run's runner.log (or agent.log with agent, or a red iteration's verify output). Never follows.",
		Profiles:    []string{mcpProfile},
		CLI:         "logs",
		Flags:       map[string]string{"agent": "agent", "iter": "iter", "verify": "verify", "lines": "n"},
		bind:        typedTool(mcpLogs),
	},
	{
		Name:        "write_draft",
		Description: "Write a spec to specs/draft/<slug>.md (mutates: creates or replaces a draft file). Refuses slugs already in ready or done.",
		Profiles:    []string{mcpProfile},
		Mutates:     true,
		bind:        typedTool(mcpWriteDraft),
	},
	{
		Name:        "lint",
		Description: "Lint a draft or ready spec (runs the checks, including verify on the base in a sandbox unless no_verify). A failing lint is a normal result, not an error.",
		Profiles:    []string{mcpProfile},
		CLI:         "lint",
		Flags:       map[string]string{"no_verify": "no-verify"},
		bind:        typedTool(mcpLint),
	},
	{
		Name:        "ready",
		Description: "Move a draft to specs/ready/ after linting it (mutates: moves the spec file; always lints, no way to skip).",
		Profiles:    []string{mcpProfile},
		Mutates:     true,
		CLI:         "ready",
		Flags:       map[string]string{"no_verify": "no-verify"},
		bind:        typedTool(mcpReady),
	},
	{
		Name:        "plan",
		Description: "Start a detached planning pass (run --plan-only -d) for a spec in specs/ready/ (mutates: starts a background process).",
		Profiles:    []string{mcpProfile},
		Mutates:     true,
		CLI:         "run",
		Flags:       map[string]string{"plan-only": "plan-only", "d": "d"},
		bind:        typedTool(mcpPlan),
	},
}

// mcpExcluded names the subcommands deliberately not offered as tools.
var mcpExcluded = map[string]string{
	"run":        "starting a run is the owner's call; only run --plan-only -d is offered, through plan",
	"done":       "closing a spec out follows a manual merge and push; the owner does it",
	"stop":       "stopping a run is the owner's call",
	"pr":         "pr reviews forge changes with its own sandbox and credentials; the owner runs it",
	"review":     "review launches a reviewer agent; the owner runs it",
	"refine":     "refine opens an interactive host claude session",
	"init":       "init sets up the home directory once, by hand",
	"version":    "no use to an assistant; the server reports its version on initialize",
	"completion": "shell completion setup for a terminal",
	"new":        "new starts an interactive interview; write_draft covers drafting",
	"mcp":        "the server itself",
}
