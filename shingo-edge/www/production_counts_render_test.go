package www

import (
	"bytes"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store"
)

// TestProductionCountsRenderInUoP: the Production page's counts read as every
// count does: at ratio 8 the UoP, the parts small beside it; at ratio 1 the
// count as it was, and no new attribute. Rows: a manual_swap position's count,
// the View button's ratio for a held partial's words, and a Lineside Buckets
// pile.
func TestProductionCountsRenderInUoP(t *testing.T) {
	t.Parallel()
	set := edgePageSet(t)
	bin := int64(5)
	manifest := `{"items":[{"part_number":"P"}]}`
	body := func(ratio int) string {
		claim := &domain.NodeClaim{PayloadCode: "P", SwapMode: "manual_swap", PiecesPerCycle: ratio, UOPCapacity: 800}
		view := store.StationNodeView{
			Node:        domain.Node{ID: 1, Name: "N1"},
			Runtime:     &domain.RuntimeState{ActiveBinID: &bin, RemainingUOPCached: 404},
			ActiveClaim: claim,
			BinState:    &domain.NodeBinState{BinLabel: "B1", Occupied: true, Manifest: &manifest},
		}
		var b bytes.Buffer
		data := map[string]any{"StationViews": []domain.OperatorStationView{{Nodes: []store.StationNodeView{view}}}}
		if err := set.ExecuteTemplate(&b, "production-body", data); err != nil {
			t.Fatalf("render production-body at %d: %v", ratio, err)
		}
		return b.String()
	}
	at8, at1 := body(8), body(1)
	if !strings.Contains(at8, `<strong>50</strong> <span class="text-muted">404 parts</span>`) {
		t.Errorf("at 8 the manual_swap count does not read 50 UoP with its parts beside it:\n%s", at8)
	}
	if !strings.Contains(at8, `data-uop-ratio="8" title="View bin contents"`) {
		t.Errorf("at 8 the View button does not carry the ratio for its held partial's words:\n%s", at8)
	}
	if !strings.Contains(at1, `<strong>404</strong>`) || strings.Contains(at1, "404 parts") ||
		strings.Contains(at1, `data-uop-ratio="1" title="View bin contents"`) {
		t.Errorf("at 1 the row is not the one it was:\n%s", at1)
	}

	pile := func(ratio int) string {
		var b bytes.Buffer
		row := linesideBucketRow{BucketID: 1, NodeName: "N1", PayloadCode: "P", Qty: 404, State: "active", Ratio: ratio}
		if err := set.ExecuteTemplate(&b, "production.html", map[string]any{"LinesideRows": []linesideBucketRow{row}}); err != nil {
			t.Fatalf("render production.html at %d: %v", ratio, err)
		}
		return b.String()
	}
	if got := pile(8); !strings.Contains(got, `class="mono">50 <span class="text-muted">404 parts</span></td>`) {
		t.Errorf("at 8 the lineside pile does not read 50 UoP with its parts beside it")
	}
	if got := pile(1); !strings.Contains(got, `class="mono">404</td>`) {
		t.Errorf("at 1 the lineside pile does not read 404 as it did")
	}
}

// TestProduction_APositionNamesWhatItsBinHolds: a position whose bin holds
// another part than its claim's names that part in the Production page's part
// column, and the claim's as the part it needs, as the station's tile does
// (StationNodeView.Part); one whose bin is its claim's part names the claim's.
func TestProduction_APositionNamesWhatItsBinHolds(t *testing.T) {
	t.Parallel()
	set := edgePageSet(t)
	partCell := func(binPart string) string {
		view := store.StationNodeView{
			Node:        domain.Node{ID: 1, Name: "N1"},
			ActiveClaim: &domain.NodeClaim{PayloadCode: "PART-WANTED", Role: "consume", SwapMode: "two_robot"},
			BinPart:     binPart,
		}
		var b bytes.Buffer
		data := map[string]any{"StationViews": []domain.OperatorStationView{{Nodes: []store.StationNodeView{view}}}}
		if err := set.ExecuteTemplate(&b, "production-body", data); err != nil {
			t.Fatalf("render production-body: %v", err)
		}
		m := regexp.MustCompile(`consume</span>\s*([^<\n]*\S)`).FindStringSubmatch(b.String())
		if m == nil {
			t.Fatalf("the row has no part column:\n%s", b.String())
		}
		return m[1]
	}
	if got := partCell("PART-HELD"); got != "PART-HELD (needs PART-WANTED)" {
		t.Errorf("a position holding another part's bin reads %q, want PART-HELD, what the bin holds, "+
			"needing PART-WANTED", got)
	}
	if got := partCell(""); got != "PART-WANTED" {
		t.Errorf("a position holding its claim's part reads %q, want PART-WANTED", got)
	}
}

// TestProduction_ALoaderRowCarriesWhatItDrew: the row of a loader's tile carries
// what a Request Empty says its page drew (production.js reSeen), and a line's
// row carries nothing.
func TestProduction_ALoaderRowCarriesWhatItDrew(t *testing.T) {
	t.Parallel()
	loader := domain.StationNodeView{Node: domain.Node{ID: 3, CoreNodeName: "W1"}, Loader: &domain.TileLoader{}, Orders: []domain.Order{{ID: 9}}}
	line := domain.StationNodeView{Node: domain.Node{ID: 4, CoreNodeName: "N1"}}
	var b bytes.Buffer
	testutil.MustNoErr(t, edgePageSet(t).ExecuteTemplate(&b, "production-body", map[string]any{
		"StationViews": []domain.OperatorStationView{{Nodes: []domain.StationNodeView{loader, line}}}}), "render production-body")
	want := `data-loader-tile="{&#34;node_id&#34;:3,&#34;node&#34;:&#34;W1&#34;,&#34;bin_id&#34;:null,&#34;orders&#34;:[9]}"`
	if got := regexp.MustCompile(`data-loader-tile="[^"]*"`).FindAllString(b.String(), -1); len(got) != 1 || got[0] != want {
		t.Errorf("the rows carry %v, want the loader's alone: %s", got, want)
	}
}
