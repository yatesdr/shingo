package fleet

import (
	"errors"
	"fmt"
)

// HeldBlock is one block a fleet order holds, as the fleet reports it: the id
// Core sent, its location, and its bin task where the fleet reports one ("" for
// a fleet that does not). Finished blocks are held too: a segment the robot has
// already driven is still a segment the fleet took.
type HeldBlock struct {
	ID       string
	Location string
	BinTask  string
}

// Held is what a fleet order holds of a segment about to be sent.
type Held int

const (
	// HeldNone: the order holds none of the segment's block ids. Sending it is
	// a fresh append.
	HeldNone Held = iota
	// HeldAll: the order holds every block of the segment as it would be sent,
	// id, location and bin task. The append landed before.
	HeldAll
	// HeldMismatch: anything else. Some ids and not others, or an id at another
	// location or with another bin task: block ids are positional
	// (<vendor order>-b<n>), and a re-pointed plan re-uses them, so an id alone
	// does not say the fleet holds this segment. A person settles it.
	HeldMismatch
)

// HeldAnswer is CompareHeld's answer. On HeldMismatch, Block is the first block
// of the segment that differs and Why says how; both are empty otherwise. Part:
// the mismatch is the order holding some of the segment's blocks, each as it
// would be sent, and none of the rest, as when the fleet is still applying it.
type HeldAnswer struct {
	Held  Held
	Block string
	Why   string
	Part  bool
}

// String is the answer in a sentence for a log line, an audit row or a cause.
func (a HeldAnswer) String() string {
	switch a.Held {
	case HeldNone:
		return "the fleet holds none of the segment"
	case HeldAll:
		return "the fleet holds every block of the segment as sent"
	default:
		return fmt.Sprintf("the fleet's blocks disagree with the segment at block %s: %s", a.Block, a.Why)
	}
}

// CompareHeld is the one compare of what a fleet order holds with a segment
// about to be sent, by block id and location, and bin task where the fleet
// reports one. The SEER adapter, the simulator and testdb.MockBackend refuse a
// repeat through it, and dispatch settles an owed segment through it. An empty
// segment (a mark-complete) holds nothing to compare: HeldNone.
// PIN: TestCompareHeld_IDsAtAnotherLocationAreAMismatch
func CompareHeld(held []HeldBlock, segment []OrderBlock) HeldAnswer {
	byID := make(map[string]HeldBlock, len(held))
	for _, h := range held {
		if _, dup := byID[h.ID]; !dup {
			byID[h.ID] = h
		}
	}
	firstMissing := ""
	found, differs := 0, HeldAnswer{}
	for _, b := range segment {
		h, ok := byID[b.BlockID]
		if !ok {
			if firstMissing == "" {
				firstMissing = b.BlockID
			}
			continue
		}
		found++
		if differs.Block != "" {
			continue
		}
		switch {
		case h.Location != b.Location:
			differs = HeldAnswer{Held: HeldMismatch, Block: b.BlockID,
				Why: fmt.Sprintf("held at %s, the segment sends it to %s", h.Location, b.Location)}
		case h.BinTask != "" && h.BinTask != b.BinTask:
			differs = HeldAnswer{Held: HeldMismatch, Block: b.BlockID,
				Why: fmt.Sprintf("held with bin task %s, the segment sends %s", h.BinTask, b.BinTask)}
		}
	}
	switch {
	case found == 0:
		return HeldAnswer{Held: HeldNone}
	case differs.Block != "":
		return differs
	case found < len(segment):
		return HeldAnswer{Held: HeldMismatch, Block: firstMissing, Part: true,
			Why: fmt.Sprintf("not held, while %d of the segment's %d blocks are", found, len(segment))}
	}
	return HeldAnswer{Held: HeldAll}
}

// SegmentReader is the optional backend capability of reading the blocks a
// fleet order holds, finished ones included. Dispatch reads it to settle a
// segment Core may already have sent: after a fleet error that is not a clear
// refusal, when the robot reports parking at a wait, and at boot. A backend
// without it cannot be settled against: the answer is "not known".
type SegmentReader interface {
	HeldBlocks(vendorOrderID string) ([]HeldBlock, error)
}

// HeldError is a fleet refusing a segment because the order already holds
// some of it (CompareHeld answered HeldAll or HeldMismatch). Nothing of the
// call was added. On HeldAll the append had landed before, and the caller's
// record is what is behind.
type HeldError struct {
	VendorOrderID string
	Answer        HeldAnswer
}

func (e *HeldError) Error() string {
	return fmt.Sprintf("fleet order %s refused the segment, nothing added: %s", e.VendorOrderID, e.Answer)
}

// AsHeld reports the compare's answer when err is a HeldError.
func AsHeld(err error) (HeldAnswer, bool) {
	if h, ok := errors.AsType[*HeldError](err); ok {
		return h.Answer, true
	}
	return HeldAnswer{}, false
}

// RefuseHeld is the refusal every backend gives a segment the order already
// holds any of: nil when it holds none (send it), else a HeldError.
func RefuseHeld(vendorOrderID string, held []HeldBlock, segment []OrderBlock) error {
	if a := CompareHeld(held, segment); a.Held != HeldNone {
		return &HeldError{VendorOrderID: vendorOrderID, Answer: a}
	}
	return nil
}

// NotSentError is a backend's refusal raised before anything reached the
// fleet: the SEER adapter's vehicle read failing or naming no robot, the
// simulator holding no such order. Like a VendorError it says for certain the
// fleet did not take the call.
type NotSentError struct{ Err error }

func (e NotSentError) Error() string { return e.Err.Error() }
func (e NotSentError) Unwrap() error { return e.Err }

// NotSent marks err as raised before anything was sent.
func NotSent(err error) error { return NotSentError{Err: err} }

// ClearRefusal reports whether err says for certain the fleet did not take the
// call: the fleet answered (VendorError) or nothing was sent (NotSentError).
// Anything else, a timeout or a dropped connection, leaves the outcome to a
// read of what the fleet holds. A HeldError is answered by its own compare.
// PIN: TestClearRefusal_OnlyAnAnswerOrANotSentIsClear
func ClearRefusal(err error) bool {
	var ve VendorError
	var ns NotSentError
	return errors.As(err, &ve) || errors.As(err, &ns)
}
