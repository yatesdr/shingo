package domain

import (
	"strings"
	"testing"

	"shingo/protocol"
)

func keyRouteClaim(route []string, task string) NodeClaimInput {
	return NodeClaimInput{
		StyleID:             1,
		CoreNodeName:        "PRESS_A",
		Role:                protocol.ClaimRoleProduce,
		SwapMode:            protocol.SwapModeTwoRobot,
		PayloadCode:         "WIDGET-A",
		InboundStaging:      "STG_A",
		OutboundStaging:     "STG_B",
		InboundSource:       "MARKET",
		OutboundDestination: "MARKET",
		KeyRoute:            &route,
		KeyTask:             &task,
	}
}

// mappedPoints is the context a key route is validated against: the vendor
// map's point set, not Core's node list, which holds only the APs Shingo gave
// a job to and no corridor waypoint. A fixture built on KnownCoreNodes would
// stay green while the check refused correct routes.
func mappedPoints(names ...string) ClaimNodeContext {
	set := map[string]bool{}
	for _, n := range names {
		set[n] = true
	}
	return ClaimNodeContext{Checked: true, KnownScenePoints: set}
}

// theUsualMap is the fixture most cases want: the claim's own nodes plus a
// couple of aisle points, all mapped.
func theUsualMap() ClaimNodeContext {
	return mappedPoints("PRESS_A", "AISLE_1", "AISLE_2", "STG_A", "STG_B", "MARKET")
}

func findingsFor(findings []FieldError, field string) []string {
	var out []string
	for _, f := range findings {
		if f.Field == field {
			out = append(out, f.Severity+": "+f.Message)
		}
	}
	return out
}

// TestValidateNodeClaim_KeyRoutePointMustResolve pins that a route point the
// map does not hold is refused, not warned: per the vendor, such a point ends
// the robot's waybill the moment the order is issued.
func TestValidateNodeClaim_KeyRoutePointMustResolve(t *testing.T) {
	t.Parallel()
	in := keyRouteClaim([]string{"AISLE_1", "NOPE"}, "")
	findings := ValidateNodeClaim(in, theUsualMap())
	got := findingsFor(findings, "key_route")
	if len(got) != 1 {
		t.Fatalf("want exactly one key_route finding (the unresolvable point); got %v", got)
	}
	if !strings.Contains(got[0], "NOPE") {
		t.Errorf("the finding must name the point that failed; got %q", got[0])
	}
	if !HasErrors(findings) {
		t.Error("an unresolvable point must REFUSE the save — a warning here is a robot that stops on issue")
	}
}

// TestValidateNodeClaim_KeyRouteAcceptsAPlainWaypoint pins the primary use of a
// key route: a corridor waypoint on the map, which is no node, saves. The
// fixture's node list leaves the waypoint out on purpose.
//
// Scar: validated against Core's node list, a waypoint was refused with a
// sentence that read like a configuration error: confident and unactionable.
func TestValidateNodeClaim_KeyRouteAcceptsAPlainWaypoint(t *testing.T) {
	t.Parallel()
	in := keyRouteClaim([]string{"WP_AISLE_N"}, "")
	ctx := mappedPoints("PRESS_A", "WP_AISLE_N", "STG_A", "STG_B", "MARKET")
	// Core's node list does NOT contain the waypoint, and must not need to.
	ctx.KnownCoreNodes = map[string]bool{
		"PRESS_A": true, "STG_A": true, "STG_B": true, "MARKET": true,
	}
	findings := ValidateNodeClaim(in, ctx)
	if got := findingsFor(findings, "key_route"); len(got) != 0 {
		t.Errorf("a mapped waypoint is a valid route point; got %v", got)
	}
	if HasErrors(findings) {
		t.Error("refusing a real map point is the defect this unit exists to fix")
	}
}

// TestValidateNodeClaim_KeyRouteDegradesWhenTheMapIsUnknown pins that an empty
// point set (no map received: a fresh Edge, a restart, a Kafka gap, a Core that
// sends no scene) saves with a warning: not a refusal, which would block setup
// when it is most likely being done, and not silence, which would read as a
// route that was verified.
func TestValidateNodeClaim_KeyRouteDegradesWhenTheMapIsUnknown(t *testing.T) {
	t.Parallel()
	in := keyRouteClaim([]string{"ANYTHING", "AT_ALL"}, "")
	for _, tc := range []struct {
		name string
		ctx  ClaimNodeContext
	}{
		{"never looked", ClaimNodeContext{}},
		{"looked, map empty", ClaimNodeContext{Checked: true, KnownScenePoints: map[string]bool{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			findings := ValidateNodeClaim(in, tc.ctx)
			got := findingsFor(findings, "key_route")
			if len(got) != 2 {
				t.Fatalf("want one unverified warning per point; got %v", got)
			}
			for _, f := range got {
				if !strings.HasPrefix(f, SeverityWarning+":") {
					t.Errorf("finding %q must be a warning — the save proceeds", f)
				}
			}
			if HasErrors(findings) {
				t.Error("a map we could not read must not refuse the save")
			}
		})
	}
}

// TestValidateNodeClaim_KeyRouteMatchesMapPointsExactly pins the exact match: a
// key route is handed to the fleet verbatim and the scene holds instance names
// as SEER does, so the bare-name fallback node names take (correct there,
// since the Edge keys on bare child names) would accept a suffix such as "L1"
// for "SMG_01.L1", a name the fleet will not recognise.
func TestValidateNodeClaim_KeyRouteMatchesMapPointsExactly(t *testing.T) {
	t.Parallel()
	in := keyRouteClaim([]string{"L1"}, "")
	if got := findingsFor(ValidateNodeClaim(in, mappedPoints("SMG_01.L1")), "key_route"); len(got) != 1 {
		t.Fatalf("a suffix of a mapped point is not that point; got %v", got)
	}
	exact := keyRouteClaim([]string{"SMG_01.L1"}, "")
	if got := findingsFor(ValidateNodeClaim(exact, mappedPoints("SMG_01.L1")), "key_route"); len(got) != 0 {
		t.Errorf("the point's own instance name must resolve; got %v", got)
	}
}

func TestValidateNodeClaim_KeyRouteRejections(t *testing.T) {
	t.Parallel()
	known := theUsualMap()
	for _, tc := range []struct {
		name  string
		in    NodeClaimInput
		field string
		want  string
	}{
		// The robot's own position, which the vendor forbids in keyRoute.
		// Asserted on its own sentence: the resolution check would also quote
		// "SELF_POSITION" back, so a name-only assertion passes without this rule.
		{"self position", keyRouteClaim([]string{"SELF_POSITION"}, ""), "key_route", "never valid in a key route"},
		// Not a vendor rule — a repeat is how a mis-click renders. Kept as a
		// refusal: keyRoute constrains the path between a source and a
		// destination, so a revisit is a routing RESULT, not an input.
		{"duplicate point", keyRouteClaim([]string{"AISLE_1", "AISLE_1"}, ""), "key_route", "more than once"},
		{"blank point", keyRouteClaim([]string{"AISLE_1", "  "}, ""), "key_route", "blank"},
		// The vendor's literals only, though nothing forwards key_task.
		{"bad key task", keyRouteClaim(nil, "sideways"), "key_task", "load"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			findings := ValidateNodeClaim(tc.in, known)
			got := findingsFor(findings, tc.field)
			if len(got) == 0 {
				t.Fatalf("want a %s finding; got none", tc.field)
			}
			if !strings.Contains(got[0], tc.want) {
				t.Errorf("finding %q does not mention %q", got[0], tc.want)
			}
			if !HasErrors(findings) {
				t.Error("must refuse, not warn")
			}
		})
	}
}

// A manual_swap loader does not drive, so it has nothing to route. The editor
// hides the fieldset for it; this is the same rule on the server, where the
// HTTP API and an import also arrive.
func TestValidateNodeClaim_KeyRouteRefusedForManualSwap(t *testing.T) {
	t.Parallel()
	in := keyRouteClaim([]string{"AISLE_1"}, "")
	in.SwapMode = protocol.SwapModeManualSwap
	in.InboundStaging, in.OutboundStaging = "", ""
	if got := findingsFor(ValidateNodeClaim(in, mappedPoints("AISLE_1")), "key_route"); len(got) == 0 {
		t.Error("a loader has no route to configure")
	}
}

// TestValidateNodeClaim_NoRouteIsSilent pins the ordinary case: a claim with no
// route draws no key-route finding, so the editor says nothing about it.
func TestValidateNodeClaim_NoRouteIsSilent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   NodeClaimInput
	}{
		{"nil route, no task", keyRouteClaim(nil, "")},
		{"empty route", keyRouteClaim([]string{}, "")},
		{"a valid route", keyRouteClaim([]string{"AISLE_1", "AISLE_2"}, "load")},
		{"unload", keyRouteClaim(nil, "unload")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			findings := ValidateNodeClaim(tc.in, theUsualMap())
			if got := append(findingsFor(findings, "key_route"), findingsFor(findings, "key_task")...); len(got) != 0 {
				t.Errorf("want silence; got %v", got)
			}
		})
	}
}
