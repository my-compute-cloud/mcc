package programtask

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/identity"
)

const hostID = "f419b74c-4cfc-4511-8c03-5ff511113ad2"
const runID = "25bb01e5-26fa-4a2c-b694-d1af22f3fc79"

// The production binary dispatches this private subcommand in cmd/mcc.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "task-watchdog" {
		_ = WatchGroup()
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func runFixture() task {
	s := base64.StdEncoding.EncodeToString([]byte("\x07\xff\x00\n$(touch injected)"))
	return task{ID: runID, Program: "demo", Stdin: &s, Deadline: time.Now().UTC().Add(time.Minute), Timeout: 30}
}

func TestFixtureExecutable(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 {
		return
	}
	args := os.Args[i+1:]
	switch args[0] {
	case "worker-crash":
		exe, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}
		_, _, _ = child(context.Background(), args[1], []string{exe, "-test.run=TestFixtureExecutable", "--", "wait-for-crash"}, nil, nil, false)
		os.Exit(2)
	case "wait-for-crash":
		if os.WriteFile("child-started", nil, 0600) != nil {
			os.Exit(2)
		}
		time.Sleep(time.Second)
		os.WriteFile("survived", nil, 0600)
		os.Exit(0)
	case "late-side-effect":
		time.Sleep(time.Second * 2)
		os.WriteFile("orphan", nil, 0600)
		os.Exit(0)
	case "run":
		input, err := io.ReadAll(os.Stdin)
		if err != nil || os.Getenv("MCC_TASK_ID") != runID || os.Getenv("CALLER_KEY") != "" {
			os.Exit(2)
		}
		log, err := os.OpenFile("invocations", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			os.Exit(2)
		}
		fmt.Fprintln(log, os.Getenv("MCC_TASK_ID"))
		log.Close()
		switch args[1] {
		case "metadata":
			fmt.Print(os.Getenv("MCC_TASK_METADATA_JSON"))
			os.Exit(0)
		case "full":
			fmt.Print(strings.Repeat("x", maxOutput))
			os.Exit(255)
		case "large":
			fmt.Print(strings.Repeat("x", maxOutput+1))
			os.Exit(7)
		case "timeout":
			cmd := exec.Command(os.Args[0], "-test.run=TestFixtureExecutable", "--", "late-side-effect")
			if cmd.Start() != nil {
				os.Exit(2)
			}
			time.Sleep(time.Minute)
		}
		os.Stdout.Write(input)
		if len(input) > 0 && input[0] == 7 {
			os.Exit(7)
		}
		os.Exit(0)
	}
	os.Exit(2)
}

func TestWorkerSIGKILL(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=TestFixtureExecutable", "--", "worker-crash", dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	limit := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "child-started")); err == nil {
			break
		}
		if time.Now().After(limit) {
			t.Fatal("child never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	time.Sleep(1250 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "survived")); !os.IsNotExist(err) {
		t.Fatal("native child survived worker SIGKILL")
	}
}

func fixture(t *testing.T, mode string) Target {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Target{Dir: t.TempDir(), Program: []string{exe, "-test.run=TestFixtureExecutable", "--", "run", mode}, testFixture: true}
}

func TestReleaseRequiresContainer(t *testing.T) {
	w := fixture(t, "echo")
	w.testFixture = false
	err := w.validate()
	if (err == nil) != fixtureBuild {
		t.Fatalf("fixture build %t: validation returned %v", fixtureBuild, err)
	}
}

func TestChildFailures(t *testing.T) {
	for _, mode := range []string{"large", "timeout", "missing", "expired", "target", "null-value", "null-object", "numeric-value", "base64", "newline", "padding", "oversized", "absent-input"} {
		t.Run(mode, func(t *testing.T) {
			w := fixture(t, mode)
			r := runFixture()
			switch mode {
			case "missing":
				w.Program[0] += ".missing"
			case "timeout":
				r.Timeout = 1
			case "expired":
				r.Deadline = time.Now().Add(-time.Minute)
			case "target":
				r.Program = "other"
			case "null-value":
				r.Metadata = json.RawMessage(`{"v":null}`)
			case "null-object":
				r.Metadata = json.RawMessage(`null`)
			case "numeric-value":
				r.Metadata = json.RawMessage(`{"v":0}`)
			case "newline":
				*r.Stdin = "YQ==\n"
			case "base64":
				*r.Stdin = "YR=="
			case "padding":
				*r.Stdin = "YQ"
			case "oversized":
				*r.Stdin = base64.StdEncoding.EncodeToString(make([]byte, maxInput+1))
			case "absent-input":
				r.Stdin = nil
			}
			out, _, err := execute(context.Background(), r, "demo", w, uuid())
			if err == nil || out != nil {
				t.Fatal("accepted invalid task or execution")
			}
			if mode == "large" && !strings.Contains(err.Error(), "stdout exceeds") {
				t.Fatal(err)
			}
			if mode == "timeout" {
				if err.Error() != "timeout" {
					t.Fatal(err)
				}
				time.Sleep(1500 * time.Millisecond)
				if _, err := os.Stat(filepath.Join(w.Dir, "orphan")); !os.IsNotExist(err) {
					t.Fatal("descendant survived timeout")
				}
			}
			if mode != "large" && mode != "timeout" {
				if _, err := os.Stat(filepath.Join(w.Dir, "invocations")); !os.IsNotExist(err) {
					t.Fatal("unexpected runner start")
				}
			}
		})
	}
}

func TestProgramBoundaries(t *testing.T) {
	for _, metadata := range []string{"", `{"CALLER_KEY":"not an env var","MCC_TASK_ID":"not the id"}`} {
		r := runFixture()
		want := metadata
		if metadata != "" {
			r.Metadata = json.RawMessage(metadata)
		} else {
			want = "{}"
		}
		out, code, err := execute(context.Background(), r, "demo", fixture(t, "metadata"), uuid())
		if err != nil || code != 0 || string(out) != want {
			t.Fatalf("metadata: %q %d %v", out, code, err)
		}
	}
	for _, size := range []int{0, maxInput} {
		r := runFixture()
		input := bytes.Repeat([]byte{0xff}, size)
		*r.Stdin = base64.StdEncoding.EncodeToString(input)
		out, code, err := execute(context.Background(), r, "demo", fixture(t, "echo"), uuid())
		if err != nil || code != 0 || !bytes.Equal(out, input) {
			t.Fatalf("echo %d: %d %v", size, code, err)
		}
	}
	out, code, err := execute(context.Background(), runFixture(), "demo", fixture(t, "full"), uuid())
	if err != nil || code != 255 || len(out) != maxOutput {
		t.Fatalf("max output: %d %d %v", len(out), code, err)
	}
}

func TestClaimAndTerminalReplay(t *testing.T) {
	dir := t.TempDir()
	journalPath := filepath.Join(dir, "task-worker.json")
	w := fixture(t, "valid")
	key, err := identity.Generate(dir)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := base64.StdEncoding.DecodeString(key.PublicKey())
	var claims, terminals [][]byte
	var ids []string
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		ts := r.Header.Get("X-MCC-Timestamp")
		text := fmt.Sprintf("mcc-task-v1\n%s\n%s\n%s\n%x", ts, hostID, r.URL.Path, sha256.Sum256(body))
		sig, _ := base64.StdEncoding.DecodeString(r.Header.Get("X-MCC-Signature"))
		sec, _ := strconv.ParseInt(ts, 10, 64)
		if r.Method != "POST" || r.Header.Get("X-MCC-Host") != hostID || time.Since(time.Unix(sec, 0)).Abs() > 10*time.Second || !ed25519.Verify(pub, []byte(text), sig) {
			t.Error("bad signed request")
		}
		var j journal
		b, e := os.ReadFile(journalPath)
		if e != nil || decode(b, &j) != nil {
			t.Error("journal not persisted before POST")
		}
		switch r.URL.Path {
		case "/agent/v1/tasks/claim":
			claims = append(claims, body)
			var c struct {
				Program string `json:"program"`
				Claim   string `json:"claim_id"`
			}
			if decode(body, &c) != nil || c.Program != "demo" || !claimUUID.MatchString(c.Claim) || c.Claim != j.Claim || j.Phase != "claiming" {
				t.Error("bad claim")
			}
			ids = append(ids, c.Claim)
			switch len(claims) {
			case 1:
				rw.WriteHeader(503)
			case 2:
				json.NewEncoder(rw).Encode(runFixture())
			default:
				rw.WriteHeader(204)
			}
		case "/agent/v1/tasks/" + runID + "/terminal":
			terminals = append(terminals, body)
			var report terminal
			if decode(body, &report) != nil || report.Error != nil || report.ExitCode == nil || *report.ExitCode != 7 || report.Stdout != *runFixture().Stdin || report.Claim != ids[0] || !bytes.Equal(j.Body, body) || j.Phase != "terminal" {
				t.Error("bad terminal")
			}
			if len(terminals) == 1 {
				rw.WriteHeader(200)
			} else {
				rw.WriteHeader(204)
			}
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			rw.WriteHeader(404)
		}
	}))
	defer srv.Close()
	if err := config.SaveState(dir, config.State{ServerURL: srv.URL, HostID: hostID}); err != nil {
		t.Fatal(err)
	}
	for i, wantErr := range []bool{true, true, false, false, false} {
		err := Once(context.Background(), dir, "demo", w)
		if (err != nil) != wantErr {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	if len(claims) != 4 || !bytes.Equal(claims[0], claims[1]) || ids[1] == ids[2] || ids[2] == ids[3] || len(terminals) != 2 || !bytes.Equal(terminals[0], terminals[1]) {
		t.Fatalf("unstable replay; claims %q terminal count %d", ids, len(terminals))
	}
	b, err := os.ReadFile(filepath.Join(w.Dir, "invocations"))
	if err != nil || string(b) != runID+"\n" {
		t.Fatal("workspace removed or executed twice")
	}
	if _, err := os.Stat(journalPath); !os.IsNotExist(err) {
		t.Fatal("journal not cleared")
	}
}

func TestContainerCleanupWaitsForAck(t *testing.T) {
	dir := t.TempDir()
	docker, logPath := filepath.Join(dir, "docker"), filepath.Join(dir, "calls")
	// A fixture runtime records removal attempts; no actual container or credentials.
	id := strings.Repeat("f", 64)
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> '%s'\nif test \"$2\" = ls; then echo %s; fi\n", logPath, id)
	if err := os.WriteFile(docker, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	code := 503
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }))
	defer server.Close()
	c, err := newClient(config.State{ServerURL: server.URL, HostID: hostID}, identity.FromSeed(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	claim := uuid()
	fail := "timeout"
	body, _ := json.Marshal(terminal{Claim: claim, Error: &fail})
	j := journal{Phase: "terminal", Claim: claim, Task: runID, Body: body, Docker: docker, Target: "demo", Host: hostID, Server: server.URL}
	path := filepath.Join(dir, "task-worker.json")
	if err := j.save(path); err != nil {
		t.Fatal(err)
	}
	w := Target{Container: &Container{Docker: docker}}
	if err := c.once(context.Background(), dir, "demo", w); err == nil {
		t.Fatal("missing terminal ACK")
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatal("cleanup before durable ACK")
	}
	code = 204
	if err := c.once(context.Background(), dir, "demo", w); err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(logPath)
	if err != nil || !strings.Contains(string(calls), claimLabel+"="+claim) || !strings.HasSuffix(string(calls), "container rm -fv "+id+"\n") {
		t.Fatalf("incorrect cleanup: %s %v", calls, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("journal not cleared")
	}
}
func TestStartedRecovery(t *testing.T) {
	dir := t.TempDir()
	j := journal{Phase: "started", Target: "demo", Claim: uuid(), Task: runID, Host: hostID}
	var body terminal
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != basePath+runID+"/terminal" {
			t.Error("reclaimed started run")
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		rw.WriteHeader(204)
	}))
	defer srv.Close()
	j.Server = srv.URL
	if err := j.save(filepath.Join(dir, "task-worker.json")); err != nil {
		t.Fatal(err)
	}
	c, err := newClient(config.State{ServerURL: srv.URL, HostID: hostID}, identity.FromSeed(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.once(context.Background(), dir, "other", Target{}); err == nil {
		t.Fatal("cross-target recovery")
	}
	f, err := lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.once(context.Background(), dir, "demo", Target{}); err == nil {
		t.Fatal("concurrent worker")
	}
	f.Close()
	if err := c.once(context.Background(), dir, "demo", Target{}); err != nil {
		t.Fatal(err)
	}
	if body.Claim != j.Claim || body.Error == nil || *body.Error == "" || body.ExitCode != nil {
		t.Fatal("did not fail interrupted run")
	}
}
