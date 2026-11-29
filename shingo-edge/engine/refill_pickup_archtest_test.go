package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestArch_InboundPickupUsesRefillPickup makes refillPickup's own claim true.
//
// Its comment declares it "the ONE way to express fetch a fresh carrier from
// the inbound source" and says every builder opening a leg at InboundSource
// must use it. Five builders in material_orders.go did not: they wrote a raw
// buildStep("pickup", claim.InboundSource) and took the Empty flag from a
// post-hoc markInboundEmpty pass in BuildSwapDispatch. Three of the five also
// carried their own Role == Produce guard; two carried nothing and were correct
// only because a caller fixed them up.
//
// That is the arrangement the constructor was written to abolish — an invariant
// living at the leaf instead of at the boundary — and git log -S markInboundEmpty
// records it being re-added to one more builder after each floor stall, seven
// times.
//
// GO CANNOT MAKE THIS UNWRITEABLE. buildStep is already unexported and every
// bypass was in the same file, so there is no visibility boundary left to move
// and no rung-5 fix to reach for. A structural grep is the strongest rung
// actually available, which is what this is.
//
// Same shape as uop/archtest_test.go: os.WalkDir plus a substring check.
func TestArch_InboundPickupUsesRefillPickup(t *testing.T) {
	t.Parallel()
	root := edgeRoot(t)
	// The needle is a raw pickup step built at an inbound source. refillPickup's
	// own body is the one legitimate occurrence.
	const needle = `buildStep("pickup", claim.InboundSource)`
	const inRefillPickup = `buildStep("pickup", toClaim.InboundSource)`

	var bad []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		rel, _ := filepath.Rel(root, path)
		for i, line := range strings.Split(string(data), "\n") {
			// A comment may name the pattern in order to forbid it, and this
			// test's own subject is a comment describing the raw form.
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			if strings.Contains(line, needle) {
				bad = append(bad, rel+":"+itoaLine(i+1))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	if len(bad) > 0 {
		t.Errorf("a leg opens at InboundSource without refillPickup:\n  %s\n\n"+
			"Use refillPickup(fromClaim, claim) — nil fromClaim in steady state. A raw pickup "+
			"there asks Core for a FULL bin of the incoming part inside the empty-carrier "+
			"supermarket, which no inventory can satisfy, so the order parks and retries until "+
			"somebody cancels it. That is Hopkinsville PLN_03/PLN_06.\n\n"+
			"The sole legitimate site is refillPickup's own body, which reads %q.",
			strings.Join(bad, "\n  "), inRefillPickup)
	}
}

// TestArch_SwapTypeComparisonsStayPut is the guard of brief M's M5: code
// outside the swap door asks a fact (flowspec.Facts, NodeClaim.ABPartner,
// WorksSecondPosition, FeedsForward, ParksOldBin), not a type name. It counts,
// in every non-test Go file of shingo-edge, the lines that compare a swap type
// (an == or != against a SwapMode constant, a case or a switch on one,
// IsPressIndex(), the press-position marker) and holds each file to the count
// below: a file that gains one, or a file not listed that has one, fails. A
// file whose count falls fails too, so the list is lowered with it.
//
// Its reach, said so it is not read as more: shingo-edge's Go only. Not the
// screens' JavaScript and templates, not Core, not the protocol module, not
// shared (the save rules' rows, shared/claimrules, which flowspec aliases; the
// swap types' words, shared/swapwords, which SwapModeWord reads); not
// IsLoaderNode (a loader card is a node kind, not a swap fact) nor
// IsTwoRobot (the fact "two legs released together", flowspec.Facts'
// ReleasedAsPair reads it). Comment lines and func declarations are skipped.
// The listed files are the door (material_orders.go, swap_dispatch.go,
// changeover_planner.go), the save rules' readers and their words
// (claim_validation.go, claims.go, the recipe wording), and the
// readers that mean the Index type itself (rule 9 and the press pass in
// changeover.go and operator_changeover_plan.go, the inverted role labels in
// station_views.go, IsPressIndex's own body) or a Sequential trip's timing
// (flow_steady.go, sequential_backfill.go).
func TestArch_SwapTypeComparisonsStayPut(t *testing.T) {
	t.Parallel()
	allowed := map[string]int{
		"domain/claim_validation.go":         5,
		"domain/process.go":                  3,
		"domain/recipe_groups.go":            1,
		"domain/recipe_spots.go":             2,
		"domain/recipe_spots_grouped.go":     1,
		"engine/changeover.go":               5,
		"engine/changeover_planner.go":       2,
		"engine/flow_steady.go":              1,
		"engine/material_orders.go":          6,
		"engine/operator_changeover_plan.go": 1,
		"engine/sequential_backfill.go":      1,
		"engine/swap_dispatch.go":            4,
		"store/processes/claims.go":          2,
		"store/station_views.go":             1,
	}
	cmp := regexp.MustCompile(`(==|!=) *(protocol\.|domain\.|flowspec\.)?SwapMode[A-Z]|case [^:]*SwapMode[A-Z]|` +
		`IsPressIndex\(\)|(==|!=) *pressPositionSwapMode|case pressPositionSwapMode|switch [^{]*SwapMode`)
	root := edgeRoot(t)
	got := map[string]int{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		for _, line := range strings.Split(string(data), "\n") {
			s := strings.TrimSpace(line)
			if strings.HasPrefix(s, "//") || strings.HasPrefix(s, "func ") {
				continue
			}
			if cmp.MatchString(line) {
				got[rel]++
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	files := map[string]bool{}
	for f := range got {
		files[f] = true
	}
	for f := range allowed {
		files[f] = true
	}
	var off []string
	for f := range files {
		if got[f] != allowed[f] {
			off = append(off, fmt.Sprintf("%s: %d comparisons of a swap type, the list says %d", f, got[f], allowed[f]))
		}
	}
	sort.Strings(off)
	if len(off) > 0 {
		t.Errorf("a swap type is compared where the list does not say:\n  %s\n\nOutside the swap door, ask a fact "+
			"(flowspec.FactsOf; NodeClaim.ABPartner, WorksSecondPosition, FeedsForward, ParksOldBin) instead of the "+
			"type; a new type is then a row in flowspec's facts table and an arm in the door (engine swapAt). If a "+
			"count fell, lower it here; if one must rise, say in the commit why the reader means the type itself.",
			strings.Join(off, "\n  "))
	}
}

func itoaLine(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
