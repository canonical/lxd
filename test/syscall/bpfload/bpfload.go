// Command bpfload loads a device cgroup bpf program with bpf(2). The "plain" program only allows
// all devices, the "probe" program also calls bpf_probe_read_kernel, which needs CAP_PERFMON.
package main

import (
	"log"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// bpfFuncProbeReadKernel is the number of the bpf_probe_read_kernel helper.
const bpfFuncProbeReadKernel = 113

// progLoadAttr is the BPF_PROG_LOAD part of union bpf_attr.
type progLoadAttr struct {
	progType    uint32
	insnCnt     uint32
	insns       uint64
	license     uint64
	logLevel    uint32
	logSize     uint32
	logBuf      uint64
	kernVersion uint32
	progFlags   uint32
	progName    [unix.BPF_OBJ_NAME_LEN]byte
}

// insn is a struct bpf_insn.
type insn struct {
	code uint8
	regs uint8 // Source register in the high nibble, destination register in the low one.
	off  int16
	imm  int32
}

func main() {
	if len(os.Args) != 2 {
		log.Fatalf("Usage: %s plain|probe", os.Args[0])
	}

	movImm := func(dst uint8, imm int32) insn {
		return insn{code: unix.BPF_ALU64 | unix.BPF_MOV | unix.BPF_K, regs: dst, imm: imm}
	}

	prog := make([]insn, 0, 7)
	switch os.Args[1] {
	case "plain":
	case "probe":
		prog = append(prog,
			// r1 = r10 - 8, r2 = 8, r3 = 0, call bpf_probe_read_kernel.
			insn{code: unix.BPF_ALU64 | unix.BPF_MOV | unix.BPF_X, regs: 10<<4 | 1},
			insn{code: unix.BPF_ALU64 | unix.BPF_ADD | unix.BPF_K, regs: 1, imm: -8},
			movImm(2, 8),
			movImm(3, 0),
			insn{code: unix.BPF_JMP | unix.BPF_CALL, imm: bpfFuncProbeReadKernel},
		)

	default:
		log.Fatalf("Unknown program %q", os.Args[1])
	}

	// Allow the device and exit.
	prog = append(prog, movImm(0, 1), insn{code: unix.BPF_JMP | unix.BPF_EXIT})

	license := []byte("GPL\x00")
	logBuf := make([]byte, 4096)
	attr := progLoadAttr{
		progType: unix.BPF_PROG_TYPE_CGROUP_DEVICE,
		insnCnt:  uint32(len(prog)),
		insns:    uint64(uintptr(unsafe.Pointer(&prog[0]))),
		license:  uint64(uintptr(unsafe.Pointer(&license[0]))),
		logLevel: 1,
		logSize:  uint32(len(logBuf)),
		logBuf:   uint64(uintptr(unsafe.Pointer(&logBuf[0]))),
	}

	fd, _, errno := unix.Syscall(unix.SYS_BPF, unix.BPF_PROG_LOAD, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr))
	runtime.KeepAlive(prog)
	runtime.KeepAlive(license)
	if errno != 0 {
		log.Fatalf("Failed loading the %q program: %v\n%s", os.Args[1], errno, unix.ByteSliceToString(logBuf))
	}

	_ = unix.Close(int(fd))
}
