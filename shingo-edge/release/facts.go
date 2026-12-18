package release

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"shingo/protocol"
)

// Facts are a leg's static release facts: what its steps say about the bins a
// release lets it move. The Edge authors the steps, so it computes these once,
// when it creates the order, and persists them on the row (orders.release_facts).
// Plan and the board then read them instead of decoding steps_json.
//
// Every question is answered for any node, not only the order's own process
// node, so a door that asks about another position of the cell (the collision
// guard's evac arm) gets the same answer the steps would give.
type Facts struct {
	// Places is every node the leg leaves a bin at: a dropoff there with no
	// later pickup from it (protocol.PlacesBinAt).
	Places []string `json:"places,omitempty"`
	// Departs maps each node the leg lifts a bin at, in the segment between its
	// first station wait and its next wait of any kind, to that pickup's step
	// index. It is the bin a release takes away.
	Departs map[string]int `json:"departs,omitempty"`
	// Touches is every node the leg picks up at or drops at after its first
	// station wait, in step order: the nodes a release lets a bin cross, which
	// the light curtain gates.
	Touches []string `json:"touches,omitempty"`
	// Role and DepartingStep say the same for the order's process node, as the
	// order was created: "departing" (its release lifts the node's bin),
	// "placing" (it leaves a bin on the node) or "neither". A leg that does both
	// is departing. DepartingStep is the step index of that lift, nil when it
	// has none.
	Role          string `json:"role"`
	DepartingStep *int   `json:"departing_step,omitempty"`
	// Purposes is each station wait's purpose, by its ordinal among the
	// leg's station waits (the number Core's OrderStaged reports). An
	// untagged wait's entry is "".
	Purposes []string `json:"purposes,omitempty"`
	// Releases is what each release of the leg moves, by the same ordinal:
	// the segment from that station wait to the next wait of any kind.
	// Departs is ordinal 0's Lifts. A row stored before this field has none,
	// and answers ordinal 0 from Departs and Places (releaseAt).
	Releases []ReleaseFacts `json:"releases,omitempty"`
	// SentHome: Core's changeover act took the leg's station wait for its
	// redirect home (protocol.ChangeoverRedirect), as a RELEASE takes it with
	// other blocks appended. Written by orders.MarkSentHome from the act's
	// answer and kept across Core's later plan words, since neither Core's
	// held redirect (no word) nor its written one (the new steps, the wait
	// still the station's and not done) says the wait is passed.
	SentHome bool `json:"sent_home,omitempty"`
}

// PointOfLeg is PointOf for a leg whose facts are read: a leg Core's act sent
// home reads as released at the station wait it stands at, exactly as a leg
// whose own RELEASE went out (PointOf's released arm), so RELEASE is not
// offered there again while its robot is still parked.
// PIN: TestChangeoverStart_NoReleaseForALegCoreSendsHome
func PointOfLeg(status protocol.Status, stationWait *int, waitKind string, intent *Intent, f Facts) StaticPoint {
	if f.SentHome && stationWait != nil && !intent.SentFor(stationWait) {
		intent = &Intent{StationWait: *stationWait, SentAt: "Core's changeover act"}
	}
	return PointOf(status, stationWait, waitKind, intent, f.Purposes)
}

// SentHomeIn reports whether a leg's stored facts (orders.release_facts) say
// Core's changeover act sent it home (Facts.SentHome), for a row read that
// does not decode the rest.
// PIN: TestChangeoverStart_NoReleaseForALegCoreSendsHome
func SentHomeIn(stored string) bool {
	if !strings.Contains(stored, `"sent_home"`) {
		return false
	}
	var f struct {
		SentHome bool `json:"sent_home"`
	}
	return json.Unmarshal([]byte(stored), &f) == nil && f.SentHome
}

// ReleaseFacts is what one release of a leg moves: the segment from its
// station wait to the next wait of any kind.
type ReleaseFacts struct {
	// Lifts maps each node the segment picks a bin up at to that pickup's
	// step index (the first, when it picks up there twice).
	Lifts map[string]int `json:"lifts,omitempty"`
	// SetsDown is every node the segment drops a bin at that the leg does not
	// pick up from again, in step order.
	SetsDown []string `json:"sets_down,omitempty"`
}

// The roles a leg can have at its process node.
const (
	RoleDeparting = "departing"
	RolePlacing   = "placing"
	RoleNeither   = "neither"
)

// FactsFromSteps computes a leg's facts from its steps. processNode is the
// order's process node (the line node), for Role and DepartingStep.
func FactsFromSteps(steps []protocol.ComplexOrderStep, processNode string) Facts {
	var f Facts
	// Places: every node the leg sets a bin down on and does not take it
	// back from (protocol.PlacesBinAt), in the order the leg first visits it.
	seen := map[string]bool{}
	for _, s := range steps {
		if s.Action == protocol.ActionDropoff && s.Node != "" && !seen[s.Node] {
			seen[s.Node] = true
			if protocol.PlacesBinAt(steps, s.Node) {
				f.Places = append(f.Places, s.Node)
			}
		}
	}
	// Purposes and Releases: one per station wait, in order, each release
	// its segment up to the next wait.
	start := -1
	for i, s := range steps {
		if s.Action == protocol.ActionWait && protocol.IsStationWaitKind(s.WaitKind) {
			f.Purposes = append(f.Purposes, s.Purpose)
			f.Releases = append(f.Releases, releaseFrom(steps, i+1))
			if start < 0 {
				start = i + 1
			}
		}
	}
	// Departs is the first release's lifts; Touches everything after the
	// first station wait.
	if len(f.Releases) > 0 {
		f.Departs = maps.Clone(f.Releases[0].Lifts)
	}
	if start >= 0 {
		for _, s := range steps[start:] {
			if (s.Action == protocol.ActionPickup || s.Action == protocol.ActionDropoff) && s.Node != "" {
				f.Touches = append(f.Touches, s.Node)
			}
		}
	}
	switch {
	case f.DepartsFrom(processNode):
		step := f.Departs[processNode]
		f.Role, f.DepartingStep = RoleDeparting, &step
	case f.PlacesBinAt(processNode):
		f.Role = RolePlacing
	default:
		f.Role = RoleNeither
	}
	return f
}

// releaseFrom is the release whose segment starts at step start and runs to
// the next wait of any kind.
func releaseFrom(steps []protocol.ComplexOrderStep, start int) ReleaseFacts {
	var r ReleaseFacts
	for i := start; i < len(steps) && steps[i].Action != protocol.ActionWait; i++ {
		s := steps[i]
		if s.Node == "" {
			continue
		}
		switch s.Action {
		case protocol.ActionPickup:
			if _, seen := r.Lifts[s.Node]; !seen {
				if r.Lifts == nil {
					r.Lifts = map[string]int{}
				}
				r.Lifts[s.Node] = i
			}
		case protocol.ActionDropoff:
			if !pickedUpAfter(steps, i, s.Node) && !slices.Contains(r.SetsDown, s.Node) {
				r.SetsDown = append(r.SetsDown, s.Node)
			}
		}
	}
	return r
}

// pickedUpAfter reports whether the leg picks a bin up at node after step i.
func pickedUpAfter(steps []protocol.ComplexOrderStep, i int, node string) bool {
	for _, s := range steps[i+1:] {
		if s.Action == protocol.ActionPickup && s.Node == node {
			return true
		}
	}
	return false
}

// releaseAt is what the leg's release at station wait ordinal moves, the
// zero value past its last station wait. A row stored before Releases
// answers ordinal 0 with its Departs and Places, the answer every release of
// it got then, and no other ordinal.
func (f Facts) releaseAt(ordinal int) ReleaseFacts {
	switch {
	case ordinal >= 0 && ordinal < len(f.Releases):
		return f.Releases[ordinal]
	case f.Releases == nil && ordinal == 0:
		return ReleaseFacts{Lifts: f.Departs, SetsDown: f.Places}
	}
	return ReleaseFacts{}
}

// LiftsAt reports whether the leg's release at station wait ordinal lifts a
// bin at node.
func (f Facts) LiftsAt(ordinal int, node string) bool {
	_, ok := f.releaseAt(ordinal).Lifts[node]
	return node != "" && ok
}

// SetsDownAt reports whether the leg's release at station wait ordinal sets a
// bin down at node and leaves it there.
func (f Facts) SetsDownAt(ordinal int, node string) bool {
	return node != "" && slices.Contains(f.releaseAt(ordinal).SetsDown, node)
}

// StoredBeforeReleases reports whether the facts are a row stored before
// Releases: it has station waits and no per-release facts, so only ordinal
// 0 answers (releaseAt).
func (f Facts) StoredBeforeReleases() bool {
	return f.Releases == nil && len(f.Purposes) > 0
}

// WithReleasesFromSteps is f whole: a row stored before Releases takes its
// per-release facts from its steps (stepsJSON, the order's steps_json), so an
// order in flight across the upgrade answers every release as a new one does.
// Steps that cannot be read leave it as stored, answering only its first
// release (releaseAt). The door (Engine.readLegFacts) and the view
// (service.legOfferFacts) both read a row through it.
// PIN: TestReleaseOffers_TheViewOffersWhatTheDoorDecides
func (f Facts) WithReleasesFromSteps(stepsJSON string) Facts {
	if !f.StoredBeforeReleases() || stepsJSON == "" || stepsJSON == "null" || stepsJSON == "[]" {
		return f
	}
	var steps []protocol.ComplexOrderStep
	if err := json.Unmarshal([]byte(stepsJSON), &steps); err != nil {
		return f
	}
	f.Releases = FactsFromSteps(steps, "").Releases
	return f
}

// PlacesBinAt is protocol.PlacesBinAt, answered from the stored facts.
func (f Facts) PlacesBinAt(node string) bool {
	return node != "" && slices.Contains(f.Places, node)
}

// DepartsFrom reports whether a release of the leg lifts a bin at node: the
// segment after its first station wait picks one up there. A leg with no
// station wait has no release, and departs from nowhere.
func (f Facts) DepartsFrom(node string) bool {
	_, ok := f.Departs[node]
	return node != "" && ok
}

// PurposeAt is the purpose of the leg's station wait with this ordinal, ""
// past its last one.
func (f Facts) PurposeAt(ordinal int) Purpose {
	if ordinal < 0 || ordinal >= len(f.Purposes) {
		return ""
	}
	return Purpose(f.Purposes[ordinal])
}

// Encode renders the facts for the orders.release_facts column.
func (f Facts) Encode() (string, error) {
	raw, err := json.Marshal(f)
	if err != nil {
		return "", fmt.Errorf("encode release facts: %w", err)
	}
	return string(raw), nil
}

// DecodeFacts reads an orders.release_facts value.
func DecodeFacts(raw string) (Facts, error) {
	var f Facts
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		return Facts{}, fmt.Errorf("decode release facts: %w", err)
	}
	return f, nil
}
