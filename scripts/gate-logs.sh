# shellcheck shell=bash
#
# gate-logs.sh — reading a `go test` log: which test printed each line. Sourced
# by scripts/gate.sh; pinned by scripts/check-gate-logs.sh.
#
# TWO SHAPES OF LOG. A plain `go test` prints a test's lines only when it fails,
# AFTER its report and indented under it:
#
#     --- FAIL: TestA (0.00s)
#         a_test.go:11: boom in A
#
# A verbose one (-v, or -json turned back into text by `gatetime testset`)
# prints them as they happen, BEFORE the report, each run of them under a
# header naming the test (=== RUN, PAUSE, CONT, NAME), and the report alone:
#
#     === NAME  TestA
#         a_test.go:11: boom in A
#     --- FAIL: TestA (0.00s)
#
# A reader that took only the lines after the report found nothing in a verbose
# log: GATE_TESTSET=on's -json logs printed every failing test's header in the
# excerpt and none of its assertion lines.
#
# GATE_LOG_AWK holds the one rule both shapes are read by, as awk functions a
# reader's program is appended to (awk "$GATE_LOG_AWK"'...'); POSIX awk has no
# include. Both are single-quoted shell, so neither may hold an apostrophe,
# comments included. Call lg_owner($0) on every line, in order:
#
#   lg_owner(s)  the name of the test line s belongs to ("TestA", "TestC/sub"),
#                or "" for a header, a report, a package line (ok, FAIL, PASS,
#                ?) and a line no test printed. Verbose: the test the last
#                header named, until a report or a package line. Plain: a line
#                indented deeper than the last report belongs to that report's
#                test (the block rule), until a line that is not.
#   LG_REPORT    after lg_owner on a report line, the test it reports.
#
# Its readers: excerpt_failures and harness_verdict (scripts/gate.sh), skips_of
# (below).
GATE_LOG_AWK='
function lg_indent(s) { match(s, /^ */); return RLENGTH }
function lg_owner(s,   n) {
  if (s ~ /^=== (RUN|PAUSE|CONT|NAME)( |$)/) {
    n = s; sub(/^=== [A-Z]+ */, "", n); sub(/[ \t].*$/, "", n)
    LG_CUR = n; LG_BLK = ""; return ""
  }
  if (s ~ /^ *--- (PASS|FAIL|SKIP): /) {
    n = s; sub(/^ *--- [A-Z]+: /, "", n); sub(/ .*$/, "", n)
    LG_REPORT = n; LG_BLK = n; LG_BIND = lg_indent(s); LG_CUR = ""; return ""
  }
  if (s ~ /^(ok|FAIL|PASS|\?)([ \t]|$)/) { LG_CUR = ""; LG_BLK = ""; return "" }
  if (LG_CUR != "") return LG_CUR
  if (LG_BLK != "" && s != "" && lg_indent(s) > LG_BIND) return LG_BLK
  LG_BLK = ""
  return ""
}'

# ── Skips: no green over a test a tier skipped ─────────────────────────────
#
# THE RULE (owner, 2026-11-28): "The gate must not read green for tests it
# skipped." `go test` exits 0 when a test skips, and a plain log does not even
# print the skip, so a gate whose environment lacked what a test needs (node,
# git, tzdata) read green over every test that skipped for it. Every test step
# (unit, docker, race, sim) runs go test verbose (-v; GATE_TESTSET=on's -json
# is verbose too) and hands its logs to skips_check, which fails the step for
# each skip that scripts/gate-skips.txt does not name (nor
# scripts/gate-os-tests.txt, for a test of the other side), naming the test,
# its message and what to change.
#
# A BY-DESIGN SKIP IS TOLD FROM A TOOL-SKIP BY THE LIST, NEVER BY THE WORDING.
# A skip is red unless a line names its package, its test and a phrase of its
# message, with why no tier is meant to run it. A rule read off the message
# ("not on PATH") would pass the first tool-skip worded another way; the list
# fails it, and a by-design skip costs one argued line. A docker test outside
# the docker step, or a sim-only test outside the sim step, is not compiled
# there (build tags), so it never skips and never reaches this.
#
# Pinned by scripts/check-gate-logs.sh, which runs a real fixture through
# these functions and a fixture gate through `gate.sh test`.

# skips_side — the OS a native step's test binaries ran on, in
# gate-os-tests.txt's words: windows under Git Bash, linux anywhere else.
skips_side() {
  case "${OSTYPE:-}" in msys*|cygwin*) echo windows ;; *) echo linux ;; esac
}

# skips_of LOG... — one line per test that skipped in verbose go test logs:
# <package> TAB <test> TAB <message>. The package is the one whose `ok` or
# `FAIL` line ends the block (go test prints each package's output together);
# the message is the test's last file.go:N: line before its report, which is
# t.Skip's own, or "(no message)".
skips_of() {
  awk "$GATE_LOG_AWK"'
    FNR == 1 { for (i = 1; i <= np; i++) print "?\t" pend[i]; np = 0; split("", last); LG_CUR = ""; LG_BLK = "" }
    { o = lg_owner($0) }
    o != "" && /\.go:[0-9]+: / { s = $0; sub(/^[ \t]+/, "", s); last[o] = s }
    /^ *--- SKIP: / { pend[++np] = LG_REPORT "\t" ((LG_REPORT in last) ? last[LG_REPORT] : "(no message)") }
    /^(ok|FAIL)[ \t]+[^ \t]/ { for (i = 1; i <= np; i++) print $2 "\t" pend[i]; np = 0; split("", last) }
    END { for (i = 1; i <= np; i++) print "?\t" pend[i] }' "$@"
}

# skips_judge SIDE LIST OSLIST <RECORDS — each skips_of record against the
# lists, SIDE being where the tests ran. Prints, one a line:
#   BAD TAB <package> <test>: <message>   a skip neither list names
#   LIST TAB <line>                        a LIST line that is not
#                                          `<package> <test> <phrase> | <why>`
#   SUM TAB <skips> TAB <listed>
# A LIST or OSLIST that cannot be read names nothing: every skip is red.
skips_judge() {
  awk -F'\t' -v side="$1" -v list="$2" -v os="$3" '
    BEGIN {
      while ((getline l < list) > 0) {
        if (l ~ /^#/ || l ~ /^[ \t]*$/) continue
        i = index(l, " | "); head = (i ? substr(l, 1, i - 1) : l); why = (i ? substr(l, i + 3) : "")
        if (split(head, f, " ") < 3 || why ~ /^[ \t]*$/) { print "LIST\t" l; continue }
        ph = head; sub(/^[^ ]+ +[^ ]+ +/, "", ph)
        k++; lp[k] = f[1]; lt[k] = f[2]; lph[k] = ph
      }
      while ((getline l < os) > 0) {
        if (l ~ /^#/ || l ~ /^[ \t]*$/) continue
        if (split(l, f, " ") >= 4) named[f[1] SUBSEP f[2]] = f[3]
      }
    }
    NF >= 3 {
      total++; top = $2; sub(/\/.*/, "", top)
      for (j = 1; j <= k; j++) if (lp[j] == $1 && lt[j] == top && index($3, lph[j])) { listed++; next }
      s = ((($1 SUBSEP top) in named) ? named[$1 SUBSEP top] : "")
      if (s != "" && s != side) { listed++; next }
      print "BAD\t" $1 " " $2 ": " $3
    }
    END { print "SUM\t" total + 0 "\t" listed + 0 }'
}

# skips_check STEP SIDE LOG... — a test step's verdict on its skips, once its
# tests have run on SIDE. 0 when every skip in LOG... is listed, SKIPS_NOTE
# then counting them for the step's ok line ("" for none); 1 otherwise, the red
# block printed and kept in .gate/skips-STEP.out (a run's kept logs take it,
# and gate_failed_logs names it). The records go to .gate/skips-STEP.tsv. A
# log that ran tests and holds no `=== RUN` line was not verbose and cannot
# show a skip: red, never read as none.
SKIPS_NOTE=""
skips_check() {
  local step="$1" side="$2" f out bad lst n=0 listed=0 nbad hint=""
  local rec="$ROOT/.gate/skips-$step.tsv" red="$ROOT/.gate/skips-$step.out"
  shift 2
  SKIPS_NOTE=""
  rm -f "$red"
  for f in "$@"; do
    [ -e "$f" ] || continue
    if grep -qE '^ok[[:space:]]+[^[:space:]]+[[:space:]]+([0-9.]+s|\(cached\))[[:space:]]*$' "$f" \
        && ! grep -q '^=== RUN' "$f"; then
      { echo "FAIL $step — $f ran tests and holds no \`=== RUN\` line: a go test without -v cannot show which tests skipped"
        echo "  fix: run it with -v, as gotest_to does (scripts/gate-testsets.sh)"; } | tee "$red"
      return 1
    fi
  done
  skips_of "$@" >"$rec"
  out="$(skips_judge "$side" "$ROOT/scripts/gate-skips.txt" "$ROOT/scripts/gate-os-tests.txt" <"$rec")"
  lst="$(printf '%s\n' "$out" | sed -n 's/^LIST\t//p')"
  bad="$(printf '%s\n' "$out" | sed -n 's/^BAD\t//p')"
  IFS=$'\t' read -r _ n listed <<<"$(printf '%s\n' "$out" | grep '^SUM')"
  if [ -z "$lst" ] && [ -z "$bad" ]; then
    [ "${n:-0}" -gt 0 ] && SKIPS_NOTE="$n skipped, each listed by design"
    return 0
  fi
  {
    if [ -n "$lst" ]; then
      echo "FAIL $step — scripts/gate-skips.txt has lines that are not <package> <test> <phrase> | <why>:"
      printf '%s\n' "$lst" | sed 's/^/    /'
    fi
    if [ -n "$bad" ]; then
      nbad="$(printf '%s\n' "$bad" | wc -l | tr -d ' ')"
      [ "$nbad" = 1 ] && echo "FAIL $step — 1 skipped test on the $side side that this tier is meant to run:" \
        || echo "FAIL $step — $nbad skipped tests on the $side side that this tier is meant to run:"
      printf '%s\n' "$bad" | head -40 | sed 's/^/    /'
      [ "$nbad" -gt 40 ] && echo "    ... and $((nbad - 40)) more ($rec)"
      case "$bad" in
        *"node not on PATH"*|*"node is not on PATH"*)
          hint=" (node: Node LTS on Windows; in WSL and on the Linux side, bash scripts/gate-linux-setup.sh installs the pinned node in ~/gate-tools)" ;;
      esac
      echo "  fix: give the $side side what each message names and run the gate again, or run the tier where it is${hint}."
      echo "  A skip that is by design gets a line in scripts/gate-skips.txt saying why no tier is meant to run it."
    fi
  } | tee "$red"
  return 1
}
