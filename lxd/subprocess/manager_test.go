//go:build !windows

package subprocess

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProcessInRoot(t *testing.T) {
	dir := t.TempDir()
	rootDir := filepath.Join(dir, "root")
	err := os.Mkdir(rootDir, 0700)
	if err != nil {
		t.Fatal(err)
	}

	root, err := os.OpenRoot(rootDir)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = root.Close() }()

	p, err := NewProcessInRoot("true", nil, root, "out.log", "out.log")
	if err != nil {
		t.Fatalf("Failed creating process: %v", err)
	}

	_, err = os.Stat(filepath.Join(rootDir, "out.log"))
	if err != nil {
		t.Errorf("Expected the output file to be created inside the root: %v", err)
	}

	p.PID = os.Getpid()
	err = p.SaveInRoot(root, "proc.pid")
	if err != nil {
		t.Fatalf("Failed saving process: %v", err)
	}

	imported, err := ImportProcessFromRoot(root, "proc.pid")
	if err != nil {
		t.Fatalf("Failed importing process: %v", err)
	}

	if imported.PID != p.PID {
		t.Errorf("Expected PID %d, got %d", p.PID, imported.PID)
	}

	// Names leading outside of the root are rejected.
	err = os.WriteFile(filepath.Join(dir, "outside.pid"), []byte("pid: 1\n"), 0600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = ImportProcessFromRoot(root, "../outside.pid")
	if err == nil {
		t.Error("Expected importing a PID file outside of the root to fail")
	}

	err = p.SaveInRoot(root, "../escaped.pid")
	if err == nil {
		t.Error("Expected saving a PID file outside of the root to fail")
	}

	_, err = NewProcessInRoot("true", nil, root, "../escaped.log", "")
	if err == nil {
		t.Error("Expected creating an output file outside of the root to fail")
	}

	for _, name := range []string{"escaped.pid", "escaped.log"} {
		_, err = os.Stat(filepath.Join(dir, name))
		if !os.IsNotExist(err) {
			t.Errorf("Expected %q not to be created outside of the root: %v", name, err)
		}
	}
}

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
