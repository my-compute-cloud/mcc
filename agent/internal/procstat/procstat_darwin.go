package procstat

import (
	"bytes"
	"encoding/binary"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func readOwn(pid int) (own, bool) {
	ri, ok := rusage(pid)
	if !ok {
		return own{}, false
	}
	return own{self: ticksToDuration(ri.user + ri.system), children: ticksToDuration(ri.childUser + ri.childSystem), memory: ri.footprint}, true
}

// readEntries reads the process table: every process, whichever account's.
func readEntries() ([]entry, bool) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, false
	}
	out := make([]entry, 0, len(procs))
	for _, p := range procs {
		t := p.Proc.P_starttime
		out = append(out, entry{
			id:   id{pid: int(p.Proc.P_pid), started: uint64(t.Sec)*1e6 + uint64(t.Usec)},
			ppid: int(p.Eproc.Ppid), pgid: int(p.Eproc.Pgid),
		})
	}
	return out, true
}

// WithOpenFile finds a process whose command name begins with comm and that has open a file
// whose path ends with suffix. A virtual machine of Apple's Virtualization framework runs in a
// process of its own, not in the process that asked for it, and is told apart by its disk.
func WithOpenFile(comm, suffix string) (int, bool) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return 0, false
	}
	for _, p := range procs {
		name := string(bytes.TrimRight(p.Proc.P_comm[:], "\x00"))
		if !strings.HasPrefix(comm, name) && !strings.HasPrefix(name, comm) {
			continue
		}
		pid := int(p.Proc.P_pid)
		for _, path := range openFiles(pid) {
			if strings.HasSuffix(path, suffix) {
				return pid, true
			}
		}
	}
	return 0, false
}

// rusageInfo is the part of struct rusage_info_v2 that is used.
type rusageInfo struct {
	user, system           uint64 // in Mach absolute time units
	childUser, childSystem uint64
	footprint              uint64
}

func rusage(pid int) (rusageInfo, bool) {
	const rusageInfoV2 = 2
	var b [160]byte // sizeof(struct rusage_info_v2)
	r, _, _ := syscall_syscall(libc_proc_pid_rusage_trampoline_addr, uintptr(pid), rusageInfoV2, uintptr(unsafe.Pointer(&b[0])))
	if int32(r) != 0 {
		return rusageInfo{}, false
	}
	u := func(off int) uint64 { return binary.LittleEndian.Uint64(b[off : off+8]) }
	return rusageInfo{user: u(16), system: u(24), footprint: u(72), childUser: u(96), childSystem: u(104)}, true
}

// The kernel counts a process's CPU time in Mach absolute time, which on Apple silicon is not
// nanoseconds.
var timebase = sync.OnceValues(func() (numer, denom uint32) {
	var tb [2]uint32
	r, _, _ := syscall_syscall(libc_mach_timebase_info_trampoline_addr, uintptr(unsafe.Pointer(&tb[0])), 0, 0)
	if int32(r) != 0 || tb[1] == 0 {
		return 1, 1
	}
	return tb[0], tb[1]
})

func ticksToDuration(ticks uint64) time.Duration {
	numer, denom := timebase()
	return time.Duration(ticks / uint64(denom) * uint64(numer))
}

// openFiles lists the paths of the files a process has open, or nothing if it may not be read.
func openFiles(pid int) []string {
	const (
		procPidListFDs         = 1
		procPidFDVnodePathInfo = 2
		proxFDTypeVnode        = 1
		fdInfoSize             = 8    // struct proc_fdinfo { int32 fd; uint32 type; }
		vnodePathInfoSize      = 1200 // struct vnode_fdinfowithpath
		pathOffset             = 176  // its vip_path
	)
	n, _, _ := syscall_syscall6(libc_proc_pidinfo_trampoline_addr, uintptr(pid), procPidListFDs, 0, 0, 0, 0)
	if int32(n) <= 0 {
		return nil
	}
	buf := make([]byte, int(n)+16*fdInfoSize)
	n, _, _ = syscall_syscall6(libc_proc_pidinfo_trampoline_addr, uintptr(pid), procPidListFDs, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0)
	if int32(n) <= 0 {
		return nil
	}
	var paths []string
	info := make([]byte, vnodePathInfoSize)
	for off := 0; off+fdInfoSize <= int(n); off += fdInfoSize {
		fd := int32(binary.LittleEndian.Uint32(buf[off:]))
		if binary.LittleEndian.Uint32(buf[off+4:]) != proxFDTypeVnode {
			continue
		}
		got, _, _ := syscall_syscall6(libc_proc_pidfdinfo_trampoline_addr, uintptr(pid), uintptr(fd), procPidFDVnodePathInfo, uintptr(unsafe.Pointer(&info[0])), vnodePathInfoSize, 0)
		if int(got) != vnodePathInfoSize {
			continue
		}
		path := info[pathOffset:]
		if i := bytes.IndexByte(path, 0); i >= 0 {
			path = path[:i]
		}
		paths = append(paths, string(path))
	}
	return paths
}
