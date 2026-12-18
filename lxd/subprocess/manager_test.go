//go:build !windows

package subprocess

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestProcessSetEnvHelper(t *testing.T) {
	if os.Getenv("LXD_TEST_SUBPROCESS_ENV_HELPER") != "1" {
		return
	}

	for _, entry := range os.Environ() {
		_, _ = fmt.Fprintln(os.Stdout, entry)
	}
}

func TestProcessSetEnv(t *testing.T) {
	t.Setenv("LXD_SUBPROCESS_INHERITED", "present")

	var out bytes.Buffer
	p := NewProcessWithFds(os.Args[0], []string{"-test.run=^TestProcessSetEnvHelper$"}, nil, &nopWriteCloser{&out}, nil)
	p.SetEnv([]string{"LXD_TEST_SUBPROCESS_ENV_HELPER=1", "LXD_SUBPROCESS_CUSTOM=expected"})

	err := p.Start(context.Background())
	if err != nil {
		t.Fatalf("Failed starting process: %v", err)
	}

	_, err = p.Wait(context.Background())
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}

	got := out.String()
	if !strings.Contains(got, "LXD_SUBPROCESS_CUSTOM=expected\n") {
		t.Errorf("Expected custom variable in child environment, got:\n%s", got)
	}

	if strings.Contains(got, "LXD_SUBPROCESS_INHERITED=") {
		t.Errorf("Expected inherited variable to be omitted, got:\n%s", got)
	}
}

type nopWriteCloser struct {
	*bytes.Buffer
}

func (*nopWriteCloser) Close() error {
	return nil
}
