package agent

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// cacheJob is a job's side of the Actions cache: a runner with Node, its cache, and the
// server mcc_actions_cache started for it.
type cacheJob struct {
	t      *testing.T
	runner string
	state  string
	url    string
	stop   func()
}

func startCacheJob(t *testing.T, cache string) *cacheJob {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node")
	}
	j := &cacheJob{t: t, runner: t.TempDir(), state: filepath.Join(t.TempDir(), "state")}
	for _, v := range []string{"node20", "node24"} {
		bin := filepath.Join(j.runner, "externals", v, "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(node, filepath.Join(bin, "node")); err != nil {
			t.Fatal(err)
		}
	}
	// The server runs on after the script that started it, as it does for the runner.
	cmd := exec.Command("bash", "-c", "set -euo pipefail\n"+actionsCache+
		`mcc_actions_cache start "$RUNNER" "$STATE"
echo "$MCC_ACTIONS_CACHE_PID"`)
	cmd.Env = append(os.Environ(), "MCC_CACHE_DIR="+cache, "RUNNER="+j.runner, "STATE="+j.state)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	pid := strings.TrimSpace(string(out))
	if pid == "" {
		t.Fatal("no server started")
	}
	j.stop = func() {
		_ = exec.Command("bash", "-c", actionsCache+`MCC_ACTIONS_CACHE_PID=`+pid+` mcc_actions_cache stop`).Run()
	}
	t.Cleanup(j.stop)
	b, err := os.ReadFile(filepath.Join(j.state, "url"))
	if err != nil {
		t.Fatal(err)
	}
	j.url = string(b)
	return j
}

// node runs a JavaScript action's Node, as the runner would, with the given environment
// added, and returns what it printed.
func (j *cacheJob) node(script string, env ...string) string {
	j.t.Helper()
	return j.run(exec.Command(filepath.Join(j.runner, "externals", "node24", "bin", "node"), "-e", script), env...)
}

// run runs cmd with the test's environment, less its ACTIONS_ variables, and env, and
// returns what it printed.
func (j *cacheJob) run(cmd *exec.Cmd, env ...string) string {
	j.t.Helper()
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "ACTIONS_") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		j.t.Fatalf("%v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// token is a job token whose "ac" claim gives these scopes (Permission 1 reads, 3 also writes).
func token(scopes ...map[string]any) string {
	ac, _ := json.Marshal(scopes)
	claims, _ := json.Marshal(map[string]any{"ac": string(ac)})
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc(claims) + ".sig"
}

func scope(name string, permission int) map[string]any {
	return map[string]any{"Scope": name, "Permission": permission}
}

func (j *cacheJob) call(tok, method string, body map[string]any) (int, map[string]any) {
	j.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", j.url+"twirp/github.actions.results.api.v1.CacheService/"+method, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		j.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func (j *cacheJob) put(url string, body []byte, headers ...string) {
	j.t.Helper()
	req, _ := http.NewRequest("PUT", url, bytes.NewReader(body))
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		j.t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 201 {
		j.t.Fatalf("PUT %s: %d", url, res.StatusCode)
	}
}

// save stores an entry as actions/cache does: in blocks, then the list of them.
func (j *cacheJob) save(tok, key string, data []byte) {
	j.t.Helper()
	_, created := j.call(tok, "CreateCacheEntry", map[string]any{"key": key, "version": "v1"})
	if created["ok"] != true {
		j.t.Fatalf("create %s: %v", key, created)
	}
	url := created["signed_upload_url"].(string)
	half := len(data) / 2
	ids := []string{base64.StdEncoding.EncodeToString([]byte("block-1")), base64.StdEncoding.EncodeToString([]byte("block-0"))}
	// Sent out of order, as parallel uploads are; the list says the order.
	j.put(url+"&comp=block&blockid="+ids[0], data[half:])
	j.put(url+"&comp=block&blockid="+ids[1], data[:half])
	j.put(url+"&comp=blocklist", []byte("<?xml version=\"1.0\"?><BlockList><Latest>"+ids[1]+"</Latest><Latest>"+ids[0]+"</Latest></BlockList>"))
	if _, done := j.call(tok, "FinalizeCacheEntryUpload", map[string]any{"key": key, "version": "v1", "size_bytes": len(data)}); done["ok"] != true {
		j.t.Fatalf("finalize %s: %v", key, done)
	}
}

// restore returns the key and data found for key and the restore keys, or "" for none.
func (j *cacheJob) restore(tok, key string, restoreKeys ...string) (string, []byte) {
	j.t.Helper()
	_, got := j.call(tok, "GetCacheEntryDownloadURL", map[string]any{"key": key, "restore_keys": restoreKeys, "version": "v1"})
	if got["ok"] != true {
		return "", nil
	}
	res, err := http.Get(got["signed_download_url"].(string))
	if err != nil {
		j.t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return got["matched_key"].(string), data
}

func TestACacheSavedInOneJobIsRestoredInTheNext(t *testing.T) {
	cache := t.TempDir()
	main := token(scope("refs/heads/main", 3))
	data := bytes.Repeat([]byte("0123456789"), 100_000)
	first := startCacheJob(t, cache)
	first.save(main, "deps-linux-abc", data)
	first.stop()

	next := startCacheJob(t, cache)
	if key, got := next.restore(main, "deps-linux-abc"); key != "deps-linux-abc" || !bytes.Equal(got, data) {
		t.Fatalf("restored %q, %d bytes", key, len(got))
	}
	// The newest entry a restore key begins.
	next.save(main, "deps-linux-def", []byte("newer"))
	if key, got := next.restore(main, "deps-linux-xyz", "deps-mac-", "deps-linux-"); key != "deps-linux-def" || string(got) != "newer" {
		t.Errorf("by restore key: %q %q", key, got)
	}
	// A range, as Azure's clients ask for one.
	_, got := next.call(main, "GetCacheEntryDownloadURL", map[string]any{"key": "deps-linux-abc", "version": "v1"})
	req, _ := http.NewRequest("GET", got["signed_download_url"].(string), nil)
	req.Header.Set("x-ms-range", "bytes=10-19")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	part, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 206 || string(part) != "0123456789" || res.Header.Get("Content-Range") != "bytes 10-19/1000000" {
		t.Errorf("range: %d %q %q", res.StatusCode, part, res.Header.Get("Content-Range"))
	}
	// Saving what is there already is refused as GitHub refuses it.
	if status, out := next.call(main, "CreateCacheEntry", map[string]any{"key": "deps-linux-abc", "version": "v1"}); status != 409 || out["code"] != "already_exists" {
		t.Errorf("a second save: %d %v", status, out)
	}
}

func TestEntriesAreScopedAsGitHubScopesThem(t *testing.T) {
	j := startCacheJob(t, t.TempDir())
	j.save(token(scope("refs/heads/main", 3)), "k", []byte("from main"))
	// A pull request reads its own branch's entries, then main's, and writes only its own.
	pr := token(scope("refs/pull/7/merge", 3), scope("refs/heads/main", 1))
	if key, got := j.restore(pr, "k"); key != "k" || string(got) != "from main" {
		t.Fatalf("the pull request read %q %q", key, got)
	}
	j.save(pr, "k", []byte("from the pull request"))
	if _, got := j.restore(pr, "k"); string(got) != "from the pull request" {
		t.Errorf("the pull request read %q, not its own", got)
	}
	if _, got := j.restore(token(scope("refs/heads/main", 3)), "k"); string(got) != "from main" {
		t.Errorf("main read %q", got)
	}
	if key, _ := j.restore(token(scope("refs/heads/other", 3)), "k"); key != "" {
		t.Errorf("another branch read main's entry")
	}
}

func TestOnlyTheCacheIsServedAndTheRestGoesToGitHub(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization")+" "+string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"signed_download_url":"https://example.blob.core.windows.net/x","matched_key":"far"}`))
	}))
	defer github.Close()
	j := startCacheJob(t, t.TempDir())
	env := []string{"ACTIONS_CACHE_SERVICE_V2=True", "ACTIONS_RESULTS_URL=" + github.URL + "/"}
	// An action is given the job's cache, and GitHub's address is kept for what it does not serve.
	if got := j.node(`console.log(process.env.ACTIONS_RESULTS_URL)`, env...); got != j.url {
		t.Fatalf("the action was given %q, want %q", got, j.url)
	}
	tok := token(scope("refs/heads/main", 3))
	// An artifact, and a lookup this host cannot answer, go to GitHub as they were.
	req, _ := http.NewRequest("POST", j.url+"twirp/github.actions.results.api.v1.ArtifactService/CreateArtifact", strings.NewReader(`{"name":"a"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if _, got := j.call(tok, "GetCacheEntryDownloadURL", map[string]any{"key": "far", "version": "v1"}); got["matched_key"] != "far" {
		t.Errorf("a lookup GitHub answers was not passed on: %v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || !strings.HasPrefix(seen[0], "POST /twirp/github.actions.results.api.v1.ArtifactService/CreateArtifact Bearer "+tok+` {"name":"a"}`) ||
		!strings.Contains(seen[1], "GetCacheEntryDownloadURL Bearer "+tok) {
		t.Errorf("GitHub saw %q", seen)
	}
}

func TestNodeIsLeftAloneWhereTheCacheCannotServe(t *testing.T) {
	j := startCacheJob(t, t.TempDir())
	print := `console.log(process.env.ACTIONS_RESULTS_URL)`
	// A job not on version 2 of the cache service.
	if got := j.node(print, "ACTIONS_RESULTS_URL=https://results.example/"); got != "https://results.example/" {
		t.Errorf("without version 2: %q", got)
	}
	// Docker's actions, which hand the address to BuildKit in a container of its own.
	if got := j.node(print, "ACTIONS_CACHE_SERVICE_V2=True", "ACTIONS_RESULTS_URL=https://results.example/", "GITHUB_ACTION_REPOSITORY=docker/build-push-action"); got != "https://results.example/" {
		t.Errorf("for docker/build-push-action: %q", got)
	}
	// A container, where the state directory is not, or a server that has stopped.
	j.stop()
	if err := os.Remove(filepath.Join(j.state, "url")); err != nil {
		t.Fatal(err)
	}
	if got := j.node(print, "ACTIONS_CACHE_SERVICE_V2=True", "ACTIONS_RESULTS_URL=https://results.example/"); got != "https://results.example/" {
		t.Errorf("without the server: %q", got)
	}
}

// An action's inputs come to it in INPUT_<NAME>, and a name may have a hyphen
// (INPUT_PYTHON-VERSION), which no shell variable can. The wrapper hands Node them all the
// same, on Ubuntu too, where /bin/sh is dash, which drops them.
func TestNodeGetsEveryVariableTheRunnerGives(t *testing.T) {
	dash, err := exec.LookPath("dash")
	if err != nil {
		t.Skip("no dash")
	}
	j := startCacheJob(t, t.TempDir())
	wrapper := filepath.Join(j.runner, "externals", "node24", "bin", "node")
	b, err := os.ReadFile(wrapper)
	if err != nil {
		t.Fatal(err)
	}
	line, _, _ := strings.Cut(string(b), "\n")
	// The wrapper run as the kernel would run it on Ubuntu, whose /bin/sh is dash.
	argv := strings.Fields(strings.TrimPrefix(line, "#!"))
	if len(argv) == 0 {
		t.Fatalf("no interpreter: %q", line)
	}
	if argv[0] == "/bin/sh" {
		argv[0] = dash
	}
	argv = append(argv, wrapper, "-e", `console.log(process.env["INPUT_FOO-BAR"], process.env.ACTIONS_RESULTS_URL)`)
	got := j.run(exec.Command(argv[0], argv[1:]...), "INPUT_FOO-BAR=kept",
		"ACTIONS_CACHE_SERVICE_V2=True", "ACTIONS_RESULTS_URL=https://results.example/")
	if want := "kept " + j.url; got != want {
		t.Errorf("Node saw %q, want %q", got, want)
	}
}

func TestWorkWithoutACacheHasNoActionsCache(t *testing.T) {
	runner := t.TempDir()
	out, err := exec.Command("bash", "-c", "set -euo pipefail\nunset MCC_CACHE_DIR\n"+actionsCache+
		`mcc_actions_cache start "`+runner+`" "`+runner+`/state"
echo "${MCC_ACTIONS_CACHE_PID:-none}"
mcc_actions_cache stop`).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "none" {
		t.Errorf("%v %q", err, out)
	}
}

func TestEveryRunnersEntryCommandServesTheActionsCache(t *testing.T) {
	for name, script := range map[string]string{"macOS guest": githubRunnerScript, "Linux guest": githubRunnerScriptLinux, "host": hostRunnerScript} {
		start, run, stop := strings.Index(script, "\nmcc_actions_cache start "), strings.Index(script, "./run.sh"), strings.Index(script, "\nmcc_actions_cache stop")
		if start < 0 || start > run {
			t.Errorf("%s: the runner starts before the Actions cache", name)
		}
		if stop < run {
			t.Errorf("%s: the Actions cache is not stopped after the runner ends", name)
		}
	}
}
