package agent

import (
	"reflect"
	"testing"

	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

func TestGPUsAreReadFromWhatTheSystemSays(t *testing.T) {
	ioreg := `+-o AGXAcceleratorG17X  <class AGXAcceleratorG17X, id 0x100000abc, registered>
    {
      "PerformanceStatistics" = {"In use system memory"=1069432832,"Device Utilization %"=37,"Renderer Utilization %"=30}
      "model" = "Apple M5 Max"
      "gpu-core-count" = 40
    }
+-o AMDRadeonX6000_AMDNavi14GraphicsAccelerator  <class AMDRadeonX6000>
    {
      "model" = "AMD Radeon Pro 5500M"
      "VRAM,totalMB" = 8192
      "PerformanceStatistics" = {"vramUsedBytes"=1048576,"Device Utilization %"=5}
    }
`
	want := []protocol.GpuUsage{
		{Name: "Apple M5 Max", Cores: 40, UtilizationPercent: 37},
		{Name: "AMD Radeon Pro 5500M", UtilizationPercent: 5, MemoryUsedBytes: 1 << 20, MemoryTotalBytes: 8 << 30},
	}
	if got := parseIOReg([]byte(ioreg)); !reflect.DeepEqual(got, want) {
		t.Errorf("ioreg: %+v", got)
	}
	smi := "NVIDIA L4, 63, 1024, 23034\nNVIDIA L4, [N/A], 0, 23034\n"
	want = []protocol.GpuUsage{
		{Name: "NVIDIA L4", UtilizationPercent: 63, MemoryUsedBytes: 1 << 30, MemoryTotalBytes: 23034 << 20},
		{Name: "NVIDIA L4", MemoryTotalBytes: 23034 << 20},
	}
	if got := parseNvidiaSMI([]byte(smi)); !reflect.DeepEqual(got, want) {
		t.Errorf("nvidia-smi: %+v", got)
	}
	if got := parseIOReg(nil); got != nil {
		t.Errorf("nothing: %+v", got)
	}
}
