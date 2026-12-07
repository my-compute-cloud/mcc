package agent

import (
	"encoding/binary"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

func loadAverage() (float64, bool) {
	// struct loadavg { fixpt_t ldavg[3]; long fscale; }
	b, err := unix.SysctlRaw("vm.loadavg")
	if err != nil || len(b) < 24 {
		return 0, false
	}
	scale := binary.LittleEndian.Uint64(b[16:24])
	if scale == 0 {
		return 0, false
	}
	return float64(binary.LittleEndian.Uint32(b[0:4])) / float64(scale), true
}

// memory reads the machine's memory and how much of it new work could have, in bytes, as
// Activity Monitor counts it: what is not app memory, wired or compressed. That is the pages
// that are free, those that hold files (macOS keeps little free and caches files in the rest,
// giving them up as soon as anything needs the room), and those that apps said may be thrown
// away. Read-ahead (speculative) pages hold files too, and are already among the file pages.
// Then swap, and the kernel's own word on memory pressure.
func memory() (m memoryReading) {
	m.total, _ = unix.SysctlUint64("hw.memsize")
	var pages uint64
	ok := true
	for _, name := range []string{"vm.page_free_count", "vm.page_pageable_external_count", "vm.page_purgeable_count"} {
		// A count is 4 bytes on some systems and 8 on others.
		b, err := unix.SysctlRaw(name)
		switch {
		case err == nil && len(b) == 4:
			pages += uint64(binary.LittleEndian.Uint32(b))
		case err == nil && len(b) == 8:
			pages += binary.LittleEndian.Uint64(b)
		default:
			ok = false
		}
	}
	if ok {
		m.available = min(pages*uint64(unix.Getpagesize()), m.total)
	}
	// struct xsw_usage { u_int64_t xsu_total, xsu_avail, xsu_used; ... }
	if b, err := unix.SysctlRaw("vm.swapusage"); err == nil && len(b) >= 24 {
		m.swapTotal = binary.LittleEndian.Uint64(b[0:8])
		m.swapUsed = binary.LittleEndian.Uint64(b[16:24])
	}
	// kVMPressureNormal, Warning, Critical.
	if level, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level"); err == nil {
		m.pressure = map[uint32]string{1: "normal", 2: "warning", 4: "critical"}[level]
	}
	return m
}

// The host port, asked for once: each call to mach_host_self adds a reference to it.
var hostPort = sync.OnceValue(func() uintptr {
	r, _, _ := syscall_syscall(libc_mach_host_self_trampoline_addr, 0, 0, 0)
	return r
})

// cpuTimes reads the machine's CPU ticks with host_statistics(HOST_CPU_LOAD_INFO). macOS counts
// them at 100 a second.
func cpuTimes() []protocol.CpuTime {
	const (
		hostCPULoadInfo = 3
		ticksPerSecond  = 100
	)
	// struct host_cpu_load_info { natural_t cpu_ticks[CPU_STATE_MAX]; }: user, system, idle, nice.
	var ticks [4]uint32
	count := uint32(len(ticks))
	host := hostPort()
	if host == 0 {
		return nil
	}
	r, _, _ := syscall_syscall6(libc_host_statistics_trampoline_addr, host, hostCPULoadInfo,
		uintptr(unsafe.Pointer(&ticks[0])), uintptr(unsafe.Pointer(&count)), 0, 0)
	if r != 0 || count != uint32(len(ticks)) {
		return nil
	}
	out := make([]protocol.CpuTime, 0, len(ticks))
	for i, mode := range []string{"user", "system", "idle", "nice"} {
		out = append(out, protocol.CpuTime{Mode: mode, Milliseconds: int(uint64(ticks[i]) * 1000 / ticksPerSecond)})
	}
	return out
}
