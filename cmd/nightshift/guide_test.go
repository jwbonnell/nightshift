package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/jwbonnell/nightshift/internal/home"
)

func TestGuideCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if got := dispatch([]string{"guide"}, &stdout, &stderr, strings.NewReader("")); got != 0 {
		t.Fatalf("exit = %d, want 0", got)
	}
	if stdout.String() != home.Guide() {
		t.Fatalf("stdout is not home.Guide()")
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q", stderr.String())
	}

	stdout.Reset()
	if got := dispatch([]string{"guide", "extra"}, &stdout, &stderr, strings.NewReader("")); got != 2 {
		t.Fatalf("exit = %d, want 2", got)
	}
	if !strings.Contains(stderr.String(), "usage: nightshift guide") || stdout.Len() != 0 {
		t.Fatalf("stdout = %q stderr = %q", stdout.String(), stderr.String())
	}
}
