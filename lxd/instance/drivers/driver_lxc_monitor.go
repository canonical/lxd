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

// lxcCommandSocketConflict returns the first of the other liblxc names sharing the command socket of name, if any.
func lxcCommandSocketConflict(lxcPath string, name string, others []string) (string, bool) {
	addr := lxcCommandSocket(lxcPath, name)

	// Only the hashed form used for long names can be shared.
	if addr == "@"+lxcPath+"/"+name+"/command" {
		return "", false
	}

	for _, other := range others {
		if lxcCommandSocket(lxcPath, other) == addr {
			return other, true
		}
	}

	return "", false
}
