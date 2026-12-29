package release

import (
	"fmt"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

func wait(node, kind string) protocol.ComplexOrderStep {
	return protocol.ComplexOrderStep{Action: protocol.ActionWait, Node: node, WaitKind: kind}
}
func pick(node string) protocol.ComplexOrderStep {
	return protocol.ComplexOrderStep{Action: protocol.ActionPickup, Node: node}
}
func drop(node string) protocol.ComplexOrderStep {
	return protocol.ComplexOrderStep{Action: protocol.ActionDropoff, Node: node}
}

// renderLifts prints a node → step map in a fixed node order.
func renderLifts(m map[string]int) string {
	out := []string{}
	for _, n := range []string{"PRESS", "B", "C", "STAGE", "IN", "OUT"} {
		if i, ok := m[n]; ok {
			out = append(out, fmt.Sprintf("%s@%d", n, i))
		}
	}
	return strings.Join(out, ",")
}

// renderFacts prints a leg's facts in a fixed order, its releases by
// ordinal last.
func renderFacts(f Facts) string {
	step := "-"
	if f.DepartingStep != nil {
		step = fmt.Sprint(*f.DepartingStep)
	}
	releases := []string{}
	for k, r := range f.Releases {
		releases = append(releases, fmt.Sprintf("%d:lifts=[%s] down=[%s]", k, renderLifts(r.Lifts), strings.Join(r.SetsDown, ",")))
	}
	return fmt.Sprintf("places=[%s] departs=[%s] touches=[%s] role=%s step=%s releases={%s}",
		strings.Join(f.Places, ","), renderLifts(f.Departs), strings.Join(f.Touches, ","), f.Role, step,
		strings.Join(releases, "; "))
}

// TestFactsFromSteps pins the facts for the shapes the step builders produce
// (engine/material_orders.go): the answers the release questions read. Places
// is protocol.PlacesBinAt by construction; Departs is "the segment after the
// first station wait lifts a bin at the node"; Touches is "every pickup and
// dropoff after the first station wait"; each release is its own segment,
// from its station wait to the next wait, with what it lifts and what it
// sets down and leaves.
func TestFactsFromSteps(t *testing.T) {
	t.Parallel()
	S := protocol.WaitKindStation
	for _, c := range []struct {
		name  string
		steps []protocol.ComplexOrderStep
		want  string
	}{
		{"two_robot A (supply)", []protocol.ComplexOrderStep{pick("STAGE"), wait("STAGE", S), drop("PRESS")},
			"places=[PRESS] departs=[] touches=[PRESS] role=placing step=- releases={0:lifts=[] down=[PRESS]}"},
		{"two_robot B (evac)", []protocol.ComplexOrderStep{wait("PRESS", S), pick("PRESS"), drop("OUT")},
			"places=[OUT] departs=[PRESS@1] touches=[PRESS,OUT] role=departing step=1 releases={0:lifts=[PRESS@1] down=[OUT]}"},
		{"press-index R1 unflipped", []protocol.ComplexOrderStep{wait("PRESS", S), pick("PRESS"), drop("OUT"), pick("IN"), drop("B")},
			"places=[OUT,B] departs=[PRESS@1,IN@3] touches=[PRESS,OUT,IN,B] role=departing step=1 releases={0:lifts=[PRESS@1,IN@3] down=[OUT,B]}"},
		{"press-index R2 flipped", []protocol.ComplexOrderStep{wait("B", S), pick("B"), drop("PRESS"), pick("IN"), drop("B")},
			"places=[PRESS,B] departs=[B@1,IN@3] touches=[B,PRESS,IN,B] role=placing step=- releases={0:lifts=[B@1,IN@3] down=[PRESS,B]}"},
		{"changeover R1 with a tooling wait", []protocol.ComplexOrderStep{wait("PRESS", S), pick("PRESS"), drop("OUT"), wait("STAGE", "tooling"), pick("IN"), drop("PRESS")},
			"places=[OUT,PRESS] departs=[PRESS@1] touches=[PRESS,OUT,IN,PRESS] role=departing step=1 releases={0:lifts=[PRESS@1] down=[OUT]}"},
		{"untagged wait is a station wait", []protocol.ComplexOrderStep{wait("PRESS", ""), pick("PRESS"), drop("OUT")},
			"places=[OUT] departs=[PRESS@1] touches=[PRESS,OUT] role=departing step=1 releases={0:lifts=[PRESS@1] down=[OUT]}"},
		{"a lane wait first, the station wait later", []protocol.ComplexOrderStep{pick("STAGE"), wait("LANE", protocol.WaitKindLane), drop("B"), wait("PRESS", S), pick("B"), drop("PRESS")},
			"places=[PRESS] departs=[B@4] touches=[B,PRESS] role=placing step=- releases={0:lifts=[B@4] down=[PRESS]}"},
		{"no station wait: nothing a release lets go", []protocol.ComplexOrderStep{pick("PRESS"), drop("OUT")},
			"places=[OUT] departs=[] touches=[] role=neither step=- releases={}"},
		{"set down and taken back", []protocol.ComplexOrderStep{wait("STAGE", S), drop("PRESS"), pick("PRESS"), drop("OUT")},
			"places=[OUT] departs=[PRESS@2] touches=[PRESS,PRESS,OUT] role=departing step=2 releases={0:lifts=[PRESS@2] down=[OUT]}"},
		// Two station waits: each release answers for its own segment.
		{"one robot held for the tooling (READY, then Tooling done)", []protocol.ComplexOrderStep{pick("IN"), drop("STAGE"), wait("PRESS", S), pick("PRESS"), drop("C"), pick("STAGE"), wait("STAGE", S), drop("PRESS"), pick("C"), drop("OUT")},
			"places=[PRESS,OUT] departs=[PRESS@3,STAGE@5] touches=[PRESS,C,STAGE,PRESS,C,OUT] role=departing step=3 releases={0:lifts=[PRESS@3,STAGE@5] down=[]; 1:lifts=[C@8] down=[PRESS,OUT]}"},
		{"two robots held: the supply waits at READY, then Tooling done", []protocol.ComplexOrderStep{pick("IN"), drop("STAGE"), wait("STAGE", S), pick("STAGE"), wait("STAGE", S), drop("PRESS")},
			"places=[PRESS] departs=[STAGE@3] touches=[STAGE,PRESS] role=placing step=- releases={0:lifts=[STAGE@3] down=[]; 1:lifts=[] down=[PRESS]}"},
		{"the carry-over: the line's cart out to staging before its one wait", []protocol.ComplexOrderStep{pick("PRESS"), drop("STAGE"), wait("STAGE", S), pick("STAGE"), drop("PRESS")},
			"places=[PRESS] departs=[STAGE@3] touches=[STAGE,PRESS] role=placing step=- releases={0:lifts=[STAGE@3] down=[PRESS]}"},
		{"the tool change: the line's cart lifted at START", []protocol.ComplexOrderStep{pick("PRESS"), drop("OUT"), pick("IN"), wait("STAGE", S), drop("PRESS")},
			"places=[OUT,PRESS] departs=[] touches=[PRESS] role=placing step=- releases={0:lifts=[] down=[PRESS]}"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := renderFacts(FactsFromSteps(c.steps, "PRESS")); got != c.want {
				t.Errorf("\n got  %s\n want %s", got, c.want)
			}
			// Places is protocol.PlacesBinAt for every node the steps name.
			f := FactsFromSteps(c.steps, "PRESS")
			for _, s := range c.steps {
				if f.PlacesBinAt(s.Node) != protocol.PlacesBinAt(c.steps, s.Node) {
					t.Errorf("Facts.PlacesBinAt(%s) disagrees with PlacesBinAt", s.Node)
				}
			}
		})
	}
}

// TestFactsRoundTrip: what creation stores is what the loader reads.
func TestFactsRoundTrip(t *testing.T) {
	t.Parallel()
	f := FactsFromSteps([]protocol.ComplexOrderStep{wait("PRESS", protocol.WaitKindStation), pick("PRESS"), drop("OUT")}, "PRESS")
	raw, err := f.Encode()
	testutil.MustNoErr(t, err, "")
	back, err := DecodeFacts(raw)
	testutil.MustNoErr(t, err, "")
	if renderFacts(back) != renderFacts(f) {
		t.Errorf("round trip changed the facts: %s -> %s", renderFacts(f), renderFacts(back))
	}
}

// TestFacts_ARowStoredBeforeReleasesAnswersOrdinalZero: a row stored before
// Releases answers ordinal 0 with its Departs and Places, the answer every
// release of it got then, and no other ordinal, and says so
// (StoredBeforeReleases) so the loader can take the rest from the steps.
func TestFacts_ARowStoredBeforeReleasesAnswersOrdinalZero(t *testing.T) {
	t.Parallel()
	old, err := DecodeFacts(`{"places":["PRESS","OUT"],"departs":{"PRESS":3,"STAGE":5},"touches":["PRESS"],` +
		`"role":"departing","departing_step":3,"purposes":["ready","tooling_done"]}`)
	testutil.MustNoErr(t, err, "")
	if !old.StoredBeforeReleases() {
		t.Error("a row with station waits and no releases is not read as stored before them")
	}
	for _, c := range []struct {
		ordinal     int
		node        string
		lifts, down bool
	}{{0, "PRESS", true, true}, {0, "OUT", false, true}, {1, "PRESS", false, false}, {1, "OUT", false, false}} {
		if got := old.LiftsAt(c.ordinal, c.node); got != c.lifts {
			t.Errorf("stored before: LiftsAt(%d, %s) = %t, want %t", c.ordinal, c.node, got, c.lifts)
		}
		if got := old.SetsDownAt(c.ordinal, c.node); got != c.down {
			t.Errorf("stored before: SetsDownAt(%d, %s) = %t, want %t", c.ordinal, c.node, got, c.down)
		}
	}
	S := protocol.WaitKindStation
	fresh := FactsFromSteps([]protocol.ComplexOrderStep{wait("PRESS", S), pick("PRESS"), drop("OUT")}, "PRESS")
	if fresh.StoredBeforeReleases() {
		t.Error("facts computed now are read as stored before releases")
	}
	if none := FactsFromSteps([]protocol.ComplexOrderStep{pick("PRESS"), drop("OUT")}, "PRESS"); none.StoredBeforeReleases() {
		t.Error("a leg with no station wait has no release to miss")
	}
}
