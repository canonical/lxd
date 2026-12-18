//go:build linux && sparc64

package ucred

// soPeerPidFd is SO_PEERPIDFD, which golang.org/x/sys/unix does not define in the version used here.
const soPeerPidFd = 0x56
