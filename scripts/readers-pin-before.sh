#!/usr/bin/env bash
# bash scripts/readers-pin-before.sh — the readers pin's release before (shared/readerspin/before/):
# the tree before the flip, which counted from the old stream, plays this tree's script.json, and
# its goldens and each half's database where the log begins are written to shared/readerspin/before/.
# This tree's halves start from those databases (readerspin.BeforeDir), so before and after are one
# script on the two streams; TestReadersPin_BeforeAndAfter holds every value they record to the
# named-difference table.
#
# It makes a scratch worktree at BEFORE_TREE, applies shared/readerspin/before/port.diff there
# (the rig's claims at boot, the placement-stamp check, no RELEASE naming a log row before the
# upgrade, the upgrade as deployed: drained, stopped, migrated, started; and the two dump hooks),
# copies the script in, and runs both halves twice with -update-readers-pin: the second run must
# write the same bytes as the first (workspace principle 9), or nothing is copied. Then it removes
# the worktree. The Core half needs Docker. Run it after any change to script.json, then
# regenerate this tree's halves: the Edge's, then the Core's, repeated until neither edge-out.json
# nor core-out.json moves (the PIN list in shared/readerspin/readerspin.go).
set -euo pipefail

BEFORE_TREE=fbdab2f3a

repo=$(git rev-parse --show-toplevel)
out="$repo/shared/readerspin/before"
sum=$(sha256sum "$repo/shared/readerspin/script.json" | cut -d' ' -f1)
scratch=$(mktemp -d)
wt="$scratch/tree"

cleanup() {
	# The worktree is this script's own, dirty with the port: --force is for it alone.
	git -C "$repo" worktree remove --force "$wt" 2>/dev/null || true
	rm -rf "${scratch:?}"
}
trap cleanup EXIT

git -C "$repo" worktree add --quiet --detach "$wt" "$BEFORE_TREE"
git -C "$wt" apply "$out/port.diff"
cp "$repo/shared/readerspin/script.json" "$wt/shared/readerspin/script.json"

render() {
	local dir="$scratch/run$1"
	mkdir -p "$dir"
	(cd "$wt/shingo-edge" && READERS_PIN_EDGE_DUMP="$dir/edge-at-upgrade.sql" READERS_PIN_BEFORE_TREE=$BEFORE_TREE \
		READERS_PIN_SCRIPT_SUM=$sum go test ./engine/ -run 'TestReadersPin_TheEdgesReaders$' -count=1 -update-readers-pin)
	(cd "$wt/integration" && READERS_PIN_CORE_DUMP="$dir/core-at-upgrade.sql" READERS_PIN_BEFORE_TREE=$BEFORE_TREE \
		READERS_PIN_SCRIPT_SUM=$sum go test -tags docker ./scenarios/ -run 'TestReadersPin_TheCoresReaders$' -count=1 \
		-update-readers-pin)
	for f in edge.golden core.golden; do
		{
			printf '#! release before: %s\n#! script sha256 %s\n#! made by: bash scripts/readers-pin-before.sh\n' \
				"$BEFORE_TREE" "$sum"
			cat "$wt/shared/readerspin/$f"
		} >"$dir/$f"
	done
}

render 1
render 2
for f in edge.golden core.golden edge-at-upgrade.sql core-at-upgrade.sql; do
	if ! cmp -s "$scratch/run1/$f" "$scratch/run2/$f"; then
		echo "readers-pin-before: $f differs between two renders of the release before: it is not deterministic," \
			"and nothing was copied. The first difference:" >&2
		cmp "$scratch/run1/$f" "$scratch/run2/$f" >&2 || true
		exit 1
	fi
done
for f in edge.golden core.golden edge-at-upgrade.sql core-at-upgrade.sql; do
	cp "$scratch/run1/$f" "$out/$f"
done
echo "readers-pin-before: two renders of $BEFORE_TREE on script sha256 $sum agree; written to shared/readerspin/before/"
