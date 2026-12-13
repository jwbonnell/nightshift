package main

import (
	"bytes"
	"context"
	"fmt"

	"github.com/jwbonnell/nightshift/internal/home"
)

type mcpLintIn struct {
	Slug     string `json:"slug" jsonschema:"spec slug (draft or ready)"`
	NoVerify bool   `json:"no_verify,omitempty" jsonschema:"skip running the verify command on the base"`
}

func mcpLint(ctx context.Context, env *mcpEnv, in mcpLintIn) (string, error) {
	if err := mcpCheckSlug(in.Slug); err != nil {
		return "", err
	}
	var out bytes.Buffer
	res, err := runLint(ctx, env.home, in.Slug, in.NoVerify, &out)
	if err != nil {
		return "", err
	}
	if res.Fails > 0 {
		fmt.Fprintf(&out, "lint: %d failing check(s)\n", res.Fails)
	} else {
		out.WriteString("lint: pass\n")
	}
	return out.String(), nil
}

func mcpReady(ctx context.Context, env *mcpEnv, in mcpLintIn) (string, error) {
	if err := mcpCheckSlug(in.Slug); err != nil {
		return "", err
	}
	var out bytes.Buffer
	res, err := runLint(ctx, env.home, in.Slug, in.NoVerify, &out)
	if err != nil {
		return "", err
	}
	if res.Fails > 0 {
		return "", mcpOutputError{out.String() + fmt.Sprintf("not moved: %s failed lint\n", in.Slug)}
	}
	if err := home.Ready(env.home, in.Slug, &out); err != nil {
		return "", err
	}
	return out.String(), nil
}
