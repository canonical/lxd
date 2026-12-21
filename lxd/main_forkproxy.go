package main

/*
#include "config.h"

#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <sched.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/epoll.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <sys/wait.h>
#include <unistd.h>

#include "lxd.h"
#include "macro.h"
#include "memory_utils.h"
#include "process_utils.h"

int whoami = -ESRCH;
int proc_self_fd = -1;

#define FORKPROXY_CHILD 1
#define FORKPROXY_PARENT 0
#define FORKPROXY_UDS_SOCK_FD_NUM 200

static int switch_uid_gid(uint32_t uid, uint32_t gid)
{
	if (setgid((gid_t)gid) < 0)
		return -1;

	if (setuid((uid_t)uid) < 0)
		return -1;

	return 0;
}

static int lxc_epoll_wait_nointr(int epfd, struct epoll_event* events,
				 int maxevents, int timeout)
{
	int ret;
again:
	ret = epoll_wait(epfd, events, maxevents, timeout);
	if (ret < 0 && errno == EINTR)
		goto again;
	return ret;
}

static void *async_wait_kludge(void *args)
{
	pid_t pid = PTR_TO_INT(args);

	wait_for_pid(pid);
	return NULL;
}

#define LISTEN_NEEDS_MNTNS 1U
#define CONNECT_NEEDS_MNTNS 2U

void forkproxy(void)
{
	unsigned int needs_mntns = 0;
	int connect_pid, connect_pidfd, listen_pid, listen_pidfd;
	size_t unix_prefix_len = sizeof("unix:") - 1;
	ssize_t ret;
	pid_t pid;
	char *connect_addr, *cur, *listen_addr;
	int sk_fds[2] = {-EBADF, -EBADF};

	// Get the pid
	cur = advance_arg(false);
	if (cur == NULL ||
	    (strcmp(cur, "--help") == 0 || strcmp(cur, "--version") == 0 ||
	     strcmp(cur, "-h") == 0))
		_exit(EXIT_FAILURE);

	listen_pid = atoi(advance_arg(true));
	listen_pidfd = atoi(advance_arg(true));
	listen_addr = advance_arg(true);
	connect_pid = atoi(advance_arg(true));
	connect_pidfd = atoi(advance_arg(true));
	connect_addr = advance_arg(true);

	if (strncmp(listen_addr, "udp:", sizeof("udp:") - 1) == 0 &&
	    strncmp(connect_addr, "udp:", sizeof("udp:") - 1) != 0) {
		    fprintf(stderr, "Error: Proxying from udp to non-udp protocol is not supported\n");
		    _exit(EXIT_FAILURE);
	}

	// We only need to attach to the mount namespace for
	// non-abstract unix sockets.
	if ((strncmp(listen_addr, "unix:", unix_prefix_len) == 0) &&
	    (listen_addr[unix_prefix_len] != '@'))
		    needs_mntns |= LISTEN_NEEDS_MNTNS;

	if ((strncmp(connect_addr, "unix:", unix_prefix_len) == 0) &&
	    (connect_addr[unix_prefix_len] != '@'))
		    needs_mntns |= CONNECT_NEEDS_MNTNS;

	ret = socketpair(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0, sk_fds);
	if (ret < 0) {
		fprintf(stderr,
			"%s - Failed creating anonymous unix socket pair\n",
			strerror(errno));
		_exit(EXIT_FAILURE);
	}

	pid = fork();
	if (pid < 0) {
		fprintf(stderr, "%s - Failed creating new process\n",
			strerror(errno));
		_exit(EXIT_FAILURE);
	}

	if (pid == 0) {
		int listen_nsfd;

		whoami = FORKPROXY_CHILD;

		// Keep a handle to /proc/self/fd before entering the listener namespaces,
		// as the listener mount namespace may not have /proc mounted.
		proc_self_fd = open("/proc/self/fd", O_RDONLY | O_DIRECTORY | O_CLOEXEC);

		ret = close(sk_fds[0]);
		if (ret < 0)
			fprintf(stderr, "%s - Failed closing fd %d\n",
				strerror(errno), sk_fds[0]);

		listen_nsfd = pidfd_nsfd(listen_pidfd, listen_pid);
		if (listen_nsfd < 0) {
			fprintf(stderr, "Error: %m - Failed safelying open namespace file descriptor based on pidfd %d\n", listen_pidfd);
			_exit(EXIT_FAILURE);
		}

		// Attach to the user namespace of the listener
		attach_userns_fd(listen_nsfd);

		// Attach to the network namespace of the listener
		if (!change_namespaces(listen_pidfd, listen_nsfd, CLONE_NEWNET)) {
			fprintf(stderr, "Error: %m - Failed setns to listener network namespace\n");
			_exit(EXIT_FAILURE);
		}

		if ((needs_mntns & LISTEN_NEEDS_MNTNS) && !change_namespaces(listen_pidfd, listen_nsfd, CLONE_NEWNS)) {
			fprintf(stderr, "Error: %m - Failed setns to listener mount namespace\n");
			_exit(EXIT_FAILURE);
		}

		close_prot_errno_disarm(listen_nsfd);
		close_prot_errno_disarm(listen_pidfd);

		ret = dup3(sk_fds[1], FORKPROXY_UDS_SOCK_FD_NUM, O_CLOEXEC);
		if (ret < 0) {
			fprintf(stderr,
				"%s - Failed duplicating fd %d to fd 200\n",
				strerror(errno), sk_fds[1]);
			_exit(EXIT_FAILURE);
		}

		ret = close(sk_fds[1]);
		if (ret < 0)
			fprintf(stderr, "%s - Failed closing fd %d\n",
				strerror(errno), sk_fds[1]);
	} else {
		pthread_t thread;
		int connect_nsfd;

		whoami = FORKPROXY_PARENT;

		ret = close(sk_fds[1]);
		if (ret < 0)
			fprintf(stderr, "%s - Failed closing fd %d\n",
				strerror(errno), sk_fds[1]);

		connect_nsfd = pidfd_nsfd(connect_pidfd, connect_pid);
		if (connect_nsfd < 0) {
			fprintf(stderr, "Error: %m - Failed safelying open namespace file descriptor based on pidfd %d\n", connect_pidfd);
			_exit(EXIT_FAILURE);
		}

		// Attach to the user namespace of the connector
		attach_userns_fd(connect_nsfd);

		// Attach to the network namespace of the connector
		if (!change_namespaces(connect_pidfd, connect_nsfd, CLONE_NEWNET)) {
			fprintf(stderr, "Error: %m - Failed setns to connector network namespace\n");
			_exit(EXIT_FAILURE);
		}

		// Attach to the mount namespace of the connector
		if ((needs_mntns & CONNECT_NEEDS_MNTNS) && !change_namespaces(connect_pidfd, connect_nsfd, CLONE_NEWNS)) {
			fprintf(stderr, "Error: %m - Failed setns to connector mount namespace\n");
			_exit(EXIT_FAILURE);
		}

		close_prot_errno_disarm(connect_nsfd);
		close_prot_errno_disarm(connect_pidfd);

		ret = dup3(sk_fds[0], FORKPROXY_UDS_SOCK_FD_NUM, O_CLOEXEC);
		if (ret < 0) {
			fprintf(stderr,
				"%s - Failed duplicating fd %d to fd 200\n",
				strerror(errno), sk_fds[1]);
			_exit(EXIT_FAILURE);
		}

		ret = close(sk_fds[0]);
		if (ret < 0)
			fprintf(stderr, "%s - Failed closing fd %d\n",
				strerror(errno), sk_fds[0]);

		// Usually we should wait for the child process somewhere here.
		// But we cannot really do this. The listener file descriptors
		// are retrieved in the go runtime but at that point we have
		// already double-fork()ed to daemonize ourselves and so we
		// can't wait on the child anymore after we received the
		// listener fds. On the other hand, if we wait on the child
		// here we wait on the child before the receive. However, if we
		// do this then we can end up in a situation where the socket
		// send buffer is full and we need to retrieve some file
		// descriptors first before we can go on sending more. But this
		// won't be possible because we're waiting before the call to
		// receive the file descriptor in the go runtime. Luckily, we
		// can just rely on init doing it's job and reaping the zombie
		// process. So, technically unsatisfying but pragmatically
		// correct.

		// Create detached waiting thread after all namespace
		// interactions have concluded since some of them require
		// single-threadedness.
		if (pthread_create(&thread, NULL, async_wait_kludge, INT_TO_PTR(pid)) ||
		    pthread_detach(thread)) {
			fprintf(stderr, "%m - Failed creating detached thread\n");
			_exit(EXIT_FAILURE);
		}
	}
}
*/
import "C"

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/daemon"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	_ "github.com/canonical/lxd/lxd/include" // Used by cgo
	"github.com/canonical/lxd/lxd/network"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/netutils"
)

const forkproxyUDSSockFDNum int = C.FORKPROXY_UDS_SOCK_FD_NUM

type cmdForkproxy struct {
	global *cmdGlobal
}

// UDP session tracking (map "client tuple" to udp session).
var udpSessions = map[string]*udpSession{}
var udpSessionsLock sync.Mutex

type udpSession struct {
	client    net.Addr
	target    net.Conn
	timer     *time.Timer
	timerLock sync.Mutex
}

// Command setup network connection proxying.
func (c *cmdForkproxy) Command() *cobra.Command {
	// Main subcommand
	cmd := &cobra.Command{}
	cmd.Use = "forkproxy <listen PID> <listen PidFd> <listen address> <connect PID> <connect PidFd> <connect address> <log path> <pid path> <listen gid> <listen uid> <listen mode> <security gid> <security uid>"
	cmd.Short = "Setup network connection proxying"
	cmd.Long = `Description:
  Setup network connection proxying

  This internal command will spawn a new proxy process for a particular
  container, connecting one side to the host and the other to the
  container.
`
	cmd.Args = cobra.ExactArgs(12)
	cmd.RunE = c.Run
	cmd.Hidden = true

	return cmd
}

func rearmUDPFd(epFd C.int, connFd C.int) {
	var ev C.struct_epoll_event
	ev.events = C.EPOLLIN | C.EPOLLONESHOT
	*(*C.int)(unsafe.Pointer(uintptr(unsafe.Pointer(&ev)) + unsafe.Sizeof(ev.events))) = connFd
	ret := C.epoll_ctl(epFd, C.EPOLL_CTL_MOD, connFd, &ev)
	if ret < 0 {
		fmt.Println("Error: Failed adding listener fd to epoll instance")
	}
}

func listenerInstance(epFd C.int, lAddr *deviceConfig.ProxyAddress, cAddr *deviceConfig.ProxyAddress, connFd C.int, lStruct *lStruct, proxy bool) error {
	// Single or multiple port -> single port
	connectAddr := cAddr.Address
	if cAddr.ConnType != "unix" {
		connectPort := cAddr.Ports[0]
		if lAddr.ConnType != "unix" && cAddr.ConnType != "unix" && len(cAddr.Ports) > 1 {
			// multiple port -> multiple port
			connectPort = cAddr.Ports[(*lStruct).lAddrIndex]
		}

		connectAddr = net.JoinHostPort(cAddr.Address, strconv.FormatUint(connectPort, 10))
	}

	if lAddr.ConnType == "udp" {
		// This only handles udp <-> udp. The C constructor will have verified this before
		go func() {
			srcConn, err := net.FileConn((*lStruct).f)
			if err != nil {
				fmt.Printf("Warning: Failed ring-assemble listener: %v\n", err)
				rearmUDPFd(epFd, connFd)
				return
			}

			dstConn, err := net.Dial(cAddr.ConnType, connectAddr)
			if err != nil {
				fmt.Printf("Warning: Failed connecting to target: %v\n", err)
				rearmUDPFd(epFd, connFd)
				return
			}

			genericRelay(srcConn, dstConn)
			rearmUDPFd(epFd, connFd)
		}()

		return nil
	}

	// Accept a new client
	listener := (*lStruct).lConn
	srcConn, err := (*listener).Accept()
	if err != nil {
		fmt.Printf("Warning: Failed accepting new connection: %v\n", err)
		return err
	}

	dstConn, err := net.Dial(cAddr.ConnType, connectAddr)
	if err != nil {
		_ = srcConn.Close()
		fmt.Printf("Warning: Failed connecting to target: %v\n", err)
		return err
	}

	if proxy && cAddr.ConnType == "tcp" {
		if lAddr.ConnType == "unix" {
			_, _ = dstConn.Write([]byte("PROXY UNKNOWN\r\n"))
		} else {
			cHost, cPort, err := net.SplitHostPort(srcConn.RemoteAddr().String())
			if err != nil {
				return err
			}

			dHost, dPort, err := net.SplitHostPort(srcConn.LocalAddr().String())
			if err != nil {
				return err
			}

			proto := srcConn.LocalAddr().Network()
			proto = strings.ToUpper(proto)
			if strings.Contains(cHost, ":") {
				proto = proto + "6"
			} else {
				proto = proto + "4"
			}

			_, _ = dstConn.Write([]byte("PROXY " + proto + " " + cHost + " " + dHost + " " + cPort + " " + dPort + "\r\n"))
		}
	}

	if cAddr.ConnType == "unix" && lAddr.ConnType == "unix" {
		// Handle OOB if both src and dst are using unix sockets
		go unixRelay(srcConn, dstConn)
	} else {
		go genericRelay(srcConn, dstConn)
	}

	return nil
}

type lStruct struct {
	f          *os.File
	lConn      *net.Listener
	lAddrIndex int
}

// Run executes the fork proxy command.
func (c *cmdForkproxy) Run(cmd *cobra.Command, args []string) error {
	// Only root should run this
	if os.Geteuid() != 0 {
		return errors.New("This must be run as root")
	}

	// Quick checks.
	if len(args) != 12 {
		_ = cmd.Help()

		if len(args) == 0 {
			return nil
		}

		return errors.New("Missing required arguments")
	}

	// Check where we are in initialization
	if C.whoami != C.FORKPROXY_PARENT && C.whoami != C.FORKPROXY_CHILD {
		return errors.New("Failed calling forkproxy constructor")
	}

	listenAddr := args[2]
	lAddr, err := network.ProxyParseAddr(listenAddr)
	if err != nil {
		return err
	}

	connectAddr := args[5]
	cAddr, err := network.ProxyParseAddr(connectAddr)
	if err != nil {
		return err
	}

	if (lAddr.ConnType == "udp" || lAddr.ConnType == "tcp") && cAddr.ConnType == "udp" || cAddr.ConnType == "tcp" {
		err := errors.New("Invalid port range")
		if len(lAddr.Ports) > 1 && len(cAddr.Ports) > 1 && (len(cAddr.Ports) != len(lAddr.Ports)) {
			fmt.Println(err)
			return err
		} else if len(lAddr.Ports) == 1 && len(cAddr.Ports) > 1 {
			fmt.Println(err)
			return err
		}
	}

	if C.whoami == C.FORKPROXY_CHILD {
		defer func() { _ = unix.Close(forkproxyUDSSockFDNum) }()
		if C.proc_self_fd >= 0 {
			defer func() { _ = unix.Close(int(C.proc_self_fd)) }()
		}

		listenAddrGID := -1
		listenAddrUID := -1
		listenAddrMode := -1
		listenDirFd := -1

		if lAddr.ConnType == "unix" && !lAddr.Abstract {
			var listenDir *os.File
			var listenName string

			// Resolve the directory only once, local users may control part of the path.
			for range 10 {
				listenDir, listenName, err = openListenDir(lAddr.Address)
				if !errors.Is(err, os.ErrNotExist) {
					break
				}

				time.Sleep(500 * time.Millisecond)
			}

			if err != nil {
				fmt.Printf("Error: Failed opening listen socket directory: %v\n", err)
				return err
			}

			defer func() { _ = listenDir.Close() }()

			err = listenDir.Chdir()
			if err != nil {
				return err
			}

			listenDirFd = int(listenDir.Fd())

			// The prefix keeps a name starting with "@" from becoming an abstract socket.
			lAddr.Address = "./" + listenName

			err = os.Remove(lAddr.Address)
			if err != nil && !os.IsNotExist(err) {
				return err
			}

			if args[6] != "" {
				listenAddrGID, err = strconv.Atoi(args[6])
				if err != nil {
					return err
				}
			}

			if args[7] != "" {
				listenAddrUID, err = strconv.Atoi(args[7])
				if err != nil {
					return err
				}
			}

			if args[8] != "" {
				parsedMode, err := strconv.ParseUint(args[8], 8, 32)
				if err != nil {
					return err
				}

				listenAddrMode = int(parsedMode)
			}
		}

		var listenAddresses []string
		if lAddr.ConnType == "unix" {
			listenAddresses = []string{lAddr.Address}
		} else {
			listenPortCount := len(lAddr.Ports)
			listenAddresses = make([]string, 0, listenPortCount)

			for i := 0; i < listenPortCount; i++ {
				listenAddresses = append(listenAddresses, net.JoinHostPort(lAddr.Address, strconv.FormatUint(lAddr.Ports[i], 10)))
			}
		}

		for _, listenAddress := range listenAddresses {
			var file *os.File
			if lAddr.ConnType == "unix" && !lAddr.Abstract {
				// Set owner and mode on the bound socket before calling listen().
				file, err = listenUnixSocket(listenAddress, listenAddrUID, listenAddrGID, listenAddrMode, int(C.proc_self_fd), listenDirFd)
			} else {
				file, err = getListenerFile(lAddr.ConnType, listenAddress)
			}

			if err != nil {
				return err
			}

		sAgain:
			err = netutils.AbstractUnixSendFd(forkproxyUDSSockFDNum, int(file.Fd()))
			if err != nil {
				errno, ok := shared.GetErrno(err)
				if ok && (errno == unix.EAGAIN) {
					goto sAgain
				}

				break
			}

			_ = file.Close()
		}

		return err
	}

	addrRecvCount := 1
	if lAddr.ConnType != "unix" {
		addrRecvCount = len(lAddr.Ports)
	}

	files := []*os.File{}
	for i := 0; i < addrRecvCount; i++ {
	rAgain:
		f, err := netutils.AbstractUnixReceiveFd(forkproxyUDSSockFDNum, netutils.UnixFdsAcceptExact)
		if err != nil {
			errno, ok := shared.GetErrno(err)
			if ok && (errno == unix.EAGAIN) {
				goto rAgain
			}

			fmt.Printf("Error: Failed receiving fd from listener process: %v\n", err)
			_ = unix.Close(forkproxyUDSSockFDNum)
			return err
		}

		if f == nil {
			fmt.Println("Error: Failed receiving fd from listener process")
			_ = unix.Close(forkproxyUDSSockFDNum)
			return err
		}

		files = append(files, f)
	}

	_ = unix.Close(forkproxyUDSSockFDNum)

	var listenerMap map[int]*lStruct

	isUDPListener := lAddr.ConnType == "udp"
	listenerMap = make(map[int]*lStruct, addrRecvCount)
	if isUDPListener {
		for i, f := range files {
			listenerMap[int(f.Fd())] = &lStruct{
				f:          f,
				lAddrIndex: i,
			}
		}
	} else {
		for i, f := range files {
			listener, err := net.FileListener(f)
			if err != nil {
				fmt.Printf("Error: Failed ring-assemble listener: %v\n", err)
				return err
			}

			listenerMap[int(f.Fd())] = &lStruct{
				lConn:      &listener,
				lAddrIndex: i,
			}
		}
	}

	// Drop privilege if requested
	gid := uint64(0)
	if args[9] != "" {
		gid, err = strconv.ParseUint(args[9], 10, 32)
		if err != nil {
			return err
		}
	}

	uid := uint64(0)
	if args[10] != "" {
		uid, err = strconv.ParseUint(args[10], 10, 32)
		if err != nil {
			return err
		}
	}

	if uid != 0 || gid != 0 {
		ret := C.switch_uid_gid(C.uint32_t(uid), C.uint32_t(gid))
		if ret < 0 {
			return fmt.Errorf("Failed switching to uid %d and gid %d", uid, gid)
		}
	}

	// Handle SIGTERM which is sent when the proxy is to be removed
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, unix.SIGTERM)

	if lAddr.ConnType == "unix" && !lAddr.Abstract {
		defer func() {
			listenDir, listenName, err := openListenDir(lAddr.Address)
			if err != nil {
				return
			}

			_ = unix.Unlinkat(int(listenDir.Fd()), listenName, 0)
			_ = listenDir.Close()
		}()
	}

	epFd := C.epoll_create1(C.EPOLL_CLOEXEC)
	if epFd < 0 {
		return errors.New("Failed creating new epoll instance")
	}

	// Wait for SIGTERM and close the listener in order to exit the loop below
	self := unix.Getpid()
	go func() {
		<-sigs
		for _, f := range files {
			C.epoll_ctl(epFd, C.EPOLL_CTL_DEL, C.int(f.Fd()), nil)
			_ = f.Close()
		}

		_ = unix.Close(int(epFd))

		if !isUDPListener {
			for _, l := range listenerMap {
				conn := (*l).lConn
				_ = (*conn).Close()
			}
		}

		_ = unix.Kill(self, unix.SIGKILL)
	}()
	defer func() { _ = unix.Kill(self, unix.SIGTERM) }()

	for _, f := range files {
		var ev C.struct_epoll_event
		ev.events = C.EPOLLIN
		if isUDPListener {
			ev.events |= C.EPOLLONESHOT
		}

		*(*C.int)(unsafe.Pointer(&ev.data)) = C.int(f.Fd())
		ret := C.epoll_ctl(epFd, C.EPOLL_CTL_ADD, C.int(f.Fd()), &ev)
		if ret < 0 {
			return errors.New("Error: Failed adding listener fd to epoll instance")
		}
	}

	// This line is used by LXD to check forkproxy has started OK.
	fmt.Println("Status: Started")

	for {
		var events [10]C.struct_epoll_event

		nfds := C.lxc_epoll_wait_nointr(epFd, &events[0], 10, -1)
		if nfds < 0 {
			fmt.Println("Error: Failed waiting on epoll instance")
			break
		}

		for i := C.int(0); i < nfds; i++ {
			curFd := *(*C.int)(unsafe.Pointer(&events[i].data))
			srcConn, ok := listenerMap[int(curFd)]
			if !ok {
				continue
			}

			err := listenerInstance(epFd, lAddr, cAddr, curFd, srcConn, shared.IsTrue(args[11]))
			if err != nil {
				fmt.Printf("Warning: Failed preparing new listener instance: %v\n", err)
			}
		}
	}

	fmt.Println("Status: Stopping proxy")
	return nil
}

func proxyCopy(dst net.Conn, src net.Conn) error {
	var err error

	// Attempt casting to UDP connections
	srcUDP, srcIsUDP := src.(*net.UDPConn)
	dstUDP, dstIsUDP := dst.(*net.UDPConn)

	buf := make([]byte, 32*1024)
	for {
	rAgain:
		var nr int
		var er error

		if srcIsUDP && srcUDP.RemoteAddr() == nil {
			var addr net.Addr
			nr, addr, er = srcUDP.ReadFrom(buf)
			if er == nil {
				// Look for existing UDP session
				udpSessionsLock.Lock()
				us, ok := udpSessions[addr.String()]
				udpSessionsLock.Unlock()

				if !ok {
					dc, err := net.Dial(dst.RemoteAddr().Network(), dst.RemoteAddr().String())
					if err != nil {
						return err
					}

					us = &udpSession{
						client: addr,
						target: dc,
					}

					udpSessionsLock.Lock()
					udpSessions[addr.String()] = us
					udpSessionsLock.Unlock()

					go func() { _ = proxyCopy(src, dc) }()
					us.timer = time.AfterFunc(30*time.Minute, func() {
						_ = us.target.Close()

						udpSessionsLock.Lock()
						delete(udpSessions, addr.String())
						udpSessionsLock.Unlock()
					})
				}

				us.timerLock.Lock()
				us.timer.Reset(30 * time.Minute)
				us.timerLock.Unlock()

				dst = us.target
				dstUDP, dstIsUDP = dst.(*net.UDPConn)
			}
		} else {
			nr, er = src.Read(buf)
		}

		// keep retrying on EAGAIN
		errno, ok := shared.GetErrno(er)
		if ok && (errno == unix.EAGAIN) {
			goto rAgain
		}

		if nr > 0 {
		wAgain:
			var nw int
			var ew error

			if dstIsUDP && dstUDP.RemoteAddr() == nil {
				var us *udpSession

				udpSessionsLock.Lock()
				for _, v := range udpSessions {
					if v.target.LocalAddr() == src.LocalAddr() {
						us = v
						break
					}
				}
				udpSessionsLock.Unlock()

				if us == nil {
					return errors.New("Connection expired")
				}

				us.timerLock.Lock()
				us.timer.Reset(30 * time.Minute)
				us.timerLock.Unlock()

				nw, ew = dstUDP.WriteTo(buf[0:nr], us.client)
			} else {
				nw, ew = dst.Write(buf[0:nr])
			}

			// keep retrying on EAGAIN
			errno, ok := shared.GetErrno(ew)
			if ok && (errno == unix.EAGAIN) {
				goto wAgain
			}

			if ew != nil {
				err = ew
				break
			}

			if nr != nw {
				err = io.ErrShortWrite
				break
			}
		}
		if er != nil {
			if er != io.EOF {
				err = er
			}

			break
		}
	}

	return err
}

func genericRelay(dst net.Conn, src net.Conn) {
	// relayer is a helper function that handles one-way data copying and signals completion through the provided channel
	relayer := func(src net.Conn, dst net.Conn, ch chan error) {
		err := proxyCopy(src, dst)
		// Support half-closed TCP connections after copying completes. This allows data to still be received.
		tcpConn, ok := src.(*net.TCPConn)
		if ok {
			_ = tcpConn.CloseWrite()
		}

		// Signal completion
		ch <- err
		close(ch)
	}

	chSend := make(chan error)
	chRecv := make(chan error)

	// Start copying in both directions
	go relayer(src, dst, chRecv)

	_, isUDP := dst.(*net.UDPConn)
	if !isUDP {
		go relayer(dst, src, chSend) // Bidirectional copying is only supported for non-UDP connections
	}

	// Wait for both copy operations to complete
	for chSend != nil || chRecv != nil {
		select {
		case errSend := <-chSend:
			if daemon.Debug && errSend != nil {
				fmt.Printf("Warning: Error while sending data: %v\n", errSend)
			}

			chSend = nil // Sending complete

		case errRecv := <-chRecv:
			if daemon.Debug && errRecv != nil {
				fmt.Printf("Warning: Error while reading data: %v\n", errRecv)
			}

			chRecv = nil // Receiving complete
		}
	}

	// Fully close both connections once both directions are complete
	_ = src.Close()
	_ = dst.Close()
}

func unixRelayer(src *net.UnixConn, dst *net.UnixConn, ch chan error) {
	dataBuf := make([]byte, 4096)
	oobBuf := make([]byte, 4096)

	for {
		// Read from the source
	readAgain:
		sData, sOob, _, _, err := src.ReadMsgUnix(dataBuf, oobBuf)
		if err != nil {
			errno, ok := shared.GetErrno(err)
			if ok && errno == unix.EAGAIN {
				goto readAgain
			}

			ch <- err
			return
		}

		var fds []int
		if sOob > 0 {
			entries, err := unix.ParseSocketControlMessage(oobBuf[:sOob])
			if err != nil {
				ch <- err
				return
			}

			for _, msg := range entries {
				fds, err = unix.ParseUnixRights(&msg)
				if err != nil {
					ch <- err
					return
				}
			}
		}

		// Send to the destination
	writeAgain:
		tData, tOob, err := dst.WriteMsgUnix(dataBuf[:sData], oobBuf[:sOob], nil)
		if err != nil {
			errno, ok := shared.GetErrno(err)
			if ok && errno == unix.EAGAIN {
				goto writeAgain
			}

			ch <- err
			return
		}

		if sData != tData || sOob != tOob {
			ch <- errors.New("Lost oob data during transfer")
			return
		}

		// Close those fds we received
		for _, fd := range fds {
			err := unix.Close(fd)
			if err != nil {
				ch <- err
				return
			}
		}
	}
}

func unixRelay(dst io.ReadWriteCloser, src io.ReadWriteCloser) {
	chSend := make(chan error)
	go unixRelayer(dst.(*net.UnixConn), src.(*net.UnixConn), chSend)

	chRecv := make(chan error)
	go unixRelayer(src.(*net.UnixConn), dst.(*net.UnixConn), chRecv)

	select {
	case errSnd := <-chSend:
		if daemon.Debug && errSnd != nil {
			fmt.Printf("Warning: Error while sending data: %v\n", errSnd)
		}

	case errRcv := <-chRecv:
		if daemon.Debug && errRcv != nil {
			fmt.Printf("Warning: Error while reading data: %v\n", errRcv)
		}
	}

	_ = src.Close()
	_ = dst.Close()

	// Empty the channels
	<-chSend //nolint:errcheck
	<-chRecv //nolint:errcheck
}

// openListenDir opens the directory of a unix socket path, only following symlinks owned by root.
func openListenDir(path string) (*os.File, string, error) {
	openFlags := unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC

	dirPath, name := filepath.Split(path)
	if name == "" {
		return nil, "", fmt.Errorf("Invalid socket path %q", path)
	}

	root := "/"
	if !strings.HasPrefix(dirPath, "/") {
		root = "."
	}

	dirFd, err := unix.Open(root, openFlags|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, "", err
	}

	defer func() { _ = unix.Close(dirFd) }()

	components := strings.Split(dirPath, "/")
	links := 0

	for len(components) > 0 {
		component := components[0]
		components = components[1:]

		if component == "" || component == "." {
			continue
		}

		// Directories are opened as such so that automounts get triggered.
		fd, err := unix.Openat(dirFd, component, openFlags|unix.O_DIRECTORY, 0)
		if err == nil {
			_ = unix.Close(dirFd)
			dirFd = fd

			continue
		}

		if !errors.Is(err, unix.ENOTDIR) {
			return nil, "", &os.PathError{Op: "open", Path: component, Err: err}
		}

		// Open without O_DIRECTORY so that symlinks can be told apart.
		fd, err = unix.Openat(dirFd, component, openFlags, 0)
		if err != nil {
			return nil, "", &os.PathError{Op: "open", Path: component, Err: err}
		}

		var stat unix.Stat_t
		err = unix.Fstat(fd, &stat)
		if err != nil {
			_ = unix.Close(fd)
			return nil, "", err
		}

		if stat.Mode&unix.S_IFMT != unix.S_IFLNK {
			_ = unix.Close(fd)
			return nil, "", &os.PathError{Op: "open", Path: component, Err: unix.ENOTDIR}
		}

		if stat.Uid != 0 {
			_ = unix.Close(fd)
			return nil, "", fmt.Errorf("Refusing to follow symlink %q as it is not owned by root", component)
		}

		buf := make([]byte, unix.PathMax)
		n, err := unix.Readlinkat(fd, "", buf)
		_ = unix.Close(fd)
		if err != nil {
			return nil, "", err
		}

		links++
		if links > 40 {
			return nil, "", unix.ELOOP
		}

		target := string(buf[:n])
		if strings.HasPrefix(target, "/") {
			fd, err = unix.Open("/", openFlags|unix.O_DIRECTORY, 0)
			if err != nil {
				return nil, "", err
			}

			_ = unix.Close(dirFd)
			dirFd = fd
		}

		components = append(strings.Split(target, "/"), components...)
	}

	// Hand over a duplicate as the descriptor used for the walk gets closed on return.
	fd, err := unix.FcntlInt(uintptr(dirFd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, "", err
	}

	return os.NewFile(uintptr(fd), dirPath), name, nil
}

func tryListen(protocol string, addr string) (net.Listener, error) {
	var listener net.Listener
	var err error

	for i := 0; i < 10; i++ {
		listener, err = net.Listen(protocol, addr)
		if err == nil {
			break
		}

		time.Sleep(500 * time.Millisecond)
	}

	if err != nil {
		return nil, err
	}

	return listener, nil
}

func tryListenUDP(protocol string, addr string) (*os.File, error) {
	var UDPConn *net.UDPConn
	var err error

	udpAddr, err := net.ResolveUDPAddr(protocol, addr)
	if err != nil {
		return nil, err
	}

	for i := 0; i < 10; i++ {
		UDPConn, err = net.ListenUDP(protocol, udpAddr)
		if err == nil {
			file, err := UDPConn.File()
			_ = UDPConn.Close()
			return file, err
		}

		time.Sleep(500 * time.Millisecond)
	}

	if err != nil {
		return nil, err
	}

	if UDPConn == nil {
		return nil, errors.New("Failed setting up UDP listener")
	}

	file, err := UDPConn.File()
	_ = UDPConn.Close()
	return file, err
}

// siocUnixFile is SIOCUNIXFILE from linux/un.h.
const siocUnixFile = unix.SIOCPROTOPRIVATE

// bindUnixSocket creates and binds a unix stream socket without calling listen().
// If umask is >= 0, it is applied during bind() and restored before returning.
func bindUnixSocket(addr string, umask int) (*os.File, error) {
	if umask >= 0 {
		oldUmask := unix.Umask(umask)
		defer unix.Umask(oldUmask)
	}

	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("Failed listening on %s: %w", addr, err)
	}

	sa := &unix.SockaddrUnix{Name: addr}
	for i := 0; i < 10; i++ {
		err = unix.Bind(fd, sa)
		if err == nil {
			return os.NewFile(uintptr(fd), addr), nil
		}

		time.Sleep(500 * time.Millisecond)
	}

	_ = unix.Close(fd)
	return nil, fmt.Errorf("Failed listening on %s: %w", addr, err)
}

// clearUnixSocketAccessACL removes any inherited POSIX access ACL from the bound socket inode.
// Because SIOCUNIXFILE returns an O_PATH fd (rejecting fremovexattr with EBADF) and /proc may not
// be mounted in the listener namespace, operate relative to the pre-setns /proc/self/fd dirfd.
// If restoreDirFd >= 0, it is used to restore the working directory without reopening ".".
func clearUnixSocketAccessACL(procSelfFd int, fd int, restoreDirFd int) (err error) {
	err = unix.Fchdir(procSelfFd)
	if err != nil {
		return fmt.Errorf("Failed entering /proc/self/fd: %w", err)
	}

	if restoreDirFd >= 0 {
		defer func() {
			restoreErr := unix.Fchdir(restoreDirFd)
			if restoreErr != nil && err == nil {
				err = fmt.Errorf("Failed restoring working directory: %w", restoreErr)
			}
		}()
	}

	err = unix.Removexattr(strconv.Itoa(fd), "system.posix_acl_access")
	if err != nil && !errors.Is(err, unix.ENODATA) && !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.ENOSYS) {
		return fmt.Errorf("Failed clearing socket access ACL: %w", err)
	}

	return nil
}

// setUnixSocketOwnerAndMode changes the owner and mode of the socket file that the listener is bound to.
func setUnixSocketOwnerAndMode(listener *os.File, uid int, gid int, mode int, procSelfFd int, restoreDirFd int) error {
	if uid == -1 && gid == -1 && mode == -1 {
		return nil
	}

	// Get the socket file from the listener, as its path can be replaced. Needs CAP_NET_ADMIN.
	fd, err := unix.IoctlRetInt(int(listener.Fd()), siocUnixFile)
	if err != nil {
		// For mode-only sockets, bind() already applied the requested mode via umask.
		if uid == -1 && gid == -1 && (errors.Is(err, unix.EPERM) || errors.Is(err, unix.ENOTTY)) {
			return nil
		}

		return fmt.Errorf("Failed opening socket file: %w", err)
	}

	defer func() { _ = unix.Close(fd) }()

	if mode != -1 {
		if procSelfFd < 0 {
			return errors.New("Failed changing socket file mode: /proc/self/fd is not open")
		}

		// Remove any inherited POSIX access ACL before chown/chmod so extended entries cannot stay unmasked.
		err = clearUnixSocketAccessACL(procSelfFd, fd, restoreDirFd)
		if err != nil {
			return err
		}
	}

	if uid != -1 || gid != -1 {
		err = unix.Fchownat(fd, "", uid, gid, unix.AT_EMPTY_PATH)
		if err != nil {
			return fmt.Errorf("Failed changing socket file owner: %w", err)
		}
	}

	if mode != -1 {
		// SIOCUNIXFILE returns an O_PATH fd, so fchmod fails with EBADF; use the pre-setns /proc/self/fd dirfd.
		err = unix.Fchmodat(procSelfFd, strconv.Itoa(fd), uint32(mode), 0)
		if err != nil {
			return fmt.Errorf("Failed changing socket file mode: %w", err)
		}
	}

	return nil
}

// unixListenerBacklog returns net.core.somaxconn if readable, falling back to unix.SOMAXCONN.
func unixListenerBacklog() int {
	data, err := os.ReadFile("/proc/sys/net/core/somaxconn")
	if err != nil {
		return unix.SOMAXCONN
	}

	backlog, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || backlog <= 0 {
		return unix.SOMAXCONN
	}

	if backlog > math.MaxInt32 {
		return math.MaxInt32
	}

	return backlog
}

// listenUnixSocket binds a unix stream socket, sets its owner and mode on the bound inode, and only then starts listening.
func listenUnixSocket(addr string, uid int, gid int, mode int, procSelfFd int, restoreDirFd int) (*os.File, error) {
	umask := -1
	if uid != -1 || gid != -1 {
		if mode != -1 {
			umask = 0777
		}
	} else if mode != -1 {
		// Apply mode via umask so mode-only proxies still work without CAP_NET_ADMIN.
		umask = int(^mode & 0777)
	}

	file, err := bindUnixSocket(addr, umask)
	if err != nil {
		return nil, err
	}

	err = setUnixSocketOwnerAndMode(file, uid, gid, mode, procSelfFd, restoreDirFd)
	if err != nil {
		_ = file.Close()
		return nil, err
	}

	err = unix.Listen(int(file.Fd()), unixListenerBacklog())
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("Failed listening on %s: %w", addr, err)
	}

	return file, nil
}

// listenNetwork returns the IPv4 only network for the IPv4 wildcard address, as Go
// otherwise listens on IPv6 too.
func listenNetwork(protocol string, addr string) string {
	if protocol != "tcp" && protocol != "udp" {
		return protocol
	}

	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return protocol
	}

	ip := net.ParseIP(host)
	if ip == nil || ip.To4() == nil || !ip.IsUnspecified() {
		return protocol
	}

	return protocol + "4"
}

func getListenerFile(protocol string, addr string) (*os.File, error) {
	if protocol == "udp" {
		return tryListenUDP(listenNetwork(protocol, addr), addr)
	}

	listener, err := tryListen(listenNetwork(protocol, addr), addr)
	if err != nil {
		return nil, fmt.Errorf("Failed listening on %s: %w", addr, err)
	}

	var file *os.File
	switch l := listener.(type) {
	case *net.TCPListener:
		file, err = l.File()
	case *net.UnixListener:
		file, err = l.File()
	default:
		return nil, errors.New("Could not get listener file: invalid listener type")
	}

	if err != nil {
		return nil, fmt.Errorf("Failed getting file from listener: %w", err)
	}

	return file, nil
}
