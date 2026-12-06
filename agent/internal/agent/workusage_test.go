package agent

import (
	"testing"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/executor/fake"
)

func TestWorkSaysWhatItUsesWhileItRunsAndWhenItEnds(t *testing.T) {
	f := fake.New()
	f.JobDuration = 2500 * time.Millisecond
	f.Using = executor.Usage{CPU: 1500 * time.Millisecond, Memory: 3 << 30, MemoryPeak: 4 << 30}
	// Every heartbeat measures, so that one does while the work runs.
	cp, _, _ := startAgentOpts(t, config.DefaultPolicy(), f, func(o *Options) { o.UsageEvery = time.Nanosecond })
	<-cp.hellos
	cp.next(func(m map[string]any) bool {
		imgs, _ := m["images_ready"].([]any)
		return m["type"] == "capacity" && len(imgs) == 1
	})
	cp.send(startMsg("a1"))
	cp.next(status("a1", "running"))

	// A heartbeat that measures the machine measures the work running on it.
	var beat map[string]any
	for deadline := time.After(5 * time.Second); beat == nil; {
		select {
		case m := <-cp.beats:
			u, _ := m["usage"].(map[string]any)
			if w, _ := u["work"].([]any); len(w) == 1 {
				beat = m
			}
		case <-deadline:
			t.Fatal("no heartbeat said what the work uses")
		}
	}
	w := beat["usage"].(map[string]any)["work"].([]any)[0].(map[string]any)
	if w["assignment_id"] != "a1" || w["cpu_milliseconds"].(float64) != 1500 || w["memory_bytes"].(float64) != 3<<30 {
		t.Errorf("work = %v", w)
	}

	done := cp.next(status("a1", "finished"))
	u, _ := done["usage"].(map[string]any)
	if u["cpu_milliseconds"].(float64) != 1500 || u["memory_peak_bytes"].(float64) != 4<<30 {
		t.Errorf("usage = %v", u)
	}
}
