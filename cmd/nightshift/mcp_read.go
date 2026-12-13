package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/jwbonnell/nightshift/internal/home"
	"github.com/jwbonnell/nightshift/internal/runner"
)

// mcpCheckSlug is the one slug gate every tool with a slug input goes
// through before touching any file.
func mcpCheckSlug(slug string) error {
	if !home.ValidSlug(slug) {
		return fmt.Errorf("invalid slug %q", slug)
	}
	return nil
}

type mcpStatusIn struct {
	Slug *string `json:"slug,omitempty" jsonschema:"show the detail for this run; omit for the table"`
	All  bool    `json:"all,omitempty" jsonschema:"table: show every row, however old"`
	Repo string  `json:"repo,omitempty" jsonschema:"table: only rows for this repo"`
}

func mcpStatus(ctx context.Context, env *mcpEnv, in mcpStatusIn) (string, error) {
	var buf bytes.Buffer
	stateRoot := home.RunsDir(env.home)
	if in.Slug != nil {
		if err := mcpCheckSlug(*in.Slug); err != nil {
			return "", err
		}
		if err := runner.PrintStatusDetail(&buf, env.home, stateRoot, *in.Slug); err != nil {
			return "", err
		}
		return buf.String(), nil
	}
	if err := runner.PrintStatusTable(&buf, env.home, stateRoot, runner.StatusTableOptions{All: in.All, Repo: in.Repo}); err != nil {
		return "", err
	}
	return buf.String(), nil
}

type mcpListSpecsIn struct {
	Stage string `json:"stage,omitempty" jsonschema:"draft, ready or done; default all three"`
}

type mcpSpecInfo struct {
	Slug      string `json:"slug"`
	Stage     string `json:"stage"`
	Created   string `json:"created,omitempty"`
	Repo      string `json:"repo,omitempty"`
	Verify    string `json:"verify,omitempty"`
	DependsOn string `json:"depends_on,omitempty"`
}

const mcpDoneLimit = 20

func mcpStageDir(h, stage string) string {
	switch stage {
	case "draft":
		return home.DraftDir(h)
	case "ready":
		return home.ReadyDir(h)
	}
	return home.DoneDir(h)
}

func mcpListSpecs(ctx context.Context, env *mcpEnv, in mcpListSpecsIn) (string, error) {
	stages := []string{"draft", "ready", "done"}
	switch in.Stage {
	case "":
	case "draft", "ready", "done":
		stages = []string{in.Stage}
	default:
		return "", fmt.Errorf("stage must be draft, ready or done")
	}
	out := []mcpSpecInfo{}
	for _, stage := range stages {
		dir := mcpStageDir(env.home, stage)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		type ent struct {
			slug string
			path string
			mod  int64
		}
		var found []ent
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.EqualFold(filepath.Ext(name), ".md") {
				continue
			}
			slug := strings.TrimSuffix(name, filepath.Ext(name))
			if !home.ValidSlug(slug) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			found = append(found, ent{slug, filepath.Join(dir, name), info.ModTime().UnixNano()})
		}
		if stage == "done" {
			sort.Slice(found, func(i, j int) bool { return found[i].mod > found[j].mod })
			if len(found) > mcpDoneLimit {
				found = found[:mcpDoneLimit]
			}
		} else {
			sort.Slice(found, func(i, j int) bool { return found[i].slug < found[j].slug })
		}
		for _, f := range found {
			data, err := runner.ReadScaffold(f.path)
			if err != nil {
				continue
			}
			fm := home.ParseFrontmatter([]byte(data))
			get := func(k string) string { return home.Unquote(strings.TrimSpace(fm[k])) }
			out = append(out, mcpSpecInfo{
				Slug: f.slug, Stage: stage,
				Created: get("created"), Repo: get("repo"), Verify: get("verify"), DependsOn: get("depends_on"),
			})
		}
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

type mcpReadSpecIn struct {
	Slug  string `json:"slug" jsonschema:"spec slug"`
	Stage string `json:"stage,omitempty" jsonschema:"draft, ready or done; default searches draft, ready, then done"`
}

func mcpReadSpec(ctx context.Context, env *mcpEnv, in mcpReadSpecIn) (string, error) {
	if err := mcpCheckSlug(in.Slug); err != nil {
		return "", err
	}
	stages := []string{"draft", "ready", "done"}
	switch in.Stage {
	case "":
	case "draft", "ready", "done":
		stages = []string{in.Stage}
	default:
		return "", fmt.Errorf("stage must be draft, ready or done")
	}
	for _, stage := range stages {
		if p, ok := home.FindFold(mcpStageDir(env.home, stage), in.Slug+".md"); ok {
			return runner.ReadScaffold(p)
		}
	}
	return "", fmt.Errorf("no spec named %s", in.Slug)
}

func mcpSpecTemplate(ctx context.Context, env *mcpEnv, in mcpNoInput) (string, error) {
	return home.ReadTemplate(env.home)
}
