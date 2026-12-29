package agent

// gitStore is a shell function for the entry commands of GitHub Actions jobs: a store of git
// objects in the job's cache (MCC_CACHE_DIR), which every checkout in the job reads before it
// asks GitHub, so that a checkout downloads only what no earlier job had. A stock
// actions/checkout of a large repository otherwise downloads the whole of its tree in every
// new VM: hundreds of megabytes, a minute or two of each job.
//
// mcc_git_store, at the start, makes the store if there is none and points git at it:
//
//   - GIT_ALTERNATE_OBJECT_DIRECTORIES names the store's objects, so that every repository the
//     job's git reads or writes also has them. Objects are named by what they hold, so one store
//     serves every repository in the cache.
//   - Git tells a server which commits it already has (its "haves") from, among others, the tips
//     of an alternate store, as core.alternateRefsCommand lists them; the server then leaves out
//     what those commits hold. The command is set through GIT_CONFIG_COUNT, so that it goes
//     wherever the alternate store goes. It lists the commits mcc_git_keep recorded (seeds).
//   - init.templateDir, set the same way, names a template that git copies into every
//     repository it makes (git init, git clone), with objects/info/alternates naming the store.
//     What reads a repository without git's environment variables then finds the borrowed
//     objects too: libgit2 reads only that file, and Nix (a flake's git+file inputs) and cargo
//     read repositories with libgit2. The template starts as a copy of the one git would
//     otherwise use, made writable: git copies its modes, and Nix's is read-only.
//   - PATH gets a git of the store's own in front (.mcc-git-bin), which runs the real one and
//     recovers from what a shallow seed can do to a fetch; see below.
//
// A server takes a have to mean the whole history of that commit. A commit kept from a shallow
// checkout, actions/checkout's default, has none of its history in the store, and offered to a
// fetch that takes history it would leave that history out: the fetch succeeds and the
// repository is broken. So such a commit is listed only to a fetch of depth 1, which takes no
// history; the command tells by the arguments of the git that runs it. Every other fetch is
// offered only commits whose whole history the store has. Anything that cannot tell is offered
// only those.
//
// A fetch of depth 1 still wants one commit, and when that commit is itself in the history of
// a listed one, the server leaves it out too, and the fetch fails ("remote did not send all
// necessary objects"). A pull request's test merge is the usual case: its parent is the tip of
// the default branch, which the next push run checks out. Two things keep a checkout from
// failing by it:
//
//   - A seed is withheld when the fetch names, by hash, one of its parents. The seeds that
//     are left still save the download.
//   - The parents are all that the store knows of a shallow seed's history, and a fetch may
//     name a branch or a tag, so the rest cannot be told beforehand. The git in front runs a
//     fetch of depth 1 again, with nothing listed, when it failed after seeds were listed to
//     it. Shallow seeds are listed only to a git that runs under that one (MCC_GIT_SEEDS), so
//     a git reached some other way downloads more and never fails by them.
//
// mcc_git_keep, when the runner has exited, adds to the store what the job's checkouts under
// the runner's work folder (its argument) fetched, and records each one's checked-out commit:
// as a shallow seed ("depth1") when the checkout was shallow and has the commit's whole tree,
// as a full one when it was not shallow. A few of each are kept for each repository. A partial
// clone, which lacks objects on purpose, is left out. Only the objects a checkout has itself
// are copied: those it borrowed are in the store already. The copies are written under another
// name and then renamed, so that a job reading the store never finds half a pack.
//
// No credentials are involved: the job's own fetch is what downloads, with its own token.
const gitStore = `mcc_git_store() {
  [ -n "${MCC_CACHE_DIR:-}" ] && command -v git >/dev/null 2>&1 || return 0
  local store="$MCC_CACHE_DIR/git/objects.git" refs="$1/.mcc-alternate-refs" n
  local template="$1/.mcc-git-template" from bin="$1/.mcc-git-bin" real
  if [ ! -d "$store/objects/pack" ]; then
    mkdir -p "$MCC_CACHE_DIR/git" 2>/dev/null || return 0
    git init -q --bare "$store" >/dev/null 2>&1 || true
    [ -d "$store/objects/pack" ] || return 0
  fi
  cat > "$refs" <<'SEEDS' || return 0
#!/bin/sh
# Written by My Compute Cloud's agent. Git runs this as core.alternateRefsCommand, with the
# job cache's object store as its argument, to learn which commits it may tell a server it
# has. A commit kept from a shallow checkout is listed only to a fetch of depth 1, and only
# when the git in .mcc-git-bin runs it, which fetches again if that made it fail.
# MCC_GIT_SEEDS is from that git: a file to write to when anything is listed, or "none".
seeds="$1/mcc-seeds"
[ -r "$seeds" ] && [ "${MCC_GIT_SEEDS:-}" != none ] || exit 0
args_of() {
  if [ -r "/proc/$1/cmdline" ]; then
    tr '\0' ' ' < "/proc/$1/cmdline"
  else
    ps -ww -o args= -p "$1" 2>/dev/null
  fi
}
parent_of() {
  if [ -r "/proc/$1/stat" ]; then
    sed 's/.*) //' "/proc/$1/stat" | cut -d' ' -f2
  else
    ps -o ppid= -p "$1" 2>/dev/null | tr -d ' '
  fi
}
kinds=full
pid=$PPID
for _ in 1 2 3 4; do
  case "$pid" in ''|0|1) break ;; esac
  args=" $(args_of "$pid") "
  first=${args# }; first=${first%% *}
  case "${first##*/}" in
    git|git-*)
      case "$args" in
        *" --unshallow "*|*" --deepen"*|*" --shallow-"*|*" --update-shallow "*) ;;
        *" --depth=1 "*|*" --depth 1 "*) [ -z "${MCC_GIT_SEEDS:-}" ] || kinds="full depth1" ;;
      esac
      break
      ;;
  esac
  pid=$(parent_of "$pid")
done
# A server leaves out the history of what is listed, so a shallow commit is not listed to a
# fetch that wants one of its parents.
withheld=
if [ "$kinds" != full ]; then
  wanted=$(printf '%s' "$args" | grep -Eo '[0-9a-f]{40,64}' | tr '\n' ' ')
  [ -z "$wanted" ] || withheld=$(awk '$1 == "depth1" { print $2 }' "$seeds" |
    git --git-dir="$1" cat-file --batch='commit-is %(objectname)' 2>/dev/null |
    awk -v wanted=" $wanted" '
      $1 == "commit-is" { seed = $2; header = 1; next }
      $0 == "" { header = 0 }
      header && $1 == "parent" && index(wanted, " " $2 " ") { printf "%s ", seed }')
fi
list=$(awk -v kinds=" $kinds " -v withheld=" $withheld" '
  index(kinds, " " $1 " ") && !($1 == "depth1" && index(withheld, " " $2 " ")) { print $2 }' "$seeds")
[ -n "$list" ] || exit 0
[ -z "${MCC_GIT_SEEDS:-}" ] || echo listed > "$MCC_GIT_SEEDS"
printf '%s\n' "$list"
SEEDS
  chmod 755 "$refs" || return 0
  MCC_GIT_STORE="$store"
  export GIT_ALTERNATE_OBJECT_DIRECTORIES="$store/objects${GIT_ALTERNATE_OBJECT_DIRECTORIES:+:$GIT_ALTERNATE_OBJECT_DIRECTORIES}"
  n=${GIT_CONFIG_COUNT:-0}
  export "GIT_CONFIG_KEY_$n=core.alternateRefsCommand" "GIT_CONFIG_VALUE_$n='$refs'"
  n=$((n + 1))
  from=$(git config --path --get init.templateDir 2>/dev/null) ||
    from="$(git --exec-path 2>/dev/null)/../../share/git-core/templates"
  if rm -rf "$template" && mkdir -p "$template" &&
    { [ ! -d "$from" ] || cp -R "$from/." "$template/" 2>/dev/null || true; } &&
    chmod -R u+w "$template" &&
    mkdir -p "$template/objects/info" &&
    echo "$store/objects" >> "$template/objects/info/alternates"; then
    export "GIT_CONFIG_KEY_$n=init.templateDir" "GIT_CONFIG_VALUE_$n=$template"
    n=$((n + 1))
  fi
  export GIT_CONFIG_COUNT=$n
  real=$(command -v git)
  case "$real" in "$bin/git") return 0 ;; /*) ;; *) return 0 ;; esac
  mkdir -p "$bin" && {
    echo '#!/bin/sh'
    printf "real='%s'\n" "$(printf '%s' "$real" | sed "s/'/'\\\\''/g")"
    cat <<'GIT'
# Written by My Compute Cloud's agent. Runs git. A fetch of depth 1 may be told of commits in
# the job's cache that make the server leave out what it wants (see .mcc-alternate-refs); if
# it fails after that, it is run again without them.
case " $* " in
  *" --stdin "*) exec "$real" "$@" ;;
  *" --depth=1 "*|*" --depth 1 "*) ;;
  *) exec "$real" "$@" ;;
esac
case " $* " in
  *" fetch "*|*" clone "*|*" submodule "*" update "*) ;;
  *) exec "$real" "$@" ;;
esac
listed=$(mktemp 2>/dev/null) || exec "$real" "$@"
rc=0
MCC_GIT_SEEDS="$listed" "$real" "$@" || rc=$?
again=
[ ! -s "$listed" ] || again=1
rm -f "$listed"
# Above 128, a signal ended it.
if [ "$rc" = 0 ] || [ "$rc" -gt 128 ] || [ -z "$again" ]; then exit "$rc"; fi
echo "The fetch failed with commits from the job's cache; fetching again without them." >&2
MCC_GIT_SEEDS=none exec "$real" "$@"
GIT
  } > "$bin/git" && chmod 755 "$bin/git" && export PATH="$bin:$PATH"
}
mcc_git_keep() {
  [ -n "${MCC_GIT_STORE:-}" ] && [ -d "$1" ] || return 0
  local store="$MCC_GIT_STORE" new
  new=$(mktemp) || return 0
  find "$1/" -maxdepth 5 \( -name _actions -o -name _temp -o -name _tool \) -prune -o \
    -type d -name .git -print 2>/dev/null | while IFS= read -r g; do
    r=${g%/.git}
    head=$(git -C "$r" rev-parse -q --verify 'HEAD^{commit}' 2>/dev/null) || continue
    [ -z "$(git -C "$r" config extensions.partialClone 2>/dev/null)" ] || continue
    # The objects the checkout has itself, loose ones packed first.
    git -C "$r" repack -q -d -l >/dev/null 2>&1 || true
    for p in "$g"/objects/pack/pack-*.pack; do
      [ -f "$p" ] && [ -f "${p%.pack}.idx" ] || continue
      b=${p##*/}; b=${b%.pack}
      [ -f "$store/objects/pack/$b.idx" ] && continue
      cp "$p" "$store/objects/pack/.mcc-$$-$b.pack" &&
        mv "$store/objects/pack/.mcc-$$-$b.pack" "$store/objects/pack/$b.pack" &&
        cp "${p%.pack}.idx" "$store/objects/pack/.mcc-$$-$b.idx" &&
        mv "$store/objects/pack/.mcc-$$-$b.idx" "$store/objects/pack/$b.idx" ||
        rm -f "$store/objects/pack/.mcc-$$-$b".*
    done
    key=$(git -C "$r" config remote.origin.url 2>/dev/null | sed 's#://[^/@]*@#://#; s#\.git$##; s# #%20#g')
    if [ "$(git -C "$r" rev-parse --is-shallow-repository 2>/dev/null)" = true ]; then
      # Only a commit whose whole tree is here: a server leaves out all of it.
      [ "$(git -C "$r" rev-list --objects --no-walk --missing=print "$head" 2>/dev/null |
        grep -c '^?')" = 0 ] || continue
      echo "depth1 $head ${key:--}"
    else
      echo "full $head ${key:--}"
    fi
  done > "$new"
  if [ -s "$new" ]; then
    # The newest first; a few of each kind for each repository.
    { cat "$new"; cat "$store/mcc-seeds" 2>/dev/null || true; } |
      awk '!seen[$2]++ && n[$1 " " $3]++ < 6' > "$store/.mcc-seeds.$$" &&
      mv "$store/.mcc-seeds.$$" "$store/mcc-seeds"
  fi
  rm -f "$new" "$store/.mcc-seeds.$$"
}
`
