#!/usr/bin/env bash
# vuln-scan.sh — the known vulnerabilities Core and the Edge call, by
# govulncheck at the symbol level: one in a module that nothing calls is not a
# finding. .github/workflows/upkeep.yml runs it every week, since the answer
# changes when the database does and not when the code does; it is no guard of
# the gate, which must not turn red for a reason outside the diff.
#
#   bash scripts/vuln-scan.sh
#
# Exit 0 = nothing to do, 1 = something to do (it is named), 2 = the scan did
# not read what it should have, 3 = the vulnerability database did not answer,
# so nothing was scanned. The last two are neither clean nor a finding.
#
# govulncheck is installed here, built with go.work's Go: one built with an
# older Go fails to load the tree. Its JSON exits 0 with findings in it, so
# shared/scripts/goupkeep judges the report and also checks it had an input
# (the Go it was loaded with, a list of modules); govulncheck's own reading of
# the same report, exit 3 when something is called, must agree.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 2
GOVULNCHECK=v1.11.0
DB=https://vuln.go.dev
want="$(sed -n 's/^go[[:space:]]*//p' go.work | tr -d '\r')"
export GOTOOLCHAIN="go$want"
T="$(mktemp -d)" || exit 2
trap 'rm -rf "$T"' EXIT

unreachable() { ! curl -fsS --retry 2 --max-time 30 -o /dev/null "$DB/index/db.json" 2>/dev/null; }

GOBIN="$(cygpath -m "$T" 2>/dev/null || echo "$T")" go install "golang.org/x/vuln/cmd/govulncheck@$GOVULNCHECK" ||
  { echo "vuln-scan: govulncheck $GOVULNCHECK did not install"; exit 2; }

# GOOS=linux: what a plant runs, from any host.
scan() { # scan APP MODULE
  (cd "$2" && GOOS=linux "$T/govulncheck" -db "$DB" -format json -scan symbol "./cmd/$1") >"$T/$1.json" 2>"$T/$1.err"
  echo $? >"$T/$1.rc"
}
scan shingocore shingo-core & scan shingoedge shingo-edge & wait
for app in shingocore shingoedge; do
  [ "$(cat "$T/$app.rc")" = 0 ] && continue
  if unreachable; then echo "vuln-scan: $DB did not answer: nothing was scanned"; exit 3; fi
  echo "vuln-scan: govulncheck exited $(cat "$T/$app.rc") on $app:"; cat "$T/$app.err"; exit 2
done

J="$(cygpath -m "$T" 2>/dev/null || echo "$T")"
(cd shared && go run ./scripts/goupkeep scan -go "$want" -ack ../scripts/vuln-acknowledged.txt \
  "shingocore=$J/shingocore.json" "shingoedge=$J/shingoedge.json") >"$T/verdict" 2>&1
rc=$?
for app in shingocore shingoedge; do
  "$T/govulncheck" -mode convert <"$T/$app.json" >"$T/$app.txt" 2>&1
  called=$?
  [ "$called" = 3 ] && cat "$T/$app.txt"
  if grep -q "^$app: 0 called" "$T/verdict"; then agree=0; else agree=3; fi
  if [ "$rc" -le 1 ] && [ "$called" != "$agree" ]; then
    echo "vuln-scan: govulncheck exits $called on $app's report and goupkeep read it otherwise:"; rc=2
  fi
done
cat "$T/verdict"
# go run exits 1 whatever its program exited, and says what that was.
grep -q '^exit status 2$' "$T/verdict" && rc=2
exit "$rc"
