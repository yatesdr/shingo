#!/usr/bin/env bash
# tier: dev
# inputs: protocol/peer_floor.go shared/scripts/release scripts/check-release-floor.sh
# check-release-floor.sh — the release a cut would make now does not step
# over a peer floor (protocol/peer_floor.go) that no release has carried yet.
#
# WHY. FloorCore and FloorEdge name the oldest peer release a build supports,
# and Core's /edges page and Core Health judge every Edge against FloorEdge. A
# floor raised ahead of the cut that carries it must name the version that cut
# makes: above it, the floor names a release that never exists; below it, the
# build's own peer reads below its floor. So while no v* tag carries the
# commit that set a floor, and no v* tag reached the floor when it was set,
# the version a cut would make (the -plan line's) must be the floor itself: a
# release another line cut since, at the floor's number but without its
# change, does not stand in for it. A floor a tag reached when it was set, or
# one a release has carried, holds whatever is cut. With nothing
# under `## Unreleased`, or no v* tag (a shallow clone has none), it judges
# nothing and says so. The rule and its pins live in shared/scripts/release
# (CheckFloors). CI runs it through guards.yml, which auto-release.yml's cut
# job needs on main, so a cut that steps over a floor is never made.
#
# Exit 0 = clean or not judged, exit 1 = a floor the cut steps over, exit 2 =
# the tree could not be read.

set -uo pipefail

cd "$(dirname "$0")/../shared"

exec go run ./scripts/release -root .. -check-floor
