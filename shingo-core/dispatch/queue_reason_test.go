package dispatch

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingocore/dispatch/plan"
	"shingocore/rds"
	"shingocore/store/orders"
)

// TestFormatQueueSentence_Snapshot pins the operator-visible wording for each
// queue code. The strings are owner-approved: changing one is a deliberate
// wording decision, and this test makes that visible.
func TestFormatQueueSentence_Snapshot(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		code   protocol.QueueCode
		params QueueParams
		want   string
	}{
		{
			// A VACATE HOLD names the bin whose leaving is the whole wait.
			name:   "slot held on a vacate stamp",
			code:   protocol.QueueWaitingForSlot,
			params: QueueParams{Destination: "LX-B1", VacateBin: "BIN-0042"},
			want:   "Waiting for BIN-0042 to leave LX-B1",
		},
		{
			name:   "slot held on a vacate stamp whose lifter ended",
			code:   protocol.QueueWaitingForSlot,
			params: QueueParams{Destination: "LX-B1", VacateBin: "BIN-0042", VacateLifterGone: true},
			want:   "Waiting for BIN-0042 to leave LX-B1 — the order that was to lift it has ended",
		},
		{
			// A TABLE TURN names the node whose table is turning, and the angle.
			name:   "lift held for the table turn",
			code:   protocol.QueueWaitingForSlot,
			params: QueueParams{TableNode: "SMN_008", TableWantDeg: 90},
			want:   "Turning the table at SMN_008 to 90°",
		},
		{
			name:   "table turn that cannot be sent",
			code:   protocol.QueueWaitingForSlot,
			params: QueueParams{TableNode: "SMN_008", TableWantDeg: 90, TableBlocked: "AMR-05 is e-stopped"},
			want:   "Cannot turn the table at SMN_008: AMR-05 is e-stopped",
		},
		{
			name:   "table turn that failed, angle read",
			code:   protocol.QueueWaitingForSlot,
			params: QueueParams{TableNode: "SMN_008", TableWantDeg: 90, TableFailed: true, TableReadsDeg: func() *float64 { v := 3.0; return &v }()},
			want:   "The table at SMN_008 did not reach 90°, reads 3° — Core stopped turning it",
		},
		{
			name:   "a lift whose load sequence cannot ride a turn",
			code:   protocol.QueueWaitingForSlot,
			params: QueueParams{TableNode: "SMN_008", Payload: "CHILD-CART", TableLoadSequence: true},
			want:   "SMN_008 turns the table before the lift, and CHILD-CART carries a load sequence that cannot run there — waiting for its configuration to be fixed",
		},
		{
			name:   "table turn that failed, angle unread",
			code:   protocol.QueueWaitingForSlot,
			params: QueueParams{TableNode: "SMN_008", TableWantDeg: 90, TableFailed: true},
			want:   "The table at SMN_008 did not reach 90° — Core stopped turning it",
		},
		{
			name:   "material full payload",
			code:   protocol.QueueWaitingForMaterial,
			params: QueueParams{Payload: "SYN-PART02B.06", Kind: "full"},
			want:   "Waiting for material: SYN-PART02B.06",
		},
		{
			name:   "material empty carrier",
			code:   protocol.QueueWaitingForMaterial,
			params: QueueParams{Kind: "empty"},
			want:   "Waiting for an empty bin",
		},
		{
			// SEND BACK's pull names the press's part, and the kind is tested
			// before the payload, so it never reads as a wait for the part.
			name:   "material tops & bottoms in its source",
			code:   protocol.QueueWaitingForMaterial,
			params: QueueParams{Kind: "tops_bottoms", Payload: "SYN-PART02B.06", Group: "SUPER-A"},
			want:   "Waiting for tops & bottoms in SUPER-A",
		},
		{
			name:   "material tops & bottoms, no source named",
			code:   protocol.QueueWaitingForMaterial,
			params: QueueParams{Kind: "tops_bottoms", Payload: "SYN-PART02B.06"},
			want:   "Waiting for tops & bottoms",
		},
		{
			// A part on no tote carrier: no tops & bottoms could serve the pull,
			// so the sentence names the configuration, not a shortage.
			name:   "material tops & bottoms, the part on no tote carrier",
			code:   protocol.QueueWaitingForMaterial,
			params: QueueParams{Kind: "tops_bottoms", Payload: "SYN-PART02B.06", Group: "SUPER-A", NoToteCarrier: true},
			want:   "No tote carrier is configured for SYN-PART02B.06 — waiting for its configuration to be fixed",
		},
		{
			// An unclassified full wait claims nothing it cannot support: testing
			// Payload == "" beside the empty kind would tell the operator to find an
			// empty.
			name:   "material unclassified does not claim an empty carrier",
			code:   protocol.QueueWaitingForMaterial,
			params: QueueParams{},
			want:   "Waiting for material",
		},
		{
			// The shortage is in the source group, not at the lineside delivery node.
			name:   "material names the group it is short in",
			code:   protocol.QueueWaitingForMaterial,
			params: QueueParams{Payload: "SYN-PART07A.06", Group: "AMR Supermarket"},
			want:   "Waiting for material: SYN-PART07A.06 in AMR Supermarket",
		},
		{
			// A FENCE IS NOT A SHORTAGE. The group holds empties and this asker
			// may not have them, so the sentence must not send anyone looking
			// for material that is standing right there. What ends this wait is
			// a config change or a different source — not a delivery.
			name:   "a reserved group says so instead of claiming a shortage",
			code:   protocol.QueueWaitingForMaterial,
			params: QueueParams{Kind: "empty", Group: "PRESS-BUFFER-A", Reserved: true},
			want:   "PRESS-BUFFER-A is kept for other equipment — waiting for an empty from elsewhere",
		},
		{
			// A NAMED SOURCE THAT DOES NOT EXIST. "Waiting for material: PANEL-A
			// in FG-DROP-09" would send someone to look in a place that is not on
			// the map; what ends this wait is a config change.
			name:   "a missing source says so instead of claiming a shortage",
			code:   protocol.QueueWaitingForMaterial,
			params: QueueParams{Payload: "PANEL-A", Group: "FG-DROP-09", SourceMissing: true},
			want:   "Source FG-DROP-09 no longer exists — waiting for its configuration to be fixed",
		},
		{
			name:   "a missing source with no name still says what happened",
			code:   protocol.QueueWaitingForMaterial,
			params: QueueParams{Kind: "empty", SourceMissing: true},
			want:   "The source this order names no longer exists — waiting for its configuration to be fixed",
		},
		{
			// AT LEVEL IS NOT OUT OF ROOM. "Waiting for a slot" sends an operator
			// to find space at a group that has space.
			name:   "an at-level group says so instead of claiming no room",
			code:   protocol.QueueWaitingForSlot,
			params: QueueParams{Destination: "PRESS-BUFFER-A", AtLevel: true},
			want:   "PRESS-BUFFER-A already holds the empties it is set to keep — waiting for one to leave",
		},
		{
			// A CONTAINMENT DESTINATION INSIDE A GROUP names the group to set:
			// the claim is what to fix, not the floor.
			name:   "a containment destination inside a group names the group",
			code:   protocol.QueueWaitingForSlot,
			params: QueueParams{Destination: "HOLD-L1-S2", MemberOf: "HOLD-AREA", Payload: "SYN-PART01"},
			want:   "Contained SYN-PART01 is held: its claim's containment names HOLD-L1-S2, a spot inside HOLD-AREA — set it to HOLD-AREA",
		},
		{
			name:   "material partial set is called out",
			code:   protocol.QueueWaitingForMaterial,
			params: QueueParams{Payload: "SYN-PART02B.06", Partial: true},
			want:   "Waiting for material: SYN-PART02B.06 — partial set already held",
		},
		{
			name:   "slot at destination",
			code:   protocol.QueueWaitingForSlot,
			params: QueueParams{Destination: "ASRS_01"},
			want:   "Waiting for a slot at ASRS_01",
		},
		{
			// A return to a dedicated loader whose home and buffers are full:
			// the spots that would take its carrier, any one of which frees it.
			name:   "loader return names the spots that would take it",
			code:   protocol.QueueWaitingForSlot,
			params: QueueParams{Destination: "SYN-HOME-OUT", EmptyOneOf: "SYN-HOME-OUT, SYN-BUF-1, SYN-BUF-2"},
			want:   "Waiting for a slot at SYN-HOME-OUT — empty one of SYN-HOME-OUT, SYN-BUF-1, SYN-BUF-2 and it goes",
		},
		{
			// "A bin is sitting there": go clear it.
			name:   "slot blocked by bins present",
			code:   protocol.QueueWaitingForSlot,
			params: QueueParams{Destination: "SMN_001", BlockingBins: 1},
			want:   "Waiting for a slot at SMN_001 — 1 bin there now",
		},
		{
			// "Another order is on its way": wait. The fix differs from the case above.
			name:   "slot blocked by inbound orders",
			code:   protocol.QueueWaitingForSlot,
			params: QueueParams{Destination: "SMN_001", InboundOrders: 1},
			want:   "Waiting for a slot at SMN_001 — 1 order already inbound",
		},
		{
			name:   "slot plural bins",
			code:   protocol.QueueWaitingForSlot,
			params: QueueParams{Destination: "SMN_001", BlockingBins: 3},
			want:   "Waiting for a slot at SMN_001 — 3 bins there now",
		},
		{
			// A delivery-node lookup failure, not a material wait: it does not send the
			// operator to inventory for a destination problem.
			name:   "destination unresolved",
			code:   protocol.QueueWaitingForSlot,
			params: QueueParams{Destination: "ALN_003", DestUnresolved: true},
			want:   "Waiting on destination ALN_003 — cannot be resolved right now",
		},
		{
			// Lane and Payload both reach the sentence.
			name:   "storage rearranging names lane and payload",
			code:   protocol.QueueStorageRearranging,
			params: QueueParams{Lane: "L12", Payload: "SYN-PART06A.06"},
			want:   "Rearranging lane L12 to reach SYN-PART06A.06",
		},
		{
			// A lane that is its group's only storage: no dig can park, so the wait
			// is for the carts in front to leave.
			name:   "a one-lane group's buried wait names lane and payload",
			code:   protocol.QueueStorageRearranging,
			params: QueueParams{Lane: "L12", Payload: "SYN-PART06A.06", CartsInFront: true},
			want:   "Waiting for the bins in front of SYN-PART06A.06 in lane L12 to leave",
		},
		{
			name:   "a one-lane group's buried wait with no payload",
			code:   protocol.QueueStorageRearranging,
			params: QueueParams{Lane: "L12", CartsInFront: true},
			want:   "Waiting for the bins in front of this material in lane L12 to leave",
		},
		{
			// With no lane named there is no lane to say the carts are in.
			name:   "a one-lane wait with no lane keeps the storage sentence",
			code:   protocol.QueueStorageRearranging,
			params: QueueParams{Payload: "SYN-PART06A.06", CartsInFront: true},
			want:   "Rearranging storage to reach SYN-PART06A.06",
		},
		{
			// A wait whose lane name could not be read (buriedWaitParams) degrades
			// to this rather than printing a raw lane ID at an operator.
			name:   "storage rearranging without a lane still names the payload",
			code:   protocol.QueueStorageRearranging,
			params: QueueParams{Payload: "SYN-PART06A.06"},
			want:   "Rearranging storage to reach SYN-PART06A.06",
		},
		{
			name: "storage rearranging with neither stays generic",
			code: protocol.QueueStorageRearranging,
			want: "Rearranging storage to reach this material",
		},
		{
			// The dig id names which excavation runs and whether it frees this order,
			// so the wait names it.
			name: "storage rearranging names the dig",
			code: protocol.QueueStorageRearranging,
			params: QueueParams{Lane: "L12", Payload: "SYN-PART06A.06",
				DigOrderID: 4471},
			want: "Rearranging lane L12 to reach SYN-PART06A.06 — dig 4471 is working this lane",
		},
		{
			// The id is the join key, and it is the whole clause now.
			name:   "storage rearranging with a dig and no payload",
			code:   protocol.QueueStorageRearranging,
			params: QueueParams{Lane: "L12", DigOrderID: 4471},
			want:   "Rearranging lane L12 to reach this material — dig 4471 is working this lane",
		},
		{
			// An unresolved dig changes nothing: a lane held by an ordinary order, or a
			// failed lock read, renders as without the clause; an unresolved dig id is
			// never invented, and zero means "not known", never "none".
			name:   "storage rearranging with no dig resolved is unchanged",
			code:   protocol.QueueStorageRearranging,
			params: QueueParams{Lane: "L12", Payload: "SYN-PART06A.06"},
			want:   "Rearranging lane L12 to reach SYN-PART06A.06",
		},
		{
			// Sibling reaches the swap-hold sentence: which leg this is and what it
			// waits for, the partner's order reaching Core.
			name:   "partner not yet received names the sibling order",
			code:   protocol.QueueWaitingForPartner,
			params: QueueParams{Sibling: "2ad889a7-1be2-4ece-9bc4-8a4a616f8147"},
			want:   "Waiting for partner order 2ad889a7 to be received — the two legs go together",
		},
		{
			name:   "partner digging its own bin out",
			code:   protocol.QueueWaitingForPartner,
			params: QueueParams{Sibling: "2ad889a7-1be2-4ece-9bc4-8a4a616f8147", SiblingStatus: StatusReshuffling},
			want:   "Waiting for partner order 2ad889a7 to dig out its bin — the two legs go together",
		},
		{
			// A leg parked at a station wait (MarkStationWaitIfOwned) names no sibling:
			// it waits for the station's RELEASE, not for a partner.
			name:   "parked at a station wait names the node and the station",
			code:   protocol.QueueWaitingForPartner,
			params: QueueParams{Destination: "PLN_012"},
			want:   "Parked at PLN_012 — the station must release it.",
		},
		{
			name:   "a sibling keeps the pair sentence, a node or not",
			code:   protocol.QueueWaitingForPartner,
			params: QueueParams{Sibling: "2ad889a7-1be2-4ece-9bc4-8a4a616f8147", SiblingStatus: "staged", Destination: "PLN_012"},
			want:   "Waiting for partner order 2ad889a7 — the two legs go together",
		},
		{
			name: "partner without a sibling or a node falls back",
			code: protocol.QueueWaitingForPartner,
			want: "Waiting for partner robot",
		},
		{
			// Which leg of a multi-step order is blocked. Step 0 is a real step, which
			// is why HasStep exists.
			name:   "step index prefixes a multi-step order",
			code:   protocol.QueueWaitingForMaterial,
			params: QueueParams{Payload: "SYN-PART07A.06", Group: "AMR Supermarket", Step: 0, HasStep: true},
			want:   "Step 0: Waiting for material: SYN-PART07A.06 in AMR Supermarket",
		},
		{
			name: "fleet unavailable",
			code: protocol.QueueFleetUnavailable,
			want: "Robot system not responding — retrying",
		},
		{
			// Fleet trouble is a whole-order condition, not a step's.
			name:   "fleet unavailable takes no step prefix",
			code:   protocol.QueueFleetUnavailable,
			params: QueueParams{Step: 2, HasStep: true},
			want:   "Robot system not responding — retrying",
		},
		{
			// The fleet answered: its code and text, not "not responding".
			name:   "fleet refused with its own reason",
			code:   protocol.QueueFleetUnavailable,
			params: QueueParams{FleetReason: "RDS error 60009: Cannot find path to [SMN_011]"},
			want:   "Fleet refused: RDS error 60009: Cannot find path to [SMN_011] — retrying",
		},
		{
			// A held release the fleet refused after the bin left: the vacate
			// sentence ("waiting for it to leave") is no longer true.
			name: "vacate hold refused by the fleet",
			code: protocol.QueueWaitingForSlot,
			params: QueueParams{VacateBin: "CARRIER-0005", Destination: "PLN_04",
				FleetReason: "RDS error 60009: Cannot find path to new block target [PLN_05]"},
			want: "Fleet refused: RDS error 60009: Cannot find path to new block target [PLN_05] — retrying",
		},
		{
			// An append the fleet did not settle (a timeout): no refusal.
			name:   "release whose outcome is not known",
			code:   protocol.QueueFleetUnavailable,
			params: QueueParams{Destination: "PLN_04", FleetUnanswered: true},
			want:   "Not known yet whether the fleet took the release — retrying",
		},
		{
			name:   "held release whose outcome is not known",
			code:   protocol.QueueWaitingForSlot,
			params: QueueParams{VacateBin: "CARRIER-0005", Destination: "PLN_04", FleetUnanswered: true},
			want:   "Not known yet whether the fleet took the release — retrying",
		},
		{
			// An empty pull waits for an empty bin, not for its part: the part
			// names what the empty is for, not what stands in the lane.
			name:   "storage rearranging for an empty names an empty bin, not the part",
			code:   protocol.QueueStorageRearranging,
			params: QueueParams{Lane: "L12", Payload: "SYN-PART06A.06", Kind: plan.KindEmpty},
			want:   "Rearranging lane L12 to reach an empty bin",
		},
		{
			name:   "a one-lane group's buried wait for an empty names an empty bin",
			code:   protocol.QueueStorageRearranging,
			params: QueueParams{Lane: "L12", Payload: "SYN-PART06A.06", Kind: plan.KindEmpty, CartsInFront: true},
			want:   "Waiting for the bins in front of an empty bin in lane L12 to leave",
		},
		{
			name:   "storage rearranging for tops & bottoms names them",
			code:   protocol.QueueStorageRearranging,
			params: QueueParams{Lane: "L12", Payload: "SYN-PART06A.06", Kind: plan.KindTopsAndBottoms},
			want:   "Rearranging lane L12 to reach tops & bottoms",
		},
		{
			name:   "storage rearranging for an empty with no lane",
			code:   protocol.QueueStorageRearranging,
			params: QueueParams{Payload: "SYN-PART06A.06", Kind: plan.KindEmpty},
			want:   "Rearranging storage to reach an empty bin",
		},
		{
			// Another order holds the lane: nothing is rearranging it for this one.
			name:   "a lane another order is using",
			code:   protocol.QueueStorageRearranging,
			params: QueueParams{Lane: "L12", Payload: "SYN-PART06A.06", LaneInUse: true},
			want:   "Waiting for lane L12 — another order is using it",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FormatQueueSentence(tc.code, tc.params)
			if got != tc.want {
				t.Fatalf("FormatQueueSentence(%s, %+v) = %q, want %q", tc.code, tc.params, got, tc.want)
			}
		})
	}
}

// TestFormatQueueSentence_Exhaustive walks every defined queue code through the
// formatter. A code with no handler renders the empty string — a regression
// gate so adding a code without a sentence branch is caught, not silently
// rendered blank. (The empty "" code is excluded — it means "uncoded", not a
// real category, and intentionally renders empty.)
func TestFormatQueueSentence_Exhaustive(t *testing.T) {
	t.Parallel()

	for _, code := range protocol.AllQueueCodes() {
		if got := FormatQueueSentence(code, QueueParams{}); got == "" {
			t.Fatalf("FormatQueueSentence has no sentence for code %q — every code must render", code)
		}
	}
}

// TestFormatQueueSentence_NeverNamesLinesideForGroupShortage is the property
// form: when the shortage is in a source group, the delivery node does not
// appear in the sentence, so no operator is sent to the line to look for a
// slot when the group has no bin of the payload.
func TestFormatQueueSentence_NeverNamesLinesideForGroupShortage(t *testing.T) {
	t.Parallel()

	const lineside = "ALN_003"
	got := FormatQueueSentence(protocol.QueueWaitingForMaterial, QueueParams{
		Payload: "SYN-PART07A.06",
		Group:   "AMR Supermarket",
	})
	if strings.Contains(got, lineside) {
		t.Fatalf("material shortage sentence names the lineside node %q: %q", lineside, got)
	}
	if !strings.Contains(got, "AMR Supermarket") {
		t.Fatalf("material shortage sentence must name the group it is short in: %q", got)
	}
}

// TestQueueParamsForCapacity_LocationRule pins the mapping from a classified
// capacity error to sentence params — specifically that a payload shortage
// carries the GROUP and never the order's delivery node, and that an
// unclassified error carries no payload to invent specificity with.
func TestQueueParamsForCapacity_LocationRule(t *testing.T) {
	t.Parallel()

	const payload, delivery = "SYN-PART07A.06", "ALN_003"

	t.Run("payload shortage uses the group, not the delivery node", func(t *testing.T) {
		p := queueParamsForCapacity(
			&capacityDetail{Kind: capacityPayload, Group: "AMR Supermarket"}, payload, delivery)
		if p.Group != "AMR Supermarket" {
			t.Errorf("Group = %q, want the source group", p.Group)
		}
		if p.Destination != "" {
			t.Errorf("Destination = %q, want empty — the lineside node is not where the shortage is", p.Destination)
		}
		if p.Payload != payload {
			t.Errorf("Payload = %q, want %q", p.Payload, payload)
		}
	})

	t.Run("genuine slot shortage keeps a destination", func(t *testing.T) {
		p := queueParamsForCapacity(
			&capacityDetail{Kind: capacitySlot, Group: "ASRS"}, payload, delivery)
		if p.Destination != "ASRS" {
			t.Errorf("Destination = %q, want the saturated group", p.Destination)
		}
	})

	t.Run("unclassified withholds the payload", func(t *testing.T) {
		p := queueParamsForCapacity(&capacityDetail{Kind: capacityUnknown}, payload, delivery)
		if p.Payload != "" {
			t.Errorf("Payload = %q, want empty — the classifier did not earn that claim", p.Payload)
		}
		if got := FormatQueueSentence(protocol.QueueWaitingForMaterial, p); got != "Waiting for material" {
			t.Errorf("unclassified sentence = %q, want the unspecific form", got)
		}
	})
}

// TestSettleCause_AnUnknownOutcomeIsNoRefusal: an append whose outcome is not
// known (a timeout, AppendUnknownError) says that on the order, never "Fleet
// refused"; a segment the fleet holds otherwise keeps the fleet's answer.
func TestSettleCause_AnUnknownOutcomeIsNoRefusal(t *testing.T) {
	t.Parallel()
	cause, p, ok := settleCause(AppendUnknownError{err: errors.New("append timed out")})
	if !ok || cause != CauseSegmentUnsettled {
		t.Fatalf("settleCause(unknown) = %q, %v; want %q", cause, ok, CauseSegmentUnsettled)
	}
	for _, code := range []protocol.QueueCode{protocol.QueueFleetUnavailable, protocol.QueueWaitingForSlot} {
		if got, want := FormatQueueSentence(code, p), "Not known yet whether the fleet took the release — retrying"; got != want {
			t.Errorf("%s: %q, want %q", code, got, want)
		}
	}
	_, p, _ = settleCause(SegmentMismatchError{err: errors.New("held elsewhere")})
	if got := FormatQueueSentence(protocol.QueueFleetUnavailable, p); !strings.HasPrefix(got, "Fleet refused: ") {
		t.Errorf("mismatch: %q, want the fleet's answer", got)
	}
}

// TestFleetRefusalCause_CarriesTheFleetsAnswer pins the split between a fleet
// that answered with a refusal and one that did not answer: a refusal carries
// RDS's code and text, not "Robot system not responding".
func TestFleetRefusalCause_CarriesTheFleetsAnswer(t *testing.T) {
	t.Parallel()
	answered := fmt.Errorf("create: %w", &rds.APIError{Code: 60009, Msg: "Cannot find path to [SMN_011]"})
	code, cause, params := FleetRefusalCause(answered, "PLN_05")
	if code != protocol.QueueFleetUnavailable || cause != CauseFleetRefusedCreate {
		t.Fatalf("answered refusal parks as (%s, %s), want (%s, %s)", code, cause,
			protocol.QueueFleetUnavailable, CauseFleetRefusedCreate)
	}
	if got, want := FormatQueueSentence(code, params), "Fleet refused: RDS error 60009: Cannot find path to [SMN_011] — retrying"; got != want {
		t.Errorf("answered refusal reads %q, want %q", got, want)
	}

	silent := errors.New("rds POST /setOrder: dial tcp 192.0.2.1:8088: i/o timeout")
	code, _, params = FleetRefusalCause(silent, "PLN_05")
	if got, want := FormatQueueSentence(code, params), "Robot system not responding — retrying"; got != want {
		t.Errorf("transport failure reads %q, want %q", got, want)
	}
}

// TestDeadLegWhy pins the partner's parenthesis: the dead leg's reason, with a
// fleet stop's repeated prefix dropped when the fleet's words follow it (the
// order page's short-text rule).
func TestDeadLegWhy(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ detail, want string }{
		{"fleet order stopped — RDS error 60009: Cannot find path to new block target [PLN_05]",
			" (RDS error 60009: Cannot find path to new block target [PLN_05])"},
		{"fleet order stopped", " (fleet order stopped)"},
		{"cancelled by admin", " (cancelled by admin)"},
		{"", ""},
	} {
		if got := deadLegWhy(&orders.Order{ErrorDetail: c.detail}); got != c.want {
			t.Errorf("deadLegWhy(%q) = %q, want %q", c.detail, got, c.want)
		}
	}
}

// TestLegFailedDemandDetail pins the demand's restart row after a leg ended its
// chapter: it names the newest FAILED leg and that leg's reason, while a
// cascade-cancelled sibling (which carries the bare marker) names nothing.
func TestLegFailedDemandDetail(t *testing.T) {
	t.Parallel()
	children := []*orders.Order{
		{ID: 3200, Status: StatusFailed, ErrorDetail: "Gave up after 45m · cannot replan (60011)"},
		{ID: 3201, Status: StatusFailed, ErrorDetail: "fleet order stopped — RDS error 60009: Cannot find path to new block target [PLN_05]"},
		{ID: 3202, Status: StatusCancelled, ErrorDetail: reshuffleLegFailedDetail},
	}
	want := "reshuffle dissolved: dig leg 3201 failed (RDS error 60009: Cannot find path to new block target [PLN_05]); the demand re-plans"
	if got := legFailedDemandDetail(children); got != want {
		t.Errorf("legFailedDemandDetail = %q, want %q", got, want)
	}
	// No failed leg (a swept one carries the marker): the bare sentence.
	if got := legFailedDemandDetail(children[2:]); got != reshuffleLegFailedDetail {
		t.Errorf("no failed leg: %q, want the bare %q", got, reshuffleLegFailedDetail)
	}
}

// TestRestartRow_NamesTheLegThatEndedTheChapter pins the words a dig's demand
// is restarted with, picked as chapterStoppedShort picks them, when the chapter
// end closed the dig because a leg was cancelled without the chapter-end marker
// (a person ending one leg, a fleet stop): they name that leg and its reason,
// whether the chapter end then cancelled siblings under the marker or had none
// left. A failed leg is named as failed, and a stale plan keeps its words.
func TestRestartRow_NamesTheLegThatEndedTheChapter(t *testing.T) {
	t.Parallel()
	words := func(children []*orders.Order) string {
		if chapterEndedInFailure(children) {
			return legFailedDemandDetail(children)
		}
		return reshuffleDissolveDetail
	}
	done := &orders.Order{ID: 4100, Status: StatusConfirmed}
	byPerson := &orders.Order{ID: 4103, Status: StatusCancelled, ErrorDetail: "cancelled by admin"}
	named := "reshuffle dissolved: dig leg 4103 was cancelled (cancelled by admin); the demand re-plans"
	for _, c := range []struct {
		name     string
		children []*orders.Order
		want     string
	}{
		{"its siblings cancelled under the marker", []*orders.Order{done, {ID: 4101, Status: StatusConfirmed},
			{ID: 4102, Status: StatusCancelled, ErrorDetail: reshuffleLegFailedDetail}, byPerson}, named},
		{"no sibling left to cancel", []*orders.Order{done, byPerson}, named},
		{"a fleet stop", []*orders.Order{done, {ID: 4104, Status: StatusCancelled,
			ErrorDetail: "fleet order stopped — RDS error 60009: Cannot find path to new block target [PLN_05]"}},
			"reshuffle dissolved: dig leg 4104 was cancelled (RDS error 60009: Cannot find path to new block " +
				"target [PLN_05]); the demand re-plans"},
		{"a failed leg", []*orders.Order{done, {ID: 4105, Status: StatusFailed, ErrorDetail: "fleet fault"},
			{ID: 4106, Status: StatusCancelled, ErrorDetail: reshuffleLegFailedDetail}},
			"reshuffle dissolved: dig leg 4105 failed (fleet fault); the demand re-plans"},
		{"a stale plan", []*orders.Order{done, {ID: 4107, Status: StatusCancelled, ErrorDetail: reshuffleDissolveDetail}},
			reshuffleDissolveDetail},
	} {
		if got := words(c.children); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// TestHandRefusal_ALaneConflictSaysTheLaneIsInUse: a hand refused at its lane
// leg because another order holds the lane's mouth (an excavation, a pull's
// or a move's source hold, any other traffic, or a row that could not be read)
// waits for that order, not for a dig of its own. Its sentence says the lane
// is in use, in any group, and names no part.
func TestHandRefusal_ALaneConflictSaysTheLaneIsInUse(t *testing.T) {
	t.Parallel()
	order := &orders.Order{ID: 9, PayloadCode: "SYN-PART06A.06"}
	for _, cause := range []QueueCause{CauseLaneHeldDig, CauseLaneHeldSource, CauseLaneHeldTraffic, CauseLaneHeldUnreadable} {
		r := &HandRefusal{OrderID: order.ID, Leg: HandLegLane, Code: protocol.QueueStorageRearranging,
			Cause: cause, Lane: "L12"}
		got := FormatQueueSentence(r.Code, r.ParkParams(order))
		if want := "Waiting for lane L12 — another order is using it"; got != want {
			t.Errorf("a hand refused at its lane leg (%s) reads %q, want %q: another order holds the lane, "+
				"and nothing is rearranging it for this one", cause, got, want)
		}
	}
}

// queueDetailRecorder is a QueueDetailStore that keeps the last sentence.
type queueDetailRecorder struct{ reason string }

func (r *queueDetailRecorder) SetOrderQueueDetail(_ int64, reason string, _ protocol.QueueCode, _ string) error {
	r.reason = reason
	return nil
}

// TestWriteQueueDetail_AFailedReadSaysSoUnderEveryCode: a wait whose cause is a
// failed read says that Core's database did not answer, whatever it was asked for
// and whatever the site passed, and no other cause says it: the one names no
// shortage nobody found, and the other sends nobody away from a real one.
func TestWriteQueueDetail_AFailedReadSaysSoUnderEveryCode(t *testing.T) {
	t.Parallel()
	const silent = "Core's database did not answer. Core tries again by itself."
	unread := []string{"admission-error", "capacity-check-failed", "finder-accessibility-unreadable", "finder-source-unreadable",
		"lane-acquire-error", "lane-held-unreadable", "loader-source-unreadable", "read-failed"}
	o := &orders.Order{ID: 9, PayloadCode: "SYN-PART06A.06", SourceIntent: SourceIntentFull}
	for _, cause := range DeclaredQueueCauses() {
		for _, code := range protocol.AllQueueCodes() {
			rec := &queueDetailRecorder{}
			WriteQueueDetail(rec, func(string, ...any) {}, "test", o, code, QueueCause(cause),
				QueueParams{Payload: o.PayloadCode, Destination: "LINE1", Lane: "L12"})
			if got, want := rec.reason == silent, slices.Contains(unread, cause); got != want {
				t.Errorf("under %s, %s reads %q; want the database's sentence: %t", code, cause, rec.reason, want)
			}
		}
	}
}

// TestWriteQueueDetail_AnEmptyPullsWaitNamesNoPart: whichever site parks an
// empty pull, and whatever it passed, its wait names the empty bin (or tops &
// bottoms) it wants, not the part the empty is for. A full pull's names its
// part.
func TestWriteQueueDetail_AnEmptyPullsWaitNamesNoPart(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, intent string
		want         protocol.Height
		code         protocol.QueueCode
		says         string
	}{
		{"an empty pull's buried wait", SourceIntentEmpty, protocol.Layers(5), protocol.QueueStorageRearranging,
			"Rearranging lane L12 to reach an empty bin"},
		{"tops & bottoms' buried wait", SourceIntentEmpty, protocol.TopsAndBottomsOnly, protocol.QueueStorageRearranging,
			"Rearranging lane L12 to reach tops & bottoms"},
		{"an empty pull's material wait", SourceIntentEmpty, protocol.Layers(5), protocol.QueueWaitingForMaterial,
			"Waiting for an empty bin"},
		{"a full pull's buried wait", SourceIntentFull, protocol.Height{}, protocol.QueueStorageRearranging,
			"Rearranging lane L12 to reach SYN-PART06A.06"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o := &orders.Order{ID: 9, PayloadCode: "SYN-PART06A.06", SourceIntent: c.intent, Want: c.want}
			rec := &queueDetailRecorder{}
			params := QueueParams{Payload: o.PayloadCode}
			if c.code == protocol.QueueStorageRearranging {
				params.Lane = "L12"
			}
			WriteQueueDetail(rec, func(string, ...any) {}, "test", o, c.code, CauseNoShuffleSlot, params)
			if rec.reason != c.says {
				t.Errorf("the wait reads %q, want %q", rec.reason, c.says)
			}
		})
	}
}

// TestWriteQueueDetail_ABinBehindOthersCartsWaitsForThemWhereNoDigIsPlanned:
// a pull whose cart stands behind carts other orders are collecting, where the
// dig was refused on their claim or promise, waits for those carts to leave;
// it reads the one-lane words in a group of any size. A wait a dig is planned
// for, or one is working, keeps "Rearranging".
func TestWriteQueueDetail_ABinBehindOthersCartsWaitsForThemWhereNoDigIsPlanned(t *testing.T) {
	t.Parallel()
	const waits = "Waiting for the bins in front of SYN-PART06A.06 in lane L12 to leave"
	const rearranging = "Rearranging lane L12 to reach SYN-PART06A.06"
	for _, c := range []struct {
		cause QueueCause
		p     QueueParams
		says  string
	}{
		{CauseDigBlockerPromised, QueueParams{HolderOrderID: 7}, waits + " — order 7 is ahead of it on that bin"},
		{CauseDigBlockerClaimed, QueueParams{}, waits},
		{CauseNoShuffleSlot, QueueParams{}, rearranging},
		{CauseLaneLocked, QueueParams{DigOrderID: 5}, rearranging + " — dig 5 is working this lane"},
		{CauseStagedOwnDig, QueueParams{DigOrderID: 5}, rearranging + " — dig 5 is working this lane"},
		{CauseDigHoldsParking, QueueParams{DigOrderID: 5}, rearranging + " — dig 5 is working this lane"},
	} {
		t.Run(string(c.cause), func(t *testing.T) {
			t.Parallel()
			o := &orders.Order{ID: 9, PayloadCode: "SYN-PART06A.06", SourceIntent: SourceIntentFull}
			rec := &queueDetailRecorder{}
			p := c.p
			p.Lane, p.Payload = "L12", o.PayloadCode
			WriteQueueDetail(rec, func(string, ...any) {}, "test", o, protocol.QueueStorageRearranging, c.cause, p)
			if rec.reason != c.says {
				t.Errorf("the wait reads %q, want %q", rec.reason, c.says)
			}
		})
	}
}
