package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jwbonnell/nightshift/internal/home"
)

func newMCPTestClient(t *testing.T, h string) *mcp.ClientSession {
	t.Helper()
	env := &mcpEnv{home: h, profile: mcpProfile, stderr: os.Stderr}
	srv := newMCPServer(env)
	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func TestMCPInstructionsAreGuide(t *testing.T) {
	cs := newMCPTestClient(t, t.TempDir())
	if got := cs.InitializeResult().Instructions; got != home.Guide() {
		t.Fatalf("instructions differ from guide")
	}
}

func TestMCPListsDesktopTools(t *testing.T) {
	cs := newMCPTestClient(t, t.TempDir())
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var got, want []string
	for _, tl := range res.Tools {
		got = append(got, tl.Name)
	}
	for _, tl := range mcpTools {
		if tl.hasProfile("desktop") {
			want = append(want, tl.Name)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
	for _, n := range want {
		found := false
		for _, g := range got {
			found = found || g == n
		}
		if !found {
			t.Fatalf("tools = %v, want %v", got, want)
		}
	}
}

func TestMCPAuditLog(t *testing.T) {
	h := t.TempDir()
	cs := newMCPTestClient(t, h)
	for i := 0; i < 2; i++ {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "guide"})
		if err != nil || res.IsError {
			t.Fatalf("guide: %v %+v", err, res)
		}
	}
	p := filepath.Join(home.LogsDir(h), "mcp.log")
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", st.Mode().Perm())
	}
	b, _ := os.ReadFile(p)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %d", len(lines))
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatal(err)
	}
	if rec["tool"] != "guide" || rec["profile"] != "desktop" || rec["ok"] != true {
		t.Fatalf("rec = %v", rec)
	}
}

func TestRedactArgsContent(t *testing.T) {
	args := redactArgs(json.RawMessage(`{"slug":"a","content":"secret body"}`))
	c, ok := args["content"].(map[string]any)
	if !ok || c["bytes"] != 11 || len(c["sha256"].(string)) != 64 {
		t.Fatalf("args = %v", args)
	}
	if strings.Contains(strings.ToLower(toJSON(args)), "secret") {
		t.Fatal("content leaked")
	}
}

func toJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestMCPStdoutGuard(t *testing.T) {
	r, w, _ := os.Pipe()
	origOut := os.Stdout
	os.Stdout = w
	t.Cleanup(func() { os.Stdout = origOut })
	got := guardStdout()
	if got != w {
		t.Fatal("guardStdout did not return original stdout")
	}
	if os.Stdout != os.Stderr {
		t.Fatal("os.Stdout not pointed at stderr")
	}
	w.Close()
	r.Close()
}

func TestMCPExtraArgUsage(t *testing.T) {
	var out, errb strings.Builder
	if got := dispatch([]string{"mcp", "x"}, &out, &errb, strings.NewReader("")); got != 2 {
		t.Fatalf("exit = %d", got)
	}
	if !strings.Contains(errb.String(), "usage: nightshift mcp") {
		t.Fatalf("stderr = %q", errb.String())
	}
}

// mcpFixtureHome builds a temp home with drafts, ready and done specs and a
// fake run.json for slug "run-a".
func mcpFixtureHome(t *testing.T) string {
	t.Helper()
	h := t.TempDir()
	spec := func(dir, slug, extra string) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		body := "---\ntype: spec\ncreated: 2026-01-02T03:04:05Z\nrepo: ~/dev/x\nverify: make test\n" + extra + "---\n\n# " + slug + "\n"
		if err := os.WriteFile(filepath.Join(dir, slug+".md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	spec(home.DraftDir(h), "draft-a", "")
	spec(home.ReadyDir(h), "run-a", "depends_on: draft-a\n")
	spec(home.DoneDir(h), "done-a", "")
	rd := filepath.Join(home.RunsDir(h), "run-a")
	if err := os.MkdirAll(rd, 0o755); err != nil {
		t.Fatal(err)
	}
	rj := `{"slug":"run-a","status":"planned","repo":"~/dev/x"}`
	if err := os.WriteFile(filepath.Join(rd, "run.json"), []byte(rj), 0o644); err != nil {
		t.Fatal(err)
	}
	return h
}

func mcpCall(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String(), res.IsError
}

func TestGuideMentionsRules(t *testing.T) {
	g := home.Guide()
	for _, want := range []string{"run <slug> --plan-only", "already lints"} {
		if !strings.Contains(g, want) {
			t.Errorf("guide missing %q", want)
		}
	}
	for _, tl := range mcpTools {
		if !strings.Contains(g, tl.Name) {
			t.Errorf("guide missing tool %q", tl.Name)
		}
	}
}

func TestMCPStatus(t *testing.T) {
	cs := newMCPTestClient(t, mcpFixtureHome(t))
	out, isErr := mcpCall(t, cs, "status", nil)
	if isErr || !strings.Contains(out, "run-a") {
		t.Fatalf("table = %q err=%v", out, isErr)
	}
	out, isErr = mcpCall(t, cs, "status", map[string]any{"slug": "run-a"})
	if isErr || !strings.Contains(out, "status:") || !strings.Contains(out, "next:") {
		t.Fatalf("detail = %q err=%v", out, isErr)
	}
	out, isErr = mcpCall(t, cs, "status", map[string]any{"slug": "nope"})
	if !isErr || out == "" {
		t.Fatalf("missing run: %q err=%v", out, isErr)
	}
}

func TestMCPListSpecs(t *testing.T) {
	cs := newMCPTestClient(t, mcpFixtureHome(t))
	out, isErr := mcpCall(t, cs, "list_specs", nil)
	if isErr {
		t.Fatal(out)
	}
	var got []mcpSpecInfo
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Slug != "draft-a" || got[0].Stage != "draft" || got[1].Stage != "ready" || got[2].Stage != "done" {
		t.Fatalf("got = %+v", got)
	}
	if got[1].DependsOn != "draft-a" || got[1].Verify != "make test" || got[1].Repo != "~/dev/x" || got[1].Created == "" {
		t.Fatalf("ready = %+v", got[1])
	}
	out, _ = mcpCall(t, cs, "list_specs", map[string]any{"stage": "ready"})
	got = nil
	_ = json.Unmarshal([]byte(out), &got)
	if len(got) != 1 || got[0].Slug != "run-a" {
		t.Fatalf("ready only = %+v", got)
	}
	if _, isErr := mcpCall(t, cs, "list_specs", map[string]any{"stage": "bogus"}); !isErr {
		t.Fatal("bogus stage accepted")
	}
}

func TestMCPListSpecsDoneCap(t *testing.T) {
	h := mcpFixtureHome(t)
	for i := 0; i < 25; i++ {
		p := filepath.Join(home.DoneDir(h), fmt.Sprintf("d%02d.md", i))
		_ = os.WriteFile(p, []byte("---\ntype: spec\n---\n"), 0o644)
	}
	cs := newMCPTestClient(t, h)
	out, _ := mcpCall(t, cs, "list_specs", map[string]any{"stage": "done"})
	var got []mcpSpecInfo
	_ = json.Unmarshal([]byte(out), &got)
	if len(got) != 20 {
		t.Fatalf("done = %d", len(got))
	}
}

func TestMCPReadSpec(t *testing.T) {
	cs := newMCPTestClient(t, mcpFixtureHome(t))
	for slug, want := range map[string]string{"draft-a": "# draft-a", "run-a": "# run-a", "done-a": "# done-a"} {
		out, isErr := mcpCall(t, cs, "read_spec", map[string]any{"slug": slug})
		if isErr || !strings.Contains(out, want) {
			t.Fatalf("%s = %q err=%v", slug, out, isErr)
		}
	}
	out, isErr := mcpCall(t, cs, "read_spec", map[string]any{"slug": "run-a", "stage": "draft"})
	if !isErr || out != "no spec named run-a" {
		t.Fatalf("staged miss = %q", out)
	}
	out, isErr = mcpCall(t, cs, "read_spec", map[string]any{"slug": "zzz"})
	if !isErr || out != "no spec named zzz" {
		t.Fatalf("miss = %q", out)
	}
}

func TestMCPSpecTemplate(t *testing.T) {
	h := mcpFixtureHome(t)
	cs := newMCPTestClient(t, h)
	want, err := home.ReadTemplate(h)
	if err != nil {
		t.Fatal(err)
	}
	out, isErr := mcpCall(t, cs, "spec_template", nil)
	if isErr || out != want {
		t.Fatalf("template mismatch err=%v", isErr)
	}
}

func TestMCPStatusInvalidSlug(t *testing.T) {
	cs := newMCPTestClient(t, mcpFixtureHome(t))
	for _, s := range []string{"../holdout/x", "A B", ""} {
		out, isErr := mcpCall(t, cs, "status", map[string]any{"slug": s})
		if !isErr || !strings.Contains(out, "invalid slug") {
			t.Fatalf("%q: %q err=%v", s, out, isErr)
		}
	}
}
