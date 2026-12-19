package cgroup

import (
	"errors"
	"testing"
)

// memoryReadWriter returns the given value for every memory key.
type memoryReadWriter struct {
	value string
	err   error
}

func (rw memoryReadWriter) Get(_ Backend, _ string, _ string) (string, error) {
	return rw.value, rw.err
}

func (rw memoryReadWriter) Set(_ Backend, _ string, _ string, _ string) error {
	return nil
}

func TestGetMemoryLimitsV2(t *testing.T) {
	oldVersion, hadVersion := cgControllers["memory"]
	cgControllers["memory"] = V2
	t.Cleanup(func() {
		if hadVersion {
			cgControllers["memory"] = oldVersion
		} else {
			delete(cgControllers, "memory")
		}
	})

	tests := []struct {
		name      string
		value     string
		err       error
		expected  int64
		expectErr bool
	}{
		{"No limit", "max", nil, -1, false},
		{"Limit", "1073741824", nil, 1073741824, false},
		{"Unreadable", "", errors.New("Boom"), -1, true},
		{"Garbage", "garbage", nil, -1, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cg, err := New(memoryReadWriter{value: tt.value, err: tt.err})
			if err != nil {
				t.Fatal(err)
			}

			for name, get := range map[string]func() (int64, error){"hard": cg.GetMemoryLimit, "soft": cg.GetMemorySoftLimit} {
				limit, err := get()
				if (err != nil) != tt.expectErr {
					t.Errorf("%s limit: expected error %v, got %v", name, tt.expectErr, err)
				}

				if limit != tt.expected {
					t.Errorf("%s limit: expected %d, got %d", name, tt.expected, limit)
				}
			}
		})
	}
}
