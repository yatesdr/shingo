# shellcheck shell=bash
#
# gate-lock.sh — the machine gate lock, taken only when a run asks for it
# (GATE_LOCK=1), and the record of the one gate running in each worktree (ONE
# GATE PER WORKTREE, at the end). Sourced by scripts/gate.sh, by the Linux
# side's half of scripts/gate-mirror.sh, by the rigs that can hold the lock
# (scripts/sim-4x2.sh, scripts/kanban-rig.sh) and by scripts/check-gate-lock.sh,
# which pins it; not run on its own.
#
# WHY IT IS OPT-IN. It began (2026-10-06) as one gate per machine, because
# several lanes running `gate.sh` at once on a 16 GB laptop exhausted its
# memory. On 2026-11-21, the laptop at 63.5 GB, the owner kept it for the runs
# whose verdict or timing had to be clean (`full`, `full --unscoped`, `race`,
# proofs, sims, rigs, gate timings), and a parallel lane skipped it with
# GATE_NO_LOCK=1 for its dev tier and own-package docker runs. On 2026-11-29
# the owner took it off by default ("release the lock", "we can always
# reinstitute if we need it"): memory, its reason, is gone, and a timed run is
# kept clean without it by the timing flag, which refuses every heavy gate mode
# beside a `gatetime run`, lock or no lock (scripts/gate-timing.sh).
#
# So gate_lock_acquire takes the lock only with GATE_LOCK=1; without it, it
# returns at once, says nothing and touches nothing (check-gate-lock.sh case 8).
# GATE_NO_LOCK=1 skips the lock even beside GATE_LOCK=1. Opt in for a timing
# study or a run you want alone. It is alone only among the runs that opted in
# too: they queue on it, and the queue says who is in front, but a run without
# GATE_LOCK=1 neither waits for it nor is waited for. Everything below is the
# mechanism as it was, kept whole, so GATE_LOCK=1 on every run reinstates it.
#
# WHERE. A directory in the clone's git COMMON dir —
# `$(git rev-parse --git-common-dir)/gate.lock` — so every worktree of a clone
# shares one lock, WSL sees the Windows clone's lock through /mnt/c, and a
# container that mounts the clone at the same path shares it too. The scope is
# therefore PER CLONE, not per kernel: two separate clones on one machine do
# not see each other. One clone per machine is the norm here.
#
# ACQUIRE is `mkdir`, which is atomic on every filesystem this runs on. The
# holder writes `owner` (who, where, which commit, which step, since when, and
# a token) and keeps `heartbeat` fresh from a background loop.
#
# SELF-RELEASE IF THE GATE DIES. The normal exit releases through the caller's
# EXIT trap. A SIGKILLed gate runs no trap — so the heartbeat loop watches the
# holder's pid and stops touching the file when it is gone, and a waiter treats
# a heartbeat older than GATE_LOCK_STALE seconds as abandoned and takes the
# lock. Staleness is judged from the heartbeat's AGE, never from a pid: pids
# mean nothing across hosts, containers or the WSL/Windows boundary. The age is
# measured against a probe file the waiter touches in the same directory, not
# against `date`, so both timestamps come from the same filesystem's clock (WSL's
# clock drifts from Windows' after a sleep).
#
# NESTED RUNS. The holder exports GATE_LOCK_HELD=<token>. A gate started with
# that token in its environment, while the lock's owner carries the same token,
# is part of the holder's run and does not wait on itself; it joins whether or
# not it carries GATE_LOCK=1 itself, since the holder opted in for its whole
# run. A token that does not match (a stale export in some shell) is ignored,
# and the run goes on as any other: it queues with GATE_LOCK=1, and starts at
# once without it.
#
# A NESTED RUN KEEPS THE HEARTBEAT TOO, FOR AS LONG AS IT LIVES: a live gate
# under the holder's token counts as the holder (R47, brief A2 step 3). The run
# that needs it is the mirror's gate (scripts/gate-mirror.sh), nested in WSL
# under the Windows caller's token: a SIGKILLed caller runs no EXIT trap, its
# heartbeat stopped, the mirror's gate ran on, and GATE_LOCK_STALE later a
# second gate took the lock beside it (scripts/check-gate-mirror.sh case 13, red
# at 6004c6e1). Why this and not "the mirror's gate ends when its caller is
# gone": liveness is already judged only by the heartbeat's age on one
# filesystem, since pids mean nothing across the WSL/Windows boundary, so a
# heartbeat kept by the side where the work runs is the same rule with a second
# writer; no live gate is stopped on a guess (the other rule must read the
# caller's death from a silence a stalled Windows host also gives, and act on it
# by killing); nothing races the stale window; and an orphan's verdict stays in
# its kept logs (.gate/runs). The cost: an orphan runs to its end holding the
# lock (at most a Linux-side cert, about 2-3 min), and the lock goes stale
# GATE_LOCK_STALE after it ends, as any dead holder's does. The nested run's
# loop is the holder's (_gate_heartbeat_loop: detached, nobody's job, stopping
# when its own gate's pid is gone or the lock's token is not the one it runs
# under); it also keeps a record of the run beside owner (joined.*) that
# lock-status prints, removed when the run releases (_gate_lock_join).
#
# Knobs (seconds unless noted), mostly for the pin's short windows:
#   GATE_LOCK=1          take the lock (unset, or any other value: not taken)
#   GATE_NO_LOCK=1       never take it, even with GATE_LOCK=1
#   GATE_LOCK_DIR        lock directory (default: <git common dir>/gate.lock)
#   GATE_LOCK_HEARTBEAT  heartbeat interval              (20)
#   GATE_LOCK_STALE      heartbeat age that frees a lock (120)
#   GATE_LOCK_POLL       how often a waiter retries      (2)
#   GATE_LOCK_REPORT     how often a waiter says who it waits for (60)
#   GATE_LOCK_TIMEOUT    give up after this long; 0 = wait forever (0)

gate_lock_dir() {
  if [ -n "${GATE_LOCK_DIR:-}" ]; then
    printf '%s' "$GATE_LOCK_DIR"
    return
  fi
  local common
  # --git-common-dir is relative (".git") in a main checkout and absolute in a
  # worktree; resolve it either way so the path is the same from any cwd.
  common="$(cd "${ROOT:-.}" && cd "$(git rev-parse --git-common-dir 2>/dev/null)" 2>/dev/null && pwd)"
  if [ -z "$common" ]; then
    # Not a git checkout (an exported tarball): per tree is the best available.
    common="${ROOT:-.}/.gate"
    mkdir -p "$common" 2>/dev/null
  fi
  printf '%s/gate.lock' "$common"
}

# _gate_mtime FILE — modification time in epoch seconds, or empty.
_gate_mtime() {
  stat -c %Y "$1" 2>/dev/null || date -r "$1" +%s 2>/dev/null
}

# _gate_lock_field DIR KEY — one value from DIR/owner.
_gate_lock_field() {
  sed -n "s/^$2=//p" "$1/owner" 2>/dev/null | head -1
}

# _gate_lock_age DIR [FILE] — seconds since the holder's last heartbeat (or
# since FILE, a nested run's record, was touched), judged against a probe
# touched now in the same parent directory. Empty when the lock vanished
# mid-measurement.
_gate_lock_age() {
  local d="$1" probe hb now
  probe="$(dirname "$d")/gate.lock.probe.$$"
  : >"$probe" 2>/dev/null && touch "$probe" 2>/dev/null
  now="$(_gate_mtime "$probe")"
  rm -f "$probe"
  [ -n "$now" ] || now="$(date +%s)"
  if [ -n "${2:-}" ]; then
    hb="$(_gate_mtime "$2")"
  else
    # Missing heartbeat = the holder died between mkdir and its first touch;
    # the directory's own mtime then stands in.
    hb="$(_gate_mtime "$d/heartbeat")"
    [ -n "$hb" ] || hb="$(_gate_mtime "$d")"
  fi
  [ -n "$hb" ] || return 0
  local age=$((now - hb))
  [ "$age" -lt 0 ] && age=0
  printf '%s' "$age"
}

# _gate_lock_who DIR — the one-line description of the holder.
_gate_lock_who() {
  local d="$1"
  printf '%s@%s %s %s %s since %s' \
    "$(_gate_lock_field "$d" user)" "$(_gate_lock_field "$d" host)" \
    "$(_gate_lock_field "$d" worktree)" "$(_gate_lock_field "$d" head)" \
    "$(_gate_lock_field "$d" steps)" "$(_gate_lock_field "$d" started)"
}

# gate_lock_status — print the holder, or "free". Never waits.
gate_lock_status() {
  local d age
  d="$(gate_lock_dir)"
  if [ ! -d "$d" ]; then
    echo "gate lock: free ($d); a gate takes it only with GATE_LOCK=1"
    return 0
  fi
  age="$(_gate_lock_age "$d")"
  echo "gate lock: held ($d)"
  sed 's/^/    /' "$d/owner" 2>/dev/null
  if [ -n "$age" ] && [ "$age" -ge "${GATE_LOCK_STALE:-120}" ]; then
    echo "    heartbeat ${age}s ago — STALE; the next gate to start will take it"
  else
    echo "    heartbeat ${age:-?}s ago"
  fi
  _gate_lock_status_joined "$d"
}

# _gate_lock_status_joined DIR — a line for each gate nested in the holder's
# run that keeps its heartbeat (_gate_lock_join), read with builtins.
_gate_lock_status_joined() {
  local d="$1" tok f k v pid wt steps started token src age
  tok="$(_gate_lock_field "$d" token)"
  for f in "$d"/joined.*; do
    [ -f "$f" ] || continue
    pid="" wt="" steps="" started="" token="" src=""
    # (Its run may release it between the glob and here.)
    { while IFS='=' read -r k v; do
        case "$k" in
          pid) pid="$v" ;; worktree) wt="$v" ;; steps) steps="$v" ;;
          started) started="$v" ;; token) token="$v" ;; mirror_of) src="$v" ;;
        esac
      done <"$f"; } 2>/dev/null
    [ "$token" = "$tok" ] || continue
    age="$(_gate_lock_age "$d" "$f")"
    if [ -n "$src" ]; then
      printf "    the mirror's gate holds it too: pid %s in %s (the mirror of %s), %s since %s" "$pid" "$wt" "$src" "$steps" "$started"
    else
      printf '    a gate nested in its run holds it too: pid %s in %s, %s since %s' "$pid" "$wt" "$steps" "$started"
    fi
    if [ -n "$age" ] && [ "$age" -ge "${GATE_LOCK_STALE:-120}" ]; then
      echo "; its heartbeat ${age}s ago — gone"
    else
      echo "; its heartbeat ${age:-?}s ago"
    fi
  done
}

# _gate_heartbeat_loop DIR TOKEN PID EVERY [RECORD] — keeps DIR's heartbeat (and
# a nested run's RECORD) fresh while PID lives and DIR's owner carries TOKEN.
_gate_heartbeat_loop() {
  local d="$1" token="$2" holder="$3" every="$4" rec="${5:-}"
  while kill -0 "$holder" 2>/dev/null; do
    # Lock released, or taken over as stale (holder suspended past the
    # window): stop refreshing a lock that is not this run's.
    [ "$(_gate_lock_field "$d" token)" = "$token" ] || exit 0
    # -c: never makes a file again once a release has removed it. Two loops
    # can beat one lock (a nested run's beside the holder's), and a file made
    # while `rm -rf` empties the directory leaves it there with no owner.
    touch -c "$d/heartbeat" ${rec:+"$rec"} 2>/dev/null
    sleep "$every"
  done
}

GATE_LOCK_MINE=""      # the token this process holds, if any
GATE_LOCK_HB_PID=""
GATE_LOCK_JOINED=""    # this run's record in the lock, when nested in the holder's
GATE_LOCK_JOINED_HB="" # that record's heartbeat loop

# _gate_lock_join DIR STEPS — this run is nested in the holder's (GATE_LOCK_HELD
# is the owner's token): keep the lock's heartbeat too while this run lives, and
# record it for lock-status (NESTED RUNS, above). Once per process; prints
# nothing; builtins but for the loop's fork. A mirror's gate names the worktree
# it mirrors (the mirror's .git/gate-mirror, scripts/gate-mirror.sh).
_gate_lock_join() {
  local d="$1" rec started src=""
  [ -z "$GATE_LOCK_JOINED" ] || return 0
  rec="$d/joined.$$.$RANDOM"
  TZ=UTC printf -v started '%(%Y-%m-%dT%H:%M:%SZ)T' -1
  [ -n "${GATE_IN_MIRROR:-}" ] && read -r src 2>/dev/null <"${ROOT:-.}/.git/gate-mirror"
  {
    printf 'pid=%s\nhost=%s\nworktree=%s\nsteps=%s\nstarted=%s\ntoken=%s\n' \
      "$$" "${HOSTNAME:-}" "${ROOT:-$PWD}" "$2" "$started" "$GATE_LOCK_HELD"
    [ -z "$src" ] || printf 'mirror_of=%s\n' "$src"
  } >"$rec" 2>/dev/null || return 0
  GATE_LOCK_JOINED="$rec"
  # Started inside the command substitution, so the loop is no job of this
  # shell (gate_lock_acquire says why); $$ there is still this shell's pid.
  GATE_LOCK_JOINED_HB="$(_gate_heartbeat_loop "$d" "$GATE_LOCK_HELD" "$$" "${GATE_LOCK_HEARTBEAT:-20}" "$rec" \
                          </dev/null >/dev/null 2>&1 & echo $!)"
}

# gate_lock_acquire STEPS — with GATE_LOCK=1, block until this run holds the
# lock (or is nested inside a run that does); without it, return at once,
# touching nothing, unless nested in a run that holds it (WHY IT IS OPT-IN,
# NESTED RUNS, above). Returns 1 only on GATE_LOCK_TIMEOUT.
gate_lock_acquire() {
  local steps="$1" d
  if [ "${GATE_NO_LOCK:-}" = 1 ]; then
    [ "${GATE_LOCK:-}" = 1 ] && echo "gate lock: not taken (GATE_NO_LOCK=1 overrides GATE_LOCK=1)" >&2
    return 0
  fi
  # Not asked for and no holder's token to join: nothing to do, not even a
  # git call to find the lock (each process is dear on the Windows host).
  [ "${GATE_LOCK:-}" = 1 ] || [ -n "${GATE_LOCK_HELD:-}" ] || return 0
  d="$(gate_lock_dir)"

  if [ -n "${GATE_LOCK_HELD:-}" ] && [ -d "$d" ] \
      && [ "$(_gate_lock_field "$d" token)" = "$GATE_LOCK_HELD" ]; then
    # Nested inside the holder's own run: it keeps the heartbeat too.
    _gate_lock_join "$d" "$steps"
    return 0
  fi
  # A stale token, and this run did not ask for the lock: it runs without it.
  [ "${GATE_LOCK:-}" = 1 ] || return 0

  local stale="${GATE_LOCK_STALE:-120}" poll="${GATE_LOCK_POLL:-2}"
  local report="${GATE_LOCK_REPORT:-60}" timeout="${GATE_LOCK_TIMEOUT:-0}"
  local start last=-1 shown="" now age tok moved
  start="$(date +%s)"
  while ! mkdir "$d" 2>/dev/null; do
    now="$(date +%s)"
    if [ ! -d "$d" ]; then continue; fi   # released between mkdir and here
    age="$(_gate_lock_age "$d")"
    if [ -n "$age" ] && [ "$age" -ge "$stale" ]; then
      # Take the abandoned lock. Rename first (atomic, and only one waiter's
      # rename can succeed), then check the renamed lock is the one judged
      # stale — another waiter may have taken over and re-created it between
      # the age check and the rename — and put it back if not.
      tok="$(_gate_lock_field "$d" token)"
      moved="$d.stale.$$"
      if mv "$d" "$moved" 2>/dev/null; then
        if [ "$(_gate_lock_field "$moved" token)" = "$tok" ]; then
          echo "gate lock: heartbeat ${age}s old — taking the lock from $(_gate_lock_who "$moved")" >&2
          rm -rf "$moved"
        else
          mv "$moved" "$d" 2>/dev/null || rm -rf "$moved"
        fi
      fi
      continue
    fi
    if [ -z "$shown" ]; then
      echo "gate lock: held by another gate on this machine ($d):" >&2
      sed 's/^/    /' "$d/owner" >&2 2>/dev/null
      shown=1
    fi
    if [ "$last" -lt 0 ] || [ $((now - last)) -ge "$report" ]; then
      echo "gate lock: waiting for $(_gate_lock_who "$d") (heartbeat ${age:-?}s ago)" >&2
      last="$now"
    fi
    if [ "$timeout" -gt 0 ] && [ $((now - start)) -ge "$timeout" ]; then
      echo "gate lock: gave up after ${timeout}s (GATE_LOCK_TIMEOUT)" >&2
      return 1
    fi
    sleep "$poll"
  done

  local started token
  started="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  token="$(hostname 2>/dev/null || echo host):$$:$(date +%s):$RANDOM$RANDOM"
  {
    echo "user=${USER:-${USERNAME:-$(id -un 2>/dev/null)}}"
    echo "host=$(hostname 2>/dev/null)"
    echo "pid=$$"
    echo "worktree=${ROOT:-$(pwd)}"
    echo "head=$(git -C "${ROOT:-.}" rev-parse --short HEAD 2>/dev/null)"
    echo "steps=$steps"
    echo "started=$started"
    echo "token=$token"
  } >"$d/owner"
  touch "$d/heartbeat"
  GATE_LOCK_MINE="$token"
  export GATE_LOCK_HELD="$token"
  # stdio detached: the loop must not hold a `gate.sh | tee` pipeline open.
  # NOT A JOB OF THIS SHELL: gate.sh's tests step collects its module runs
  # with a bare `wait`, which waits for every child job — and a loop that
  # stops only when this shell dies would hold it forever. The subshell starts
  # the loop and exits at once, so the loop is nobody's job; its pid comes
  # back through a file. ($$ in the subshell is still this shell's pid.)
  ( _gate_heartbeat_loop "$d" "$token" "$$" "${GATE_LOCK_HEARTBEAT:-20}" \
      </dev/null >/dev/null 2>&1 &
    echo $! >"$d/heartbeat.pid" )
  GATE_LOCK_HB_PID="$(cat "$d/heartbeat.pid" 2>/dev/null)"
  [ -n "$shown" ] && echo "gate lock: acquired after $(( $(date +%s) - start ))s" >&2
  return 0
}

# gate_lock_release — idempotent; safe from an EXIT trap. Removes the lock only
# if it is still ours (a takeover after a suspend must not be undone). A nested
# run stops its heartbeat and removes its record, never the lock.
gate_lock_release() {
  if [ -n "$GATE_LOCK_JOINED" ]; then
    [ -n "$GATE_LOCK_JOINED_HB" ] && kill "$GATE_LOCK_JOINED_HB" 2>/dev/null
    rm -f "$GATE_LOCK_JOINED"
    GATE_LOCK_JOINED="" GATE_LOCK_JOINED_HB=""
  fi
  [ -n "$GATE_LOCK_MINE" ] || return 0
  local d
  d="$(gate_lock_dir)"
  [ -n "$GATE_LOCK_HB_PID" ] && kill "$GATE_LOCK_HB_PID" 2>/dev/null
  if [ "$(_gate_lock_field "$d" token)" = "$GATE_LOCK_MINE" ]; then
    rm -rf "$d"
  fi
  GATE_LOCK_MINE=""
  GATE_LOCK_HB_PID=""
}

# ── ONE GATE PER WORKTREE ─────────────────────────────────────────────────
#
# Two gates in one worktree share its .gate/ (the steps' logs, the test-set
# records, the mirror's sync files) and its mirror on the Linux side, so one
# can test, or sync over, the other's tree; the lock above parts them only when
# both ask for it. So every heavy mode holds the worktree's record,
# $ROOT/.gate/live, for its whole run, lock or no lock, and a second gate in
# the worktree refuses at once, naming the first (pid, steps, since). The
# record is kept the lock's way: `mkdir` takes it, `owner` names the holder,
# the holder's heartbeat loop keeps `heartbeat` fresh while its pid lives, and
# a heartbeat GATE_LOCK_STALE seconds old is a dead holder's, which the next
# gate takes over, naming it. A gate a guard starts in the same tree carries
# the holder's token (GATE_LIVE_HELD) and runs. Other worktrees hold records of
# their own. The Linux side never syncs a mirror whose own record is live
# (mirror_linux_run). PIN: scripts/check-gate-lock.sh case 9 and
# scripts/check-gate-mirror.sh case 13.

GATE_LIVE_MINE=""    # the token of the record this process holds, if any
GATE_LIVE_HB_PID=""

# _gate_live_read DIR — DIR/owner's pid, steps, started and token into
# GATE_LIVE_PID, GATE_LIVE_STEPS, GATE_LIVE_SINCE and GATE_LIVE_TOKEN (empty
# when DIR holds none), with builtins.
_gate_live_read() {
  local k v
  GATE_LIVE_PID="" GATE_LIVE_STEPS="" GATE_LIVE_SINCE="" GATE_LIVE_TOKEN=""
  [ -f "$1/owner" ] || return 0
  { while IFS='=' read -r k v; do
      case "$k" in
        pid) GATE_LIVE_PID="$v" ;; steps) GATE_LIVE_STEPS="$v" ;;
        started) GATE_LIVE_SINCE="$v" ;; token) GATE_LIVE_TOKEN="$v" ;;
      esac
    done <"$1/owner"; } 2>/dev/null
}

# _gate_live_state DIR — GATE_LIVE_STATE: free (no record), own (this run's,
# by GATE_LIVE_HELD), stale (its heartbeat GATE_LOCK_STALE seconds old) or
# live, with GATE_LIVE_AGE the heartbeat's age.
_gate_live_state() {
  GATE_LIVE_STATE=free GATE_LIVE_AGE=""
  [ -d "$1" ] || return 0
  _gate_live_read "$1"
  if [ -n "${GATE_LIVE_HELD:-}" ] && [ "$GATE_LIVE_TOKEN" = "$GATE_LIVE_HELD" ]; then
    GATE_LIVE_STATE=own
    return 0
  fi
  GATE_LIVE_AGE="$(_gate_lock_age "$1")"
  [ -n "$GATE_LIVE_AGE" ] || return 0   # released while it was read
  if [ "$GATE_LIVE_AGE" -ge "${GATE_LOCK_STALE:-120}" ]; then GATE_LIVE_STATE=stale; else GATE_LIVE_STATE=live; fi
}

# _gate_live_refuse WHERE — the refusal, naming the live gate _gate_live_state
# read; WHERE names its tree. Returns 1.
_gate_live_refuse() {
  echo "gate: REFUSED — another gate is running in $1: pid ${GATE_LIVE_PID:-?}, ${GATE_LIVE_STEPS:-?}, since ${GATE_LIVE_SINCE:-?} (heartbeat ${GATE_LIVE_AGE}s ago)."
  echo "  Two gates in one worktree share its .gate/ and its mirror: start this one when that one ends."
  return 1
}

# gate_live_check DIR WHERE — 1, naming the gate, when another gate is live in
# the tree whose record DIR is; else 0.
gate_live_check() {
  _gate_live_state "$1"
  [ "$GATE_LIVE_STATE" != live ] || _gate_live_refuse "$2"
}

# gate_live_acquire STEPS — this run holds the worktree's record until
# gate_live_release; 0 when it may run here (holding the record, or under the
# holder's token), 1 when another gate is live in the worktree.
gate_live_acquire() {
  local d="${ROOT:-.}/.gate/live" tok moved started token n=0
  until mkdir "$d" 2>/dev/null; do
    _gate_live_state "$d"
    case "$GATE_LIVE_STATE" in
      own) return 0 ;;
      live) _gate_live_refuse "this worktree (${ROOT:-$PWD})"; return 1 ;;
      stale)
        # Rename first, so one taker wins, then check the renamed record is the
        # one judged stale (gate_lock_acquire says why).
        tok="$GATE_LIVE_TOKEN" moved="$d.stale.$$"
        if mv "$d" "$moved" 2>/dev/null; then
          _gate_live_read "$moved"
          if [ "$GATE_LIVE_TOKEN" = "$tok" ]; then
            echo "gate: the gate that ran in this worktree is gone (pid ${GATE_LIVE_PID:-?}, ${GATE_LIVE_STEPS:-?}, since ${GATE_LIVE_SINCE:-?}; heartbeat ${GATE_LIVE_AGE}s old): going on" >&2
            rm -rf "$moved"
          else
            mv "$moved" "$d" 2>/dev/null || rm -rf "$moved"
          fi
        fi ;;
      *)
        # free: released between mkdir and here. A mkdir that fails on no
        # record at all (no .gate/, no write access) must not spin.
        n=$((n + 1))
        [ "$n" -lt 20 ] || { echo "gate: FAILED — cannot make $d"; return 1; } ;;
    esac
  done
  TZ=UTC printf -v started '%(%Y-%m-%dT%H:%M:%SZ)T' -1
  token="${HOSTNAME:-host}:$$:${EPOCHSECONDS:-0}:$RANDOM$RANDOM"
  printf 'pid=%s\nhost=%s\nworktree=%s\nsteps=%s\nstarted=%s\ntoken=%s\n' \
    "$$" "${HOSTNAME:-}" "${ROOT:-$PWD}" "$1" "$started" "$token" >"$d/owner"
  : >"$d/heartbeat"
  GATE_LIVE_MINE="$token"
  export GATE_LIVE_HELD="$token"
  # Detached and nobody's job, as the lock's loop is (gate_lock_acquire).
  ( _gate_heartbeat_loop "$d" "$token" "$$" "${GATE_LOCK_HEARTBEAT:-20}" \
      </dev/null >/dev/null 2>&1 &
    echo $! >"$d/heartbeat.pid" )
  read -r GATE_LIVE_HB_PID 2>/dev/null <"$d/heartbeat.pid"
  return 0
}

# gate_live_release — idempotent; safe from an EXIT trap. Removes the record
# only while it is still this run's (a takeover must not be undone).
gate_live_release() {
  [ -n "$GATE_LIVE_MINE" ] || return 0
  local d="${ROOT:-.}/.gate/live"
  [ -n "$GATE_LIVE_HB_PID" ] && kill "$GATE_LIVE_HB_PID" 2>/dev/null
  _gate_live_read "$d"
  [ "$GATE_LIVE_TOKEN" = "$GATE_LIVE_MINE" ] && rm -rf "$d"
  GATE_LIVE_MINE="" GATE_LIVE_HB_PID=""
  return 0
}
