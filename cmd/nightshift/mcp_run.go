package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/jwbonnell/nightshift/internal/home"
	"github.com/jwbonnell/nightshift/internal/runner"
)

const (
	mcpSectionCap  = 64 << 10
	mcpLogsDefault = 200
	mcpLogsMax     = 2000
)

type mcpShowRunIn struct {
	Slug string `json:"slug" jsonschema:"run slug"`
}

// mcpCapHead bounds one show_run section, keeping its start.
func mcpCapHead(s string) string {
	if len(s) <= mcpSectionCap {
		return s
	}
	cut := mcpSectionCap
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n[truncated: %d bytes omitted]", len(s)-cut)
}

// mcpCapTail bounds text whose newest part is at the end, keeping the end
// and starting on a whole line when it can.
func mcpCapTail(s string) string {
	if len(s) <= mcpSectionCap {
		return s
	}
	start := len(s) - mcpSectionCap
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	if s[start-1] != '\n' {
		if i := strings.IndexByte(s[start:], '\n'); i >= 0 && start+i+1 < len(s) {
			start += i + 1
		}
	}
	return fmt.Sprintf("[truncated: %d bytes omitted from the start]\n", start) + s[start:]
}

func mcpSection(sb *strings.Builder, title, body string, capf func(string) string) {
	if strings.TrimSpace(body) == "" {
		body = "(none)"
	}
	fmt.Fprintf(sb, "## %s\n%s\n\n", title, capf(body))
}

func mcpShowRun(ctx context.Context, env *mcpEnv, in mcpShowRunIn) (string, error) {
	if err := mcpCheckSlug(in.Slug); err != nil {
		return "", err
	}
	stateRoot := home.RunsDir(env.home)
	scaffold := func(p string) string {
		s, err := runner.ReadScaffold(p)
		if err != nil {
			return ""
		}
		return s
	}
	note := func(p string) string {
		if p == "" {
			return ""
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return ""
		}
		return string(b)
	}
	clone := runner.CloneDir(stateRoot, in.Slug)
	results := home.ResultsDir(env.home)

	var sb strings.Builder
	mcpSection(&sb, "run.json", scaffold(filepath.Join(stateRoot, in.Slug, "run.json")), mcpCapHead)
	next := ""
	if _, err := os.Stat(filepath.Join(stateRoot, in.Slug, "run.json")); err == nil {
		next = runner.NextStep(env.home, stateRoot, in.Slug, runner.Status(runner.RunStatus(stateRoot, in.Slug)))
	}
	mcpSection(&sb, "next", next, mcpCapHead)
	mcpSection(&sb, "PROGRESS.md", scaffold(filepath.Join(clone, "PROGRESS.md")), mcpCapTail)
	mcpSection(&sb, "QUESTION.md", scaffold(filepath.Join(clone, "QUESTION.md")), mcpCapHead)
	mcpSection(&sb, "result note", note(runner.LatestResultNote(results, in.Slug)), mcpCapHead)
	mcpSection(&sb, "review note", note(runner.LatestReviewNote(results, in.Slug)), mcpCapHead)
	return sb.String(), nil
}

type mcpLogsIn struct {
	Slug   string `json:"slug" jsonschema:"run slug"`
	Agent  bool   `json:"agent,omitempty" jsonschema:"show agent.log activity instead of runner.log"`
	Iter   int    `json:"iter,omitempty" jsonschema:"with agent: only this iteration"`
	Verify int    `json:"verify,omitempty" jsonschema:"print the verify output of this red iteration"`
	Lines  int    `json:"lines,omitempty" jsonschema:"last N lines (default 200, max 2000)"`
}

func mcpLogs(ctx context.Context, env *mcpEnv, in mcpLogsIn) (string, error) {
	if err := mcpCheckSlug(in.Slug); err != nil {
		return "", err
	}
	if in.Iter < 0 || in.Verify < 0 || in.Lines < 0 {
		return "", fmt.Errorf("iter, verify and lines must not be negative")
	}
	if in.Iter > 0 && !in.Agent {
		return "", fmt.Errorf("iter needs agent")
	}
	if in.Verify > 0 && (in.Agent || in.Iter > 0) {
		return "", fmt.Errorf("verify can't be combined with agent or iter")
	}
	n := in.Lines
	if n == 0 {
		n = mcpLogsDefault
	}
	if n > mcpLogsMax {
		n = mcpLogsMax
	}
	var buf bytes.Buffer
	err := runner.Logs(runner.LogsOptions{
		StateRoot: home.RunsDir(env.home),
		Slug:      in.Slug,
		Agent:     in.Agent,
		Iter:      in.Iter,
		Verify:    in.Verify,
		N:         n,
		Stdout:    &buf,
		Ctx:       ctx,
	})
	if err != nil {
		return "", err
	}
	return mcpCapTail(buf.String()), nil
}
