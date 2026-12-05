package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

func TestAPolicyCheckSaysWhenAHostTakesNoGitHubJobs(t *testing.T) {
	p := config.DefaultPolicy()
	if got := describePolicy(p); slices.Contains(got, "No GitHub Actions jobs.") {
		t.Fatalf("the default refuses GitHub jobs: %v", got)
	}
	p.AllowedWorkloads = &[]string{}
	p.Tasks = map[string]config.Task{"blip-prod": {}, "blip-lab": {}}
	got := describePolicy(p)
	for _, want := range []string{"No GitHub Actions jobs.", "No callers' scripts.", "Declared tasks only: blip-lab, blip-prod."} {
		if !slices.Contains(got, want) {
			t.Errorf("want %q in %v", want, got)
		}
	}
	p.Tasks = nil
	if got := strings.Join(describePolicy(p), " "); !strings.Contains(got, "takes no work at all") {
		t.Errorf("a host that takes nothing: %s", got)
	}
}

func TestWhatAHostReportedItTakesIsSaidInWords(t *testing.T) {
	for _, c := range []struct {
		workloads []string
		want      string
	}{
		{nil, "github-runner"},
		{[]string{}, "declared tasks only, no GitHub Actions jobs"},
		{[]string{"github-runner", "script"}, "github-runner, script"},
	} {
		if got := reportedWorkloads(protocol.HostPolicy{AllowedWorkloads: c.workloads}); got != c.want {
			t.Errorf("%#v: %q, want %q", c.workloads, got, c.want)
		}
	}
}
