package drivers

import (
	"fmt"
	"hash/fnv"
)

// lxcCommandSocket returns the abstract address of the command socket of a container's LXC monitor.
func lxcCommandSocket(lxcPath string, name string) string {
	path := lxcPath + "/" + name
	addr := "@" + path + "/command"

	// liblxc uses a hash of the path instead when the address does not fit in sun_path.
	if len(addr) < 107 {
		return addr
	}

	hash := fnv.New64a()
	_, _ = hash.Write([]byte(path))

	return fmt.Sprintf("@lxc/%016x/command", hash.Sum64())
}
