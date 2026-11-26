package dispatch

import (
	"testing"

	"shingo/protocol"
)

// homeAcceptsCarrier is the whole of the payload gate's decision, and every
// input except one is a reason to ALLOW. Table-driven rather than a handful of
// named tests because the failure mode that matters is a future edit flipping
// one of the fail-open arms closed: an over-eager guard here sends every
// ordinary swap return to buffer and exhausts the pool within a shift, which is
// a worse outage than the one the guard exists to prevent.
func TestHomeAcceptsCarrier(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		homePin string
		carrier string
		known   bool
		want    bool
		because string
	}{
		{
			name: "match", homePin: "PART-X", carrier: "PART-X", known: true, want: true,
			because: "the ordinary case: a carrier going back to its own home",
		},
		{
			name: "mismatch", homePin: "PART-X", carrier: "PART-Y", known: true, want: false,
			because: "THE ONE REFUSAL — SPR 2026-09-03, a 74871 carrier onto 63145's home",
		},
		{
			name: "unpinned home takes anything", homePin: "", carrier: "PART-Y", known: true, want: true,
			because: "a buffer or unassigned position has no opinion and never had one",
		},
		{
			name: "spent carrier holds its home", homePin: "PART-X", carrier: "", known: true, want: true,
			because: "payload is CLEARED on release; this is the most common return in the plant",
		},
		{
			name: "unreadable carrier fails open", homePin: "PART-X", carrier: "", known: false, want: true,
			because: "diverting on an unread fact trades a rare wrong park for a common one",
		},
		{
			name: "unreadable with a stale value fails open", homePin: "PART-X", carrier: "PART-Y", known: false, want: true,
			because: "known=false disqualifies the value entirely; it must not be compared",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := homeAcceptsCarrier(tc.homePin, tc.carrier, tc.known); got != tc.want {
				t.Errorf("homeAcceptsCarrier(%q, %q, %v) = %v, want %v — %s",
					tc.homePin, tc.carrier, tc.known, got, tc.want, tc.because)
			}
		})
	}
}

// liftOrigin names the lift that first picked up the cart a set-down carries
// (carrierPayloadFor reads that cart). A return leg opens with a station WAIT
// at the line and only then picks up, so "first step" and "first pickup" are
// different steps; and a trip that carries two carts sets each down where it
// was lifted for, so "the trip's first pickup" is the wrong cart for its later
// set-down.
func TestLiftOrigin(t *testing.T) {
	t.Parallel()
	p := func(n string) resolvedStep { return resolvedStep{Action: protocol.ActionPickup, Node: n} }
	d := func(n string) resolvedStep { return resolvedStep{Action: protocol.ActionDropoff, Node: n} }
	w := func(n string) resolvedStep { return resolvedStep{Action: protocol.ActionWait, Node: n} }
	// staged/single_robot/changeover/B, as the Edge builds it.
	partChange := []resolvedStep{p("HOME-B"), d("STAGE"), w("LINE"), p("LINE"), d("OSTAGE"), p("STAGE"), d("LINE"),
		p("OSTAGE"), d("HOME")}
	tests := []struct {
		name  string
		steps []resolvedStep
		at    int
		want  string
	}{
		{name: "return leg skips the leading wait", steps: []resolvedStep{w("LINE"), p("LINE"), d("HOME")}, at: 2,
			want: "LINE"},
		{name: "supply leg picks at the home", steps: []resolvedStep{p("HOME"), d("LINE")}, at: 1, want: "HOME"},
		{name: "a re-collect carries the cart it set down", steps: []resolvedStep{p("HOME"), d("STAGE"), w("STAGE"),
			p("STAGE"), d("LINE")}, at: 4, want: "HOME"},
		{name: "a part change sets the line's old cart down last", steps: partChange, at: 8, want: "LINE"},
		{name: "a part change sets the new part's full on the line", steps: partChange, at: 6, want: "HOME-B"},
		{name: "nothing in hand", steps: []resolvedStep{d("HOME")}, at: 0, want: ""},
		{name: "a node-less pickup is not an answer", steps: []resolvedStep{{Action: protocol.ActionPickup},
			p("HOME"), d("LINE")}, at: 2, want: "HOME"},
		{name: "empty plan", steps: nil, at: 0, want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ""
			if o := liftOrigin(tc.steps, tc.at); o >= 0 {
				got = tc.steps[o].Node
			}
			if got != tc.want {
				t.Errorf("liftOrigin(step %d) lifted at %q, want %q", tc.at, got, tc.want)
			}
		})
	}
}
