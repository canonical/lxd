//go:build linux && cgo && !agent

package sys

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/canonical/lxd/lxd/cgroup"
	"github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/idmap"
	"github.com/canonical/lxd/lxd/node"
	"github.com/canonical/lxd/lxd/storage/filesystem"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/osarch"
	"github.com/canonical/lxd/shared/version"
)

// InotifyTargetInfo records the inotify information associated with a given
// inotify target.
type InotifyTargetInfo struct {
	Mask uint32
	Wd   int
	Path string
}

// InotifyInfo records the inotify information associated with a given
// inotify instance.
type InotifyInfo struct {
	Fd int
	sync.RWMutex
	Targets map[string]*InotifyTargetInfo
}

// AppArmorFeaturesInfo records the AppArmor features availability.
type AppArmorFeaturesInfo struct {
	sync.Mutex
	Map map[string]bool
}

// OS is a high-level facade for accessing all operating-system
// level functionality that LXD uses.
type OS struct {
	// Directories
	CacheDir string // Cache directory (e.g. /var/cache/lxd/).
	LogDir   string // Log directory (e.g. /var/log/lxd).
	VarDir   string // Data directory (e.g. /var/lib/lxd/).

	// Daemon environment
	Architectures   []int           // Cache of detected system architectures
	BackingFS       string          // Backing filesystem of $LXD_DIR/containers
	ExecPath        string          // Absolute path to the LXD executable
	IdmapSet        *idmap.IdmapSet // Information about user/group ID mapping
	InotifyWatch    InotifyInfo
	LxcPath         string      // Path to the $LXD_DIR/containers directory
	MockMode        bool        // If true some APIs will be mocked (for testing)
	Nodev           atomic.Bool // Set when the devices path is mounted nodev.
	RunningInUserNS bool

	// Privilege dropping
	UnprivUser  string
	UnprivUID   uint32
	UnprivGroup string
	UnprivGID   uint32

	// Apparmor features
	AppArmorAdmin     bool
	AppArmorAvailable bool
	AppArmorConfined  bool
	AppArmorStacked   bool
	AppArmorStacking  bool
	AppArmorFeatures  AppArmorFeaturesInfo
	AppArmorCacheLoc  string
	AppArmorCacheDir  string // Based on AppArmorCacheLoc, but may also point to a subdirectory influenced by features.

	// Cgroup features
	CGInfo cgroup.Info

	// Kernel features
	BPFToken                bool        // BPFToken indicates support for BPF token delegation mechanism.
	CloseRange              bool        // CloseRange indicates support for the close_range syscall.
	CoreScheduling          atomic.Bool // CoreScheduling indicates support for core scheduling syscalls.
	IdmappedMounts          bool        // IdmappedMounts indicates kernel support for VFS idmap.
	NativeTerminals         bool        // NativeTerminals indicates support for TIOGPTPEER ioctl.
	NetnsGetifaddrs         bool        // NetnsGetifaddrs indicates support for NETLINK_GET_STRICT_CHK.
	PidFds                  atomic.Bool // PidFds indicates support for PID fds.
	PidFdSetns              bool        // PidFdSetns indicates support for setns through PID fds.
	SeccompListenerAddfd    bool        // SeccompListenerAddfd indicates support for passing new FD to process through seccomp notify.
	SeccompListener         bool        // SeccompListener indicates support for seccomp notify.
	SeccompListenerContinue bool        // SeccompListenerContinue indicates support continuing syscalls path for process through seccomp notify.
	UeventInjection         bool        // UeventInjection indicates support for injecting uevents to a specific netns.
	UnprivBinfmt            bool        // UnprivBinfmt indicates support for mounting binfmt_misc inside of a user namespace.
	VFS3Fscaps              bool        // VFS3FScaps indicates support for v3 filesystem capabilities.

	// LXC features
	LXCFeatures map[string]bool

	// OS info
	ReleaseInfo map[string]string
	Uname       *shared.Utsname
	BootTime    time.Time

	// Version info
	KernelVersion   version.DottedVersion
	AppArmorVersion *version.DottedVersion // AppArmorVersion is nil if AppArmorAvailable is false.

	// Storage capabilities
	CephModernMountSyntax bool

	// LXD server UUID
	ServerUUID string
}

// DefaultOS returns a fresh uninitialized OS instance with default values.
func DefaultOS() *OS {
	newOS := &OS{
		VarDir:   shared.VarPath(),
		CacheDir: shared.CachePath(),
		LogDir:   shared.LogPath(),
	}

	newOS.InotifyWatch.Fd = -1
	newOS.InotifyWatch.Targets = make(map[string]*InotifyTargetInfo)
	newOS.ReleaseInfo = make(map[string]string)
	return newOS
}

// Init our internal data structures.
func (s *OS) Init() ([]cluster.Warning, error) {
	var dbWarnings []cluster.Warning

	_, err := os.Stat("/sys/fs/cgroup/cgroup.controllers")
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("LXD requires a unified cgroup v2 hierarchy on the host")
	}

	if err != nil {
		return nil, err
	}

	err = s.initDirs()
	if err != nil {
		return nil, err
	}

	err = s.initServerUUID()
	if err != nil {
		return nil, err
	}

	s.Architectures, err = util.GetArchitectures()
	if err != nil {
		return nil, err
	}

	s.LxcPath = filepath.Join(s.VarDir, "containers")

	s.BackingFS, err = filesystem.Detect(s.LxcPath)
	if err != nil {
		logger.Error("Error detecting backing fs", logger.Ctx{"err": err})
	}

	// Detect if it is possible to run daemons as an unprivileged user and group.
	for _, userName := range []string{"lxd", "nobody"} {
		u, err := user.Lookup(userName)
		if err != nil {
			continue
		}

		uid, err := strconv.ParseUint(u.Uid, 10, 32)
		if err != nil {
			return nil, err
		}

		s.UnprivUser = userName
		s.UnprivUID = uint32(uid)
		break
	}

	// The "lxd" group isn't used as it usually grants access to the LXD socket.
	for _, groupName := range []string{"nogroup", "nobody"} {
		g, err := user.LookupGroup(groupName)
		if err != nil {
			continue
		}

		gid, err := strconv.ParseUint(g.Gid, 10, 32)
		if err != nil {
			return nil, err
		}

		s.UnprivGroup = groupName
		s.UnprivGID = uint32(gid)
		break
	}

	s.IdmapSet = idmap.GetIdmapSet()
	s.ExecPath = util.GetExecPath()
	s.RunningInUserNS = shared.RunningInUserNS()

	dbWarnings = s.initAppArmor()
	cgroup.Init()
	s.CGInfo = cgroup.GetInfo()

	// Fill in the OS release info.
	osInfo, err := osarch.GetLSBRelease()
	if err != nil {
		return nil, err
	}

	s.ReleaseInfo = osInfo

	uname, err := shared.Uname()
	if err != nil {
		return nil, err
	}

	s.Uname = uname

	kernelVersion, err := version.Parse(uname.Release)
	if err == nil {
		s.KernelVersion = *kernelVersion
	}

	// Check if the kernel supports the modern CephFS mount syntax (>= 5.17.0).
	minCephMountVer, _ := version.NewDottedVersion("5.17.0")
	s.CephModernMountSyntax = s.KernelVersion.Compare(minCephMountVer) >= 0

	// Fill in the boot time.
	out, err := os.ReadFile("/proc/stat")
	if err != nil {
		return nil, err
	}

	btime := int64(0)
	for line := range strings.SplitSeq(string(out), "\n") {
		if !strings.HasPrefix(line, "btime ") {
			continue
		}

		fields := strings.Fields(line)
		btime, err = strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return nil, err
		}

		break
	}

	if btime > 0 {
		s.BootTime = time.Unix(btime, 0)
	}

	return dbWarnings, nil
}

// initServerUUID checks if there is a server.uuid file in OS.VarDir. If it is present, the contents are set as
// OS.ServerUUID. If it is not present, a new v7 UUID is created and written to the file, and then set as OS.ServerUUID.
func (s *OS) initServerUUID() error {
	uuidPath := filepath.Join(s.VarDir, "server.uuid")

	uuidBytes, err := os.ReadFile(uuidPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("Failed reading server.uuid file: %w", err)
	}

	if err == nil {
		s.ServerUUID = string(uuidBytes)
		return nil
	}

	// File doesn't exist; generate a new UUID and write it.
	newServerUUID, err := uuid.NewV7()
	if err != nil {
		return fmt.Errorf("Failed generating a new server UUID: %w", err)
	}

	serverUUID := newServerUUID.String()

	err = os.WriteFile(uuidPath, []byte(serverUUID), 0600)
	if err != nil {
		return fmt.Errorf("Failed creating server.uuid file: %w", err)
	}

	s.ServerUUID = serverUUID
	return nil
}

// InitStorage initialises the storage layer after it has been mounted.
func (s *OS) InitStorage(config *node.Config) error {
	return s.initStorageDirs(config)
}

// InUbuntuCore returns true if we're running on Ubuntu Core.
func (s *OS) InUbuntuCore() bool {
	if !shared.InSnap() {
		return false
	}

	if s.ReleaseInfo["NAME"] == "Ubuntu Core" {
		return true
	}

	return false
}

// GetUnixSocket returns the full path to the unix.socket file that this daemon is listening on. Used by tests.
func (s *OS) GetUnixSocket() string {
	path := os.Getenv("LXD_SOCKET")
	if path != "" {
		return path
	}

	return filepath.Join(s.VarDir, "unix.socket")
}
