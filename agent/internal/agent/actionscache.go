package agent

import _ "embed"

// actionsCacheServer is GitHub Actions' cache service kept in the job's cache: see the file.
//
//go:embed actionscache.js
var actionsCacheServer string

// actionsCache is a shell function for the entry commands of GitHub Actions jobs: GitHub's
// cache service, the one actions/cache, the setup-* actions, Swatinem/rust-cache, sccache's
// GitHub backend and Docker's gha cache use, served from the job's cache (MCC_CACHE_DIR), so
// that a workflow written for GitHub's runners restores and saves its caches at the speed of
// the host's disk, with no change to the workflow.
//
// mcc_actions_cache start <runner> <state> starts the server (actionscache.js) with the
// runner's own Node, and puts a wrapper in the place of each of the runner's Node programs.
// The runner hands every JavaScript action the results service's address, ACTIONS_RESULTS_URL,
// just before it starts Node, over anything the job's environment says, so the address can be
// changed nowhere earlier. The wrapper records the address the runner gave, for the server to
// pass through to whatever it does not serve itself (artifacts, a lookup it cannot answer),
// and gives the action the server's instead. It does so only when the server is running, the
// job uses the cache service's version 2 (ACTIONS_CACHE_SERVICE_V2, as every job on
// github.com does) and the state directory is there: in a container job's container it is
// not, and Node there talks to GitHub as before. Actions that hand the address on to the
// programs they start, as sccache's does, hand on the server's. Docker's actions hand it to
// BuildKit, which runs in a container of its own where 127.0.0.1 is not the VM, so they are
// left with GitHub's.
//
// mcc_actions_cache stop, when the runner has exited, stops the server.
var actionsCache = `mcc_actions_cache() {
  if [ "$1" = stop ]; then
    [ -z "${MCC_ACTIONS_CACHE_PID:-}" ] || kill "$MCC_ACTIONS_CACHE_PID" 2>/dev/null || true
    return 0
  fi
  [ -n "${MCC_CACHE_DIR:-}" ] || return 0
  local runner="$2" state="$3" store="$MCC_CACHE_DIR/actions-cache" n d sh node="" i
  mkdir -p "$state" "$store" 2>/dev/null || return 0
  rm -f "$state/url" "$state/upstream"
  cat > "$state/server.js" <<'MCC_ACTIONS_CACHE_JS' || return 0
` + actionsCacheServer + `MCC_ACTIONS_CACHE_JS
  for n in "$runner"/externals/node*/bin/node; do
    [ -f "$n" ] || continue
    d=${n%/node}
    # The wrapper must hand Node the environment exactly as the runner gave it. Actions read
    # their inputs from INPUT_<NAME>, and an input's name may have a hyphen (python-version),
    # which no shell variable can: dash, Ubuntu's sh, drops such variables, so bash runs it,
    # with -p so that it neither runs a job's BASH_ENV nor reads functions from the
    # environment, and passes all of it on as it came. Alpine's Node runs in Alpine
    # containers, which have no bash; their sh, BusyBox's, passes such variables on.
    sh="/bin/bash -p"
    case "$d" in *_alpine*) sh=/bin/sh ;; esac
    cat > "$n.tmp" <<WRAPPER || continue
#!$sh
# Written by My Compute Cloud's agent: gives a JavaScript action the job's local Actions cache
# in the place of GitHub's, and records GitHub's for it to pass on what it does not serve.
s='$state'
# Docker's actions hand the address to BuildKit, in a container of its own, where 127.0.0.1
# is not this machine: they keep GitHub's.
case "\${GITHUB_ACTION_REPOSITORY:-} \$*" in
  docker/*|crazy-max/ghaction-github-runtime*|*/_actions/docker/*) s=/nonexistent ;;
esac
if [ -n "\${ACTIONS_CACHE_SERVICE_V2:-}" ] && [ -n "\${ACTIONS_RESULTS_URL:-}" ] && [ -r "\$s/url" ]; then
  u=\$(cat "\$s/url")
  if [ "\$ACTIONS_RESULTS_URL" != "\$u" ]; then
    printf '%s' "\$ACTIONS_RESULTS_URL" > "\$s/upstream.\$\$" && mv -f "\$s/upstream.\$\$" "\$s/upstream"
    ACTIONS_RESULTS_URL=\$u
    export ACTIONS_RESULTS_URL
  fi
fi
exec "\$(dirname "\$0")/node.mcc" "\$@"
WRAPPER
    chmod 755 "$n.tmp" || { rm -f "$n.tmp"; continue; }
    # Node itself moves aside only once; a runner already wrapped gets a new wrapper.
    if [ ! -e "$d/node.mcc" ]; then
      mv "$n" "$d/node.mcc" || { rm -f "$n.tmp"; continue; }
    fi
    mv -f "$n.tmp" "$n" || { mv -f "$d/node.mcc" "$n"; continue; }
    # The newest Node, not one built for another C library (Alpine's, for containers).
    case "$d" in *_alpine*) ;; *) node="$d/node.mcc" ;; esac
  done
  [ -n "$node" ] || return 0
  "$node" "$state/server.js" "$state" "$store" >> "$state/log" 2>&1 &
  MCC_ACTIONS_CACHE_PID=$!
  for i in $(seq 1 100); do
    [ -s "$state/url" ] && return 0
    kill -0 "$MCC_ACTIONS_CACHE_PID" 2>/dev/null || break
    sleep 0.1
  done
  kill "$MCC_ACTIONS_CACHE_PID" 2>/dev/null || true
  MCC_ACTIONS_CACHE_PID=
  rm -f "$state/url"
}
`
