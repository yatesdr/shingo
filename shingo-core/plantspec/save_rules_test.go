package plantspec

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/shared/claimrules"
	"shingo/shared/saverules"
)

var updateSaveRules = flag.Bool("update-save-rules", false,
	"rewrite Core's column of shared/saverules/golden.json from the plant-spec checker")

// saveRulesPath is the shared golden, from this package's directory.
var saveRulesPath = filepath.Join("..", "..", "shared", "saverules", "golden.json")

// saveRulesPlant is validPlant with the golden's plant added: a spot as a
// station, a group as a zone of positions (no lanes, so it needs no wait
// point), a member as one of its positions, a loader home as the node of a
// loader claim. With no case's claim in it, it
// validates: a finding the checker gives with a case's claim added is about
// that claim, which is what the test asserts of every finding it reads.
func saveRulesPlant(t *testing.T, nodes []saverules.Node) *Plant {
	t.Helper()
	p := validPlant()
	zone := map[string]int{}
	for _, n := range nodes {
		switch n.Kind {
		case saverules.KindSpot:
			p.Stations = append(p.Stations, Station{Name: n.Name, Kind: "staging"})
		case saverules.KindGroup:
			zone[n.Name] = len(p.Zones)
			p.Zones = append(p.Zones, Zone{Name: n.Name, RetrieveAlgorithm: "FIFO", StoreAlgorithm: "DPTH"})
		case saverules.KindMember:
		default:
			t.Fatalf("golden node %s is a %q, which this test does not put in a plant spec: map the kind here", n.Name, n.Kind)
		}
	}
	for _, n := range nodes {
		if n.Kind != saverules.KindMember {
			continue
		}
		i, ok := zone[n.Group]
		if !ok {
			t.Fatalf("golden node %s is a member of %q, which is no group of the golden's", n.Name, n.Group)
		}
		p.Zones[i].Positions = append(p.Zones[i].Positions, Slot{Name: n.Name, Depth: 1})
	}
	// A loader home is a node a loader claim names: a produce loader's window
	// on it, which seeds the loader's home there.
	for _, n := range nodes {
		if n.LoaderHome {
			p.Claims = append(p.Claims, Claim{CoreNode: n.Name, Style: "STYLE-A", Role: "produce",
				SwapMode: "manual_swap", Payload: "PART-A", UOPCapacity: 1000, OutboundDestination: "SM-A"})
		}
	}
	if err := p.Validate(); err != nil {
		t.Fatalf("the golden's plant with no case's claim must validate, or a finding cannot be told to be the case's: %v", err)
	}
	return p
}

// coreSaveAnswer is the checker's answer for one case's claim under one type:
// the claim added to the plant, and every finding about it read for the
// claim fields its sentence names. The claim takes validPlant's style and
// part, which every case shares.
func coreSaveAnswer(t *testing.T, base *Plant, mode string, tc saverules.Case) string {
	t.Helper()
	p, c := *base, tc.Claim
	claim := Claim{
		CoreNode: c.CoreNode, Style: "STYLE-A", Role: c.Role, SwapMode: mode,
		Payload: "PART-A", UOPCapacity: 1000,
		InboundStaging: c.InboundStaging, OutboundStaging: c.OutboundStaging,
		InboundSource: c.InboundSource, OutboundDestination: c.OutboundDestination,
		PairedCoreNode: c.PairedCoreNode, KeepStagedNode: c.KeepStagedNode,
		RefillBy: protocol.RefillBy(c.RefillBy), ChangeoverEvacNodes: slices.Clone(c.ChangeoverEvacNodes),
		ChangeoverCarryoverDisposition: c.ChangeoverCarryoverDisposition,
		PartialDestination:             c.PartialDestination,
	}
	p.Claims = append(slices.Clone(base.Claims), claim)
	err := p.Validate()
	if err == nil {
		return saverules.OK
	}
	about := fmt.Sprintf("claim[%d] %s/%s: ", len(p.Claims)-1, claim.CoreNode, claim.Style)
	findings := strings.Split(err.Error(), "\n  - ")[1:]
	var fields []string
	for _, f := range findings {
		if !strings.HasPrefix(f, about) {
			t.Fatalf("%s / %s: the checker found %q, which is not about the case's claim; the golden's plant "+
				"must give no finding but the claim's", mode, tc.Name, f)
		}
		fields = append(fields, saverules.FieldsNamed(strings.TrimPrefix(f, about))...)
	}
	return saverules.Answer(true, fields)
}

// TestTableHas_IsTotal: the checker's map of a spec claim onto the shared table
// (Claim.tableHas) names every field the table has, either as one the spec
// declares (blank on an empty claim, set on a claim carrying every spec field)
// or as specless. A field the table gains fails here until the map says which,
// rather than being a field Core's checker silently never asks about.
func TestTableHas_IsTotal(t *testing.T) {
	t.Parallel()
	full := Claim{
		InboundStaging: "IN", OutboundStaging: "OUT", PairedCoreNode: "BACK", OutboundDestination: "DEST",
		InboundSource: "SRC", Payload: "PART-A", AllowedPayloads: []string{"PART-A"}, ReorderPoint: 1,
		AutoReorder: true, KeepStagedNode: "KEEP", ChangeoverEvacNodes: []string{"LINE"},
		ChangeoverCarryoverDisposition: "keep_lineside", RefillBy: protocol.RefillByIndexRobot,
		AutoConfirm: true, AutoPush: true, KeyRoute: []string{"P1"}, KeyTask: "load", PartialDestination: "PART",
	}
	for _, f := range claimrules.Fields() {
		blank, spec0 := Claim{}.tableHas(f)
		set, spec1 := full.tableHas(f)
		switch {
		case specless[f]:
			if spec0 || spec1 || blank || set {
				t.Errorf("%s is listed specless and tableHas still reads it", f)
			}
		case !spec0 || !spec1:
			t.Errorf("the shared table's %s is neither mapped by tableHas nor listed specless: say which", f)
		case blank:
			t.Errorf("an empty claim carries %s", f)
		case !set:
			t.Errorf("a claim carrying every spec field does not carry %s: map it to its spec key", f)
		}
	}
}

// TestSaveRules_CoresColumn is Core's half of the shared save-rules golden
// (shared/saverules): every swap type against every case, through the
// plant-spec checker, holds the file's core column. The Edge's half is
// shingo-edge/store TestSaveRules_TheEdgesColumns, beside it in the file.
func TestSaveRules_CoresColumn(t *testing.T) {
	t.Parallel()
	file, err := saverules.Load()
	if err != nil {
		t.Fatal(err)
	}
	base := saveRulesPlant(t, file.Nodes)
	got := file.Rendered(func(r *saverules.Row, c saverules.Case) {
		r.Core = coreSaveAnswer(t, base, r.Mode, c)
	})
	b, err := got.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if *updateSaveRules {
		if err := os.WriteFile(saveRulesPath, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if bytes.Equal(b, saverules.Raw()) {
		return
	}
	moved := saverules.Moved(file, got, saverules.ColumnCore)
	if len(moved) == 0 {
		moved = []string{"no answer moved: the file is not in its one form (saverules.Golden.Marshal)"}
	}
	t.Fatalf("shared/saverules/golden.json does not hold Core's plant-spec checker:\n  %s\n"+
		"A moved answer is a change to what a plant spec may declare. Regenerate Core's column and read each "+
		"moved row's edge columns beside it; a new disagreement with the Edge is named in the commit:\n"+
		"  cd shingo-core && go test ./plantspec/ -run TestSaveRules_CoresColumn -update-save-rules",
		strings.Join(moved, "\n  "))
}
