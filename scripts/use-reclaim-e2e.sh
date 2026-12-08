#!/usr/bin/env bash
# use-reclaim-e2e.sh BINARY SCRATCH
#
# Proves per-checkout use state, generation and fenced reclaim on a real
# Linux FUSE daemon: a private daemon (its own state and mount below
# SCRATCH, never the user's), driven only through the CLI. Each case prints
# PASS or FAIL; the script exits non-zero when any fails.
#
#   1 an open file handle reads active; after close, quiescent
#   2 a shell whose working directory is in the checkout keeps it active
#   3 reclaim racing a new open: the open wins and reclaim refuses, or
#     reclaim wins and the open finds the path gone; never a half state
#   4 reclaim at a stale generation refuses and changes nothing
#   5 a daemon killed during reclaim leaves the checkout openable, each path
#     present whole or gone
#   6 right after a daemon restart every checkout reads unknown until the
#     settle time passes
#   7 the folder, the shared package copy and other checkouts are byte for
#     byte unchanged after a reclaim
#   8 50 stats of absent names under a subfolder (negative dentries that hold
#     their parents) settle to quiescent, and the checkout stays quiescent
set -uo pipefail
BIN=${1:?binary}
ROOT=${2:?scratch directory}
BIN=$(realpath "$BIN")
mkdir -p "$ROOT"
ROOT=$(realpath "$ROOT")
export OVNFS_STATE=$ROOT/state OVNFS_MOUNT=$ROOT/mnt
export OVNFS_VIEW_SETTLE=${OVNFS_VIEW_SETTLE:-2s}
# Every write on disk at once, so the upper's hashes below see whole trees
# (a kill -9 loses memory files by design, reclaim or not).
export OVNFS_MEMORY=0
SETTLE=${OVNFS_VIEW_SETTLE%s}
fails=0
log() { printf '%s %s\n' "$(date -u +%H:%M:%S)" "$*"; }
pass() { log "PASS $*"; }
fail() { log "FAIL $*"; fails=$((fails + 1)); }

ov() { "$BIN" "$@"; }
# field CHECKOUT KEY: one field of the checkout's ls --json entry
field() { ov ls "$1" --json | python3 -c "import json,sys; print(json.load(sys.stdin)['checkouts'][0]['$2'])"; }
# wait_state CHECKOUT STATE [SECONDS]: poll ls until the checkout reads STATE
wait_state() {
  local end=$((SECONDS + ${3:-30})) s
  while ((SECONDS < end)); do
    s=$(field "$1" state) && [[ $s == "$2" ]] && return 0
    sleep 0.1
  done
  log "  $1 still reads $(ov ls "$1" --json), want $2"
  return 1
}
# upper CHECKOUT: the checkout's upper directory, from the daemon's state
upper() { python3 -c "import json,sys; d=json.load(open(sys.argv[1])); print(sys.argv[2]+'/uppers/'+next((c.get('dir') or c['name']) for c in d['checkouts'] if c['name']==sys.argv[3]))" "$OVNFS_STATE/state.json" "$OVNFS_STATE" "$1"; }
# hash DIR: one digest of every path, mode and content below DIR
hash() { (cd "$1" 2>/dev/null && find . -printf '%p %M %l\n' | LC_ALL=C sort && find . -type f -print0 | LC_ALL=C sort -z | xargs -0r sha256sum) | sha256sum | cut -c1-16; }
# build_tree DIR FILES: a node_modules-like tree
build_tree() {
  local dir=$1 n=$2 i
  for ((i = 0; i < n; i++)); do
    mkdir -p "$dir/pkg$((i % 20))"
    printf 'module.exports = %d\n%01024d' "$i" "$i" >"$dir/pkg$((i % 20))/f$i.js"
  done
}

cleanup() {
  ov stop >/dev/null 2>&1
  fusermount3 -u -z "$OVNFS_MOUNT" 2>/dev/null
}
trap cleanup EXIT

rm -rf "$ROOT/src" "$OVNFS_STATE" "$OVNFS_MOUNT"
mkdir -p "$ROOT/src/packages/app" "$ROOT/src/sub/deep"
(
  cd "$ROOT/src" && git init -q && printf 'node_modules/\n' >.gitignore &&
    printf '{"name":"e2e"}\n' >package.json && printf 'hi\n' >packages/app/index.js && printf 'x\n' >sub/deep/file &&
    git add -A && git -c user.email=e2e@example.com -c user.name=e2e commit -qm init
)
build_tree "$ROOT/src/node_modules" 200 # the folder's own packages: the shared copy
ov start >/dev/null || { fail "daemon did not start"; exit 1; }
log "daemon $(ov --json status | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d["build_version"], d["proto"], "views", d.get("views"))')"
A=$(ov new --name e2e-a "$ROOT/src") && B=$(ov new --name e2e-b "$ROOT/src") || { fail "new"; exit 1; }
wait_state e2e-a quiescent 60

# 1
exec 7<"$A/package.json"
if wait_state e2e-a active 5 && sleep $((SETTLE * 2)) && [[ $(field e2e-a state) == active && $(field e2e-a open_handles) -ge 1 ]]; then
  exec 7<&-
  if wait_state e2e-a quiescent 30; then pass "1 open handle active ($(field e2e-a lookups) lookups now), quiescent after close"; else fail "1 not quiescent after close"; fi
else
  exec 7<&-
  fail "1 open handle did not read active with a handle"
fi

# 2
(cd "$A/packages/app" && exec sleep 600) &
shpid=$!
sleep $((SETTLE * 3))
u=$(ov ls e2e-a --json | python3 -c "import json,sys; c=json.load(sys.stdin)['checkouts'][0]; print(c['state'], c['lookups'], c['open_handles'])")
read -r st lk oh <<<"$u"
kill $shpid; wait $shpid 2>/dev/null
if [[ $st == active && $lk -gt 0 && $oh -eq 0 ]] && wait_state e2e-a quiescent 30; then
  pass "2 working directory keeps it active ($lk lookups, $oh handles over $((SETTLE * 3))s), quiescent after exit"
else
  fail "2 working directory read $u"
fi

# 8
for i in $(seq 1 50); do stat "$A/sub/missing-$i" >/dev/null 2>&1; done
u=$(ov ls e2e-a --json | python3 -c "import json,sys; c=json.load(sys.stdin)['checkouts'][0]; print(c['state'], c['lookups'])")
read -r st lk <<<"$u"
if [[ $st == active && $lk -gt 0 ]] && wait_state e2e-a quiescent 30; then
  q=$(field e2e-a lookups)
  sleep $((SETTLE * 2))
  if [[ $(field e2e-a state) == quiescent && $(field e2e-a lookups) == 0 ]]; then
    pass "8 50 absent names held $lk lookups, quiescent after the prune (lookups $q then 0)"
  else
    fail "8 something re-pinned the checkout after the prune: $(ov ls e2e-a --json)"
  fi
else
  fail "8 50 absent names read $u, want active then quiescent"
fi

# 3: the checkout's own packages go in node_modules/own; the folder's show through around them
won_open=0 won_reclaim=0 bad=0
for round in $(seq 1 30); do
  [[ -d $A/node_modules/own/pkg3 ]] || build_tree "$A/node_modules/own" 400
  want=$(hash "$(upper e2e-a)/node_modules")
  wait_state e2e-a quiescent 30 || { bad=$((bad + 1)); continue; }
  gen=$(field e2e-a generation)
  (sleep "0.0$((RANDOM % 6))$((RANDOM % 10))"; cat "$A/node_modules/own/pkg3/f3.js" >"$ROOT/read.out" 2>"$ROOT/read.err"; echo $? >"$ROOT/read.rc") &
  rpid=$!
  out=$(ov reclaim e2e-a --path node_modules --if-generation "$gen" --json)
  wait $rpid
  result=$(python3 -c "import json,sys; print(json.loads(sys.argv[1])['result'])" "$out")
  rc=$(cat "$ROOT/read.rc")
  if [[ $result == refused ]]; then
    if [[ $rc == 0 && $(hash "$(upper e2e-a)/node_modules") == "$want" ]]; then won_open=$((won_open + 1)); else bad=$((bad + 1)); log "  round $round refused but read rc=$rc or tree changed"; fi
  elif [[ $result == reclaimed ]]; then
    if [[ -e $A/node_modules/own || -e $(upper e2e-a)/node_modules ]]; then bad=$((bad + 1)); log "  round $round: own packages survived the reclaim"; fi
    if ! cmp -s "$ROOT/src/node_modules/pkg3/f3.js" "$A/node_modules/pkg3/f3.js"; then bad=$((bad + 1)); log "  round $round: the folder's packages do not show through"; fi
    if [[ $rc == 0 ]]; then won_open=$((won_open + 1)) # read and forgotten before the reclaim looked
    elif grep -q 'No such file' "$ROOT/read.err"; then won_reclaim=$((won_reclaim + 1))
    else bad=$((bad + 1)); log "  round $round: read after reclaim failed: $(cat "$ROOT/read.err")"; fi
  else
    bad=$((bad + 1)); log "  round $round: $out"
  fi
done
if ((bad == 0 && won_open > 0 && won_reclaim > 0)); then pass "3 race: open won $won_open, reclaim won $won_reclaim, no half state"; else fail "3 race: $bad bad rounds (open $won_open, reclaim $won_reclaim)"; fi

# 4
[[ -d $A/node_modules/own/pkg3 ]] || build_tree "$A/node_modules/own" 400
wait_state e2e-a quiescent 30
gen=$(field e2e-a generation)
before=$(hash "$(upper e2e-a)")
stat "$A/package.json" >/dev/null # a use: the generation moves
wait_state e2e-a quiescent 30
out=$(ov reclaim e2e-a --path node_modules --if-generation "$gen" --json)
rc=$?
if [[ $rc == 3 && $out == *'"result":"refused"'* && -d $A/node_modules/own/pkg3 && $(hash "$(upper e2e-a)") == "$before" ]]; then
  pass "4 stale generation $gen refused (exit 3), upper unchanged: $out"
else
  fail "4 stale generation: exit $rc $out"
fi

# 7
build_tree "$B/node_modules/own" 50
[[ -d $A/node_modules/own/pkg3 ]] || build_tree "$A/node_modules/own" 400
wait_state e2e-a quiescent 30
src0=$(hash "$ROOT/src") bases0=$(hash "$OVNFS_STATE/bases") b0=$(hash "$B") bu0=$(hash "$(upper e2e-b)")
gen=$(field e2e-a generation)
out=$(ov reclaim e2e-a --path node_modules --if-generation "$gen" --json)
if [[ $out == *'"result":"reclaimed"'* && $out == *'"removed":["node_modules"]'* && ! -e $A/node_modules/own && $(hash "$ROOT/src") == "$src0" && $(hash "$OVNFS_STATE/bases") == "$bases0" && $(hash "$B") == "$b0" && $(hash "$(upper e2e-b)") == "$bu0" ]] &&
  cmp -s "$ROOT/src/node_modules/pkg3/f3.js" "$A/node_modules/pkg3/f3.js" && [[ -d $B/node_modules/own/pkg3 ]]; then
  pass "7 folder, shared captures, other checkout unchanged; folder's packages show through: $out"
else
  fail "7 something besides the checkout's upper changed: $out"
fi

# 5
outcomes=""
for round in $(seq 1 8); do
  [[ -e $A/node_modules/own/pkg1 ]] || build_tree "$A/node_modules/own" 3000
  [[ -e $A/packages/app/node_modules/pkg1 ]] || build_tree "$A/packages/app/node_modules" 3000
  up=$(upper e2e-a)
  h1=$(hash "$up/node_modules") h2=$(hash "$up/packages/app/node_modules")
  [[ -d $up/node_modules/own && -d $up/packages/app/node_modules ]] || { fail "5 round $round: trees not in the upper"; continue; }
  wait_state e2e-a quiescent 60 || { fail "5 round $round never quiescent"; continue; }
  gen=$(field e2e-a generation)
  pid=$(ov --json status | python3 -c 'import json,sys; print(json.load(sys.stdin)["pid"])')
  ov reclaim e2e-a --path node_modules --path packages/app/node_modules --if-generation "$gen" --json >/dev/null 2>&1 &
  sleep "0.$((RANDOM % 4))$((RANDOM % 10))"
  kill -9 "$pid"; wait 2>/dev/null
  while kill -0 "$pid" 2>/dev/null; do sleep 0.05; done
  ov start >/dev/null 2>&1 || { fail "5 round $round: daemon did not restart"; continue; }
  if ! ls "$A" >/dev/null || ! cat "$A/package.json" >/dev/null; then fail "5 round $round: checkout does not open"; continue; fi
  state=""
  for p in node_modules packages/app/node_modules; do
    want=$h1; [[ $p == packages/* ]] && want=$h2
    u="$(upper e2e-a)/$p"
    if [[ ! -e $u ]]; then state+="gone "
    elif [[ $(hash "$u") == "$want" ]]; then state+="whole "
    else state+="PARTIAL "; fi
  done
  outcomes+="[$state] "
  [[ $state == *PARTIAL* ]] && fail "5 round $round: $state"
done
[[ $outcomes != *PARTIAL* ]] && pass "5 kill -9 during reclaim, 8 rounds, each path whole or gone: $outcomes"

# 6
ov stop >/dev/null 2>&1
unset OVNFS_VIEW_SETTLE # the daemon's default
ov start >/dev/null
t0=$SECONDS
states=$(ov ls --json | python3 -c "import json,sys; print(' '.join(c['name']+'='+c['state'] for c in json.load(sys.stdin)['checkouts']))")
views=$(ov --json status | python3 -c 'import json,sys; print(json.load(sys.stdin)["views"])')
early=1
while ((SECONDS - t0 < 9)); do
  [[ $(ov ls --json) == *'"state":"active"'* || $(ov ls --json) == *'"state":"quiescent"'* ]] && { early=0; break; }
  sleep 0.5
done
if [[ $states != *=active* && $states != *=quiescent* && $early == 1 ]] && wait_state e2e-a quiescent 20 && wait_state e2e-b quiescent 20; then
  pass "6 after restart: $states, status views $views; unknown for 9s, quiescent after the default settle ($((SECONDS - t0))s)"
else
  fail "6 after restart: $states early=$early"
fi

ov rm e2e-a --force >/dev/null 2>&1
ov rm e2e-b --force >/dev/null 2>&1
log "done: $fails failed"
exit $((fails > 0))
