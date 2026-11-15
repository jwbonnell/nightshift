//go:build linux

package runner

import (
	"context"
	"testing"
)

func TestNewChildCmdOwnProcessGroup(t *testing.T) {
	cmd := newChildCmd(context.Background(), "/bin/true", []string{"x"})
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatalf("SysProcAttr = %+v, want Setpgid", cmd.SysProcAttr)
	}
}
