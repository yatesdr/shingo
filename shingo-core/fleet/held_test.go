package fleet

import (
	"errors"
	"fmt"
	"testing"
)

func seg(blocks ...OrderBlock) []OrderBlock { return blocks }

var (
	b2 = OrderBlock{BlockID: "v-b2", Location: "B", BinTask: "JackUnload"}
	b3 = OrderBlock{BlockID: "v-b3", Location: "W", BinTask: "Wait"}
)

func TestCompareHeld_NoneAllAndMismatch(t *testing.T) {
	head := HeldBlock{ID: "v-b1", Location: "A", BinTask: "JackLoad"}
	cases := []struct {
		name      string
		held      []HeldBlock
		segment   []OrderBlock
		want      Held
		wantBlock string
	}{
		{"nothing held", nil, seg(b2, b3), HeldNone, ""},
		{"only earlier blocks held", []HeldBlock{head}, seg(b2, b3), HeldNone, ""},
		{"every block held as sent", []HeldBlock{head, {ID: "v-b2", Location: "B", BinTask: "JackUnload"},
			{ID: "v-b3", Location: "W", BinTask: "Wait"}}, seg(b2, b3), HeldAll, ""},
		{"a fleet that reports no bin task", []HeldBlock{{ID: "v-b2", Location: "B"}, {ID: "v-b3", Location: "W"}},
			seg(b2, b3), HeldAll, ""},
		{"some held, some not", []HeldBlock{{ID: "v-b2", Location: "B", BinTask: "JackUnload"}}, seg(b2, b3),
			HeldMismatch, "v-b3"},
		{"held with another bin task", []HeldBlock{{ID: "v-b2", Location: "B", BinTask: "JackLoad"},
			{ID: "v-b3", Location: "W", BinTask: "Wait"}}, seg(b2, b3), HeldMismatch, "v-b2"},
		{"an empty segment holds nothing", []HeldBlock{head}, nil, HeldNone, ""},
	}
	for _, c := range cases {
		got := CompareHeld(c.held, c.segment)
		if got.Held != c.want || got.Block != c.wantBlock {
			t.Errorf("%s: got %v at %q (%s), want %v at %q", c.name, got.Held, got.Block, got.Why, c.want, c.wantBlock)
		}
		// Part is the one mismatch a fleet still applying the segment reads as
		// (dispatch's settleFailedAppend): some held as sent, the rest not.
		if want := c.name == "some held, some not"; got.Part != want {
			t.Errorf("%s: Part = %v, want %v", c.name, got.Part, want)
		}
	}
}

// Block ids are positional: a re-pointed plan re-cuts the same ids at other
// locations. Ids alone would read that as landed while the robot runs the old
// locations; the compare reads it as a disagreement naming the first block.
func TestCompareHeld_IDsAtAnotherLocationAreAMismatch(t *testing.T) {
	held := []HeldBlock{{ID: "v-b2", Location: "B", BinTask: "JackUnload"}, {ID: "v-b3", Location: "OLD-W", BinTask: "Wait"}}
	got := CompareHeld(held, seg(b2, b3))
	if got.Held != HeldMismatch {
		t.Fatalf("ids held at another location must be a mismatch, got %v", got.Held)
	}
	if got.Block != "v-b3" {
		t.Fatalf("the mismatch must name the first block that differs, got %q (%s)", got.Block, got.Why)
	}
}

func TestRefuseHeld_ATypedRefusalCarriesTheAnswer(t *testing.T) {
	if err := RefuseHeld("v", nil, seg(b2)); err != nil {
		t.Fatalf("a segment held nowhere is sent: %v", err)
	}
	err := fmt.Errorf("wrapped: %w", RefuseHeld("v", []HeldBlock{{ID: "v-b2", Location: "B"}}, seg(b2)))
	a, ok := AsHeld(err)
	if !ok || a.Held != HeldAll {
		t.Fatalf("a held segment's refusal must carry the compare's answer through a wrap; got %v %v", a, ok)
	}
	if _, ok := AsHeld(errors.New("timeout")); ok {
		t.Fatal("an error that is no HeldError carries no answer")
	}
}

type vendorRefusal struct{}

func (vendorRefusal) Error() string      { return "RDS error 60000: busy" }
func (vendorRefusal) VendorCode() int    { return 60000 }
func (vendorRefusal) VendorText() string { return "busy" }

func TestClearRefusal_OnlyAnAnswerOrANotSentIsClear(t *testing.T) {
	if !ClearRefusal(fmt.Errorf("append: %w", vendorRefusal{})) {
		t.Error("a refusal the fleet answered is clear")
	}
	if !ClearRefusal(fmt.Errorf("append: %w", NotSent(errors.New("no vehicle")))) {
		t.Error("a refusal raised before anything was sent is clear")
	}
	if ClearRefusal(errors.New("context deadline exceeded")) {
		t.Error("a timeout says nothing about whether the fleet took the call")
	}
}
