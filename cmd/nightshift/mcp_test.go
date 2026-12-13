package main

import (
	"context"
	"encoding/json"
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
