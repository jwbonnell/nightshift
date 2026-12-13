package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jwbonnell/nightshift/internal/home"
)

type mcpWriteDraftIn struct {
	Slug      string `json:"slug" jsonschema:"draft slug"`
	Content   string `json:"content" jsonschema:"full spec text, starting with a --- frontmatter block containing type: spec"`
	Overwrite bool   `json:"overwrite,omitempty" jsonschema:"replace an existing draft"`
}

// hasSpecFrontmatter reports whether content opens with a --- block that
// contains a `type: spec` line.
func hasSpecFrontmatter(content string) bool {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return false
	}
	for _, l := range lines[1:] {
		l = strings.TrimSpace(l)
		if l == "---" {
			return false
		}
		if l == "type: spec" {
			return true
		}
	}
	return false
}

func mcpWriteDraft(ctx context.Context, env *mcpEnv, in mcpWriteDraftIn) (string, error) {
	if err := mcpCheckSlug(in.Slug); err != nil {
		return "", err
	}
	for _, st := range []struct{ name, dir string }{
		{"ready", home.ReadyDir(env.home)},
		{"done", home.DoneDir(env.home)},
	} {
		if _, ok := home.FindFold(st.dir, in.Slug+".md"); ok {
			return "", fmt.Errorf("spec %s is already in %s — edit it there by hand", in.Slug, st.name)
		}
	}
	dir := home.DraftDir(env.home)
	if _, ok := home.FindFold(dir, in.Slug+".md"); ok && !in.Overwrite {
		return "", fmt.Errorf("draft %s exists — pass overwrite to replace it", in.Slug)
	}
	if !hasSpecFrontmatter(in.Content) {
		return "", fmt.Errorf("content must start with spec frontmatter (type: spec)")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".write-draft-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(in.Content); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return "", err
	}
	path := filepath.Join(dir, in.Slug+".md")
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", err
	}
	return path + "\nnext: lint it, then ready it\n", nil
}
