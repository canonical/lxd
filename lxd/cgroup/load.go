package cgroup

import (
	"errors"
	"strings"
)

// New setups a new CGroup abstraction using the provided read/writer.
func New(rw ReadWriter) (*CGroup, error) {
	if rw == nil {
		return nil, errors.New("A CGroup read/writer is required")
	}

	cg := CGroup{}
	cg.rw = rw

	return &cg, nil
}

func (cg *CGroup) get(key string) (string, error) {
	controller, _, _ := strings.Cut(key, ".")
	if cgControllers[controller] != V2 {
		return "", ErrControllerMissing
	}

	return cg.rw.Get(V2, controller, key)
}

func (cg *CGroup) set(key string, value string) error {
	controller, _, _ := strings.Cut(key, ".")
	if cgControllers[controller] != V2 {
		return ErrControllerMissing
	}

	return cg.rw.Set(V2, controller, key, value)
}
