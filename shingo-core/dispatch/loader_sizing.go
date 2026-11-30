package dispatch

import "fmt"

// loader_sizing.go sizes how many carriers a loader needs to reach its
// threshold. The guard on per-bin capacity sits inside the sizing, so a caller
// cannot reach the arithmetic without passing the precondition.

// SizingOutcome says what the sizing decided and why. Every value is a normal
// answer — none of them is an error — but they are distinguished because the
// caller logs them and because two of them mean "create nothing", which is a
// result a reader will otherwise mistake for a failure.
type SizingOutcome string

const (
	// SizingOK: a positive number of carriers is wanted.
	SizingOK SizingOutcome = "ok"
	// SizingAtThreshold: the loop is already at or above its threshold. Nothing
	// to do, and nothing wrong.
	SizingAtThreshold SizingOutcome = "at_threshold"
	// SizingNoCapacity: the payload has no per-bin capacity in the catalog, so
	// "how many bins" has no answer. A configuration error, not a demand signal.
	SizingNoCapacity SizingOutcome = "no_per_bin_capacity"
)

// BinsToReachThreshold answers how many full carriers of a payload it takes to
// bring a loop from currentUOP up to threshold, given how many units fit in
// one carrier. perBinCapacity comes from the payload catalog, never the loader
// (a supermarket-side loader carries 0); zero or negative is SizingNoCapacity,
// not a fallback to counting bins. A negative currentUOP is a broken ledger: the
// gap is sized from 0, and ordering continues, since material moved off the
// books is when the loop needs it. The result is a ceiling, not the count to
// create: what is on its way and the free windows bound it later.
func BinsToReachThreshold(threshold, currentUOP, perBinCapacity int) (bins int, outcome SizingOutcome, detail string) {
	if perBinCapacity <= 0 {
		return 0, SizingNoCapacity, fmt.Sprintf("payload has no per-bin capacity (uop_capacity=%d)", perBinCapacity)
	}
	current := currentUOP
	if current < 0 {
		current = 0
	}
	gap := threshold - current
	if gap <= 0 {
		return 0, SizingAtThreshold, fmt.Sprintf("currentUOP=%d already meets threshold=%d", currentUOP, threshold)
	}
	// Round up: a partial carrier's worth of shortfall still needs a carrier.
	return (gap + perBinCapacity - 1) / perBinCapacity, SizingOK, ""
}

// NegativeCurrentUOP reports whether a reading was clamped by the sizing above.
// Split out so the caller can log the clamp without re-deriving the rule, and so
// a change to what counts as a broken ledger happens in one place.
func NegativeCurrentUOP(currentUOP int) bool { return currentUOP < 0 }
