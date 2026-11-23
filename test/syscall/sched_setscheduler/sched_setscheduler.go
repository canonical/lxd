package main

import (
	"fmt"
	"log"
	"os"
	"runtime"
	"strconv"
	"unsafe"

	"golang.org/x/sys/unix"
)

// schedParam mirrors the kernel's struct sched_param.
type schedParam struct {
	priority int32
}

func main() {
	if len(os.Args) != 3 {
		log.Fatalf("Usage: %s <pid> <policy>", os.Args[0])
	}

	pid, err := strconv.Atoi(os.Args[1])
	if err != nil {
		log.Fatalf("Invalid pid %q: %v", os.Args[1], err)
	}

	policy, err := strconv.Atoi(os.Args[2])
	if err != nil {
		log.Fatalf("Invalid policy %q: %v", os.Args[2], err)
	}

	// pid 0 means calling thread, keep it on the same one
	runtime.LockOSThread()

	param := schedParam{}
	_, _, errno := unix.Syscall(unix.SYS_SCHED_SETSCHEDULER, uintptr(pid), uintptr(policy), uintptr(unsafe.Pointer(&param)))
	if errno != 0 {
		log.Fatalf("Failed setting scheduling policy of pid %d: %v", pid, errno)
	}

	current, _, errno := unix.Syscall(unix.SYS_SCHED_GETSCHEDULER, uintptr(pid), 0, 0)
	if errno != 0 {
		log.Fatalf("Failed getting scheduling policy of pid %d: %v", pid, errno)
	}

	fmt.Println(current)
}
