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
