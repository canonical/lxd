// Command threadmknod creates a /dev/null style character device node at the given path from a
// thread other than the main one, so that the caller's thread ID differs from its process ID.
package main

import (
	"errors"
	"log"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

func init() {
	// Keep the main goroutine on the main thread so that the goroutine below gets another one.
	runtime.LockOSThread()
}

func main() {
	if len(os.Args) != 2 {
		log.Fatal("Usage: threadmknod <path>")
	}

	errCh := make(chan error, 1)

	go func() {
		// The main thread is taken, so this pins the goroutine to a different one.
		runtime.LockOSThread()

		if unix.Gettid() == unix.Getpid() {
			errCh <- errors.New("Running on the main thread")
			return
		}

		errCh <- unix.Mknod(os.Args[1], unix.S_IFCHR|0o666, int(unix.Mkdev(1, 3)))
	}()

	err := <-errCh
	if err != nil {
		log.Fatal(err)
	}
}
