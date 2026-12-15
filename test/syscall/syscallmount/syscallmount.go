// Command syscallmount calls mount(2) directly with the given file system type, source and target,
// optionally from a new user namespace in which the caller is root. With --userns the mount
// namespace is kept, so the new user namespace does not own it. With --userns-mntns a new mount
// namespace owned by the new user namespace is created too.
package main

import (
	"log"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

func main() {
	args := os.Args[1:]
	if len(args) == 4 && (args[0] == "--userns" || args[0] == "--userns-mntns") {
		cloneFlags := uintptr(syscall.CLONE_NEWUSER)
		if args[0] == "--userns-mntns" {
			cloneFlags |= syscall.CLONE_NEWNS
		}

		// Re-run without the flag from a new user namespace mapping the caller to root.
		cmd := exec.Command("/proc/self/exe", args[1:]...)
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:  cloneFlags,
			UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
			// Like a nested container, and as attaching to the user namespace drops the groups.
			GidMappingsEnableSetgroups: true,
		}

		err := cmd.Run()
		if err != nil {
			log.Fatalf("Failed running in a new user namespace: %v", err)
		}

		return
	}

	if len(args) != 3 {
		log.Fatalf("Usage: %s [--userns|--userns-mntns] <fstype> <source> <target>", os.Args[0])
	}

	err := unix.Mount(args[1], args[2], args[0], 0, "")
	if err != nil {
		log.Fatalf("Failed mounting %q on %q: %v", args[1], args[2], err)
	}
}
