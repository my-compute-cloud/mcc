package agent

import (
	"context"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// gpuTimeout bounds asking a tool about the machine's GPUs, which runs once a minute.
const gpuTimeout = 5 * time.Second

// output runs a tool and returns what it printed, or nothing if it is not there or fails.
func output(name string, args ...string) []byte {
	path, err := exec.LookPath(name)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), gpuTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, args...).Output()
	if err != nil {
		return nil
	}
	return out
}

var (
	ioregEntry  = regexp.MustCompile(`(?m)^\+-o `)
	ioregModel  = regexp.MustCompile(`"model" = "([^"]*)"`)
	ioregCores  = regexp.MustCompile(`"gpu-core-count" = (\d+)`)
	ioregBusy   = regexp.MustCompile(`"Device Utilization %"=(\d+)`)
	ioregMemory = regexp.MustCompile(`"VRAM,totalMB" = (\d+)`)
	ioregUsed   = regexp.MustCompile(`"vramUsedBytes"=(\d+)`)
)

// parseIOReg reads `ioreg -r -d 1 -w 0 -c IOAccelerator`: one entry per GPU, with its
// performance statistics, which macOS keeps for any account to read.
func parseIOReg(b []byte) []protocol.GpuUsage {
	var out []protocol.GpuUsage
	for _, entry := range ioregEntry.Split(string(b), -1) {
		m := ioregModel.FindStringSubmatch(entry)
		if m == nil {
			continue
		}
		g := protocol.GpuUsage{Name: m[1]}
		if v := ioregCores.FindStringSubmatch(entry); v != nil {
			g.Cores, _ = strconv.Atoi(v[1])
		}
		if v := ioregBusy.FindStringSubmatch(entry); v != nil {
			g.UtilizationPercent, _ = strconv.Atoi(v[1])
		}
		// A GPU of its own memory says how much; Apple silicon's shares the machine's.
		if v := ioregMemory.FindStringSubmatch(entry); v != nil {
			mb, _ := strconv.Atoi(v[1])
			g.MemoryTotalBytes = mb << 20
			if u := ioregUsed.FindStringSubmatch(entry); u != nil {
				g.MemoryUsedBytes, _ = strconv.Atoi(u[1])
			}
		}
		out = append(out, g)
	}
	return out
}

// parseNvidiaSMI reads `nvidia-smi --query-gpu=name,utilization.gpu,memory.used,memory.total
// --format=csv,noheader,nounits`, whose memory is in MiB.
func parseNvidiaSMI(b []byte) []protocol.GpuUsage {
	var out []protocol.GpuUsage
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		f := strings.Split(line, ",")
		if len(f) != 4 {
			continue
		}
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		g := protocol.GpuUsage{Name: f[0]}
		// A figure the driver does not have is "[N/A]", and is left out.
		g.UtilizationPercent, _ = strconv.Atoi(f[1])
		used, _ := strconv.Atoi(f[2])
		total, _ := strconv.Atoi(f[3])
		g.MemoryUsedBytes, g.MemoryTotalBytes = used<<20, total<<20
		out = append(out, g)
	}
	return out
}
