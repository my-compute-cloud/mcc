package agent

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/executor/fake"
)

// hook writes a program for a task's hook and returns its path.
func hook(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/bash\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func vmTaskStart(id, task, stdin string, params map[string]string) map[string]any {
	m := taskStart(id, task, params, 0)
	delete(m, "isolation")
	m["image"] = image
	w := m["workload"].(map[string]any)
	w["task_id"] = "task-" + id
	if stdin != "" {
		w["stdin_base64"] = base64.StdEncoding.EncodeToString([]byte(stdin))
	}
	return m
}

func TestATaskInAVMGetsItsInputAsSentAndWhatItsOwnersHooksHandIt(t *testing.T) {
	record := filepath.Join(t.TempDir(), "finish")
	p := config.DefaultPolicy()
	p.Tasks = map[string]config.Task{"agent": {
		Command: []string{"/opt/agent/run", "it's"},
		Params:  map[string]string{"REPO": "[a-z/]{1,40}"},
		Stdin:   true,
		Prepare: []string{hook(t, "prepare", `echo "from the vault" > "$MCC_HOOK_DIR/auth.json"
echo "TOKEN=se'cret \$HOME for $MCC_PARAM_REPO"
echo "hook=$MCC_HOOK task=$MCC_TASK id=$MCC_TASK_ID" >&2`)},
		Finish: []string{hook(t, "finish", `{ echo "outcome=$MCC_TASK_OUTCOME code=$MCC_TASK_EXIT_CODE hook=$MCC_HOOK"
echo "auth=$(cat "$MCC_HOOK_DIR/auth.json")"; ls -A "$MCC_HOOK_DIR"; } > "`+record+`"`)},
	}}
	if err := p.Validate(); err != nil {
		t.Fatalf("a task needs no host_tasks to run in a VM: %v", err)
	}

	f := fake.New()
	f.ExitCode = 4
	var env string
	f.During = func(h executor.Handle, _ string) {
		id := h.AssignmentID
		_, _, opts := f.Given(id)
		dir := opts.SharedDirs[taskShare].Path
		b, _ := os.ReadFile(filepath.Join(dir, taskEnvFile))
		env = string(b)
		// What the guest does: the task refreshes a credential it was handed.
		_ = os.WriteFile(filepath.Join(dir, "auth.json"), []byte("refreshed in the guest\n"), 0o600)
	}
	cp, _, _ := startAgent(t, p, f)
	<-cp.hellos
	tasks, _ := cp.next(isType("capacity"))["tasks"].([]any)
	if len(tasks) != 1 || tasks[0].(map[string]any)["stdin"] != true {
		t.Fatalf("declared tasks %v", tasks)
	}

	// Input is bytes: nothing about it is tidied on the way.
	const input = "\t first line \r\n\xff\x00 caf\u00e9 \n\n"
	cp.send(vmTaskStart("v1", "agent", input, map[string]string{"REPO": "acme/app"}))
	cp.next(status("v1", "running"))
	m := cp.next(status("v1", "finished"))
	if m["exit_code"] != float64(4) {
		t.Fatalf("status %v", m)
	}

	entry, stdin, opts := f.Given("v1")
	if stdin != input {
		t.Errorf("stdin %q, want %q", stdin, input)
	}
	// The command is the owner's, word for word, and what the hook printed is not on it.
	if !strings.HasSuffix(entry, "exec '/opt/agent/run' 'it'\\''s'\n") || strings.Contains(entry, "cret") {
		t.Errorf("entry command:\n%s", entry)
	}
	for _, want := range []string{"export MCC_PARAM_REPO='acme/app'\n", "export MCC_TASK='agent'\n", "MCC_TASK_FILES='/Volumes/My Shared Files/mcc-task'\n"} {
		if !strings.Contains(entry, want) {
			t.Errorf("want %q in entry command:\n%s", want, entry)
		}
	}
	if env != "export TOKEN='se'\\''cret $HOME for acme/app'\n" {
		t.Errorf("the task's environment file: %q", env)
	}
	share := opts.SharedDirs[taskShare]
	if !share.Writable || len(opts.SharedDirs) != 1 {
		t.Errorf("shared into the task's VM: %v", opts.SharedDirs)
	}
	// The finish hook ran after the VM was gone, saw what the guest left, and not the
	// environment file; then the directory went too.
	b, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); got != "outcome=finished code=4 hook=finish\nauth=refreshed in the guest\nauth.json\n" {
		t.Errorf("finish hook saw:\n%s", got)
	}
	if _, err := os.Stat(share.Path); !os.IsNotExist(err) {
		t.Errorf("the hand-off directory was left behind: %v", err)
	}
	if started, stopped := f.Snapshot(); len(started) != 1 || len(stopped) != 1 {
		t.Errorf("VMs started %v, stopped %v", started, stopped)
	}
}

func TestATaskDoesNotRunWhenItsPrepareHookFails(t *testing.T) {
	record := filepath.Join(t.TempDir(), "finish")
	cases := map[string]string{
		"exits non-zero":     `echo "TOKEN=leaked-secret"; echo "vault said: leaked-secret" >&2; exit 3`,
		"prints no KEY=":     `echo "not an assignment"`,
		"sets the agent's":   `echo "MCC_TASK=other"`,
		"runs past its time": `sleep 30`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			p := config.DefaultPolicy()
			p.Tasks = map[string]config.Task{"agent": {
				Command: []string{"/opt/agent/run"}, HookTimeoutSeconds: 1,
				Prepare: []string{hook(t, "prepare", body)},
				Finish:  []string{hook(t, "finish", `echo ran > "`+record+`"`)},
			}}
			f := fake.New()
			cp, _, _ := startAgent(t, p, f)
			<-cp.hellos
			cp.send(vmTaskStart("v1", "agent", "", nil))
			m := cp.next(status("v1", "failed"))
			reason := m["reason"].(string)
			if !strings.Contains(reason, "prepare hook failed") || strings.Contains(reason, "leaked-secret") {
				t.Fatalf("status %v", m)
			}
			if started, _ := f.Snapshot(); len(started) != 0 {
				t.Errorf("a VM was started: %v", started)
			}
			if _, err := os.Stat(record); err == nil {
				t.Error("the finish hook ran for a task that never started")
			}
		})
	}
}

func TestTheSameTaskRunsWhereItsPoolSaysAndReadsInputOnlyIfItsOwnerSays(t *testing.T) {
	// One declaration, on a host that runs work both ways.
	p := taskPolicy(t, filepath.Join(t.TempDir(), "r"), "exit 0")

	t.Run("through a pool with an image it runs in a VM", func(t *testing.T) {
		f := fake.New()
		cp, _, _ := startAgentOpts(t, p, f, func(*Options) {})
		<-cp.hellos
		cp.send(vmTaskStart("v1", "build", "", map[string]string{"SCHEME": "App"}))
		cp.next(status("v1", "finished"))
		entry, _, opts := f.Given("v1")
		if !strings.Contains(entry, "export MCC_PARAM_SCHEME='App'\n") || strings.Contains(entry, "MCC_TASK_FILES") || len(opts.SharedDirs) != 0 {
			t.Errorf("entry command:\n%s\nshares %v", entry, opts.SharedDirs)
		}
		if started, stopped := f.Snapshot(); len(started) != 1 || len(stopped) != 1 {
			t.Errorf("VMs started %v, stopped %v", started, stopped)
		}
	})
	t.Run("through a pool without one it runs on the host", func(t *testing.T) {
		cp, _, _ := startHostAgent(t, p, oneRunner(""))
		<-cp.hellos
		cp.send(taskStart("t1", "build", nil, 0))
		cp.next(status("t1", "finished"))
	})
	t.Run("on the host only if its owner lets work run there", func(t *testing.T) {
		vmOnly := config.DefaultPolicy()
		vmOnly.Tasks = p.Tasks
		f := fake.New()
		cp, _, _ := startAgent(t, vmOnly, f)
		<-cp.hellos
		cp.send(taskStart("t1", "build", nil, 0))
		if m := cp.next(status("t1", "failed")); !strings.Contains(m["reason"].(string), "host_tasks") || m["code"] != "refused_policy" {
			t.Fatalf("status %v", m)
		}
	})
	t.Run("input it does not take is refused", func(t *testing.T) {
		f := fake.New()
		cp, _, _ := startAgentOpts(t, p, f, func(*Options) {})
		<-cp.hellos
		cp.send(vmTaskStart("v1", "build", "do this", nil))
		if m := cp.next(status("v1", "failed")); !strings.Contains(m["reason"].(string), "takes no input") || m["code"] != "refused_policy" {
			t.Fatalf("status %v", m)
		}
		if started, _ := f.Snapshot(); len(started) != 0 {
			t.Errorf("a VM was started: %v", started)
		}
	})
}

func TestATaskOnTheHostReadsItsInputAndWhatItsHooksHandIt(t *testing.T) {
	record := filepath.Join(t.TempDir(), "record")
	finished := filepath.Join(t.TempDir(), "finish")
	p := taskPolicy(t, filepath.Join(t.TempDir(), "r"), "exit 0")
	p.Tasks["agent"] = config.Task{
		Command: []string{hook(t, "task", `{ echo "token=$TOKEN"; echo "auth=$(cat "$MCC_TASK_FILES/auth.json")"; echo "stdin=$(cat)"; } > "`+record+`"`)},
		Stdin:   true,
		Prepare: []string{hook(t, "prepare", `echo vault > "$MCC_HOOK_DIR/auth.json"; echo "TOKEN=a b'c"`)},
		Finish:  []string{hook(t, "finish", `echo "$MCC_TASK_OUTCOME $MCC_TASK_EXIT_CODE" > "`+finished+`"`)},
	}
	cp, _, px := startHostAgent(t, p, oneRunner(""))
	<-cp.hellos
	m := taskStart("t1", "agent", nil, 0)
	m["workload"].(map[string]any)["stdin_base64"] = base64.StdEncoding.EncodeToString([]byte("the issue body"))
	cp.send(m)
	cp.next(status("t1", "finished"))
	b, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); got != "token=a b'c\nauth=vault\nstdin=the issue body\n" {
		t.Errorf("the task saw:\n%s", got)
	}
	if b, _ := os.ReadFile(finished); string(b) != "finished 0\n" {
		t.Errorf("finish hook saw %q", b)
	}
	if entries, _ := os.ReadDir(px.Dir); len(entries) != 0 {
		t.Errorf("the task's directory was not deleted: %v", entries)
	}
}
