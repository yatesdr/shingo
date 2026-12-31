#!/usr/bin/env bash
# golangci-run.sh — golangci_run, `golangci-lint` with a bounded retry on its
# lock handoff, and golangci_built_for, whether the one on PATH can read the
# tree's Go. Sourced by scripts/gate.sh (step_lint) and
# scripts/check-test-error-discard-ratchet.sh; pinned by
# scripts/check-golangci-run.sh.
#
# --allow-serial-runners makes golangci-lint WAIT for its machine-global lock
# instead of failing, and three runs started at one instant all pass with it
# (gate.sh step_lint's measurement). A handoff can still fail: the laptop
# probe's second cert run (REPORT-laptop-probe, 2026-11-21) had its scripts step
# exit 3, "parallel golangci-lint is running", with the flag on. The serial
# wait has no timeout (golangci-lint's pkg/commands/run.go, acquireFileLock), so
# the message means TryLock errored; the probe's reading of why, not re-verified
# here: on Windows gofrs/flock reopens the lock file on every try and
# golangci-lint deletes it on release. The gate makes the contention itself:
# `full` runs lint and the push-tier ratchet side by side.
#
# golangci_run ERRFILE ARGS...
#   Runs `golangci-lint ARGS...` (GOLANGCI_LINT overrides the binary), with its
#   stderr in ERRFILE. Only exit 3 WITH that message is retried, at most
#   GOLANGCI_RETRIES runs in all (default 10), GOLANGCI_RETRY_SLEEP seconds
#   apart (default 2): any other exit is the verdict, and a genuine exit 3 still
#   fails after the bound. When it retried, a line saying how many runs it took
#   is appended to ERRFILE, so a retry is never silent. Returns the last exit.
golangci_run() {
  local err=$1 runs=1 rc
  shift
  while :; do
    rc=0
    "${GOLANGCI_LINT:-golangci-lint}" "$@" 2>"$err" || rc=$?
    if [ "$rc" -eq 3 ] && [ "$runs" -lt "${GOLANGCI_RETRIES:-10}" ] &&
        grep -q "parallel golangci-lint is running" "$err"; then
      runs=$((runs + 1))
      sleep "${GOLANGCI_RETRY_SLEEP:-2}"
      continue
    fi
    break
  done
  if [ "$runs" -gt 1 ]; then
    echo "golangci-lint: its lock handoff failed; took $runs runs (exit $rc)" >>"$err"
  fi
  return "$rc"
}

# golangci_built_for GO
#   Passes when the golangci-lint on PATH was built with GO's minor version or a
#   newer one. An older one cannot type-check the tree: it stops with "the Go
#   language version ... is lower than the targeted", or, where only the host's
#   go moved on, reports every package as a typechecking error. Minor, not
#   patch: the release binary lags a Go patch (v2.16.0's is go1.27.4). When it
#   refuses it prints the install command.
golangci_built_for() {
  local want=$1 built pin
  built="$("${GOLANGCI_LINT:-golangci-lint}" version 2>/dev/null | sed -n 's/.* built with \(go[0-9][0-9.]*\).*/\1/p' | head -1)"
  [ -n "$built" ] && awk -v a="${built#go}" -v b="${want#go}" 'BEGIN {
    split(a, x, "."); split(b, y, ".")
    exit !(x[1] + 0 > y[1] + 0 || (x[1] + 0 == y[1] + 0 && x[2] + 0 >= y[2] + 0)) }' && return 0
  pin="$(tr -d ' \r\n' <"$(dirname "${BASH_SOURCE[0]}")/../.golangci-lint-version")"
  echo "  this golangci-lint is built with ${built:-(it did not say which Go)}, the tree is on $want:"
  echo "  GOTOOLCHAIN=$want go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v${pin#v}"
  return 1
}
