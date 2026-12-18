package main

/*
#ifndef _GNU_SOURCE
#define _GNU_SOURCE 1
#endif
#include <fcntl.h>
#include <grp.h>
#include <libgen.h>
#include <sched.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/capability.h>
#include <sys/fsuid.h>
#include <sys/prctl.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <sys/vfs.h>
#include <sys/wait.h>
#include <sys/xattr.h>
#include <unistd.h>

#include "include/lxd_seccomp.h"
#include "include/macro.h"
#include "include/memory_utils.h"
#include "include/mount_utils.h"
#include "include/process_utils.h"
#include "include/syscall_numbers.h"
#include "include/syscall_wrappers.h"
#include "../shared/netutils/unixfd.h"

extern char* advance_arg(bool required);
extern void attach_userns_fd(int ns_fd);
extern int in_same_namespace(pid_t pid1, int ns_fd_pid2, const char *ns);
extern int pidfd_nsfd(int pidfd, pid_t pid);
extern int preserve_ns(pid_t pid, int ns_fd, const char *ns);
extern bool change_namespaces(int pidfd, int nsfd, unsigned int flags);
extern int mount_detach_idmap(const char *path, int fd_userns);

static bool chdirchroot_in_mntns(int cwd_fd, int root_fd)
{
	ssize_t len;
	char buf[PATH_MAX];

	if (fchdir(cwd_fd))
		return false;

	len = readlinkat(root_fd, "", buf, sizeof(buf));
	if (len < 0 || len >= sizeof(buf))
		return false;
	buf[len] = '\0';

	if (chroot(buf))
		return false;

	return true;
}

static bool acquire_basic_creds(pid_t pid, int pidfd, int ns_fd,
				int *rootfd, int *cwdfd)
{
	__do_close int cwd_fd = -EBADF, root_fd = -EBADF;
	char buf[256];

	snprintf(buf, sizeof(buf), "/proc/%d/root", pid);
	root_fd = open(buf, O_PATH | O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
	if (root_fd < 0)
		return false;

	snprintf(buf, sizeof(buf), "/proc/%d/cwd", pid);
	cwd_fd = open(buf, O_PATH | O_RDONLY | O_CLOEXEC);
	if (cwd_fd < 0)
		return false;

	if (!change_namespaces(pidfd, ns_fd, CLONE_NEWNS))
		return false;

	if (!chdirchroot_in_mntns(cwd_fd, root_fd))
		return false;

	if (rootfd)
		*rootfd = move_fd(root_fd);

	if (cwdfd)
		*cwdfd = move_fd(cwd_fd);
	return true;
}

static bool reacquire_basic_creds(int pidfd, int ns_fd,
				  int root_fd, int cwd_fd)
{
	if (!change_namespaces(pidfd, ns_fd, CLONE_NEWNS))
		return false;

	if (!chdirchroot_in_mntns(cwd_fd, root_fd))
		return false;

	return true;
}

static bool acquire_final_creds(pid_t pid, uid_t uid, gid_t gid, uid_t fsuid, gid_t fsgid)
{
	int ret;
	cap_t caps;

	caps = cap_get_pid(pid);
	if (!caps) {
		fprintf(stderr, "%d", ENOANO);
		return false;
	}

	ret = prctl(PR_SET_KEEPCAPS, 1);
	if (ret) {
		fprintf(stderr, "%d", ENOANO);
		return false;
	}

	ret = setegid(gid);
	if (ret) {
		fprintf(stderr, "%d", ENOANO);
		return false;
	}

	setfsgid(fsgid);
	if (setfsgid(-1) != fsgid) {
		fprintf(stderr, "%d", ENOANO);
		return false;
	}


	ret = seteuid(uid);
	if (ret) {
		fprintf(stderr, "%d", ENOANO);
		return false;
	}

	setfsuid(fsuid);
	if (setfsuid(-1) != fsuid) {
		fprintf(stderr, "%d", ENOANO);
		return false;
	}

	ret = cap_set_proc(caps);
	if (ret) {
		fprintf(stderr, "%d", ENOANO);
		return false;
	}

	return true;
}

// Returns the caller's user namespace, or -EINVAL if it is our own.
// This reads our own /proc entry so it must run before acquire_basic_creds().
static int caller_userns(int ns_fd)
{
	int userns_fd;

	userns_fd = in_same_namespace(getpid(), ns_fd, "user");
	if (userns_fd < 0 && userns_fd != -EINVAL) {
		fprintf(stderr, "%d", ENOANO);
		_exit(EXIT_FAILURE);
	}

	return userns_fd;
}

// Takes on the caller's IDs and its capabilities within its own user
// namespace. This cannot be undone, so it is only for use in a child.
static bool acquire_caller_creds(cap_t caps, int userns_fd, uid_t uid, gid_t gid, uid_t fsuid, gid_t fsgid)
{
	cap_t caps_self;

	caps_self = cap_get_proc();
	if (!caps || !caps_self)
		return false;

	// Our own supplementary groups must not grant the caller anything.
	if (setgroups(0, NULL) || setegid(gid) || seteuid(uid))
		return false;

	// Raise again what seteuid() dropped so that we can join the user namespace.
	if (cap_set_proc(caps_self))
		return false;

	setfsgid(fsgid);
	setfsuid(fsuid);
	if (setfsgid(-1) != fsgid || setfsuid(-1) != fsuid)
		return false;

	if (userns_fd >= 0 && setns(userns_fd, CLONE_NEWUSER))
		return false;

	if (cap_set_proc(caps))
		return false;

	return true;
}

// Opens @path as the caller (using its IDs, user namespace and capabilities)
// so the kernel enforces ancestor directory traversal permissions, optionally
// checks @access_mode with lxd_faccessat2 (when @access_mode != 0), and passes
// the verified fd back to the parent over a socketpair via SCM_RIGHTS.
// Returns the opened fd on success, or -1 on failure (having printed the errno
// to stderr).
static int caller_open_path(pid_t pid, int userns_fd, const char *path,
			    int open_flags, int access_mode,
			    uid_t uid, gid_t gid, uid_t fsuid, gid_t fsgid)
{
	__do_close int sk_parent = -EBADF, sk_child = -EBADF;
	int sk_fds[2] = {-EBADF, -EBADF};
	pid_t pid_check;
	struct unix_fds fds = {
		.fd_count_max = 1,
		.flags = UNIX_FDS_ACCEPT_EXACT,
	};
	char ok = 0;

	if (socketpair(AF_UNIX, SOCK_SEQPACKET | SOCK_CLOEXEC, 0, sk_fds) < 0) {
		fprintf(stderr, "%d", ENOANO);
		return -1;
	}

	sk_parent = sk_fds[0];
	sk_child = sk_fds[1];

	pid_check = fork();
	if (pid_check < 0) {
		fprintf(stderr, "%d", ENOANO);
		return -1;
	}

	if (pid_check == 0) {
		__do_close int fd = -EBADF;

		close(sk_parent);
		sk_parent = -EBADF;

		if (!acquire_caller_creds(cap_get_pid(pid), userns_fd, uid, gid, fsuid, fsgid)) {
			fprintf(stderr, "%d", ENOANO);
			_exit(EXIT_FAILURE);
		}

		fd = open(path, open_flags);
		if (fd < 0) {
			fprintf(stderr, "%d", errno);
			_exit(EXIT_FAILURE);
		}

		if (access_mode != 0 && lxd_faccessat2(fd, "", access_mode, AT_EACCESS | AT_EMPTY_PATH)) {
			fprintf(stderr, "%d", errno);
			_exit(EXIT_FAILURE);
		}

		ok = 1;
		if (lxc_abstract_unix_send_fds(sk_child, &fd, 1, &ok, sizeof(ok)) < 0) {
			fprintf(stderr, "%d", ENOANO);
			_exit(EXIT_FAILURE);
		}

		_exit(EXIT_SUCCESS);
	}

	close(sk_child);
	sk_child = -EBADF;

	if (wait_for_pid(pid_check) != 0)
		return -1;

	if (lxc_abstract_unix_recv_fds(sk_parent, &fds, &ok, sizeof(ok)) < 0 ||
	    fds.fd_count_ret != 1 || fds.fd[0] < 0) {
		fprintf(stderr, "%d", ENOANO);
		return -1;
	}

	return fds.fd[0];
}

// The caller must be privileged over its mount namespace to mount.
static bool caller_may_mount(pid_t pid, int ns_fd, int userns_fd,
			     uid_t uid, gid_t gid, uid_t fsuid, gid_t fsgid)
{
	pid_t pid_check;

	pid_check = fork();
	if (pid_check < 0)
		return false;

	if (pid_check == 0) {
		__do_close int mntns_fd = -EBADF;
		cap_value_t cap = CAP_SYS_CHROOT;
		cap_t caps;

		// The caller's own credentials may not be enough to open this.
		mntns_fd = preserve_ns(-ESRCH, ns_fd, "mnt");
		if (mntns_fd < 0)
			_exit(EXIT_FAILURE);

		// Joining a mount namespace needs what mount() needs, plus
		// CAP_SYS_CHROOT which mount() does not need.
		caps = cap_get_pid(pid);
		if (!caps ||
		    cap_set_flag(caps, CAP_PERMITTED, 1, &cap, CAP_SET) ||
		    cap_set_flag(caps, CAP_EFFECTIVE, 1, &cap, CAP_SET))
			_exit(EXIT_FAILURE);

		if (!acquire_caller_creds(caps, userns_fd, uid, gid, fsuid, fsgid))
			_exit(EXIT_FAILURE);

		if (setns(mntns_fd, CLONE_NEWNS))
			_exit(EXIT_FAILURE);

		_exit(EXIT_SUCCESS);
	}

	return wait_for_pid(pid_check) == 0;
}

// Parses the <notify fd> <notify id> arguments naming the seccomp notification
// that the system call being emulated was trapped with. The notification is
// what identifies the requestor: its ID is a thread ID, so a pidfd cannot be
// used for this. The fd is marked close-on-exec so that nothing the helper
// executes can inherit it.
static int advance_notify_args(uint64_t *notify_id)
{
	int notify_fd;

	notify_fd = atoi(advance_arg(true));
	*notify_id = strtoull(advance_arg(true), NULL, 10);
	if (notify_fd < 0 || fcntl(notify_fd, F_SETFD, FD_CLOEXEC) < 0) {
		fprintf(stderr, "%d", EPERM);
		_exit(EXIT_FAILURE);
	}

	return notify_fd;
}

// Exits unless the requestor is still blocked in the system call being
// emulated. Anything resolved through the requestor's numeric ID before this
// check then belongs to the requestor: it has been alive all along, so its ID
// can't have been recycled in the meantime.
static void require_notify_valid(int notify_fd, uint64_t notify_id)
{
	if (seccomp_notify_id_valid(notify_fd, notify_id)) {
		fprintf(stderr, "%d", EPERM);
		_exit(EXIT_FAILURE);
	}
}

// Expects command line to be in the form:
// <PID> <notify fd> <notify id> <path> <mode> <dev> <uid> <gid> <fsuid> <fsgid>
static void mknod_emulate(void)
{
	__do_close int target_dir_fd = -EBADF, notify_fd = -EBADF, ns_fd = -EBADF, userns_fd = -EBADF;
	char *target = NULL, *target_dir = NULL;
	int ret;
	char path[PATH_MAX];
	mode_t mode;
	dev_t dev;
	pid_t pid;
	uid_t fsuid, uid;
	gid_t fsgid, gid;
	struct statfs sfs;
	uint64_t notify_id;

	pid = atoi(advance_arg(true));
	notify_fd = advance_notify_args(&notify_id);

	ns_fd = pidfd_nsfd(-EBADF, pid);
	if (ns_fd < 0)
		_exit(EXIT_FAILURE);
	target = advance_arg(true);
	mode = atoi(advance_arg(true));
	dev = atoi(advance_arg(true));
	uid = atoi(advance_arg(true));
	gid = atoi(advance_arg(true));
	fsuid = atoi(advance_arg(true));
	fsgid = atoi(advance_arg(true));

	userns_fd = caller_userns(ns_fd);

	if (!acquire_basic_creds(pid, -EBADF, ns_fd, NULL, NULL)) {
		fprintf(stderr, "%d", ENOANO);
		_exit(EXIT_FAILURE);
	}

	snprintf(path, sizeof(path), "%s", target);
	target_dir = dirname(path);

	// Open the directory as the caller so the kernel enforces ancestor
	// traversal permissions, and check that the caller can create entries in it.
	target_dir_fd = caller_open_path(pid, userns_fd, target_dir,
					 O_PATH | O_RDONLY | O_CLOEXEC | O_DIRECTORY,
					 W_OK | X_OK, uid, gid, fsuid, fsgid);
	if (target_dir_fd < 0)
		_exit(EXIT_FAILURE);

	if (!acquire_final_creds(pid, uid, gid, fsuid, fsgid)) {
		fprintf(stderr, "%d", ENOANO);
		_exit(EXIT_FAILURE);
	}

	ret = fstatfs(target_dir_fd, &sfs);
	if (ret) {
		fprintf(stderr, "%d", ENOANO);
		_exit(EXIT_FAILURE);
	}

	if (sfs.f_flags & MS_NODEV) {
		fprintf(stderr, "%d", EPERM);
		_exit(EXIT_FAILURE);
	}

	// Root, cwd, namespaces and capabilities were resolved by numeric ID.
	require_notify_valid(notify_fd, notify_id);

	// Create the node by name in the directory that was checked. Passing
	// the full path would resolve it again, and an absolute one would
	// ignore the directory entirely.
	snprintf(path, sizeof(path), "%s", target);
	ret = mknodat(target_dir_fd, basename(path), mode, dev);
	if (ret) {
		if (errno == EPERM)
			fprintf(stderr, "%d", ENOMEDIUM);
		else
			fprintf(stderr, "%d", errno);

		_exit(EXIT_FAILURE);
	}
}

const static int ns_flags[] = { CLONE_NEWUSER, CLONE_NEWPID, CLONE_NEWUTS, CLONE_NEWIPC, CLONE_NEWNET, CLONE_NEWCGROUP };

static bool change_creds(int pidfd, int ns_fd, cap_t caps, uid_t nsuid, gid_t nsgid, uid_t nsfsuid, gid_t nsfsgid)
{
	if (prctl(PR_SET_KEEPCAPS, 1))
		return false;

	for (int i = 0; i < ARRAY_SIZE(ns_flags); i++) {
		if (!change_namespaces(pidfd, ns_fd, ns_flags[i]))
			return false;
	}

	if (setegid(nsgid))
		return false;

	setfsgid(nsfsgid);

	if (seteuid(nsuid))
		return false;

	setfsuid(nsfsuid);

	if (cap_set_proc(caps))
		return false;

	return true;
}

static void setxattr_emulate(void)
{
	__do_close int ns_fd = -EBADF, pidfd = -EBADF, target_fd = -EBADF, userns_fd = -EBADF;
	int flags = 0;
	char *name, *target;
	uid_t nsfsuid, nsuid, fsuid, uid;
	gid_t nsfsgid, nsgid, fsgid, gid;
	pid_t pid = 0;
	cap_t caps;
	cap_flag_value_t flag;
	int whiteout;
	void *data;
	size_t size;

	pid = atoi(advance_arg(true));
	pidfd = atoi(advance_arg(true));
	ns_fd = pidfd_nsfd(pidfd, pid);
	if (ns_fd < 0)
		_exit(EXIT_FAILURE);
	uid = atoi(advance_arg(true));
	gid = atoi(advance_arg(true));
	fsuid = atoi(advance_arg(true));
	fsgid = atoi(advance_arg(true));
	nsuid = atoi(advance_arg(true));
	nsgid = atoi(advance_arg(true));
	nsfsuid = atoi(advance_arg(true));
	nsfsgid = atoi(advance_arg(true));
	name = advance_arg(true);
	target = advance_arg(true);
	flags = atoi(advance_arg(true));
	whiteout = atoi(advance_arg(true));
	size = atoi(advance_arg(true));
	data = advance_arg(true);

	userns_fd = caller_userns(ns_fd);

	if (!acquire_basic_creds(pid, pidfd, ns_fd, NULL, NULL)) {
		fprintf(stderr, "%d", ENOANO);
		_exit(EXIT_FAILURE);
	}

	caps = cap_get_pid(pid);
	if (!caps) {
		fprintf(stderr, "%d", ENOANO);
		_exit(EXIT_FAILURE);
	}

	if (whiteout == 1) {
		if (cap_get_flag(caps,  CAP_SYS_ADMIN, CAP_EFFECTIVE, &flag) != 0) {
			fprintf(stderr, "%d", EPERM);
			_exit(EXIT_FAILURE);
		}

		if (flag == CAP_CLEAR) {
			fprintf(stderr, "%d", EPERM);
			_exit(EXIT_FAILURE);
		}
	}

	// Open the target as the caller so the kernel enforces ancestor
	// traversal permissions for both whiteout and non-whiteout setxattr.
	// For whiteouts, the xattr is set with our own privileges, so also
	// check that the caller is allowed to write to the target itself.
	target_fd = caller_open_path(pid, userns_fd, target,
				     O_RDONLY | O_NONBLOCK | O_NOCTTY | O_CLOEXEC,
				     whiteout == 1 ? W_OK : 0, uid, gid, fsuid, fsgid);
	if (target_fd < 0)
		_exit(EXIT_FAILURE);

	if (whiteout == 1) {
		if (fsetxattr(target_fd, "trusted.overlay.opaque", "y", 1, flags)) {
			fprintf(stderr, "%d", errno);
			_exit(EXIT_FAILURE);
		}
	} else {
		if (!change_creds(pidfd, ns_fd, caps, nsuid, nsgid, nsfsuid, nsfsgid)) {
			fprintf(stderr, "%d", EFAULT);
			_exit(EXIT_FAILURE);
		}

		if (fsetxattr(target_fd, name, data, size, flags)) {
			fprintf(stderr, "%d", errno);
			_exit(EXIT_FAILURE);
		}
	}
}

static bool is_dir(const char *path)
{
	struct stat statbuf;
	int ret;

	ret = stat(path, &statbuf);
	if (ret == 0 && S_ISDIR(statbuf.st_mode))
		return true;

	return false;
}

static int make_private_tmpmount(char *template, bool dir)
{
	if (dir) {
		if (!mkdtemp(template))
			return -1;
	} else {
		__do_close int fd = -EBADF;

		fd = mkstemp(template);
		if (fd < 0)
			return -1;
	}

	if (mount(template, template, NULL, MS_BIND, NULL))
		return -1;

	return mount(NULL, template, NULL, MS_PRIVATE, NULL);
}

static bool lxd_cap_is_set(cap_t caps, cap_value_t cap, cap_flag_t flag)
{
	int ret;
	cap_flag_value_t flagval;

	ret = cap_get_flag(caps, cap, flag, &flagval);
	if (ret < 0)
		return false;

	return flagval == CAP_SET;
}

static void mount_emulate(void)
{
	__do_close int fd_mntns = -EBADF, fd_userns = -EBADF, pidfd = -EBADF,
		       ns_fd = -EBADF, root_fd = -EBADF, cwd_fd = -EBADF,
		       fd_userns_caller = -EBADF;
	char *source = NULL, *shiftfs = NULL, *target = NULL, *fstype = NULL;
	bool use_fuse;
	uid_t nsuid = -1, uid = -1, nsfsuid = -1, fsuid = -1;
	gid_t nsgid = -1, gid = -1, nsfsgid = -1, fsgid = -1;
	int ret;
	pid_t pid = -1;
	unsigned long flags = 0;
	const void *data;
	cap_t caps;

	pid = atoi(advance_arg(true));
	pidfd = atoi(advance_arg(true));
	ns_fd = pidfd_nsfd(pidfd, pid);
	if (ns_fd < 0)
		_exit(EXIT_FAILURE);
	use_fuse = (atoi(advance_arg(true)) == 1);
	if (!use_fuse) {
		source = advance_arg(true);
		target = advance_arg(true);
		fstype = advance_arg(true);
		flags = atoi(advance_arg(true));
		shiftfs = advance_arg(true);
	}

	uid = atoi(advance_arg(true));
	gid = atoi(advance_arg(true));
	fsuid = atoi(advance_arg(true));
	fsgid = atoi(advance_arg(true));
	if (!use_fuse) {
		nsuid = atoi(advance_arg(true));
		nsgid = atoi(advance_arg(true));
		nsfsuid = atoi(advance_arg(true));
		nsfsgid = atoi(advance_arg(true));
		data = advance_arg(false);
	}

	// FUSE gets the caller's IDs in the container's user namespace, -1
	// when unmapped, which seteuid() and setegid() would ignore.
	if (use_fuse && (uid == (uid_t)-1 || gid == (gid_t)-1))
		_exit(EXIT_FAILURE);

	fd_userns = preserve_ns(-ESRCH, ns_fd, "user");
	if (fd_userns < 0)
		_exit(EXIT_FAILURE);

	fd_mntns = preserve_ns(getpid(), ns_fd, "mnt");
	if (fd_mntns < 0)
		_exit(EXIT_FAILURE);

	if (use_fuse) {
		// The kernel never sees this mount, so check the caller here.
		caps = cap_get_pid(pid);
		if (!caps)
			_exit(EXIT_FAILURE);

		if (!lxd_cap_is_set(caps, CAP_SYS_ADMIN, CAP_EFFECTIVE))
			_exit(EXIT_FAILURE);

		// Attach to pid namespace so that if we spawn a fuse daemon
		// it'll belong to the correct pid namespace and dies with the
		// container. This must come first as a nested user namespace
		// does not own it.
		if (!change_namespaces(pidfd, ns_fd, CLONE_NEWPID))
			_exit(EXIT_FAILURE);

		attach_userns_fd(ns_fd);
	} else {
		// The mount is done from our own user namespace, so check the caller.
		fd_userns_caller = caller_userns(ns_fd);
		if (!caller_may_mount(pid, ns_fd, fd_userns_caller, uid, gid, fsuid, fsgid))
			_exit(EXIT_FAILURE);
	}

	if (!acquire_basic_creds(pid, pidfd, ns_fd, &root_fd, &cwd_fd))
		_exit(EXIT_FAILURE);

	if (!acquire_final_creds(pid, uid, gid, fsuid, fsgid))
		_exit(EXIT_FAILURE);

	if (use_fuse) {
		int status;
		pid_t pid_fuse;

		pid_fuse = fork();
		if (pid_fuse < 0)
			_exit(EXIT_FAILURE);

		if (pid_fuse == 0) {
			const char *fuse_source, *fuse_target, *fuse_opts;

			fuse_source = advance_arg(true);
			fuse_target = advance_arg(true);
			fuse_opts = advance_arg(true);

			// Drop the real and saved IDs too: execve() grants full
			// capabilities to a process whose real UID is 0.
			if (setresgid(gid, gid, gid) || setresuid(uid, uid, uid))
				_exit(EXIT_FAILURE);

			if (strcmp(fuse_opts, "") == 0)
				execlp("mount.fuse", "mount.fuse", fuse_source, fuse_target, (char *) NULL);
			else
				execlp("mount.fuse", "mount.fuse", fuse_source, fuse_target, "-o", fuse_opts, (char *) NULL);
			_exit(EXIT_FAILURE);
		}

		ret = waitpid(pid_fuse, &status, 0);
		if ((ret != pid_fuse) || !WIFEXITED(status) || WEXITSTATUS(status))
			_exit(EXIT_FAILURE);
	} else if (strcmp(shiftfs, "idmapped") == 0) {
		int fd_tree;
		int fs_fd = -EBADF;

		struct lxc_mount_attr attr = {
		    .attr_set		= MOUNT_ATTR_IDMAP,
		};

		fs_fd = lxd_fsopen(fstype, FSOPEN_CLOEXEC);
		if (fs_fd < 0)
			die("error: failed to create detached idmapped mount: fsopen");

		ret = lxd_fsconfig(fs_fd, FSCONFIG_SET_STRING, "source", source, 0);
		if (ret < 0)
			die("error: failed to create detached idmapped mount: fsconfig");

		ret = lxd_fsconfig(fs_fd, FSCONFIG_CMD_CREATE, NULL, NULL, 0);
		if (ret < 0)
			die("error: failed to create detached idmapped mount: fsconfig");

		fd_tree = lxd_fsmount(fs_fd, FSMOUNT_CLOEXEC, flags);
		if (fd_tree < 0)
			die("error: failed to create detached idmapped mount: fsmount");

		attr.userns_fd = fd_userns;
		ret = lxd_mount_setattr(fd_tree, "", AT_EMPTY_PATH, &attr, sizeof(attr));
		if (ret < 0)
			die("error: failed to create detached idmapped mount");

		ret = setns(fd_mntns, CLONE_NEWNS);
		if (ret)
			die("error: failed to attach to old mount namespace");

		attach_userns_fd(ns_fd);

		if (!change_namespaces(pidfd, ns_fd, CLONE_NEWUSER))
			die("error: failed to change to target user namespace");

		if (!reacquire_basic_creds(pidfd, ns_fd, root_fd, cwd_fd))
			die("error: failed to acquire basic creds");

		if (!acquire_final_creds(pid, nsuid, nsgid, nsfsuid, nsfsgid))
			die("error: failed to acquire final creds");

		ret = lxd_move_mount(fd_tree, "", -EBADF, target, MOVE_MOUNT_F_EMPTY_PATH);
		if (ret)
			die("error: failed to attach detached mount");
	} else if (strcmp(shiftfs, "shiftfs") == 0) {
		char template[] = P_tmpdir "/.lxd_tmp_mount_XXXXXX";

		// Create basic mount in container's mount namespace.
		// If @target is on a shared mount then @source will become a
		// shared mount.
		ret = mount(source, target, fstype, flags, data);
		if (ret)
			_exit(EXIT_FAILURE);

		// If the parent mount of @target is a shared mount we won't be
		// able to MS_MOVE the shiftfs mount. So make @target a
		// dependent mount. This is safe since we created a new
		// bind-mount above anyway.
		ret = mount(NULL, target, NULL, MS_SLAVE | MS_REC, NULL);
		if (ret) {
			umount2(target, MNT_DETACH); // @source@target
			_exit(EXIT_FAILURE);
		}

		// Mark the mount as shiftable.
		ret = mount(target, target, "shiftfs", 0, "mark,passthrough=3");
		if (ret) {
			umount2(target, MNT_DETACH); // @source@target
			_exit(EXIT_FAILURE);
		}

		// We need to reattach to the old mount namespace, then attach
		// to the user namespace of the container, and then attach to
		// the mount namespace again to get the ownership right when
		// creating our final shiftfs mount.
		ret = setns(fd_mntns, CLONE_NEWNS);
		if (ret) {
			umount2(target, MNT_DETACH); // @source@target
			umount2(target, MNT_DETACH); // @shiftfs@target
			_exit(EXIT_FAILURE);
		}

		if (!change_namespaces(pidfd, ns_fd, CLONE_NEWUSER)) {
			umount2(target, MNT_DETACH); // @source@target
			umount2(target, MNT_DETACH); // @shiftfs@target
			_exit(EXIT_FAILURE);
		}

		if (!reacquire_basic_creds(pidfd, ns_fd, root_fd, cwd_fd)) {
			umount2(target, MNT_DETACH); // @source@target
			umount2(target, MNT_DETACH); // @shiftfs@target
			_exit(EXIT_FAILURE);
		}

		if (!acquire_final_creds(pid, nsuid, nsgid, nsfsuid, nsfsgid)) {
			umount2(target, MNT_DETACH); // @source@target
			umount2(target, MNT_DETACH); // @shiftfs@target
			_exit(EXIT_FAILURE);
		}

		// This is weird to explain without having mount structures
		// clearly represented in your head: @template's mount is
		// likely /. That's likely a shared mount. If we MS_MOVE
		// @target to @template then not just would @target become a
		// shared mount. It also means @target would have a shared
		// mount - again likely / - as it's parent. So the next MS_MOVE
		// would fail.
		//
		// IOW, we need a non-shared mount we can temporarily move
		// @target to and that serve's as @target's non-shared parent mount.
		ret = make_private_tmpmount(template, is_dir(target));
		if (ret) {
			umount2(target, MNT_DETACH); // @source@target
			umount2(target, MNT_DETACH); // @shiftfs@target
			_exit(EXIT_FAILURE);
		}

		ret = mount(target, template, "shiftfs", 0, "passthrough=3");
		if (ret) {
			umount2(target, MNT_DETACH);	// @source@target
			umount2(target, MNT_DETACH);	// @shiftfs@target
			umount2(template, MNT_DETACH);	// @template@template
			_exit(EXIT_FAILURE);
		}

		umount2(target, MNT_DETACH); // @source@target
		umount2(target, MNT_DETACH); // @shiftfs@target

		ret = mount(template, target, "none", MS_MOVE | MS_REC, NULL);
		if (ret) {
			umount2(template, MNT_DETACH); // @shiftfs@template
			umount2(template, MNT_DETACH); // @template@template
			remove(template);
			_exit(EXIT_FAILURE);
		}

		umount2(template, MNT_DETACH); // @template@template
		remove(template);
	} else {
		if (mount(source, target, fstype, flags, data) < 0)
			_exit(EXIT_FAILURE);
	}
}

static void sched_setscheduler_emulate(void)
{
	__do_close int pidfd = -EBADF, ns_fd = -EBADF;
	pid_t pid_caller = -ESRCH, pid_target = -ESRCH;
	int policy = -1, sched_priority = -1;
	int switch_pidns = 0;
	struct sched_param param = {};
	cap_t caps;

	pid_caller = atoi(advance_arg(true));

	pidfd = atoi(advance_arg(true));
	ns_fd = pidfd_nsfd(pidfd, pid_caller);
	if (ns_fd < 0)
		_exit(EXIT_FAILURE);

	switch_pidns = atoi(advance_arg(true));

	pid_target = atoi(advance_arg(true));
	if (pid_target < 0)
		_exit(EXIT_FAILURE);

	policy = atoi(advance_arg(true));
	if (policy < 0)
		_exit(EXIT_FAILURE);

	sched_priority = atoi(advance_arg(true));
	if (sched_priority < 0)
		_exit(EXIT_FAILURE);

	param.sched_priority = sched_priority;

	caps = cap_get_pid(pid_caller);
	if (!caps)
		_exit(EXIT_FAILURE);

	if (!lxd_cap_is_set(caps, CAP_SYS_NICE, CAP_EFFECTIVE))
		_exit(EXIT_FAILURE);

	if (switch_pidns && !change_namespaces(pidfd, ns_fd, CLONE_NEWPID))
		_exit(EXIT_FAILURE);

	if (sched_setscheduler(pid_target, policy, &param))
		_exit(EXIT_FAILURE);
}

void forksyscall(void)
{
	char *syscall = NULL;

	// Check that we're root
	if (geteuid() != 0)
		_exit(EXIT_FAILURE);

	// Get the subcommand
	syscall = advance_arg(false);
	if (syscall == NULL ||
	    (strcmp(syscall, "--help") == 0 ||
	     strcmp(syscall, "--version") == 0 || strcmp(syscall, "-h") == 0))
		_exit(EXIT_SUCCESS);

	if (strcmp(syscall, "mknod") == 0)
		mknod_emulate();
	else if (strcmp(syscall, "sched_setscheduler") == 0)
		sched_setscheduler_emulate();
	else if (strcmp(syscall, "setxattr") == 0)
		setxattr_emulate();
	else if (strcmp(syscall, "mount") == 0)
		mount_emulate();
	else
		_exit(EXIT_FAILURE);

	_exit(EXIT_SUCCESS);
}
*/
import "C"

import (
	"fmt"

	"github.com/spf13/cobra"

	// Used by cgo
	_ "github.com/canonical/lxd/lxd/include"
)

type cmdForksyscall struct {
	global *cmdGlobal
}

func (c *cmdForksyscall) Command() *cobra.Command {
	// Main subcommand
	cmd := &cobra.Command{}
	cmd.Use = "forksyscall <syscall> <PID> <PidFd|NotifyFd> [...]"
	cmd.Short = "Perform syscall operations"
	cmd.Long = `Description:
  Perform syscall operations

  This set of internal commands is used for all seccomp-based container syscall
  operations.
`
	cmd.RunE = c.Run
	cmd.Hidden = true

	return cmd
}

func (c *cmdForksyscall) Run(cmd *cobra.Command, args []string) error {
	return fmt.Errorf("This command should have been intercepted in cgo")
}
