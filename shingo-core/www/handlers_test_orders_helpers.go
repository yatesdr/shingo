// handlers_test_orders_helpers.go — the swap orders the /test-orders complex
// forms send, shared by the Kafka and Direct submitters: one builder, so the
// two routes cannot send different swaps.
//
// THE STEPS ARE THE EDGE'S. The page has no step list of its own. A swap's
// orders are the Edge builders' steady legs for its mode, read from
// shared/parkvectors (written from those builders by shingo-edge/engine
// TestParkVectors_AreTheBuildersShapes), with the vectors' node names put onto
// the form's fields. The page's own lists, until 2026-11-28, were a different
// choreography: a set-down at the line before any lift, waits with no node and
// no owner, an empty set down inside the removal leg, and no Index Swap. Pinned
// by TestTestOrdersSwapsAreTheEdgesShapes.
//
// A swap the vectors do not hold is refused by name, never built here: the
// page sends what the Edge sends or nothing
// (TestTestOrdersSwapRefusesWhatTheEdgeDoesNotBuild). The staging dropoffs
// are declared exclusive because the Edge's are
// (TestEveryWwwStagingDropoffIsDeclared walks the page's orders for them).

package www

import (
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"shingo/protocol"
	"shingo/shared/parkvectors"
)

// complexSwapRequest is the /test-orders complex-order form, shared by both
// submission routes (Kafka publish and in-process dispatch). One named type
// rather than two anonymous ones, so the builder below can take it without
// re-declaring the field list at every seam.
//
// Role and PairedCoreNode are a claim's fields of the same names: the role
// picks fulls (consume) or empties (produce) in, and the paired core node is
// an Index Swap's back position. Leg picks which of a mode's orders to send
// where the Edge sends them at different times: blank is the swap's first
// (with its pair's other leg), "backfill" a Sequential A/B's Order B, which the
// Edge makes at Order A's release and so the page sends when asked.
type complexSwapRequest struct {
	CycleMode           protocol.SwapMode  `json:"cycle_mode"`
	Role                protocol.ClaimRole `json:"role"`
	Leg                 string             `json:"leg"`
	Location            string             `json:"location"`
	PairedCoreNode      string             `json:"paired_core_node"`
	InboundStaging      string             `json:"inbound_staging"`
	OutboundStaging     string             `json:"outbound_staging"`
	InboundSource       string             `json:"inbound_source"`
	OutboundDestination string             `json:"outbound_destination"`
	PayloadCode         string             `json:"payload_code"`
	Priority            int                `json:"priority"`
}

// pageRouting is the routing each role's swaps are read from: the one whose
// vectors give each form field a node of its own (the Edge's parkRoutings,
// shingo-edge/engine/park_vectors_test.go: source HOME, staging STAGE,
// destination OUT). The other routings share one node between two fields
// (staged's HOME is the source and the destination), so their steps cannot be
// put back onto a form that names each field.
var pageRouting = map[protocol.ClaimRole]string{
	protocol.ClaimRoleConsume: "home-fed",
	protocol.ClaimRoleProduce: "produce-home-fed",
}

// pagePart is the line's part in the vectors, the form's payload code.
const pagePart = "PART-X"

// formNode is the form's node for one of the vectors' node names, with the
// form field's JSON name; ok false for a name the form has no field for.
func (req complexSwapRequest) formNode(name string) (field, node string, ok bool) {
	switch name {
	case "LINE":
		return "location", req.Location, true
	case "PAIR":
		return "paired_core_node", req.PairedCoreNode, true
	case "HOME":
		return "inbound_source", req.InboundSource, true
	case "STAGE":
		return "inbound_staging", req.InboundStaging, true
	case "OSTAGE":
		return "outbound_staging", req.OutboundStaging, true
	case "OUT":
		return "outbound_destination", req.OutboundDestination, true
	}
	return "", "", false
}

// coreDecides are the fields the form may leave blank ("Core Decides"): a
// pickup there names no node and Core picks the bin, as it does for a 2-Robot
// Swap the Edge sends with no source. Every other field a swap's steps name is
// required, the outbound destination too: Core's intake refuses a set-down
// that names no node (dispatch/complex_intake.go, pinned by
// TestComplexIntake_RefusesASetDownThatNamesNoNode), and the Edge refuses the
// blank at REQUEST (requireOutboundDestination), so the form's "Core Decides"
// there, until 2026-11-28, could only ever be refused.
var coreDecides = map[string]bool{"inbound_source": true}

// pageLeg is one order of a page swap, as both routes send it: the direct
// route hands it to the dispatcher, the Kafka route publishes it.
type pageLeg struct {
	Label       string // what the page's answer calls this leg: supply or evac
	OrderUUID   string
	SiblingUUID string // the pair's other leg; "" for a leg sent alone
	ProcessNode string
	PayloadCode string
	Steps       []protocol.ComplexOrderStep
}

// buildPageSwap is the page's swap as the orders it sends: the vectors' steady
// leg the request names, with its pair's other leg when it has one, each put
// onto the form. An error is the request's fault, answered 400.
//
// BOTH UUIDS BEFORE EITHER ORDER, as the Edge's pair doors do: each leg of a
// pair names the other in its own request. With only the removal carrying a
// pointer, the supply reached intake as a solo order and went to the fleet
// before its removal existed. The legs go in the vectors' order, the Edge's.
func buildPageSwap(req complexSwapRequest) ([]pageLeg, error) {
	role := req.Role
	if role == "" {
		role = protocol.ClaimRoleConsume
	}
	routing, ok := pageRouting[role]
	if !ok {
		return nil, fmt.Errorf("invalid role %q: consume or produce", req.Role)
	}
	leg := req.Leg
	if leg == "" {
		leg = "A"
	}
	cases, err := parkvectors.Cases()
	if err != nil {
		return nil, err
	}
	var picked *parkvectors.Case
	modeKnown := false
	for i := range cases {
		c := &cases[i]
		if c.Config != routing || c.Phase != "steady" || c.Mode != string(req.CycleMode) {
			continue
		}
		modeKnown = true
		if c.Leg == leg {
			picked = c
		}
	}
	if !modeKnown {
		return nil, fmt.Errorf("invalid cycle_mode %q: the page sends only a swap the Edge builds", req.CycleMode)
	}
	if picked == nil {
		return nil, fmt.Errorf("invalid leg %q for %s", req.Leg, req.CycleMode)
	}
	var unit []parkvectors.Case
	uuids := map[string]string{}
	for _, c := range cases {
		if c.Config == routing && (c.Name == picked.Name || (picked.Sibling != "" && c.Name == picked.Sibling)) {
			unit = append(unit, c)
			uuids[c.Name] = uuid.New().String()
		}
	}
	legs := make([]pageLeg, 0, len(unit))
	for _, c := range unit {
		l, err := req.pageLeg(c, uuids)
		if err != nil {
			return nil, err
		}
		legs = append(legs, l)
	}
	if err := req.oneNode(unit); err != nil {
		return nil, err
	}
	return legs, nil
}

// oneNode refuses a swap whose form names one node in two of the fields its
// steps use, except the source and the destination. The vectors give each
// field a node of its own, and only that pair may share one and still be a
// swap the Edge builds: it is the vectors' staged routing (a loader's home
// feeds the line and takes the old bin back), step for step the page's with
// OUT read as HOME. Any other pair is not: a staging that is the source is
// the Edge's home-staging swap, which sends no fetch to stage, where the
// page's would set the bin down where it lifted it; two stagings, or a back
// position on the line, are swaps the Edge's save refuses. Pinned by
// TestTestOrdersSwapRefusesWhatTheEdgeDoesNotBuild.
func (req complexSwapRequest) oneNode(unit []parkvectors.Case) error {
	fieldAt := map[string]string{} // node -> the first field that named it
	for _, c := range unit {
		var steps []protocol.ComplexOrderStep
		if err := json.Unmarshal(c.Steps, &steps); err != nil {
			return fmt.Errorf("parkvectors %s: %w", c.Name, err)
		}
		for _, s := range steps {
			field, node, _ := req.formNode(s.Node)
			if node == "" {
				continue
			}
			prev, seen := fieldAt[node]
			if !seen {
				fieldAt[node] = field
				continue
			}
			sourceIsDestination := (prev == "inbound_source" && field == "outbound_destination") ||
				(prev == "outbound_destination" && field == "inbound_source")
			if prev != field && !sourceIsDestination {
				return fmt.Errorf("%s and %s are one node, %s: the page sends no swap for that", prev, field, node)
			}
		}
	}
	return nil
}

// pageLeg puts one vector leg onto the form: its steps' nodes and parts, its
// process node, and its partner's uuid.
func (req complexSwapRequest) pageLeg(c parkvectors.Case, uuids map[string]string) (pageLeg, error) {
	var steps []protocol.ComplexOrderStep
	if err := json.Unmarshal(c.Steps, &steps); err != nil {
		return pageLeg{}, fmt.Errorf("parkvectors %s: %w", c.Name, err)
	}
	for i := range steps {
		s := &steps[i]
		field, node, ok := req.formNode(s.Node)
		if !ok {
			return pageLeg{}, fmt.Errorf("%s names %q, which the form has no field for", c.Name, s.Node)
		}
		if node == "" && (!coreDecides[field] || s.Action == protocol.ActionWait) {
			return pageLeg{}, fmt.Errorf("%s is required for %s", field, req.CycleMode)
		}
		s.Node = node
		part, err := req.formPart(c.Name, s.PayloadCode)
		if err != nil {
			return pageLeg{}, err
		}
		s.PayloadCode = part
	}
	_, processNode, ok := req.formNode(c.ProcessNode)
	if !ok {
		return pageLeg{}, fmt.Errorf("%s serves %q, which the form has no field for", c.Name, c.ProcessNode)
	}
	part, err := req.formPart(c.Name, c.PayloadCode)
	if err != nil {
		return pageLeg{}, err
	}
	sibling := ""
	if c.Sibling != "" {
		if sibling, ok = uuids[c.Sibling]; !ok {
			return pageLeg{}, fmt.Errorf("%s names partner %s, which the vectors do not hold", c.Name, c.Sibling)
		}
	}
	label := "evac"
	if protocol.PlacesBinAt(steps, processNode) {
		label = "supply"
	}
	return pageLeg{Label: label, OrderUUID: uuids[c.Name], SiblingUUID: sibling, ProcessNode: processNode,
		PayloadCode: part, Steps: steps}, nil
}

// formPart is the form's payload code for a part the vectors name: the line's
// part is the form's, no part stays none, and any other (an incoming style's)
// is refused, since the form names one part.
func (req complexSwapRequest) formPart(leg, part string) (string, error) {
	switch part {
	case "":
		return "", nil
	case pagePart:
		return req.PayloadCode, nil
	}
	return "", fmt.Errorf("%s carries part %q, which the form does not name", leg, part)
}
