package main

import (
	"fmt"
	"io"
	"regexp"
	"strings"

	"shingo/protocol"
)

// Floor is a peer floor by the name of its constant in protocol/peer_floor.go,
// with what the release tags said when its value was set (whenSet).
type Floor struct {
	Name, Version string
	// SetAmong are the v* tags merged into the commit that set Version: the
	// releases this line had when the floor was raised. Nil when no commit
	// set it (an edit not yet committed, a fixture): the tags merged into HEAD.
	SetAmong []Version
	// Shipped is that a v* tag carries the commit that set Version.
	Shipped bool
}

// PeerFloors are protocol's peer floors as this tool was built: run from the
// repo (go run, as scripts/check-release-floor.sh does), the tree's own.
var PeerFloors = []Floor{{Name: "FloorCore", Version: protocol.FloorCore}, {Name: "FloorEdge", Version: protocol.FloorEdge}}

// CheckFloors holds the version a cut makes to each floor: a floor set while
// no release reached it names the release that carries it, so until a release
// carries it the cut must be the floor itself, the first release at or above
// a floor is the floor, and a floor never names a release that does not carry
// it. A floor a release reached when it was set (SetAmong), or one a release
// has carried (Shipped), holds whatever is cut. A release another line cut
// since, merged into tags, does not stand in for the one that carries the
// floor: it reaches the number without the change the floor was raised for.
// Each finding names the constant to change.
// PIN: TestCheckFloors_TheFirstReleaseAtOrAboveAFloorIsTheFloor
// PIN: TestCheckReleaseFloor_AFloorSetAheadOfItsCutNamesTheCutThatCarriesIt
func CheckFloors(cut Version, tags []Version, floors []Floor) []string {
	var problems []string
	for _, f := range floors {
		fv, ok := ParseVersion(f.Version)
		if !ok {
			problems = append(problems, fmt.Sprintf("%s %q in protocol/peer_floor.go is not vMAJOR.MINOR.PATCH", f.Name, f.Version))
			continue
		}
		among := f.SetAmong
		if among == nil {
			among = tags
		}
		if f.Shipped || reached(fv, among) || cut == fv {
			continue
		}
		if reached(fv, tags) {
			problems = append(problems, fmt.Sprintf("this cut is %s, and %s %s was set while no release reached it, so it names the release that carries it; "+
				"%s was cut since on another line, without it. Set %s in protocol/peer_floor.go to %s",
				cut, f.Name, fv, fv, f.Name, cut))
			continue
		}
		if fv.Less(cut) {
			problems = append(problems, fmt.Sprintf("this cut is %s, above %s %s, which no release reaches: %s would never exist. Set %s in protocol/peer_floor.go to %s",
				cut, f.Name, fv, fv, f.Name, cut))
			continue
		}
		problems = append(problems, fmt.Sprintf("this cut is %s, below %s %s, which no release reaches: the build's own peer would read below its floor. Set %s in protocol/peer_floor.go to %s, or cut %s",
			cut, f.Name, fv, f.Name, cut, fv))
	}
	return problems
}

// reached reports whether a tag is at or above v.
func reached(v Version, tags []Version) bool {
	for _, t := range tags {
		if !t.Less(v) {
			return true
		}
	}
	return false
}

// FloorResult is what the release floor check found for the cut a release
// would make now (Plan.Version).
type FloorResult struct {
	Cut      Version
	Skipped  string // why nothing was judged; "" when the floors were
	Problems []string
}

// CheckReleaseFloor runs CheckFloors on the version a cut from the tree at dir
// would make (PlanRelease) against the v* tags merged into HEAD. With nothing
// to release, or no v* tag (a shallow clone has none), it judges nothing and
// says so. The error is for a tree that cannot be read.
func CheckReleaseFloor(dir string, floors []Floor) (*FloorResult, error) {
	root, err := TopLevel(dir)
	if err != nil {
		return nil, err
	}
	p, err := PlanRelease(root)
	if err != nil {
		return nil, err
	}
	r := &FloorResult{Cut: p.Version}
	tags, err := releaseTags(root)
	if err != nil {
		return nil, err
	}
	switch {
	case !p.Content:
		r.Skipped = "`## Unreleased` is empty: nothing to cut"
	case len(tags) == 0:
		r.Skipped = "no v* tag (a shallow clone has none; check out with fetch-depth: 0)"
	default:
		set := make([]Floor, len(floors))
		for i, f := range floors {
			if set[i], err = whenSet(root, f); err != nil {
				return nil, err
			}
		}
		r.Problems = CheckFloors(p.Version, tags, set)
	}
	return r, nil
}

// peerFloorPath is the file that declares the floors.
const peerFloorPath = "protocol/peer_floor.go"

// whenSet is f with the release tags of the commit that set its value: the
// newest commit whose change to the constant's line left f.Version there,
// found on the line HEAD follows. SetAmong are the v* tags merged into that
// commit; Shipped is that a v* tag contains it. A value HEAD's file does not
// hold (an edit not yet committed) or no commit set comes back as it is, read
// against HEAD's tags.
func whenSet(root string, f Floor) (Floor, error) {
	line := regexp.MustCompile(`\b` + f.Name + `\s*=\s*"([^"]*)"`)
	valueAt := func(rev string) string {
		out, err := git(root, "show", rev+":"+peerFloorPath)
		if err != nil {
			return ""
		}
		if m := line.FindSubmatch(out); m != nil {
			return string(m[1])
		}
		return ""
	}
	if valueAt("HEAD") != f.Version {
		return f, nil
	}
	log, err := git(root, "log", "--format=%H", "-G", `\b`+f.Name+`\s*=`, "HEAD", "--", peerFloorPath)
	if err != nil {
		return f, err
	}
	for _, sha := range strings.Fields(string(log)) {
		if valueAt(sha) != f.Version || valueAt(sha+"^") == f.Version {
			continue
		}
		if f.SetAmong, err = tagsOf(root, "--merged", sha); err != nil {
			return f, err
		}
		if f.SetAmong == nil {
			f.SetAmong = []Version{}
		}
		carriers, err := tagsOf(root, "--contains", sha)
		f.Shipped = len(carriers) > 0
		return f, err
	}
	return f, nil
}

// tagsOf are the vMAJOR.MINOR.PATCH tags `git tag <how> <rev>` lists
// (--merged: in its history; --contains: holding it), in git's order; a
// v-name that does not parse is skipped.
func tagsOf(root, how, rev string) ([]Version, error) {
	out, err := git(root, "tag", how, rev, "--list", "v*")
	if err != nil {
		return nil, err
	}
	var tags []Version
	for _, name := range strings.Fields(string(out)) {
		if v, ok := ParseVersion(name); ok {
			tags = append(tags, v)
		}
	}
	return tags, nil
}

// Print writes the guard's lines and reports whether the check passed.
func (r *FloorResult) Print(w io.Writer, floors []Floor) bool {
	switch {
	case len(r.Problems) > 0:
		for _, p := range r.Problems {
			fmt.Fprintf(w, "FAIL release-floor  %s\n", p)
		}
		fmt.Fprintln(w, "     (the rule is CheckFloors in shared/scripts/release)")
		return false
	case r.Skipped != "":
		fmt.Fprintf(w, "ok   release-floor (not judged: %s)\n", r.Skipped)
	default:
		var named []string
		for _, f := range floors {
			named = append(named, f.Name+" "+f.Version)
		}
		fmt.Fprintf(w, "ok   release-floor (cut %s; %s)\n", r.Cut, strings.Join(named, ", "))
	}
	return true
}
