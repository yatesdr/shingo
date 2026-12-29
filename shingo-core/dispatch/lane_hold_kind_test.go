package dispatch

import (
	"errors"
	"testing"

	"shingocore/store/reservations"
)

// TestClassifyLaneHoldCause_AForeignDigRowIsADig pins the three-row precedence
// table in classifyLaneHoldCause's doc. The hold asked is the shared outbound
// row, which another order's outbound row shares, so a foreign dig row is what
// refuses it and it reads as a dig whatever its tag; any other foreign row is
// traffic. The classifier is pure, so the unreadable case can be handed to it.
//
// MUTATION: return CauseLaneHeldDig only for a row tagged as an excavation; the
// untagged-dig sub-test fails.
func TestClassifyLaneHoldCause_AForeignDigRowIsADig(t *testing.T) {
	t.Parallel()

	const self = int64(7)
	excavation := func(owner int64) reservations.MouthHold {
		return reservations.MouthHold{OrderID: owner, Mode: reservations.ModeDig, ReservedBy: reservations.ByExcavation}
	}
	gateDig := func(owner int64) reservations.MouthHold {
		return reservations.MouthHold{OrderID: owner, Mode: reservations.ModeDig, ReservedBy: reservations.BySourceLock}
	}
	sourceHold := func(owner int64) reservations.MouthHold {
		return reservations.MouthHold{OrderID: owner, Mode: reservations.ModeOutbound, ReservedBy: reservations.BySourceLock}
	}
	traffic := func(owner int64) reservations.MouthHold {
		return reservations.MouthHold{OrderID: owner, Mode: reservations.ModeInbound}
	}

	cases := []struct {
		name  string
		reads []laneHoldRead
		want  QueueCause
		why   string
	}{
		{
			name:  "a foreign excavation is a dig",
			reads: []laneHoldRead{{rows: []reservations.MouthHold{excavation(11)}}},
			want:  CauseLaneHeldDig,
			why:   "a reshuffle really is working this lane",
		},
		{
			name:  "a foreign dig row the gate tagged is a dig too",
			reads: []laneHoldRead{{rows: []reservations.MouthHold{gateDig(11)}}},
			want:  CauseLaneHeldDig,
			why: "no door writes one now, but a row left from before an in-lane move took the shared " +
				"hold still holds the lane whole, and the refusal is a dig's",
		},
		{
			name:  "another order's shared source hold is traffic, not a dig",
			reads: []laneHoldRead{{rows: []reservations.MouthHold{sourceHold(11)}}},
			want:  CauseLaneHeldTraffic,
			why: "an outbound row shares with the outbound ask; beside a refusal it is not the " +
				"refuser, and naming it as one would send an engineer to a pull that held nothing back",
		},
		{
			name:  "a holder of another mode is traffic",
			reads: []laneHoldRead{{rows: []reservations.MouthHold{traffic(11)}}},
			want:  CauseLaneHeldTraffic,
			why:   "a different-mode holder refuses without a dig",
		},
		{
			name:  "the order's OWN rows are not a conflict",
			reads: []laneHoldRead{{rows: []reservations.MouthHold{excavation(self), gateDig(self)}}},
			want:  CauseLaneHeldTraffic,
			why:   "the owner exemption",
		},
		{
			name: "a dig on a LATER lane still wins over another lane's source hold",
			reads: []laneHoldRead{
				{rows: []reservations.MouthHold{sourceHold(11)}},
				{rows: []reservations.MouthHold{excavation(12)}},
			},
			want: CauseLaneHeldDig,
			why: "a dig SEEN is the strongest fact available and must not depend on which lane the " +
				"gathering loop happened to read first",
		},
		{
			name: "a dig still wins over an unreadable sibling",
			reads: []laneHoldRead{
				{err: errors.New("read failed")},
				{rows: []reservations.MouthHold{excavation(12)}},
			},
			want: CauseLaneHeldDig,
			why:  "reporting unreadable there would hide an answer we actually have",
		},
		{
			name: "unreadable outranks traffic",
			reads: []laneHoldRead{
				{rows: []reservations.MouthHold{sourceHold(11)}},
				{err: errors.New("read failed")},
			},
			want: CauseLaneHeldUnreadable,
			why: "a lane that could not be read may hold a dig, and 'we cannot tell' must not be " +
				"reported as the weaker definite answer",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := classifyLaneHoldCause(self, tc.reads); got != tc.want {
				t.Errorf("classifyLaneHoldCause = %q, want %q — %s", got, tc.want, tc.why)
			}
		})
	}
}
