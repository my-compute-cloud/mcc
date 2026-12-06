package agent

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// gpus reads NVIDIA GPUs through nvidia-smi, where it is installed, and AMD GPUs from what
// their driver puts in sysfs.
func gpus() []protocol.GpuUsage {
	out := parseNvidiaSMI(output("nvidia-smi", "--query-gpu=name,utilization.gpu,memory.used,memory.total", "--format=csv,noheader,nounits"))
	return append(out, amdGPUs("/sys/class/drm")...)
}

// amdGPUs reads each card under drm that has amdgpu's gpu_busy_percent.
func amdGPUs(drm string) []protocol.GpuUsage {
	cards, _ := filepath.Glob(filepath.Join(drm, "card[0-9]*", "device", "gpu_busy_percent"))
	var out []protocol.GpuUsage
	for _, busy := range cards {
		dev := filepath.Dir(busy)
		num := func(name string) int {
			b, err := os.ReadFile(filepath.Join(dev, name))
			if err != nil {
				return 0
			}
			v, _ := strconv.Atoi(strings.TrimSpace(string(b)))
			return v
		}
		name := "AMD GPU"
		if b, err := os.ReadFile(filepath.Join(dev, "product_name")); err == nil && strings.TrimSpace(string(b)) != "" {
			name = strings.TrimSpace(string(b))
		}
		out = append(out, protocol.GpuUsage{
			Name:               name,
			UtilizationPercent: num("gpu_busy_percent"),
			MemoryUsedBytes:    num("mem_info_vram_used"),
			MemoryTotalBytes:   num("mem_info_vram_total"),
		})
	}
	return out
}
