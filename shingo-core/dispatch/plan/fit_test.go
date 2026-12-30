package plan

import (
	"cmp"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/shared/fitvectors"
)

// fitWords is a leg in words: each step's verb and node, a fetch with what it
// brings, a wait with its purpose. A pickup's part is its own or the order's.
func fitWords(steps []Step, orderPart string) string {
	var out []string
	for _, s := range steps {
		switch s.Action {
		case protocol.ActionPickup:
			what := s.PayloadCode
			switch {
			case s.Takes == protocol.TakesClear:
				what = "its bin"
			case what == "":
				what = orderPart
			}
			if s.Empty {
				what = "empty for " + what
			}
			out = append(out, fmt.Sprintf("lift %s (%s)", s.Node, what))
		case protocol.ActionDropoff:
			out = append(out, "set "+s.Node)
		default:
			out = append(out, fmt.Sprintf("wait %s (%s)", s.Node, s.Purpose))
		}
	}
	return strings.Join(out, ", ")
}

func lift(takes protocol.Takes, node string) Step {
	return Step{Action: protocol.ActionPickup, Takes: takes, Node: node}
}

func fitSteps(t *testing.T, l fitvectors.Leg) []Step {
	t.Helper()
	var steps []Step
	if err := json.Unmarshal(l.Steps, &steps); err != nil {
		t.Fatalf("decode a leg: %v", err)
	}
	return steps
}

// changeoverOnBare is a changeover's plan where the line holds no bin: READY is
// never left out, and the bin comes the swap's way. %s is what the fetch
// brings; the first form fetches from the source, the second takes the spare.
var changeoverOnBare = map[string][2]string{
	"single_robot": {"lift IN (%s), set AT, wait LINE (ready), lift AT (PART), set LINE",
		"wait LINE (ready), lift SPOT (%s), set LINE"},
	"single_robot/no staging": {"wait LINE (ready), lift IN (%s), set LINE"},
	"two_robot": {"lift IN (%s), set AT, wait AT (ready), lift AT (), set LINE",
		"wait SPOT (ready), lift SPOT (%s), set LINE"},
	"two_robot/no staging": {"wait IN (ready), lift IN (%s), set LINE"},
	"sequential":           {"wait LINE (ready), lift IN (%s), set LINE", "wait LINE (ready), lift SPOT (%s), set LINE"},
	"index/one position":   {"wait LINE (ready), lift IN (%s), set LINE"},
	"index/robot 1 refills": {"wait B (ready), lift B (BACK), set LINE | wait LINE (ready), lift IN (%s), set B",
		"wait B (ready), lift B (BACK), set LINE | wait LINE (ready), lift SPOT (%s), set B"},
	"index/robot 2 refills": {"wait B (ready), lift B (BACK), set LINE, lift IN (%s), set B",
		"wait B (ready), lift B (BACK), set LINE, lift SPOT (%s), set B"},
	"index/robot 3 refills": {"wait B (ready), lift B (BACK), set LINE", "wait B (ready), lift B (BACK), set LINE"},
}

// indexOnBare is an index swap where the front holds no bin: the back moves to
// the front and the back is refilled. Both robots keep their waits only while
// one refills the node the other lifts from.
var indexOnBare = map[string][2]string{
	"index/robot 1 refills": {"wait LINE (swap), lift IN (%s), set B | wait B (swap), lift B (BACK), set LINE",
		"wait LINE (swap), lift SPOT (%s), set B | wait B (swap), lift B (BACK), set LINE"},
	"index/robot 2 refills": {"lift B (BACK), set LINE, lift IN (%s), set B", "lift B (BACK), set LINE, lift SPOT (%s), set B"},
	"index/robot 3 refills": {"lift B (BACK), set LINE", "lift B (BACK), set LINE"},
}

// toolWant is the plan a tool change wants on its floor: the old bin out, a bin
// that stands where the new one is held taken home, and the new one brought there
// for Tooling done. A bin carried over goes out and comes back; with none on the
// line a new one is fetched after Tooling done, and the spot is not held at.
func toolWant(c fitvectors.Case) string {
	brings, old, to, outAndBack := "NEXT", "PART", "OUT", c.Tool.Kind == "same part, out and back"
	if strings.HasPrefix(c.Tool.Kind, "same part") {
		brings = "PART"
	}
	if c.Role == string(protocol.ClaimRoleProduce) {
		brings = "empty for " + brings
	}
	if c.Shape == "sequential parked side" && c.Role == string(protocol.ClaimRoleProduce) {
		old = "empty for " // the side that waits holds an empty, and its order names no part
	}
	if c.Tool.Markets == "one" {
		to = "IN"
	}
	var steps []string
	if c.Tool.Kind == "new position" && strings.HasPrefix(c.Shape, "index") {
		steps, old = []string{"wait LINE (ready)"}, "NEXT"
	}
	if c.Floor.Line == "full" {
		if outAndBack {
			return "lift LINE (PART), set OUT-STG, wait OUT-STG (tooling_done), lift OUT-STG (" + brings + "), set LINE"
		}
		steps = append(steps, "lift LINE ("+old+")", "set "+to)
	}
	from, holdAt := "IN", map[string]string{"staging": "IN-STG", "spot": "SPOT", "source": "IN"}[c.Tool.Held]
	switch c.Floor.Spot {
	case "coming":
		return "waits for SPOT"
	case "right":
		from = "SPOT"
	case "leaving", "wrong":
		if !outAndBack {
			steps = append(steps, "lift SPOT (its bin)", "set its home")
		}
	}
	if outAndBack {
		holdAt = from
	}
	fetch, hold := "lift "+from+" ("+brings+")", "wait "+holdAt+" (tooling_done)"
	switch {
	case c.Tool.Held == "": // the position is dropped: nothing comes
		return strings.Join(steps, ", ")
	case holdAt == from && from != "SPOT" || outAndBack: // the robot waits under the bin
		fetch, hold = hold, fetch
	}
	return strings.Join(append(steps, fetch, hold, "set LINE"), ", ")
}

// inTheWay is what stands on a case's kept spot that a tool change is to be rid
// of: a bin that is not the one its fetch takes there.
func inTheWay(c fitvectors.Case) map[string]InTheWay {
	if c.Tool == nil || (c.Floor.Spot != "leaving" && c.Floor.Spot != "wrong") {
		return nil
	}
	return map[string]InTheWay{"SPOT": {Bin: 5, Home: "its home"}}
}

// fitWant is the plan a case wants, and why where it is not the Edge's own.
func fitWant(t *testing.T, c fitvectors.Case) (want, why string) {
	t.Helper()
	if c.Tool != nil {
		return toolWant(c), "a tool change's own plan"
	}
	bringsPart := map[string]string{"steady": "PART", "changeover": "NEXT"}[c.Moment]
	brings, backThen := bringsPart, "PART"
	if c.Role == string(protocol.ClaimRoleProduce) {
		brings, backThen = "empty for "+bringsPart, "empty for PART"
	}
	written := func(forms [2]string) string {
		w, at := forms[0], "IN-STG"
		if c.Floor.Spot != "none" {
			at = "SPOT"
		}
		if c.Floor.Spot == "right" {
			w = forms[1]
		}
		w = strings.NewReplacer("%s", brings, "BACK", brings, "AT", at).Replace(w)
		return w
	}
	index := strings.HasPrefix(c.Shape, "index/robot")
	switch {
	case c.Floor.Spot == "coming" && strings.Contains(string(c.Sent[0].Steps)+string(c.Sent[len(c.Sent)-1].Steps), "spare_node"):
		return "waits for SPOT", "a bin really on its way to the spot is waited for, by every swap type"
	case c.Floor.Line == "empty" && c.Moment == "changeover":
		return written(changeoverOnBare[c.Shape]), "a changeover keeps READY on an empty line, and may take the kept spare"
	case c.Floor.Line == "empty" && index:
		return written(indexOnBare[c.Shape]), "an empty front is filled from the back, and the back refilled"
	case c.Floor.Line == "empty" && c.Shape == "sequential":
		return "", "the first order has nothing to take away; the Edge makes the second when Core skips it"
	}
	var legs []string
	for _, l := range c.Edge {
		if l.Plain && c.Floor.Line == "full" {
			why = "Core's bin reserve answers for an index back that is not ready, not an order of the Edge's"
			continue
		}
		legs = append(legs, fitWords(fitSteps(t, l), l.Payload))
	}
	want = strings.Join(legs, " | ")
	if index && c.Moment == "changeover" {
		want = strings.Replace(want, "lift B ("+backThen+")", "lift B ("+brings+")", 1)
		why = "an index press's lift at the back asks for the bin the line is to run on"
	}
	return want, why
}

// TestFit_IsTheEdgesPlanOrADifferenceWrittenDown: over every swap type, role
// and moment on every floor, the whole swap fitted to the floor is the plan the
// Edge made with a perfect copy of Core's bins, but for the differences fitWant
// writes out. A tool change is judged by the plan its floor wants (toolWant).
func TestFit_IsTheEdgesPlanOrADifferenceWrittenDown(t *testing.T) {
	t.Parallel()
	cases, err := fitvectors.Cases()
	if err != nil || len(cases) == 0 {
		t.Fatalf("%d cases, %v: regenerate them from shingo-edge (TestFitVectors_SentIsTheEdgesPlan)", len(cases), err)
	}
	reasons := map[string]int{}
	for _, c := range cases {
		f := Floor{Line: "LINE", LineBare: c.Floor.Line == "empty", Spares: map[string]Spare{}, InTheWay: inTheWay(c)}
		switch c.Floor.Spot {
		case "right":
			f.Spares["SPOT"] = SpareStands
		case "coming":
			f.Spares["SPOT"] = SpareComes
		}
		plans := make([][]Step, 2)
		for i, l := range c.Sent {
			plans[i] = fitSteps(t, l)
		}
		before := fmt.Sprint(plans)
		var legs []string
		waits := ""
		for i, l := range c.Sent {
			f.Part = l.Payload
			got, at := Fit(plans[i], &Partner{Steps: plans[1-i]}, f)
			if at != "" {
				waits = "waits for " + at
			}
			if slices.ContainsFunc(got, func(s Step) bool { return s.Action == protocol.ActionPickup }) {
				legs = append(legs, fitWords(got, l.Payload))
			}
		}
		got := strings.Join(legs, " | ")
		if waits != "" {
			got = waits
		}
		want, why := fitWant(t, c)
		if got != want {
			t.Errorf("%s:\n got  %s\n want %s", c.Name, got, want)
		}
		if fmt.Sprint(plans) != before {
			t.Errorf("%s: the fit changed the plan as sent", c.Name)
		}
		reasons[why]++
	}
	for why, n := range reasons {
		t.Logf("%3d %s", n, map[bool]string{true: "the Edge's own plan", false: why}[why == ""])
	}
}

// TestFit_AnOlderEdgesPlan: an Edge that names no kept spot plans from its own
// copy of Core's bins, so what it sends for a floor is already that floor's
// plan, and Core changes none of it. It says of no lift which bin it is for: Core
// fills the words in.
func TestFit_AnOlderEdgesPlan(t *testing.T) {
	t.Parallel()
	cases, err := fitvectors.Cases()
	if err != nil || len(cases) == 0 {
		t.Fatalf("%d cases, %v", len(cases), err)
	}
	for _, c := range cases {
		var legs []fitvectors.Leg
		for _, l := range c.Edge {
			if !l.Plain {
				legs = append(legs, l)
			}
		}
		for i, l := range legs {
			var partner *Partner
			if len(legs) == 2 {
				partner = &Partner{Steps: fitSteps(t, legs[1-i])}
			}
			sent := fitSteps(t, l)
			got, at := Fit(sent, partner, Floor{Line: "LINE", LineBare: c.Floor.Line == "empty", Part: l.Payload})
			for j := range got {
				if lifts := got[j].Action == protocol.ActionPickup; lifts != (got[j].Takes != "") {
					t.Errorf("%s leg %d: step %d is left with the word %q", c.Name, i, j, got[j].Takes)
				}
				got[j].Takes = ""
			}
			if at != "" || !reflect.DeepEqual(got, sent) {
				t.Errorf("%s leg %d: waits %q\n sent %s\n got  %s", c.Name, i, at, fitWords(sent, l.Payload), fitWords(got, l.Payload))
			}
		}
	}
}

// TestFit_AMissingWordIsFilledIn: a plan from before the word is read as it was:
// what its lift at the line takes is the old bin, what it lifts again where it
// set a bin down is its own, and any other is a new one. A lift that says which
// bin it is for keeps its word.
func TestFit_AMissingWordIsFilledIn(t *testing.T) {
	t.Parallel()
	pick := func(node string) Step { return lift("", node) }
	set := func(node string) Step { return Step{Action: protocol.ActionDropoff, Node: node} }
	wait := func(node string) Step { return Step{Action: protocol.ActionWait, Node: node} }
	fetchNamed := func(node, part string) Step {
		return Step{Action: protocol.ActionPickup, Node: node, PayloadCode: part}
	}
	for _, c := range []struct {
		name, want string
		steps      []Step
	}{
		{"one robot parks the old bin and brings the new one", "new old own own", []Step{pick("IN"), set("AT"), wait("LINE"),
			pick("LINE"), set("PARK"), pick("AT"), set("LINE"), pick("PARK"), set("OUT")}},
		{"a tool change's bin out and back", "old own", []Step{pick("LINE"), set("PARK"), wait("PARK"), pick("PARK"), set("LINE")}},
		{"the old bin goes to the market the new one comes from", "old new", []Step{wait("LINE"), pick("LINE"), set("IN"), pick("IN"), set("B")}},
		{"held at that market", "old new", []Step{pick("LINE"), set("IN"), wait("IN"), fetchNamed("IN", "NEXT"), set("LINE")}},
		{"Core chooses both", "old new", []Step{pick("LINE"), set(""), wait("LINE"), pick(""), set("LINE")}},
		{"a spare taken off the spot first", "new new", []Step{fetchNamed("SPOT", "PART"), set("IN"), fetchNamed("IN", "NEXT"), wait("SPOT"), set("LINE")}},
		{"the word it has", "clear old", []Step{lift(protocol.TakesClear, "SPOT"), set("IN"), pick("LINE"), set("OUT")}},
	} {
		before := fmt.Sprint(c.steps)
		got, _ := Fit(c.steps, nil, Floor{Line: "LINE", InTheWay: map[string]InTheWay{"SPOT": {Bin: 5, Home: "IN"}}})
		var words []string
		for _, s := range got {
			if s.Action == protocol.ActionPickup {
				words = append(words, string(s.Takes))
			}
		}
		if w := strings.Join(words, " "); w != c.want {
			t.Errorf("%s: the lifts take %s, want %s", c.name, w, c.want)
		}
		if fmt.Sprint(c.steps) != before {
			t.Errorf("%s: the fill changed the plan it was given", c.name)
		}
	}
}

// TestFit_AnOldBinGoesWhereTheNewOneComesFrom: a line may send its old bins to
// the place its new ones come from, one market for both. Every swap of the table
// with the two made one node is fitted as it is with two. A tool change's cases
// name their own markets.
//
// Scar: the fetch of the back's bin was read as the old bin lifted again, so a
// bare index line's back was left bare, or one robot waited for a partner that
// had gone.
func TestFit_AnOldBinGoesWhereTheNewOneComesFrom(t *testing.T) {
	t.Parallel()
	cases, err := fitvectors.Cases()
	if err != nil || len(cases) == 0 {
		t.Fatalf("%d cases, %v", len(cases), err)
	}
	oneMarket := func(steps []Step) []Step {
		out := slices.Clone(steps)
		for i := range out {
			if out[i].Node == "OUT" {
				out[i].Node = "IN"
			}
			out[i].Sent = nil
		}
		return out
	}
	for _, c := range cases {
		if c.Tool != nil {
			continue
		}
		plans := make([][]Step, 2)
		for i, l := range c.Sent {
			plans[i] = fitSteps(t, l)
		}
		for i, l := range c.Sent {
			f := Floor{Line: "LINE", LineBare: c.Floor.Line == "empty", Part: l.Payload, Spares: map[string]Spare{}}
			if c.Floor.Spot == "right" {
				f.Spares["SPOT"] = SpareStands
			}
			two, _ := Fit(plans[i], &Partner{Steps: plans[1-i]}, f)
			one, _ := Fit(oneMarket(plans[i]), &Partner{Steps: oneMarket(plans[1-i])}, f)
			if want := oneMarket(two); !reflect.DeepEqual(oneMarket(one), want) {
				t.Errorf("%s leg %d:\n one market  %s\n two         %s", c.Name, i, fitWords(one, l.Payload), fitWords(want, l.Payload))
			}
		}
	}
}

// TestFit_ACarriedOverBinComesBack: a tool change's out-and-back brings back the
// bin it took off the line, its claim's source named or not and whatever its
// kept spot holds; with none on the line it brings the spare, or one from the
// source, but where a person set that bin down on its own spot, that one.
func TestFit_ACarriedOverBinComesBack(t *testing.T) {
	t.Parallel()
	trip := func(source string) []Step {
		return []Step{lift(protocol.TakesOld, "LINE"), {Action: protocol.ActionDropoff, Node: "OUT-STG"},
			{Action: protocol.ActionWait, Node: "OUT-STG", Purpose: "tooling_done"},
			{Action: protocol.ActionPickup, Takes: protocol.TakesOwn, Node: "OUT-STG", PayloadCode: "PART", SpareNode: "SPOT", ElseFrom: source},
			{Action: protocol.ActionDropoff, Node: "LINE"}}
	}
	const itsOwn = "lift LINE (PART), set OUT-STG, wait OUT-STG (tooling_done), lift OUT-STG (PART), set LINE"
	const spare = "wait SPOT (tooling_done), lift SPOT (PART), set LINE"
	for _, c := range []struct {
		name  string
		spare Spare
		bare  string            // a bare line, whatever the source
		none  map[string]string // a bare line where the spot offers nothing, by source
	}{
		{name: "no spare", spare: SpareNone, none: map[string]string{
			"IN": "wait IN (tooling_done), lift IN (PART), set LINE",
			"":   "wait OUT-STG (tooling_done), lift OUT-STG (PART), set LINE"}},
		{name: "the spare stands", spare: SpareStands, bare: spare},
		{name: "a spare is coming", spare: SpareComes, bare: "waits for SPOT"},
	} {
		for _, source := range []string{"IN", ""} {
			for _, bare := range []bool{false, true} {
				got, at := Fit(trip(source), nil, Floor{Line: "LINE", LineBare: bare, Part: "PART", Spares: map[string]Spare{"SPOT": c.spare}})
				w, want := fitWords(got, "PART"), itsOwn
				if at != "" {
					w = "waits for " + at
				}
				if bare {
					want = cmp.Or(c.bare, c.none[source])
				}
				if w != want {
					t.Errorf("%s, source %q, line bare %v:\n got  %s\n want %s", c.name, source, bare, w, want)
				}
			}
			moved, at := Fit(trip(source), nil, Floor{Line: "LINE", LineBare: true, Part: "PART",
				Spares: map[string]Spare{"SPOT": c.spare}, Aside: AsideBin{Node: "OUT-STG", Bin: 7}})
			if w := fitWords(moved, "PART"); at != "" || w != "wait OUT-STG (tooling_done), lift OUT-STG (PART), set LINE" || moved[1].BinID != 7 {
				t.Errorf("%s, source %q, the bin set down on its spot: waits for %q, %s; want it lifted there by name", c.name, source, at, w)
			}
			if got := AsSent(moved); !reflect.DeepEqual(got, trip(source)) {
				t.Errorf("as sent, after the bin was named: %+v, want %+v", got, trip(source))
			}
		}
	}
}

// TestFit_WhatTheTableCannotHold: a request that was old when Core first read
// it keeps its wait at a line that reads bare; a fetch that names its bin (the
// operator's pick) still names it where it takes it off the spot, and neither it
// nor one that names a kept spot is the lift of a bin set down at its source
// just before; the lift the Edge sends at a line that
// holds a bin is never left out; and a robot held under the bin it fetches is
// held at the spot when it takes the spare.
func TestFit_WhatTheTableCannotHold(t *testing.T) {
	t.Parallel()
	step := func(action, node string) Step { return Step{Action: action, Node: node} }
	wait := Step{Action: protocol.ActionWait, Node: "LINE", Purpose: "swap"}
	fetch := Step{Action: protocol.ActionPickup, Takes: protocol.TakesNew, Node: "IN", SpareNode: "SPOT", BinID: 7}
	swap := []Step{fetch, step("dropoff", "SPOT"), wait, lift(protocol.TakesOld, "LINE"), step("dropoff", "PARK"),
		lift(protocol.TakesOwn, "SPOT"), step("dropoff", "LINE"), lift(protocol.TakesOwn, "PARK"), step("dropoff", "OUT")}
	bare := Floor{Line: "LINE", LineBare: true, Part: "PART"}
	old := slices.Clone(swap)
	old[2].KeepWait = true
	spare := Floor{Line: "LINE", Part: "PART", Spares: map[string]Spare{"SPOT": SpareStands}}
	carried := func(fetch Step) []Step {
		return []Step{lift(protocol.TakesNew, "SPOT"), step("dropoff", "IN"), fetch, step("dropoff", "LINE")}
	}
	held := []Step{{Action: protocol.ActionWait, Node: "IN", Purpose: "tooling_done"},
		{Action: protocol.ActionPickup, Takes: protocol.TakesNew, Node: "IN", SpareNode: "SPOT"}, step("dropoff", "LINE")}
	for _, c := range []struct {
		name string
		sent []Step
		f    Floor
		want string
	}{
		{"a bare line", swap, bare, "lift IN (PART), set LINE"},
		{"a bare line, an old request", old, bare, "lift IN (PART), set SPOT, wait LINE (swap), lift SPOT (PART), set LINE"},
		{"the picked bin on the spot", swap, spare, "wait LINE (swap), lift LINE (PART), set PARK, lift SPOT (PART), set LINE, lift PARK (PART), set OUT"},
		{"a spare set down where the picked bin stands", carried(Step{Action: protocol.ActionPickup, Takes: protocol.TakesNew, Node: "IN", BinID: 7}), bare,
			"lift SPOT (PART), set IN, lift IN (PART), set LINE"},
		{"a spare set down where the next one comes from", carried(Step{Action: protocol.ActionPickup, Takes: protocol.TakesNew, Node: "IN", SpareNode: "SPOT"}), bare,
			"lift SPOT (PART), set IN, lift IN (PART), set LINE"},
		{"held at its source", held, spare, "wait SPOT (tooling_done), lift SPOT (PART), set LINE"},
	} {
		got, _ := Fit(c.sent, nil, c.f)
		if w := fitWords(got, "PART"); w != c.want {
			t.Errorf("%s:\n got  %s\n want %s", c.name, w, c.want)
		}
		if i := nextAt(got, 0, protocol.ActionPickup, "SPOT"); c.name == "the picked bin on the spot" && got[i].BinID != 7 {
			t.Errorf("the lift off the spot names bin %d, want the pick, 7", got[i].BinID)
		}
	}
}

// TestFit_ALegGoesByWhatItsPartnerStillHasToDo: on a bare line a leg keeps the
// swap's wait only while its partner has yet to work a node they share. An old bin
// the partner has lifted is no such work: one market takes the old bins and gives
// the new ones, and the leg that lifts a new one there is not held for the old one's
// set-down.
func TestFit_ALegGoesByWhatItsPartnerStillHasToDo(t *testing.T) {
	t.Parallel()
	wait := func(node string) Step { return Step{Action: protocol.ActionWait, Node: node, Purpose: purposeSwap} }
	set := func(node string) Step { return Step{Action: protocol.ActionDropoff, Node: node} }
	refills := []Step{wait("LINE"), lift(protocol.TakesOld, "LINE"), set("MARKET"), lift(protocol.TakesNew, "MARKET"), set("BACK")}
	shifts := []Step{wait("BACK"), lift(protocol.TakesNew, "BACK"), set("LINE")}
	takes := refills[:3]
	brings := []Step{wait("MARKET"), lift(protocol.TakesNew, "MARKET"), set("LINE")}
	for _, c := range []struct {
		name           string
		steps, partner []Step
		held           int // it waits until the partner has done this many steps
	}{
		{"Robot 1, for Robot 2's lift off the back", refills, shifts, 2},
		{"Robot 2, for Robot 1's set-down on the back", shifts, refills, 5},
		{"the new bin, for the old one's set-down", brings, takes, 0},
	} {
		for done := 0; done <= len(c.partner); done++ {
			got, _ := Fit(c.steps, &Partner{Steps: c.partner, Done: done}, Floor{Line: "LINE", LineBare: true, Part: "PART"})
			if waits := got[0].Action == protocol.ActionWait; waits != (done < c.held) {
				t.Errorf("%s, %d of its partner's %d steps done: %s", c.name, done, len(c.partner), fitWords(got, "PART"))
			}
		}
	}
}

// TestFit_ASwapsWaitStaysWhereNoLegLiftsAnOldBin: on a bare line a swap's wait
// goes with the old bin it waits out. One leg was to lift that bin, though it has
// done so and its stored plan no longer says it; where neither was, the wait is for
// something else and stays.
func TestFit_ASwapsWaitStaysWhereNoLegLiftsAnOldBin(t *testing.T) {
	t.Parallel()
	bare := Floor{Line: "LINE", LineBare: true, Part: "PART"}
	brings := []Step{{Action: protocol.ActionWait, Node: "MARKET", Purpose: purposeSwap}, lift(protocol.TakesNew, "MARKET"),
		{Action: protocol.ActionDropoff, Node: "LINE"}}
	takes := []Step{lift(protocol.TakesOld, "LINE"), {Action: protocol.ActionDropoff, Node: "OUT"},
		lift(protocol.TakesNew, "ELSEWHERE"), {Action: protocol.ActionDropoff, Node: "BACK"}}
	without, _ := Fit(takes, nil, bare)
	const waits, goes = "wait MARKET (swap), lift MARKET (PART), set LINE", "lift MARKET (PART), set LINE"
	for _, c := range []struct {
		name    string
		partner *Partner
		want    string
	}{
		{"no partner", nil, waits},
		{"a partner that lifts no old bin", &Partner{Steps: takes[2:]}, waits},
		{"a partner that has yet to lift it", &Partner{Steps: takes}, goes},
		{"a partner that has lifted it", &Partner{Steps: takes, Done: 1}, goes},
		{"a partner whose order is over", &Partner{Steps: takes, Done: len(takes)}, goes},
		{"a partner fitted to go without it", &Partner{Steps: without, Done: 1}, goes},
	} {
		if got, _ := Fit(brings, c.partner, bare); fitWords(got, "PART") != c.want {
			t.Errorf("%s:\n got  %s\n want %s", c.name, fitWords(got, "PART"), c.want)
		}
	}
}

// TestAsSent_KeepsWhatWasChosenSince: a fitted plan goes back to the plan as
// sent, the steps the floor had done included, and a slot chosen for a step
// since stays on that step. The bin the fit took off the spot is not a choice:
// the fetch goes back to its source.
func TestAsSent_KeepsWhatWasChosenSince(t *testing.T) {
	t.Parallel()
	step := func(action, node string) Step { return Step{Action: action, Node: node} }
	sent := []Step{{Action: protocol.ActionPickup, Takes: protocol.TakesNew, Node: "IN", SpareNode: "SPOT"}, step("dropoff", "SPOT"),
		{Action: protocol.ActionWait, Node: "LINE", Purpose: "swap"}, lift(protocol.TakesOld, "LINE"), step("dropoff", "GROUP"),
		lift(protocol.TakesOwn, "SPOT"), step("dropoff", "LINE")}
	fitted, _ := Fit(sent, nil, Floor{Line: "LINE", Part: "PART", Spares: map[string]Spare{"SPOT": SpareStands}})
	if w := fitWords(fitted, "PART"); w != "wait LINE (swap), lift LINE (PART), set GROUP, lift SPOT (PART), set LINE" {
		t.Fatalf("fitted: %s", w)
	}
	raw, err := json.Marshal(fitted)
	if err != nil {
		t.Fatal(err)
	}
	var stored []Step
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	stored[2].Node, stored[2].Group = "SLOT", "GROUP"
	want := slices.Clone(sent)
	want[4].Node, want[4].Group = "SLOT", "GROUP"
	if got := AsSent(stored); !reflect.DeepEqual(got, want) {
		t.Errorf("as sent:\n got  %+v\n want %+v", got, want)
	}
	atSource := []Step{{Action: protocol.ActionWait, Node: "IN"},
		{Action: protocol.ActionPickup, Takes: protocol.TakesNew, Node: "IN", SpareNode: "SPOT"}, step("dropoff", "LINE")}
	moved, _ := Fit(atSource, nil, Floor{Line: "LINE", Part: "PART", Spares: map[string]Spare{"SPOT": SpareStands}})
	if got := AsSent(moved); !reflect.DeepEqual(got, atSource) {
		t.Errorf("a wait moved to the spot does not go back to its source: %+v", got)
	}
	if at, made := SentAt(stored, 2), SentAt(stored, 3); at != 4 || made != -1 {
		t.Errorf("the drop at the slot is sent step %d, want 4; the lift off the spot is %d, want -1", at, made)
	}
	if got := AsSent(sent); !reflect.DeepEqual(got, sent) || SentAt(sent, 3) != 3 {
		t.Errorf("a plan that was not fitted is not its own plan as sent: %+v", got)
	}
	if same, _ := Fit(sent, nil, Floor{Line: "LINE"}); !reflect.DeepEqual(same, sent) {
		t.Errorf("a floor that has done nothing changed the plan: %+v", same)
	}
}

// TestFirstLift_IsWhereTheBinStoodBeforeThePlan: a lift of the plan's own bin is
// followed back over each of its set-downs to the lift that took it first.
func TestFirstLift_IsWhereTheBinStoodBeforeThePlan(t *testing.T) {
	t.Parallel()
	set := func(node string) Step { return Step{Action: protocol.ActionDropoff, Node: node} }
	sent := []Step{lift(protocol.TakesNew, "IN"), set("STG"), lift(protocol.TakesOld, "LINE"), set("PARK"),
		lift(protocol.TakesOwn, "STG"), set("LINE"), lift(protocol.TakesOwn, "PARK"), set("STG"), lift(protocol.TakesOwn, "STG"), set("OUT"),
		lift(protocol.TakesOwn, "ELSEWHERE")}
	for from, want := range map[int]int{0: 0, 2: 2, 4: 0, 6: 2, 8: 2, 10: 10, -1: -1} {
		if got := FirstLift(sent, from); got != want {
			t.Errorf("lift %d is first taken at step %d, want %d", from, got, want)
		}
	}
}
