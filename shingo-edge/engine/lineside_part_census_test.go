package engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// lineside_part_census_test.go — the Edge does not guess what is on a spot to
// choose where a carrier goes. It aims every leg at the outbound of the claim
// the leg is for; Core holds the bin and sends a carrier of another part to its
// own claim's outbound at the lift (shingo-core dispatch's by-contents choice).
//
// The lineside part (what Core said the carrier on a node is) stays, for the
// board, the tick and the changeover's done rule. Every reader is named here
// with what it uses it for, found by parsing, so a new one that aims a leg by
// it has to arrive here and say so.

// TestCensus_NoLegIsAimedByTheLinesidePart pins the readers of the lineside
// part, and that the deleted aim is gone.
func TestCensus_NoLegIsAimedByTheLinesidePart(t *testing.T) {
	t.Parallel()
	readers := map[string]string{
		"engine/count_rule_input.go:seatInput":                "the tick: the cart's part, as the count rule reads it",
		"engine/handler_bin_landed.go:HandleBinLanded":        "a landing: records what Core says the carrier is",
		"engine/handler_bin_landed.go:landRepair":             "a seat repair's landing: records what Core says the carrier is",
		"engine/handler_uop_adjustment.go:takeCount":          "a count adjustment: against the carrier's own part",
		"engine/handler_uop_adjustment.go:recordDeclaredPart": "a person's load or clear: records the part it names",
		"engine/lineside_carrier_doorway.go:boundCarrier":     "the doorway's writer: what a bind records",
		"engine/lineside_carrier_doorway.go:chargeNaming":     "the doorway's writer: what a stroke filling an empty of another part records",
		"engine/count_fence.go:seatPressed":                   "a LOAD, a CLEAR or a home's clear: records the part the press left",
		"engine/acts.go:answerAct":                            "a press of the log answered: records the part it left, with the row that ends it",
		"engine/acts.go:holding":                              "a consume stroke, a tile or a RELEASE behind a press that waits: the part the press left",
		"engine/release_commit.go:commitMaterial":             "the Material page's move carries the carrier's own part; it is aimed at the claim's outbound",
		"engine/swap_leg_role.go:nodeStateOf":                 "the changeover's done rule: a node already holding the incoming part",
		"service/station_serves.go:servedHave":                "the board: what the station has",
		"store/processes/processes.go:scanRuntime":            "the runtime row's scan",
		"domain/process.go:PartRecorded":                      "the domain's accessor",
		"domain/process.go:SeatPart":                          "the seat's part: the carrier a tick counts on, and the ratio it draws and reads at",
		"domain/process.go:RecordsOtherPart":                  "a carrier recorded as another part: none of the claim's part on hand for auto-reorder, and the sim's bin-done",
		"domain/process.go:HoldsAnotherPartsParts":            "a production bin holding another part's parts: auto-reorder asks for its position at once",
		"domain/process.go:EmptyOfAnotherPart":                "an empty production bin of another part: the stroke that fills it records it as the claim's part",
	}
	gone := []string{"residentEvacDest", "withResidentEvacDest", "aimEvacsAtResidentHome", "ClaimForLinesidePayload"}

	var got []string
	declared := map[string]string{}
	fset := token.NewFileSet()
	err := filepath.Walk("..", func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, p, nil, 0)
		if perr != nil {
			return perr
		}
		rel := strings.TrimPrefix(filepath.ToSlash(p), "../")
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			if slices.Contains(gone, fd.Name.Name) {
				declared[fd.Name.Name] = rel
			}
			ast.Inspect(fd, func(n ast.Node) bool {
				if se, ok := n.(*ast.SelectorExpr); ok && (se.Sel.Name == "LinesidePayloadCode" || se.Sel.Name == "LinesidePayloadKnown") {
					if site := rel + ":" + fd.Name.Name; !slices.Contains(got, site) {
						got = append(got, site)
					}
				}
				return true
			})
		}
		return nil
	})
	testutil.MustNoErr(t, err, "walk the module")
	for name, at := range declared {
		t.Errorf("%s is declared again in %s: the Edge aims a leg at its claim's outbound, and Core sends a "+
			"carrier of another part home", name, at)
	}
	slices.Sort(got)
	var want []string
	for k := range readers {
		want = append(want, k)
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		var extra, missing []string
		for _, g := range got {
			if _, ok := readers[g]; !ok {
				extra = append(extra, g)
			}
		}
		for _, w := range want {
			if !slices.Contains(got, w) {
				missing = append(missing, w)
			}
		}
		t.Errorf("the readers of the lineside part moved.\n  in the tree, not named: %v\n  named, not in the tree: %v\n"+
			"A new reader says here what it uses the part for. One that chooses where a carrier goes belongs in Core, "+
			"which holds the bin.", extra, missing)
	}
}
