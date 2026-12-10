package cgroup

import (
	"errors"
	"strings"
)

// New returns a cgroup backed by the given reader and writer.
func (info Info) New(rw ReadWriter) (*CGroup, error) {
	if rw == nil {
		return nil, errors.New("A CGroup read/writer is required")
	}

	return &CGroup{rw: rw, info: info}, nil
}

func (cg *CGroup) get(key string) (string, error) {
	controller, _, _ := strings.Cut(key, ".")
	if !cg.info.Supports(Resource(controller)) {
		return "", ErrControllerMissing
	}

	return cg.rw.Get(V2, controller, key)
}

func (cg *CGroup) set(key string, value string) error {
	controller, _, _ := strings.Cut(key, ".")
	if !cg.info.Supports(Resource(controller)) {
		return ErrControllerMissing
	}

	return cg.rw.Set(V2, controller, key, value)
}
