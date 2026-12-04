package agent

import "testing"

func TestLinuxReadingsAreParsed(t *testing.T) {
	cpu := parseStat([]byte("cpu  100 2 30 4000 5 6 7 8 9 10\ncpu0 1 2 3 4\n"))
	want := map[string]int{"user": 1000, "nice": 20, "system": 300, "idle": 40000, "iowait": 50, "irq": 60, "softirq": 70, "steal": 80}
	if len(cpu) != len(want) {
		t.Fatalf("cpu = %+v", cpu)
	}
	for _, c := range cpu {
		if want[c.Mode] != c.Milliseconds {
			t.Errorf("%s = %d, want %d", c.Mode, c.Milliseconds, want[c.Mode])
		}
	}
	m := parseMeminfo([]byte("MemTotal: 1000 kB\nMemFree: 10 kB\nMemAvailable: 600 kB\nSwapTotal: 200 kB\nSwapFree: 50 kB\n"))
	if m.total != 1000*1024 || m.available != 600*1024 || m.swapTotal != 200*1024 || m.swapUsed != 150*1024 {
		t.Errorf("memory = %+v", m)
	}
	ms, ok := parsePressure([]byte("some avg10=0.00 avg60=0.00 avg300=0.00 total=123456789\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=5\n"))
	if !ok || ms != 123456 {
		t.Errorf("stall = %d, %v", ms, ok)
	}
}
