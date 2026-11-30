package protocol

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"testing"
)

// plant_claim_legs_test.go: PlantClaim's legs on the plant.claims wire
// (InboundSource, OutboundDestination, PairedCoreNode: where a node's inbound
// comes from, where its outbound goes, a two-robot cell's paired position).
// They are additive in three ways, one test each: a claim with no legs encodes
// to the legacy key set; an old Edge's claim, with no leg keys, decodes into
// blanks; a new Edge's claim decodes on an old Core's struct, which drops the
// leg keys. The last two are the halves of a rollout: Core and the Edges
// deploy separately, so both directions exist at once and neither may fail.

// legacyPlantClaimKeys is the plant.claims claim key set as it shipped before
// the leg fields. Every key here is REQUIRED on the wire (none carries
// omitempty), so this is exactly what an unset claim encodes to.
var legacyPlantClaimKeys = []string{
	"allowed_payload_codes",
	"core_node_name",
	"payload_code",
	"reorder_point",
	"role",
	"swap_mode",
	"uop_capacity",
}

// oldCorePlantClaim is protocol.PlantClaim as an OLD CORE BINARY holds it —
// the seven fields above and nothing else. It is a copy on purpose: the point
// of the test that uses it is what a binary WITHOUT the new fields does with a
// payload that has them, and that binary cannot be simulated by the struct
// this package is currently compiling.
type oldCorePlantClaim struct {
	CoreNodeName        string    `json:"core_node_name"`
	Role                ClaimRole `json:"role"`
	SwapMode            SwapMode  `json:"swap_mode"`
	PayloadCode         string    `json:"payload_code"`
	AllowedPayloadCodes []string  `json:"allowed_payload_codes"`
	UOPCapacity         int       `json:"uop_capacity"`
	ReorderPoint        int       `json:"reorder_point"`
}

// jsonKeys returns the top-level object keys of an encoded value, sorted.
func jsonKeys(t *testing.T, b []byte) []string {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(b, &obj); err != nil {
		t.Fatalf("unmarshal into a key map: %v", err)
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// TestPlantClaim_ClaimReportingNoLegsEncodesToTheLegacyKeySet is the byte
// argument, stated as a key set so a failure names the field that broke it.
// A plant.claims message carries all the live claims of the process it names
// (PlantClaimsPublisher.reportFor), so a required (non-omitempty) leg field
// would put three more keys on every claim at every plant, including the
// plants that never configure a leg.
func TestPlantClaim_ClaimReportingNoLegsEncodesToTheLegacyKeySet(t *testing.T) {
	t.Parallel()
	c := PlantClaim{
		CoreNodeName:        "PLN_002",
		Role:                ClaimRoleConsume,
		SwapMode:            SwapModeSequential,
		PayloadCode:         "SYN-PART-A",
		AllowedPayloadCodes: []string{"SYN-PART-A"},
		UOPCapacity:         120,
		ReorderPoint:        30,
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if got := jsonKeys(t, b); !reflect.DeepEqual(got, legacyPlantClaimKeys) {
		t.Errorf("a claim reporting no legs encodes keys %v, want %v.\n"+
			"Every field added to PlantClaim must carry omitempty: this feed is one message "+
			"per process per spec edit plus an hourly snapshot, on a Pi, and a required field "+
			"bills every claim at every plant for a leg most of them never configure.",
			got, legacyPlantClaimKeys)
	}
}

// TestPlantClaim_OldEdgeReportDecodesToBlanks is the old-Edge-to-new-Core half
// of the rollout. The JSON below is what an Edge that has never heard of the
// leg fields sends; decoding it must succeed and must leave every field this
// Core knows about but the sender did not send at its zero value.
//
// Written as a whole-struct comparison against a literal rather than a
// field-by-field check, so a field added to PlantClaim without a wire default
// of "" shows up here as a diff instead of passing unexamined.
func TestPlantClaim_OldEdgeReportDecodesToBlanks(t *testing.T) {
	t.Parallel()
	const oldEdgeClaim = `{
		"core_node_name": "PLN_002",
		"role": "consume",
		"swap_mode": "sequential",
		"payload_code": "SYN-PART-A",
		"allowed_payload_codes": ["SYN-PART-A"],
		"uop_capacity": 120,
		"reorder_point": 30
	}`
	var got PlantClaim
	if err := json.Unmarshal([]byte(oldEdgeClaim), &got); err != nil {
		t.Fatalf("an old Edge's claim must decode without error: %v", err)
	}
	want := PlantClaim{
		CoreNodeName:        "PLN_002",
		Role:                ClaimRoleConsume,
		SwapMode:            SwapModeSequential,
		PayloadCode:         "SYN-PART-A",
		AllowedPayloadCodes: []string{"SYN-PART-A"},
		UOPCapacity:         120,
		ReorderPoint:        30,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("old Edge claim decoded to %+v, want %+v — an absent key must read as the "+
			"zero value (\"not reported\"), never as an error and never as a guess", got, want)
	}
}

// TestPlantClaim_NewEdgeReportIsAcceptedByAnOldCore is the other half, and the
// one that cannot be written against the current struct: it decodes a payload
// carrying the leg keys into oldCorePlantClaim, the struct a Core that has not
// been upgraded holds. encoding/json drops an unknown key, and the subject
// router's decode (router.RegisterSubject) does not refuse one, so the old
// Core keeps the seven fields it knows and never sees the three it does not.
func TestPlantClaim_NewEdgeReportIsAcceptedByAnOldCore(t *testing.T) {
	t.Parallel()
	const newEdgeClaim = `{
		"core_node_name": "PLN_002",
		"role": "consume",
		"swap_mode": "sequential",
		"payload_code": "SYN-PART-A",
		"allowed_payload_codes": ["SYN-PART-A"],
		"uop_capacity": 120,
		"reorder_point": 30,
		"inbound_source": "SMN_SYN_A",
		"outbound_destination": "SMN_SYN_B",
		"paired_core_node": "PLN_003"
	}`
	var got oldCorePlantClaim
	if err := json.Unmarshal([]byte(newEdgeClaim), &got); err != nil {
		t.Fatalf("a new Edge's claim must decode on an old Core without error: %v", err)
	}
	want := oldCorePlantClaim{
		CoreNodeName:        "PLN_002",
		Role:                ClaimRoleConsume,
		SwapMode:            SwapModeSequential,
		PayloadCode:         "SYN-PART-A",
		AllowedPayloadCodes: []string{"SYN-PART-A"},
		UOPCapacity:         120,
		ReorderPoint:        30,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("old Core decoded a new Edge's claim to %+v, want %+v — the unknown keys "+
			"must be dropped, and the known ones must survive beside them", got, want)
	}
}

// TestPlantClaim_AnOlderEdgesThirdPositionIsDroppedOnDecode is the mixed pair
// across the three-position press's removal: an Edge below schema v62 still
// sends second_paired_core_node, set on a press that has a third position, and
// this Core has no field for it. The claim decodes without error and keeps
// every field this Core knows; the third position alone is dropped. An Edge at
// v62 or later sends two-position presses only: v62 refuses the upgrade while a
// live claim names a third position (TestV62_ALiveThirdPositionRefusesTheUpgrade).
func TestPlantClaim_AnOlderEdgesThirdPositionIsDroppedOnDecode(t *testing.T) {
	t.Parallel()
	const olderEdgeClaim = `{
		"core_node_name": "PLN_001",
		"role": "produce",
		"swap_mode": "two_robot_press_index",
		"payload_code": "SYN-PART-A",
		"inbound_source": "SMN_SYN_A",
		"outbound_destination": "SMN_SYN_B",
		"paired_core_node": "PLN_002",
		"second_paired_core_node": "PLN_003"
	}`
	var got PlantClaim
	if err := json.Unmarshal([]byte(olderEdgeClaim), &got); err != nil {
		t.Fatalf("an older Edge's claim must decode without error: %v", err)
	}
	want := PlantClaim{
		CoreNodeName:        "PLN_001",
		Role:                ClaimRoleProduce,
		SwapMode:            SwapModeTwoRobotPressIndex,
		PayloadCode:         "SYN-PART-A",
		InboundSource:       "SMN_SYN_A",
		OutboundDestination: "SMN_SYN_B",
		PairedCoreNode:      "PLN_002",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("an older Edge's claim decoded to %+v, want %+v", got, want)
	}
}

// syntheticPressLineReport is a 12-claim process, shaped like a press line:
// three styles the cell can change over between, four claims each (two consume
// positions and two produce positions), all identifiers synthetic.
//
// It exists so the byte count below is taken on the shape the feed actually
// carries rather than on a single claim. Deterministic by construction —
// encoding/json writes struct fields in declaration order — so the encoded
// length is a number a test can pin.
func syntheticPressLineReport(withLegs func(i int) (string, string, string)) PlantClaimsReport {
	report := PlantClaimsReport{ProcessID: "SYN-PRESS-4", ConfigGen: 7}
	claim := 0
	for s := 0; s < 3; s++ {
		style := PlantClaimsStyle{
			StyleID: fmt.Sprintf("SYN-STYLE-%03d", s),
			Active:  s == 1,
		}
		for n := 0; n < 4; n++ {
			role, mode := ClaimRoleConsume, SwapModeSequential
			if n >= 2 {
				role, mode = ClaimRoleProduce, SwapModeTwoRobot
			}
			c := PlantClaim{
				CoreNodeName:        fmt.Sprintf("SYN-PLN_%03d", n),
				Role:                role,
				SwapMode:            mode,
				PayloadCode:         fmt.Sprintf("SYN-PART-%03d-%d", s, n),
				AllowedPayloadCodes: []string{fmt.Sprintf("SYN-PART-%03d-%d", s, n)},
				UOPCapacity:         120,
				ReorderPoint:        30,
			}
			if withLegs != nil {
				in, out, paired := withLegs(claim)
				applyPressLineLegs(&c, in, out, paired)
			}
			style.Claims = append(style.Claims, c)
			claim++
		}
		report.Styles = append(report.Styles, style)
	}
	return report
}

// pressLineLegs is the populated leg set the byte count uses — one synthetic
// supermarket each way and a two-position pairing, which is the heaviest shape
// a press cell configures.
func pressLineLegs(i int) (inbound, outbound, paired string) {
	return fmt.Sprintf("SYN-SMN_%03d", i),
		fmt.Sprintf("SYN-SMN_%03d", i+100),
		fmt.Sprintf("SYN-PLN_%03d", i+10)
}

// pressLineReportBytesUnset is the encoded size of syntheticPressLineReport
// with no claim reporting a leg: the shape every plant that never configures a
// leg sends. The populated case is paid by the cells that configure legs; this
// one is paid by every cell on every publish, so a required field added to
// PlantClaim, PlantClaimsStyle or PlantClaimsReport moves it.
// PIN: TestPlantClaimsReport_UnsetPressLineIsUnchangedOnTheWire
const pressLineReportBytesUnset = 2438

func TestPlantClaimsReport_UnsetPressLineIsUnchangedOnTheWire(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(syntheticPressLineReport(nil))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if len(b) != pressLineReportBytesUnset {
		t.Errorf("a 12-claim press line reporting no legs encodes to %d bytes, want %d.\n"+
			"Every claim in this feed is sent on every spec edit and every hourly snapshot, "+
			"from a Pi. If this grew, a field was added without omitempty and the whole fleet "+
			"is paying for it. If it shrank, say so in the commit — it is still a wire change.",
			len(b), pressLineReportBytesUnset)
	}
}

// applyPressLineLegs sets a claim's three leg fields for the byte-cost report.
func applyPressLineLegs(c *PlantClaim, inbound, outbound, paired string) {
	c.InboundSource, c.OutboundDestination = inbound, outbound
	c.PairedCoreNode = paired
}

// pressLineLegsByteDelta is what a fully-configured 12-claim press line costs
// over the same line reporting no legs — the bill a cell that actually
// configures its loop pays, once per publish of that process.
const pressLineLegsByteDelta = 1212

// TestPlantClaimsReport_PopulatedPressLineByteCost reports what the legs cost
// when a cell actually configures them, so the number is on the record rather
// than estimated. It is an equality check for the same reason as the one
// above: the delta is a fact about the wire, and a fact that drifts silently
// is not being measured.
func TestPlantClaimsReport_PopulatedPressLineByteCost(t *testing.T) {
	t.Parallel()
	unset, err := json.Marshal(syntheticPressLineReport(nil))
	if err != nil {
		t.Fatalf("marshal unset: %v", err)
	}
	populated, err := json.Marshal(syntheticPressLineReport(pressLineLegs))
	if err != nil {
		t.Fatalf("marshal populated: %v", err)
	}
	delta := len(populated) - len(unset)
	if delta != pressLineLegsByteDelta {
		t.Errorf("legs on all 12 claims cost %d bytes (%d → %d), want %d — "+
			"the per-process cost of this feed is a measured number, not an estimate",
			delta, len(unset), len(populated), pressLineLegsByteDelta)
	}
}
