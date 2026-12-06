package agent

import "github.com/my-compute-cloud/mcc/agent/internal/protocol"

func gpus() []protocol.GpuUsage {
	return parseIOReg(output("ioreg", "-r", "-d", "1", "-w", "0", "-c", "IOAccelerator"))
}
