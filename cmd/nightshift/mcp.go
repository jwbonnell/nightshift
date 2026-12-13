package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jwbonnell/nightshift/internal/home"
)

// mcpProfile is the only profile that exists today; the server registers
// just the tools whose Profiles include it.
const mcpProfile = "desktop"

// mcpEnv is what every tool handler gets: the resolved home, the profile
// and the audit log.
type mcpEnv struct {
	home    string
	profile string
	stderr  io.Writer

	auditMu   sync.Mutex
	auditWarn sync.Once
}

// cmdMCP serves nightshift over stdio until stdin closes or a signal.
func cmdMCP(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintln(stderr, "usage: nightshift mcp")
		return 2
	}
	h, ok := resolveHome(stderr)
	if !ok {
		return 1
	}
	// dispatch's stdout is ignored on purpose: the transport owns the real
	// stdout file, and os.Stdout is pointed at stderr so strays can't leak.
	transportOut := guardStdout()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	env := &mcpEnv{home: h, profile: mcpProfile, stderr: stderr}
	srv := newMCPServer(env)
	err := srv.Run(ctx, &mcp.IOTransport{Reader: os.Stdin, Writer: transportOut})
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) {
		fmt.Fprintf(stderr, "nightshift: mcp: %v\n", err)
		return 1
	}
	return 0
}

// guardStdout returns the original stdout for the transport and points
// os.Stdout at stderr.
func guardStdout() *os.File {
	orig := os.Stdout
	os.Stdout = os.Stderr
	return orig
}

// newMCPServer builds a server with the registry's tools for env.profile.
func newMCPServer(env *mcpEnv) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "nightshift", Version: version},
		&mcp.ServerOptions{Instructions: home.Guide()})
	for i := range mcpTools {
		t := &mcpTools[i]
		if t.hasProfile(env.profile) {
			t.bind(srv, env, t)
		}
	}
	return srv
}

// redactArgs decodes raw tool arguments for the audit log, replacing a
// content field with its size and hash.
func redactArgs(raw json.RawMessage) map[string]any {
	args := map[string]any{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &args)
	}
	if s, ok := args["content"].(string); ok {
		sum := sha256.Sum256([]byte(s))
		args["content"] = map[string]any{"bytes": len(s), "sha256": hex.EncodeToString(sum[:])}
	}
	return args
}

// audit appends one JSON line to <Home>/logs/mcp.log. A write failure is
// reported once on stderr and never fails the call.
func (e *mcpEnv) audit(tool string, raw json.RawMessage, ok bool, d time.Duration) {
	line, err := json.Marshal(map[string]any{
		"time":    time.Now().Format(time.RFC3339),
		"profile": e.profile,
		"tool":    tool,
		"args":    redactArgs(raw),
		"ok":      ok,
		"ms":      d.Milliseconds(),
	})
	if err == nil {
		e.auditMu.Lock()
		err = appendAudit(home.LogsDir(e.home), append(line, '\n'))
		e.auditMu.Unlock()
	}
	if err != nil {
		e.auditWarn.Do(func() { fmt.Fprintf(e.stderr, "nightshift mcp: audit log: %v\n", err) })
	}
}

func appendAudit(dir string, line []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "mcp.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	_, err = f.Write(line)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
