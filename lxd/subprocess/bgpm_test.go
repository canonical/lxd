//go:build !windows

package subprocess

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSignalHandling(t *testing.T) {
	var a []string
	a = append(a, "testscript/signal.sh")
	var file *os.File
	p, err := NewProcess("sh", a, "testscript/signal_out.txt", "")

	if err != nil {
		t.Error("Failed process creation: ", err)
	}

	err = p.Start(context.Background())
	if err != nil {
		t.Error("Failed to start process ", err)
	}

	time.Sleep(2 * time.Second)
	err = p.Reload()
	if err != nil {
		t.Error("Unable to Reload process: ", err)
	}

	time.Sleep(2 * time.Second)
	err = p.Signal(10)
	if err != nil {
		t.Error("Unable to Signal process: ", err)
	}

	ecode, err := p.Wait(context.Background())
	if err == nil {
		t.Error("Did not exit with an error")
	} else if ecode != 1 {
		t.Error("Exit code is not 1: ", ecode)
	}

	file, err = os.OpenFile("testscript/signal_out.txt", os.O_RDWR, 0644)
	if err != nil {
		t.Error("Could not open file ", err)
	}

	defer func() { _ = file.Close() }()

	var text = make([]byte, 1024)
	for {
		_, err = file.Read(text)
		// Break if finally arrived at end of file
		if err == io.EOF {
			break
		}

		// Break if error occurred
		if err != nil && err != io.EOF {
			t.Error("Error in reading file ", err)
		}
	}

	if !strings.Contains(string(text), "Called with signal 1") {
		t.Errorf("Reload failed. File output mismatch. Got %s", string(text))
	}

	if !strings.Contains(string(text), "Called with signal 10") {
		t.Errorf("Signal failed. File output mismatch. Got %s", string(text))
	}

	err = os.Remove("testscript/signal_out.txt")
	if err != nil {
		t.Error("Could not delete file ", err)
	}
}

// tests newprocess, start, stop, save, import, restart, wait.
func TestStopRestart(t *testing.T) {
	var a []string
	a = append(a, "testscript/stoprestart.sh")

	p, err := NewProcess("sh", a, "", "")
	if err != nil {
		t.Error("Failed process creation: ", err)
	}

	err = p.Start(context.Background())
	if err != nil {
		t.Error("Failed to start process: ", err)
	}

	err = p.Stop()
	if err != nil {
		t.Error("Failed to stop process: ", err)
	}

	err = p.Save("testscript/test2.yaml")
	if err != nil {
		t.Error("Failed to save process: ", err)
	}

	p, err = ImportProcess("testscript/test2.yaml")
	if err != nil {
		t.Error("Failed to import process: ", err)
	}

	err = p.Start(context.Background())
	if err != nil {
		t.Error("Failed to start process: ", err)
	}

	err = p.Restart(context.Background())
	if err != nil {
		t.Error("Failed to restart process: ", err)
	}

	exitcode, err := p.Wait(context.Background())
	if err != nil {
		t.Error("Could not wait for process: ", err)
	} else if exitcode != 0 {
		t.Errorf("Exit code expected to be 0 but got %d", exitcode)
	}

	err = os.Remove("testscript/test2.yaml")
	if err != nil {
		t.Error("Could not delete file: ", err)
	}
}

func TestProcessStartWaitExit(t *testing.T) {
	var a []string
	var file *os.File
	var exp string
	var text []byte
	a = append(a, "testscript/exit1.sh")
	p, err := NewProcess("sh", a, "testscript/out.txt", "")
	if err != nil {
		t.Error("Failed process creation: ", err)
	}

	err = p.Start(context.Background())
	if err != nil {
		t.Error("Failed to start process: ", err)
	}

	ecode, err := p.Wait(context.Background())
	if err == nil {
		t.Error("Did not exit with an error")
	} else if ecode != 1 {
		t.Error("Exit code is not 1: ", ecode)
	}

	file, err = os.OpenFile("testscript/out.txt", os.O_RDWR, 0644)
	if err != nil {
		t.Error("Could not open file: ", err)
	}

	defer func() { _ = file.Close() }()

	exp = "hello again\nwaiting now\n"
	// Read file, line by line
	text = make([]byte, len(exp))
	for {
		_, err = file.Read(text)
		// Break if finally arrived at end of file
		if err == io.EOF {
			break
		}
		// Break if error occurred
		if err != nil && err != io.EOF {
			t.Error("Error reading file: ", err)
		}
	}

	if string(text) != exp {
		t.Errorf("File output mismatch Expected %s got %s", "hello again\nwaiting now\n", string(text))
	}

	// Cleanup
	err = os.Remove("testscript/out.txt")
	if err != nil {
		t.Error("Could not delete file: ", err)
	}
}

// TestNewProcessFromPID checks that a record of a process started outside of this package
// only ever signals that process once imported.
func TestNewProcessFromPID(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	err := cmd.Start()
	if err != nil {
		t.Fatal("Failed starting process: ", err)
	}

	t.Cleanup(func() { _ = cmd.Process.Kill() })

	record, err := NewProcessFromPID(cmd.Path, cmd.Args[1:], cmd.Process.Pid)
	if err != nil {
		t.Fatal("Failed creating process record from PID: ", err)
	}

	if record.StartTime == 0 || record.BootID == "" {
		t.Fatal("Process identity was not recorded")
	}

	path := filepath.Join(t.TempDir(), "proc.yaml")
	signal := func(record *Process) error {
		err := record.Save(path)
		if err != nil {
			t.Fatal("Failed saving process: ", err)
		}

		imp, err := ImportProcess(path)
		if err != nil {
			t.Fatal("Failed importing process: ", err)
		}

		return imp.Signal(int64(syscall.SIGKILL))
	}

	// A record of an earlier process with the same PID must not reach the process.
	record.StartTime--
	err = signal(record)
	if !errors.Is(err, ErrNotRunning) {
		t.Fatal("Expected ErrNotRunning for a mismatched start time, got: ", err)
	}

	record.StartTime++
	bootID := record.BootID
	record.BootID = "00000000-dead-beef-0000-000000000000"
	err = signal(record)
	if !errors.Is(err, ErrNotRunning) {
		t.Fatal("Expected ErrNotRunning for a mismatched boot ID, got: ", err)
	}

	// The record of the process itself must reach it.
	record.BootID = bootID
	err = signal(record)
	if err != nil {
		t.Fatal("Failed signaling process through its record: ", err)
	}

	err = cmd.Wait()
	if err == nil {
		t.Fatal("Expected process to have been killed")
	}

	// Recording an exited or invalid PID must fail closed rather than omitting identity fields.
	_, err = NewProcessFromPID(cmd.Path, cmd.Args[1:], cmd.Process.Pid)
	if err == nil {
		t.Fatal("Expected error for exited PID")
	}

	_, err = NewProcessFromPID("nonexistent", nil, -1)
	if err == nil {
		t.Fatal("Expected error for invalid PID")
	}
}
