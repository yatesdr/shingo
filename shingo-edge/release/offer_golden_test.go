package release

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cnt is a seat's count.
func cnt(v int) *int { return &v }

type offerRow struct {
	name   string
	facts  OfferFacts
	before string
}

var offerRows = []offerRow{
	{"steady swap, per-order RELEASE, consume, count 30", OfferFacts{Lifts: true, SetsDown: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks steady pull=SYN-PART keypad buttons=release_partial,bin_empty"},
	{"steady swap, per-order RELEASE, consume, count 0", OfferFacts{Lifts: true, SetsDown: true, Count: cnt(0), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks steady pull=SYN-PART buttons=release_empty"},
	{"steady swap, per-order RELEASE, produce, count 30", OfferFacts{Lifts: true, SetsDown: true, Count: cnt(30), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"steady swap, per-order RELEASE, produce, count 0", OfferFacts{Lifts: true, SetsDown: true, Count: cnt(0), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"steady two_robot, pair click, consume, count 30", OfferFacts{Lifts: true, SetsDown: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks steady pull=SYN-PART keypad buttons=release_partial,bin_empty"},
	{"steady two_robot, pair click, consume, count 0", OfferFacts{Lifts: true, SetsDown: true, Count: cnt(0), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks steady pull=SYN-PART buttons=release_empty"},
	{"steady two_robot, pair click, produce, count 30", OfferFacts{Lifts: true, SetsDown: true, Count: cnt(30), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"steady two_robot, pair click, produce, count 0", OfferFacts{Lifts: true, SetsDown: true, Count: cnt(0), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"steady two_robot supply, per-order RELEASE, consume, count 30", OfferFacts{SetsDown: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks steady pull=SYN-PART keypad buttons=release_partial,bin_empty"},
	{"steady two_robot supply, per-order RELEASE, consume, count 0", OfferFacts{SetsDown: true, Count: cnt(0), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks steady pull=SYN-PART buttons=release_empty"},
	{"steady two_robot supply, per-order RELEASE, produce, count 30", OfferFacts{SetsDown: true, Count: cnt(30), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"steady two_robot supply, per-order RELEASE, produce, count 0", OfferFacts{SetsDown: true, Count: cnt(0), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"part change, tile RELEASE: READY, consume, count 30", OfferFacts{Lifts: true, SetsDown: true, Changeover: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks returns keypad buttons=release_partial,bin_empty"},
	{"part change, tile RELEASE: READY, consume, count 0", OfferFacts{Lifts: true, SetsDown: true, Changeover: true, Count: cnt(0), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks returns buttons=release_empty"},
	{"part change, tile RELEASE: READY, produce, count 30", OfferFacts{Lifts: true, SetsDown: true, Changeover: true, Count: cnt(30), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"part change, tile RELEASE: READY, produce, count 0", OfferFacts{Lifts: true, SetsDown: true, Changeover: true, Count: cnt(0), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"part change two_robot supply, per-order RELEASE, consume, count 30", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks steady pull=SYN-PART keypad buttons=release_partial,bin_empty"},
	{"part change two_robot supply, per-order RELEASE, consume, count 0", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(0), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks steady pull=SYN-PART buttons=release_empty"},
	{"part change two_robot supply, per-order RELEASE, produce, count 30", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(30), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"part change two_robot supply, per-order RELEASE, produce, count 0", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(0), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"part change, pair click, consume, count 30", OfferFacts{Lifts: true, SetsDown: true, Changeover: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks steady pull=SYN-PART keypad buttons=release_partial,bin_empty"},
	{"part change, pair click, consume, count 0", OfferFacts{Lifts: true, SetsDown: true, Changeover: true, Count: cnt(0), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks steady pull=SYN-PART buttons=release_empty"},
	{"part change, pair click, produce, count 30", OfferFacts{Lifts: true, SetsDown: true, Changeover: true, Count: cnt(30), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"part change, pair click, produce, count 0", OfferFacts{Lifts: true, SetsDown: true, Changeover: true, Count: cnt(0), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"carry-over, tile RELEASE: TOOLING DONE, consume, count 30", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks sets_down keypad buttons=release_partial,bin_empty"},
	{"carry-over, tile RELEASE: TOOLING DONE, consume, count 0", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(0), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks sets_down buttons=release_empty"},
	{"carry-over, tile RELEASE: TOOLING DONE, produce, count 30", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(30), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"carry-over, tile RELEASE: TOOLING DONE, produce, count 0", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(0), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"carry-over, per-order RELEASE, consume, count 30", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks sets_down keypad buttons=release_partial,bin_empty"},
	{"carry-over, per-order RELEASE, consume, count 0", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(0), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks sets_down buttons=release_empty"},
	{"carry-over, per-order RELEASE, produce, count 30", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(30), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"carry-over, per-order RELEASE, produce, count 0", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(0), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"tool change, tile RELEASE: TOOLING DONE, consume, count 30", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks sets_down keypad buttons=release_partial,bin_empty"},
	{"tool change, tile RELEASE: TOOLING DONE, consume, count 0", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(0), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks sets_down buttons=release_empty"},
	{"tool change, tile RELEASE: TOOLING DONE, produce, count 30", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(30), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"tool change, tile RELEASE: TOOLING DONE, produce, count 0", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(0), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"tool change, per-order RELEASE, consume, count 30", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks sets_down keypad buttons=release_partial,bin_empty"},
	{"tool change, per-order RELEASE, consume, count 0", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(0), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks sets_down buttons=release_empty"},
	{"tool change, per-order RELEASE, produce, count 30", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(30), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"tool change, per-order RELEASE, produce, count 0", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(0), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"held one_robot, tile RELEASE: READY, consume, count 30", OfferFacts{Lifts: true, Changeover: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks returns keypad buttons=release_partial,bin_empty"},
	{"held one_robot, tile RELEASE: READY, consume, count 0", OfferFacts{Lifts: true, Changeover: true, Count: cnt(0), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks returns buttons=release_empty"},
	{"held one_robot, tile RELEASE: READY, produce, count 30", OfferFacts{Lifts: true, Changeover: true, Count: cnt(30), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"held one_robot, tile RELEASE: READY, produce, count 0", OfferFacts{Lifts: true, Changeover: true, Count: cnt(0), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"held one_robot, tile RELEASE: TOOLING DONE, consume, count 30", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks sets_down keypad buttons=release_partial,bin_empty"},
	{"held one_robot, tile RELEASE: TOOLING DONE, consume, count 0", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(0), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks sets_down buttons=release_empty"},
	{"held one_robot, tile RELEASE: TOOLING DONE, produce, count 30", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(30), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"held one_robot, tile RELEASE: TOOLING DONE, produce, count 0", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(0), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"held one_robot TOOLING DONE, per-order RELEASE, consume, count 30", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks steady pull=SYN-PART keypad buttons=release_partial,bin_empty"},
	{"held one_robot TOOLING DONE, per-order RELEASE, consume, count 0", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(0), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks steady pull=SYN-PART buttons=release_empty"},
	{"held one_robot TOOLING DONE, per-order RELEASE, produce, count 30", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(30), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"held one_robot TOOLING DONE, per-order RELEASE, produce, count 0", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(0), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"held two_robot, tile RELEASE: TOOLING DONE, consume, count 30", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks sets_down keypad buttons=release_partial,bin_empty"},
	{"held two_robot, tile RELEASE: TOOLING DONE, consume, count 0", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(0), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks sets_down buttons=release_empty"},
	{"held two_robot, tile RELEASE: TOOLING DONE, produce, count 30", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(30), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"held two_robot, tile RELEASE: TOOLING DONE, produce, count 0", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(0), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"held two_robot supply READY, per-order RELEASE, consume, count 30", OfferFacts{Changeover: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks steady pull=SYN-PART keypad buttons=release_partial,bin_empty"},
	{"held two_robot supply READY, per-order RELEASE, consume, count 0", OfferFacts{Changeover: true, Count: cnt(0), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks steady pull=SYN-PART buttons=release_empty"},
	{"held two_robot supply READY, per-order RELEASE, produce, count 30", OfferFacts{Changeover: true, Count: cnt(30), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"held two_robot supply READY, per-order RELEASE, produce, count 0", OfferFacts{Changeover: true, Count: cnt(0), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"drop, tile RELEASE: READY, consume, count 30", OfferFacts{Lifts: true, Changeover: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks returns keypad buttons=release_partial,bin_empty"},
	{"drop, tile RELEASE: READY, consume, count 0", OfferFacts{Lifts: true, Changeover: true, Count: cnt(0), Role: "consume", Parts: []string{"SYN-PART"}},
		"asks returns buttons=release_empty"},
	{"drop, tile RELEASE: READY, produce, count 30", OfferFacts{Lifts: true, Changeover: true, Count: cnt(30), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"drop, tile RELEASE: READY, produce, count 0", OfferFacts{Lifts: true, Changeover: true, Count: cnt(0), Role: "produce", Parts: []string{"SYN-PART"}},
		"posts release"},
	{"steady swap, per-order RELEASE, consume, count 0, no payloads", OfferFacts{Lifts: true, SetsDown: true, Count: cnt(0), Role: "consume"},
		"posts release_empty"},
	{"part change, tile RELEASE: READY, consume, count 0, no payloads", OfferFacts{Lifts: true, SetsDown: true, Changeover: true, Count: cnt(0), Role: "consume"},
		"posts release_empty"},
	{"carry-over, tile RELEASE: TOOLING DONE, consume, count 0, no payloads", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(0), Role: "consume"},
		"posts release_empty"},
	{"held one_robot, tile RELEASE: TOOLING DONE, consume, count 0, no payloads", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(0), Role: "consume"},
		"posts release_empty"},
	{"steady swap, per-order RELEASE, consume, count 30, no payloads", OfferFacts{Lifts: true, SetsDown: true, Count: cnt(30), Role: "consume"},
		"asks steady pull=none keypad buttons=release_partial,bin_empty"},
	{"steady swap, per-order RELEASE, consume, count unknown", OfferFacts{Lifts: true, SetsDown: true, Role: "consume", Parts: []string{"SYN-PART"}},
		"asks steady pull=SYN-PART buttons=release_empty"},
	{"steady swap, per-order RELEASE, consume, count unknown, no payloads", OfferFacts{Lifts: true, SetsDown: true, Role: "consume"},
		"asks steady pull=none buttons=release_empty"},
	{"steady swap, per-order RELEASE, no claim, count 30, no payloads", OfferFacts{Lifts: true, SetsDown: true, Count: cnt(30)},
		"asks steady pull=none keypad buttons=release_partial,bin_empty"},
	{"part change, tile RELEASE: READY, no claim, count 0, no payloads", OfferFacts{Lifts: true, SetsDown: true, Changeover: true, Count: cnt(0)},
		"asks returns buttons=release_empty"},
	{"steady swap, per-order RELEASE, produce, count 20, RELEASE SHORT", OfferFacts{Lifts: true, SetsDown: true, Count: cnt(20), Role: "produce", Short: true, Parts: []string{"SYN-PART"}},
		"asks short buttons=release_full"},
	{"steady two_robot, pair click, produce, count 20, RELEASE SHORT", OfferFacts{Lifts: true, SetsDown: true, Count: cnt(20), Role: "produce", Short: true, Parts: []string{"SYN-PART"}},
		"asks short buttons=release_full"},
	{"part change, tile RELEASE: READY, produce, count 20, RELEASE SHORT", OfferFacts{Lifts: true, SetsDown: true, Changeover: true, Count: cnt(20), Role: "produce", Short: true, Parts: []string{"SYN-PART"}},
		"posts release"},
	{"tool change, per-order RELEASE, produce, count 20, RELEASE SHORT", OfferFacts{SetsDown: true, Changeover: true, Count: cnt(20), Role: "produce", Short: true, Parts: []string{"SYN-PART"}},
		"asks short buttons=release_full"},
	{"steady swap, per-order RELEASE, consume, count 30, two payloads", OfferFacts{Lifts: true, SetsDown: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART", "SYN-PART-B"}},
		"asks steady pull=SYN-PART,SYN-PART-B keypad buttons=release_partial,bin_empty"},
	{"steady swap, per-order RELEASE, consume, count 30 of 300", OfferFacts{Lifts: true, SetsDown: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART"}, Capacity: 300},
		"asks steady pull=SYN-PART keypad buttons=release_partial,bin_empty"},
	{"steady swap, per-order RELEASE, consume, count 31 of 300", OfferFacts{Lifts: true, SetsDown: true, Count: cnt(31), Role: "consume", Parts: []string{"SYN-PART"}, Capacity: 300},
		"asks steady pull=SYN-PART keypad buttons=release_partial,bin_empty"},
	{"steady swap, per-order RELEASE, consume, count 0 of 300", OfferFacts{Lifts: true, SetsDown: true, Count: cnt(0), Role: "consume", Parts: []string{"SYN-PART"}, Capacity: 300},
		"asks steady pull=SYN-PART buttons=release_empty"},
	{"steady swap, per-order RELEASE, consume, count unknown, of 300", OfferFacts{Lifts: true, SetsDown: true, Role: "consume", Parts: []string{"SYN-PART"}, Capacity: 300},
		"asks steady pull=SYN-PART buttons=release_empty"},
	{"part change, tile RELEASE: READY, consume, count 300 of 300", OfferFacts{Lifts: true, SetsDown: true, Changeover: true, Count: cnt(300), Role: "consume", Parts: []string{"SYN-PART"}, Capacity: 300},
		"asks returns keypad buttons=release_partial,bin_empty"},
	{"part change, tile RELEASE: READY, consume, count 30, two payloads", OfferFacts{Lifts: true, SetsDown: true, Changeover: true, Count: cnt(30), Role: "consume", Parts: []string{"SYN-PART", "SYN-PART-B"}},
		"asks returns keypad buttons=release_partial,bin_empty"},
}

func renderOffer(o Offer) string {
	var b []string
	for _, x := range o.Buttons {
		b = append(b, string(x))
	}
	if !o.Asks {
		return "posts " + strings.Join(b, ",")
	}
	out := []string{"asks", string(o.Header)}
	if o.Pull {
		parts := "none"
		if len(o.Parts) > 0 {
			parts = strings.Join(o.Parts, ",")
		}
		if o.PullAsks {
			parts += "(asks first)"
		}
		out = append(out, "pull="+parts)
	}
	if o.Count {
		out = append(out, "keypad")
	}
	return strings.Join(append(out, "buttons="+strings.Join(b, ",")), " ")
}

// TestOfferGolden pins OfferFor over named facts: shape x release x count above
// 0 or 0 x role, and the rows the brief's questions need. Each row carries the
// page's answer before, recorded from operator-release.js at the base through
// its own functions, beside OfferFor's, so a row that moved says so. "posts B"
// is one outcome posted at the press; "asks H" opens the screen with header H,
// "pull=" PULL PARTS and its chips, "keypad" the count on RELEASE PARTIAL,
// "buttons=" the answers. Regenerate with:
//
//	go test ./release -run TestOfferGolden -update
//
// Scar: a pull at a changeover left the parts uncounted on a stranded pile
// while the cart was wiped as empty and came back as new stock.
func TestOfferGolden(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	b.WriteString("# The release offer over named facts (release/offer_golden_test.go): the page's\n")
	b.WriteString("# answer before (recorded from operator-release.js at the base) and OfferFor's.\n")
	moved := 0
	for _, r := range offerRows {
		after := renderOffer(OfferFor(r.facts))
		mark := ""
		if after != r.before {
			mark, moved = "  (moved)", moved+1
		}
		fmt.Fprintf(&b, "\n%s\n    before: %s\n    after:  %s%s\n", r.name, r.before, after, mark)
	}
	fmt.Fprintf(&b, "\n# %d rows, %d moved\n", len(offerRows), moved)
	got := b.String()
	path := filepath.Join("testdata", "offer.golden")
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s (run with -update to create it): %v", path, err)
	}
	if string(want) != got {
		t.Errorf("the offers moved from %s; if the change is intended, run with -update and review the diff.\n%s",
			path, got)
	}
}

// TestOffer_TakesCountIsAButtonThatStatesOne: the door applies a press's count
// only where the offer takes one, and a lone RELEASE takes none.
func TestOffer_TakesCountIsAButtonThatStatesOne(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		buttons []Button
		want    bool
	}{
		{[]Button{ButtonRelease}, false},
		{[]Button{ButtonReleaseFull}, false},
		{[]Button{ButtonReleaseEmpty}, true},
		{[]Button{ButtonReleasePartial, ButtonBinEmpty}, true},
		{[]Button{ButtonBinEmpty}, true},
	} {
		if got := (Offer{Buttons: c.buttons}).TakesCount(); got != c.want {
			t.Errorf("%v: TakesCount = %v, want %v", c.buttons, got, c.want)
		}
	}
}
