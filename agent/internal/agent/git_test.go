package agent

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// gitWorld is a repository to check out, standing in for GitHub, and a job cache.
type gitWorld struct {
	t      *testing.T
	origin string
	cache  string
}

func newGitWorld(t *testing.T) *gitWorld {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	w := &gitWorld{t: t, origin: filepath.Join(t.TempDir(), "app"), cache: t.TempDir()}
	// Many files, as a repository whose checkout is worth keeping has.
	w.sh("", `git init -q -b main "$ORIGIN" && cd "$ORIGIN" &&
for i in $(seq 1 200); do seq "$i" 400 > "f$i"; done &&
git add . && git commit -qm one`)
	return w
}

// sh runs a script with the entry commands' git functions defined, in a new home, as a job
// with this world's cache would. A non-empty cache says to set up the store first.
func (w *gitWorld) sh(cache, script string) string {
	w.t.Helper()
	home := w.t.TempDir()
	setup := ""
	if cache != "" {
		setup = gitStore + `mcc_git_store "$HOME"` + "\n"
	}
	cmd := exec.Command("bash", "-c", "set -euo pipefail\n"+setup+script)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home, "ORIGIN=" + w.origin,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@a", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@a",
	}
	if cache != "" {
		cmd.Env = append(cmd.Env, "MCC_CACHE_DIR="+cache)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		w.t.Fatalf("%v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit adds a commit to the origin that changes one file.
func (w *gitWorld) commit(n int) {
	w.t.Helper()
	w.sh("", fmt.Sprintf(`cd "$ORIGIN" && echo %d >> f1 && git commit -qam c%d`, n, n))
}

// job checks the origin's main out as actions/checkout does, in a new work folder, with the
// given fetch arguments (a fetch for each, one after the other, as a workflow that fetches
// again after the checkout does), keeps what it fetched when it ends, and says how many objects it
// downloaded. Its checkout must be whole: git fsck finds nothing wrong, and its history is
// there unless the fetch was shallow.
func (w *gitWorld) job(fetches ...string) int {
	w.t.Helper()
	work := w.t.TempDir()
	fetch := ""
	for _, f := range fetches {
		fetch += "git -c protocol.version=2 fetch -q --no-tags --prune " + f + " origin '+refs/heads/main:refs/remotes/origin/main'\n"
	}
	out := w.sh(w.cache, `R="`+work+`/app/app"
mkdir -p "$R" && cd "$R"
git init -q && git remote add origin "file://$ORIGIN"
`+fetch+`git checkout -q -B main refs/remotes/origin/main
test "$(head -1 f200)" = 200
git fsck --no-progress --no-dangling >&2
# As libgit2 reads it (Nix's flake inputs, cargo): without git's environment variables.
env -u GIT_ALTERNATE_OBJECT_DIRECTORIES -u GIT_CONFIG_COUNT git fsck --no-progress --no-dangling >&2
if [ "$(git rev-parse --is-shallow-repository)" = false ]; then
  git log --format=%H >/dev/null
fi
git count-objects -v | awk '$1 == "count:" || $1 == "in-pack:" { n += $2 } END { print n }'
mcc_git_keep "`+work+`"`)
	n, err := strconv.Atoi(out[strings.LastIndex(out, "\n")+1:])
	if err != nil {
		w.t.Fatalf("job printed %q", out)
	}
	return n
}

func TestASecondShallowCheckoutDownloadsOnlyWhatIsNew(t *testing.T) {
	w := newGitWorld(t)
	if n := w.job("--depth=1"); n < 200 {
		t.Fatalf("the first checkout downloaded %d objects, want the whole tree", n)
	}
	w.commit(2)
	// The new commit, its tree and the one file changed, and what git adds to a fetched pack
	// to make it whole.
	if n := w.job("--depth=1"); n > 6 {
		t.Errorf("the second checkout downloaded %d objects", n)
	}
	w.commit(3)
	if n := w.job("--depth=1"); n > 6 {
		t.Errorf("the third checkout downloaded %d objects", n)
	}
}

func TestAFetchThatTakesHistoryIsNotOfferedAShallowCheckout(t *testing.T) {
	w := newGitWorld(t)
	w.commit(2)
	w.job("--depth=1")
	w.commit(3)
	// Offered the shallow commit, the server would leave out its history and the checkout
	// would be broken; job checks that it is whole.
	w.job("")
	for i, fetches := range [][]string{{"--depth=2"}, {"--depth=1", "--deepen=1"}, {"--depth=1", "--unshallow"}} {
		w.commit(4 + i)
		w.job("--depth=1")
		w.commit(10 + i)
		w.job(fetches...)
	}
}

func TestACheckoutWithHistoryServesEveryLaterFetch(t *testing.T) {
	w := newGitWorld(t)
	w.commit(2)
	if n := w.job(""); n < 200 {
		t.Fatalf("the first checkout downloaded %d objects", n)
	}
	w.commit(3)
	for _, fetch := range []string{"", "--depth=1", "--depth=3"} {
		if n := w.job(fetch); n > 6 {
			t.Errorf("a checkout fetching with %q downloaded %d objects", fetch, n)
		}
	}
}

func TestTheStoreKeepsAFewCommitsForEachRepository(t *testing.T) {
	w := newGitWorld(t)
	for i := 2; i < 12; i++ {
		w.commit(i)
		w.job("--depth=1")
	}
	b, err := os.ReadFile(filepath.Join(w.cache, "git", "objects.git", "mcc-seeds"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 6 {
		t.Errorf("kept %d commits:\n%s", len(lines), b)
	}
	newest := w.sh("", `git -C "$ORIGIN" rev-parse HEAD`)
	if want := "depth1 " + newest + " file://" + w.origin; lines[0] != want {
		t.Errorf("the newest is %q, want %q", lines[0], want)
	}
}

func TestWorkWithoutACacheHasNoStore(t *testing.T) {
	w := newGitWorld(t)
	out := w.sh("", gitStore+`mcc_git_store "$HOME"
echo "${GIT_ALTERNATE_OBJECT_DIRECTORIES:-}${GIT_CONFIG_COUNT:-}"
mcc_git_keep "$HOME"`)
	if out != "" {
		t.Errorf("without a cache: %q", out)
	}
}

func TestGitSettingsAlreadyInTheEnvironmentAreKept(t *testing.T) {
	w := newGitWorld(t)
	got := w.sh("", `export MCC_CACHE_DIR="`+w.cache+`" GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=user.name GIT_CONFIG_VALUE_0=me
`+gitStore+`mcc_git_store "$HOME"
echo "$GIT_CONFIG_COUNT $GIT_CONFIG_KEY_0=$GIT_CONFIG_VALUE_0 $GIT_CONFIG_KEY_1 $GIT_CONFIG_KEY_2"`)
	if got != "3 user.name=me core.alternateRefsCommand init.templateDir" {
		t.Errorf("got %q", got)
	}
}

func TestEveryRunnersEntryCommandKeepsCheckouts(t *testing.T) {
	for name, script := range map[string]string{"macOS guest": githubRunnerScript, "Linux guest": githubRunnerScriptLinux, "host": hostRunnerScript} {
		setup, run, keep := strings.Index(script, "\nmcc_git_store \""), strings.Index(script, "./run.sh"), strings.Index(script, "\nmcc_git_keep \"")
		if setup < 0 || setup > run {
			t.Errorf("%s: the runner starts before the git store is set up", name)
		}
		if keep < run || !strings.Contains(script[keep:], "/_work") {
			t.Errorf("%s: what the job checked out is not kept after the runner ends", name)
		}
		if strings.Contains(script, "exec ./run.sh") {
			t.Errorf("%s: the runner is exec'd, so nothing runs after it", name)
		}
	}
}
