package main

/*
#cgo LDFLAGS: -ldl

#include "config.h"

#include <dirent.h>
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <gnu/lib-names.h>
#include <grp.h>
#include <iconv.h>
#include <limits.h>
#include <locale.h>
#include <nss.h>
#include <pwd.h>
#include <sched.h>
#include <signal.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/capability.h>
#include <sys/prctl.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

#include "lxd.h"
#include "macro.h"
#include "memory_utils.h"

define_cleanup_function(cap_t, cap_free);
#define __do_cap_free call_cleaner(cap_free)

static void forkfile_init_libc(void)
{
	static const char *const nss_dbs[] = {
		"aliases",
		"ethers",
		"group",
		"gshadow",
		"hosts",
		"initgroups",
		"netgroup",
		"networks",
		"passwd",
		"protocols",
		"publickey",
		"rpc",
		"services",
		"shadow",
	};
	__do_free char *gocoverdir = NULL, *path = NULL;
	struct passwd pwd, *pwd_res = NULL;
	struct group grp, *grp_res = NULL;
	char buf[4096];
	iconv_t cd;
	const char *env_val, *err_str;
	void *handle;
	int ret;

	env_val = getenv("PATH");
	if (env_val != NULL) {
		path = strdup(env_val);
		if (path == NULL) {
			error("error: strdup");
			_exit(1);
		}
	}

	env_val = getenv("GOCOVERDIR");
	if (env_val != NULL) {
		gocoverdir = strdup(env_val);
		if (gocoverdir == NULL) {
			error("error: strdup");
			_exit(1);
		}
	}

	if (clearenv() != 0) {
		error("error: clearenv");
		_exit(1);
	}

	if (path != NULL && setenv("PATH", path, 1) < 0) {
		error("error: setenv");
		_exit(1);
	}

	if (gocoverdir != NULL && setenv("GOCOVERDIR", gocoverdir, 1) < 0) {
		error("error: setenv");
		_exit(1);
	}

	if (setenv("LC_ALL", "C", 1) < 0 || setenv("LANG", "C", 1) < 0 || setenv("TZ", "UTC", 1) < 0) {
		error("error: setenv");
		_exit(1);
	}

	if (setlocale(LC_ALL, "C") == NULL) {
		error("error: setlocale");
		_exit(1);
	}

	tzset();
	err_str = strerror(ENOENT);
	(void)err_str;

	cd = iconv_open("UTF-8", "ASCII");
	if (cd != (iconv_t)-1)
		(void)iconv_close(cd);

	handle = dlopen(LIBGCC_S_SO, RTLD_NOW | RTLD_GLOBAL);
	(void)handle;

	for (size_t i = 0; i < ARRAY_SIZE(nss_dbs); i++) {
		if (__nss_configure_lookup(nss_dbs[i], "files") < 0) {
			error("error: __nss_configure_lookup");
			_exit(1);
		}
	}

	ret = getpwuid_r(0, &pwd, buf, sizeof(buf), &pwd_res);
	(void)ret;
	ret = getgrgid_r(0, &grp, buf, sizeof(buf), &grp_res);
	(void)ret;
}

static bool forkfile_drop_caps(void)
{
	static const cap_value_t keep[] = {
		CAP_CHOWN,
		CAP_DAC_OVERRIDE,
		CAP_DAC_READ_SEARCH,
		CAP_FOWNER,
		CAP_FSETID,
		CAP_SYS_RESOURCE,
	};
	__do_cap_free cap_t cur_caps = NULL, new_caps = NULL;

	if (prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) < 0)
		return false;

	cur_caps = cap_get_proc();
	if (!cur_caps)
		return false;

	new_caps = cap_init();
	if (!new_caps)
		return false;

	for (size_t i = 0; i < ARRAY_SIZE(keep); i++) {
		cap_value_t cap = keep[i];
		cap_flag_value_t val = CAP_CLEAR;

		if (cap_get_flag(cur_caps, cap, CAP_PERMITTED, &val) == 0 && val == CAP_SET) {
			if (cap_set_flag(new_caps, CAP_PERMITTED, 1, &cap, CAP_SET) < 0)
				return false;
		}

		val = CAP_CLEAR;
		if (cap_get_flag(cur_caps, cap, CAP_EFFECTIVE, &val) == 0 && val == CAP_SET) {
			if (cap_set_flag(new_caps, CAP_EFFECTIVE, 1, &cap, CAP_SET) < 0)
				return false;
		}
	}

	if (cap_set_proc(new_caps) < 0)
		return false;

	return true;
}

void forkfile(void)
{
	__do_close int ns_fd = -EBADF;
	int pidfd = -EBADF, rootfs_fd = -EBADF;
	char *listenfd = NULL;
	pid_t pid = 0;

	// Check the first argument.
	listenfd = advance_arg(false);
	if (listenfd == NULL)
		return;

	if (strcmp(listenfd, "--") == 0)
		listenfd = advance_arg(false);

	if (listenfd == NULL || (strcmp(listenfd, "--help") == 0 || strcmp(listenfd, "--version") == 0 || strcmp(listenfd, "-h") == 0))
		return;

	// Check that we're root.
	if (geteuid() != 0) {
		fprintf(stderr, "Error: forkfile requires root privileges\n");
		_exit(1);
	}

	// Initialize C library locale, NSS, and unwind support on the host before
	// switching into the instance's root filesystem.
	forkfile_init_libc();

	// Get the container rootfs.
	rootfs_fd = atoi(advance_arg(true));

	// Get the container PID.
	pidfd = atoi(advance_arg(true));
	pid = atoi(advance_arg(true));

	if (pid > 0 || pidfd >= 0) {
		ns_fd = pidfd_nsfd(pidfd, pid);
		if (ns_fd < 0) {
			_exit(1);
		}
	}

	// Attach to the container.
	if (ns_fd >= 0) {
		attach_userns_fd(ns_fd);

		if (!change_namespaces(pidfd, ns_fd, CLONE_NEWNS)) {
			error("error: setns");
			_exit(1);
		}
	} else {
		if (fchdir(rootfs_fd) < 0) {
			error("error: fchdir");
			_exit(1);
		}

		if (chroot(".") < 0) {
			error("error: chroot");
			_exit(1);
		}

		if (chdir("/") < 0) {
			error("error: chdir");
			_exit(1);
		}
	}

	if (pidfd > STDERR_FILENO)
		close_prot_errno_disarm(pidfd);

	if (!forkfile_drop_caps()) {
		error("error: drop capabilities");
		_exit(1);
	}
}
*/
import "C"

import (
	"net"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

type cmdForkfile struct {
	global *cmdGlobal
}

func (c *cmdForkfile) command() *cobra.Command {
	// Main subcommand
	cmd := &cobra.Command{}
	cmd.Use = "forkfile <listen fd> <rootfs fd> <PIDFd> <PID>"
	cmd.Short = "Perform container file operations"
	cmd.Long = `Description:
  Perform container file operations

  This spawns a daemon inside of the instance's filesystem which can
  then receive command over a simple SFTP API operating on the provided
  listen fd.

  The command can be called with PID and PIDFd set to 0 to just operate on the rootfs fd.
  In such cases, it's the responsibility of the caller to handle any kind of userns shifting.
`
	cmd.Hidden = true
	cmd.Args = cobra.ExactArgs(4)
	cmd.RunE = c.run

	return cmd
}

func (c *cmdForkfile) run(cmd *cobra.Command, args []string) error {
	var mu sync.RWMutex
	var connections uint64
	var transactions uint64

	// Avoid reading /etc/localtime or /usr/share/zoneinfo inside the instance.
	time.Local = time.UTC

	// Convert the listener FD number.
	listenFD, err := strconv.Atoi(args[0])
	if err != nil {
		return err
	}

	// Setup listener.
	listenerFile := os.NewFile(uintptr(listenFD), "forkfile.sock")
	listener, err := net.FileListener(listenerFile)
	if err != nil {
		return err
	}

	defer func() { _ = listener.Close() }()

	// Convert the rootfs FD number.
	rootfsFD, err := strconv.Atoi(args[1])
	if err != nil {
		return err
	}

	// Automatically shutdown after inactivity.
	go func() {
		for {
			time.Sleep(10 * time.Second)

			// Check for active connections.
			mu.RLock()
			if connections > 0 {
				mu.RUnlock()
				continue
			}

			// Look for recent activity
			oldCount := transactions
			mu.RUnlock()

			time.Sleep(5 * time.Second)

			mu.RLock()
			if oldCount == transactions {
				mu.RUnlock()

				// Daemon has been inactive for 10s, exit.
				os.Exit(0) //nolint:revive
			}

			mu.RUnlock()
		}
	}()

	// Signal handler.
	go func() {
		// Wait for SIGINT.
		sigs := make(chan os.Signal, 1)
		signal.Notify(sigs, unix.SIGINT)
		<-sigs

		// Prevent new connections.
		_ = listener.Close()

		// Wait for connections to be gone and exit.
		for {
			mu.RLock()
			if connections == 0 {
				mu.RUnlock()
				break
			}

			mu.RUnlock()

			time.Sleep(time.Second)
		}

		os.Exit(0) //nolint:revive
	}()

	// Connection handler.
	for {
		// Accept new connection.
		conn, err := listener.Accept()
		if err != nil {
			continue
		}

		go func(conn net.Conn) {
			defer func() {
				_ = conn.Close()

				mu.Lock()
				connections -= 1
				mu.Unlock()
			}()

			// Increase counters.
			mu.Lock()
			transactions += 1
			connections += 1
			mu.Unlock()

			// Spawn the server.
			server, err := sftp.NewServer(conn)
			if err != nil {
				return
			}

			_ = server.Serve()

			// Sync the filesystem.
			_ = unix.Syncfs(int(rootfsFD))
		}(conn)
	}
}
