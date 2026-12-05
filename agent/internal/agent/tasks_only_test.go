package agent

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor/fake"
)

// tasksOnly is a policy whose owner says, with an empty allowed_workloads, that the host takes
// nothing but the tasks it declares.
func tasksOnly(p config.Policy) config.Policy {
	p.AllowedWorkloads = &[]string{}
	return p
}

// A host that takes declared tasks only tells the control plane so, with an empty list that is
// sent and not left out: left out, it would read as the default of GitHub runners.
func TestATasksOnlyHostReportsAnEmptyListOfWorkloads(t *testing.T) {
	r := policyReport(tasksOnly(config.DefaultPolicy()), true)
	if r.AllowedWorkloads == nil || len(r.AllowedWorkloads) != 0 {
		t.Fatalf("workloads %#v", r.AllowedWorkloads)
	}
	b, _ := json.Marshal(r)
	if !strings.Contains(string(b), `"allowed_workloads":[]`) {
		t.Fatalf("report %s", b)
	}
	// The default is said in full too.
	b, _ = json.Marshal(policyReport(config.DefaultPolicy(), true))
	if !strings.Contains(string(b), `"allowed_workloads":["github-runner"]`) {
		t.Fatalf("report %s", b)
	}

	cp, _, _ := startAgent(t, tasksOnly(config.DefaultPolicy()), fake.New())
	if got := (<-cp.hellos).Policy; got.AllowedWorkloads == nil || len(got.AllowedWorkloads) != 0 {
		t.Fatalf("hello %+v", got)
	}
}

// Whatever the control plane sends, a tasks-only host refuses GitHub Actions jobs and scripts,
// and starts no VM for them.
func TestATasksOnlyHostRefusesGitHubJobsAndScripts(t *testing.T) {
	cases := []struct {
		name  string
		start map[string]any
		want  string
	}{
		{"a GitHub Actions job", startMsg("r1"), "GitHub Actions jobs are not allowed"},
		{"a script", scriptStart("r1", "id"), "scripts are not allowed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := fake.New()
			cp, _, _ := startAgent(t, tasksOnly(config.DefaultPolicy()), f)
			<-cp.hellos
			if capacity := cp.next(isType("capacity")); capacity["scripts"] == true {
				t.Fatalf("a tasks-only host says it takes scripts: %v", capacity)
			}
			cp.send(c.start)
			m := cp.next(status("r1", "failed"))
			if !strings.Contains(m["reason"].(string), c.want) || m["code"] != "refused_policy" {
				t.Fatalf("refusal %v", m)
			}
			if started, _ := f.Snapshot(); len(started) != 0 {
				t.Errorf("a VM was started for refused work: %v", started)
			}
		})
	}
}

// The tasks it declares are what a tasks-only host is for: they run.
func TestATasksOnlyHostRunsItsDeclaredTasks(t *testing.T) {
	record := filepath.Join(t.TempDir(), "record")
	cp, _, _ := startHostAgent(t, tasksOnly(taskPolicy(t, record, "exit 0")), oneRunner(""))
	<-cp.hellos
	cp.send(taskStart("t1", "build", nil, 0))
	cp.next(status("t1", "running"))
	if m := cp.next(status("t1", "finished")); m["code"] != nil {
		t.Fatalf("a declared task on a tasks-only host: %v", m)
	}
}
