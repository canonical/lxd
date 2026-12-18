// Command setxattr sets the trusted.overlay.opaque extended attribute to "y" on the given path,
// or prints its value when called with "get"
package main

import (
	"fmt"
	"log"
	"os"

	"golang.org/x/sys/unix"
)

const xattrName = "trusted.overlay.opaque"

func main() {
	if len(os.Args) != 2 && (len(os.Args) != 3 || os.Args[2] != "get") {
		log.Fatalf("Usage: %s <path> [get]", os.Args[0])
	}

	path := os.Args[1]

	if len(os.Args) == 3 {
		buf := make([]byte, 64)
		n, err := unix.Getxattr(path, xattrName, buf)
		if err != nil {
			log.Fatalf("Failed getting xattr %q: %v", path, err)
		}

		fmt.Printf("%s\n", buf[:n])
		return
	}

	err := unix.Setxattr(path, xattrName, []byte("y"), 0)
	if err != nil {
		log.Fatalf("Failed setting xattr %q: %v", path, err)
	}
}
