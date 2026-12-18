package drivers

import (
	"testing"
)

func TestQemuCPUTopology_EmptyPinSet(t *testing.T) {
	d := &qemu{}

	// A reversed range expands to no CPUs and must not produce a topology.
	_, _, _, _, _, err := d.cpuTopology("3-1")
	if err == nil {
		t.Fatal("Expected an error for an empty CPU pin set")
	}
}
