package cgroup

// Resource identifies a cgroup v2 controller or feature.
type Resource string

const (
	// IO controls block I/O limits and weights.
	IO Resource = "io"
	// CPU controls CPU time and accounting.
	CPU Resource = "cpu"
	// CPUSet controls CPU pinning.
	CPUSet Resource = "cpuset"
	// Devices controls device access through BPF.
	Devices Resource = "devices"
	// Freezer controls pausing and resuming processes.
	Freezer Resource = "freezer"
	// Hugetlb controls huge page limits.
	Hugetlb Resource = "hugetlb"
	// Memory controls memory limits and accounting.
	Memory Resource = "memory"
	// MemorySwap controls swap limits.
	MemorySwap Resource = "memory.swap.max"
	// MemorySwapUsage reports swap usage.
	MemorySwapUsage Resource = "memory.swap.current"
	// Pids controls the process count.
	Pids Resource = "pids"
)
