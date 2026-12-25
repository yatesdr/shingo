package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/fitvectors"
	"shingoedge/domain"
	"shingoedge/engine/changeover"
)

// TestTakes_EveryPickupAStationWritesSaysWhichBinItIsFor: over every plan the
// builders make of the fit's table, a drop's legs and an out-and-back whose claim
// names no source, the word on each lift (ComplexOrderStep.Takes) is the one its
// own plan gives (takesByThePlan), but for the exceptions named here.
func TestTakes_EveryPickupAStationWritesSaysWhichBinItIsFor(t *testing.T) {
	t.Parallel()
	const (
		comesBack   = "a tool change's out-and-back: the line's old bin comes back on the line"
		onDeckEmpty = "a produce Sequential pair's parked side: the line's old bin is an empty"
	)
	asked, excepted := map[protocol.Takes]int{}, map[string]int{}
	check := func(name string, steps []protocol.ComplexOrderStep) {
		for i, s := range steps {
			if s.Action != protocol.ActionPickup {
				if s.Takes != "" {
					t.Errorf("%s: step %d, a %s, says which bin it takes: %q", name, i, s.Action, s.Takes)
				}
				continue
			}
			asked[s.Takes]++
			read := takesByThePlan(steps, i)
			switch {
			case s.Takes == protocol.TakesOld && read == protocol.TakesNew && s.Node == "LINE" && steps[i+1].Node == "OUT-STG":
				excepted[comesBack]++
			case s.Takes != read:
				t.Errorf("%s: the lift at %s, step %d, takes %q; by its plan it takes %q", name, s.Node, i, s.Takes, read)
			case s.Takes == protocol.TakesOld && s.Empty:
				excepted[onDeckEmpty]++
				if !strings.Contains(name, "sequential parked side, produce") {
					t.Errorf("%s: the lift at %s, step %d, takes the old bin and asks for an empty", name, s.Node, i)
				}
			}
		}
	}
	legs := func(c fitvectors.Case) {
		for _, l := range c.Sent {
			var steps []protocol.ComplexOrderStep
			testutil.MustNoErr(t, json.Unmarshal(l.Steps, &steps), c.Name)
			check(c.Name, steps)
		}
	}
	for _, c := range toolCases(t) {
		legs(c)
	}
	cases, err := fitvectors.Cases()
	testutil.MustNoErr(t, err, "the table")
	shapes := fitShapes()
	for _, c := range cases {
		if i := slices.IndexFunc(shapes, func(s fitShape) bool { return s.name == c.Shape }); c.Tool == nil && i >= 0 {
			c.Sent = fitSent(t, shapes[i], c)
			legs(c)
		}
	}
	claim := fitClaim(shapes[0], protocol.ClaimRoleConsume, "PART", false)
	check("a drop", BuildReleaseSteps(claim))
	check("a drop that waits", BuildStagedReleaseSteps(claim))
	claim.InboundSource, claim.ChangeoverCarryoverDisposition = "", domain.CarryoverOutboundStaging
	a := changeover.NodeAction{CoreNodeName: "LINE"}
	setCarryoverRoundTrip(&a, "OUT-STG", claim, claim)
	check("out and back, no source", a.SupplyOrder.Complex.Steps)

	for _, w := range []protocol.Takes{protocol.TakesOld, protocol.TakesNew, protocol.TakesOwn, protocol.TakesClear} {
		if asked[w] == 0 {
			t.Errorf("no lift takes %q: the word is not asked", w)
		}
	}
	for _, why := range []string{comesBack, onDeckEmpty} {
		if excepted[why] == 0 {
			t.Errorf("no plan needs the exception %q: take it out", why)
		}
	}
}

// takesByThePlan is which bin lift i of steps takes, by where it is lifted and
// where it ends on the table's nodes. IN is a market: a bin set down there is gone
// among others, and the next one lifted there is another.
func takesByThePlan(steps []protocol.ComplexOrderStep, i int) protocol.Takes {
	onLine := func(node string) bool {
		return slices.Contains([]string{"LINE", "B", "FRONT", "BACK", "PAIR"}, node)
	}
	next := func(from int, action, node string) int {
		for j := from; j < len(steps); j++ {
			if steps[j].Action == action && (node == "" || steps[j].Node == node) {
				return j
			}
		}
		return len(steps)
	}
	node := steps[i].Node
	if node != "IN" && next(0, protocol.ActionDropoff, node) < i {
		return protocol.TakesOwn
	}
	ends := ""
	for at := i; at < len(steps); {
		set := next(at, protocol.ActionDropoff, "")
		if set == len(steps) {
			break
		}
		if ends = steps[set].Node; ends == "IN" {
			break
		}
		at = next(set, protocol.ActionPickup, ends)
	}
	switch {
	case onLine(ends):
		return protocol.TakesNew
	case onLine(node):
		return protocol.TakesOld
	}
	return protocol.TakesClear
}

// TestTakes_NoPickupIsWrittenWithoutItsWord: each line of the station's code that
// writes a pickup step names its word, so a builder the table does not know of
// names one too. Listed: the steps written to ask a question, which no order
// carries.
func TestTakes_NoPickupIsWrittenWithoutItsWord(t *testing.T) {
	t.Parallel()
	asksOnly := map[string]bool{"engine/flow_setup_check.go": true, "engine/swap_leg_role.go": true}
	writes := regexp.MustCompile(`Action: *(protocol\.ActionPickup|"pickup")|buildStep\((protocol\.ActionPickup|"pickup")`)
	root, written := edgeRoot(t), 0
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		lines := strings.Split(string(data), "\n")
		for i, line := range lines {
			if !writes.MatchString(line) || asksOnly[filepath.ToSlash(rel)] {
				continue
			}
			written++
			if !strings.Contains(line, "Takes: ") && !strings.Contains(lines[i+1], ".Takes = ") {
				t.Errorf("%s:%d writes a pickup that does not say which bin it takes: name one on it (protocol.TakesOld, TakesNew, "+
					"TakesOwn, TakesClear)", filepath.ToSlash(rel), i+1)
			}
		}
		return nil
	})
	testutil.MustNoErr(t, err, "walk")
	if written == 0 {
		t.Fatal("no line writes a pickup: the scan reads nothing")
	}
}
