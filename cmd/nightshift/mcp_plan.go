package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"

	"github.com/jwbonnell/nightshift/internal/home"
)

type mcpPlanIn struct {
	Slug string `json:"slug" jsonschema:"slug of a spec in specs/ready/"`
}

// mcpExecPlan starts the detached planning child and returns its combined
// output and exit code. Tests replace it.
var mcpExecPlan = func(ctx context.Context, args []string) (string, int, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", 0, err
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Stdin = nil // /dev/null
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err = cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		return out.String(), ee.ExitCode(), nil
	}
	return out.String(), 0, err
}

func mcpPlan(ctx context.Context, env *mcpEnv, in mcpPlanIn) (string, error) {
	if err := mcpCheckSlug(in.Slug); err != nil {
		return "", err
	}
	p, ok := home.FindFold(home.ReadyDir(env.home), in.Slug+".md")
	if !ok {
		if _, isDraft := home.FindFold(home.DraftDir(env.home), in.Slug+".md"); isDraft {
			return "", fmt.Errorf("%s is a draft — use the ready tool first", in.Slug)
		}
		return "", fmt.Errorf("no ready spec named %s", in.Slug)
	}
	out, code, err := mcpExecPlan(ctx, []string{"run", p, "--plan-only", "-d"})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%sexit code: %d\nthe planning pass runs in the background; check it with status or show_run\n", out, code), nil
}
