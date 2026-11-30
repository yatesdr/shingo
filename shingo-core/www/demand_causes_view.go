package www

import (
	"fmt"
	"sort"
	"strings"

	"shingo/protocol"
	"shingocore/domain"
)

// Cause classification for the demand-episodes page: why an episode's cost
// ratio reads as it does, from what became of its child orders. Pure functions
// of (status, vendor id, counts); the categories map as
//
//   - legitimate consumption → confirmed, delivered          (OutcomeConsumed)
//   - orders dying           → skipped; failed               (OutcomeSkipped, OutcomeFailed)
//   - re-arm churn           → cancelled with no vendor id   (OutcomeCancelledEarly, a proxy)
//   - corrupt denominator    → not this column: the Expected and Ratio cells say it
//
// The cause prints a name and a ring, not a .chip-* pill, whose fill mixes its
// own label colour and so cannot pass both contrast floors. The proxy reads the
// orders row only (order_history per child is the cost the aggregate avoids) and
// is sound one way: every re-arm cancel has no vendor id, not every cancel
// without one is a re-arm, so it says "Cancelled early".
// PIN: TestReArmProxySeparatesPreFromPostDispatchCancels

// OutcomeClass is what became of one child order.
type OutcomeClass string

const (
	// OutcomeConsumed — the order did its job. This is the healthy case and the
	// one that explains nothing about a bad ratio.
	OutcomeConsumed OutcomeClass = "consumed"

	// OutcomeSkipped — protocol's "the work was never needed" terminal. On a
	// demand episode this is the sourcing story: the finder had no bin, so the
	// order was never needed by the time anyone looked. queue_cause carries
	// which finder tier gave up (finder-group-empty, finder-pool-empty,
	// finder-node-empty, finder-plant-empty).
	OutcomeSkipped OutcomeClass = "skipped"

	// OutcomeFailed — attempted and ended badly. Kept apart from skipped
	// because "never needed" and "tried and broke" are opposite findings.
	OutcomeFailed OutcomeClass = "failed"

	// OutcomeCancelledEarly — cancelled with no vendor order id. THE PROXY.
	// Named for what it measures, not for the hypothesis it supports.
	OutcomeCancelledEarly OutcomeClass = "cancelled_early"

	// OutcomeCancelledLate — cancelled after the vendor acknowledged it. The
	// half the proxy excludes with certainty.
	OutcomeCancelledLate OutcomeClass = "cancelled_late"

	// OutcomeLive — any non-terminal status. Derived from protocol.IsTerminal
	// rather than enumerated, so a status added to the protocol lands here
	// automatically instead of falling through to Other and reading as a data
	// defect.
	OutcomeLive OutcomeClass = "live"

	// OutcomeOther — a status string this build does not recognise at all.
	//
	// The same third state ClosedBySummary.Other keeps, for the same reason: a
	// summary that silently dropped unknown values would under-report the total
	// and make every share wrong. An unrecognised value is not an absent one.
	OutcomeOther OutcomeClass = "other"
)

// Label is the outcome's PRINTED name — the channel that is not colour.
func (o OutcomeClass) Label() string {
	switch o {
	case OutcomeConsumed:
		return "Consumed"
	case OutcomeSkipped:
		return "Never sourced"
	case OutcomeFailed:
		return "Failed"
	case OutcomeCancelledEarly:
		return "Cancelled early"
	case OutcomeCancelledLate:
		return "Cancelled in flight"
	case OutcomeLive:
		return "Still running"
	case OutcomeOther:
		return "Unrecognised"
	default:
		// An unrecognised class renders as itself.
		return humanizeUnknown(string(o))
	}
}

// ClassifyChild places one child order in exactly one outcome.
//
// TAKES THE RAW vendor_order_id STRING, not a pre-computed bool, so the "never
// populated" rule has exactly one home and that home is covered by a test. A
// signature taking a bool would put the load-bearing half of the proxy in
// whichever caller computed it.
func ClassifyChild(status, vendorOrderID string) OutcomeClass {
	s := protocol.Status(status)

	switch s {
	case protocol.StatusConfirmed, protocol.StatusDelivered:
		return OutcomeConsumed
	case protocol.StatusSkipped:
		return OutcomeSkipped
	case protocol.StatusFailed:
		return OutcomeFailed
	case protocol.StatusCancelled:
		// THE PROXY. Empty vendor id means the vendor never acknowledged this
		// order, so it cannot have been cancelled after dispatch.
		if strings.TrimSpace(vendorOrderID) == "" {
			return OutcomeCancelledEarly
		}
		return OutcomeCancelledLate
	}

	// Known to the protocol and not terminal → still running. Asking
	// IsTerminal rather than listing the live statuses means a new protocol
	// status is classified by its own transition table instead of by this
	// file going stale.
	if isKnownStatus(s) && !protocol.IsTerminal(s) {
		return OutcomeLive
	}
	return OutcomeOther
}

// isKnownStatus reports whether the protocol declares this status at all.
//
// Derived from protocol.AllStatuses() rather than from a list here, because a
// list here is the drift this whole file is trying not to have.
func isKnownStatus(s protocol.Status) bool {
	for _, known := range protocol.AllStatuses() {
		if known == s {
			return true
		}
	}
	return false
}

// ChildOutcomes is one episode's child mix.
//
// Every field is a REAL MEASURED COUNT including zero. There is no absence
// state inside this struct: absence is the struct not existing for an origin,
// which the caller renders as NoData.
type ChildOutcomes struct {
	Consumed       int
	Skipped        int
	Failed         int
	CancelledEarly int
	CancelledLate  int
	Live           int
	Other          int
	Total          int
}

// Add folds one classified order into the mix.
func (m *ChildOutcomes) Add(class OutcomeClass, n int) {
	m.Total += n
	switch class {
	case OutcomeConsumed:
		m.Consumed += n
	case OutcomeSkipped:
		m.Skipped += n
	case OutcomeFailed:
		m.Failed += n
	case OutcomeCancelledEarly:
		m.CancelledEarly += n
	case OutcomeCancelledLate:
		m.CancelledLate += n
	case OutcomeLive:
		m.Live += n
	default:
		m.Other += n
	}
}

// Count returns one class's tally.
func (m ChildOutcomes) Count(class OutcomeClass) int {
	switch class {
	case OutcomeConsumed:
		return m.Consumed
	case OutcomeSkipped:
		return m.Skipped
	case OutcomeFailed:
		return m.Failed
	case OutcomeCancelledEarly:
		return m.CancelledEarly
	case OutcomeCancelledLate:
		return m.CancelledLate
	case OutcomeLive:
		return m.Live
	case OutcomeOther:
		return m.Other
	}
	return 0
}

// causePrecedence orders the classes for tie-breaking, most explanatory first.
//
// A dominant cause is a plurality, and pluralities tie. Churn and dead orders
// explain a ratio that reads wrong; "still running" says it is too early to
// say; "consumed" explains nothing, so it is last: first, an episode split
// evenly between consumed and cancelled-early would report "Consumed" and hide
// the churn this column exists to surface.
var causePrecedence = []OutcomeClass{
	OutcomeCancelledEarly,
	OutcomeSkipped,
	OutcomeFailed,
	OutcomeCancelledLate,
	OutcomeOther,
	OutcomeLive,
	OutcomeConsumed,
}

// DominantOutcome returns the class holding the plurality, ties broken by
// causePrecedence. Returns ("", false) for an empty mix — the caller decides how
// to render "no orders", because that is the page's WORST case and not a
// formatting detail this function should quietly pick a word for.
func DominantOutcome(m ChildOutcomes) (OutcomeClass, bool) {
	if m.Total <= 0 {
		return "", false
	}
	best, bestN := OutcomeClass(""), -1
	for _, class := range causePrecedence {
		if n := m.Count(class); n > bestN {
			best, bestN = class, n
		}
	}
	if bestN <= 0 {
		return "", false
	}
	return best, true
}

// MixSummary renders the whole mix as prose for the cell's title, so the one
// printed name never has to be the only thing the reader can get.
//
// Only non-zero classes appear. A title listing six zeroes buries the one
// number that is not zero, and the counts are already exact in the struct for
// anything that wants them all.
func MixSummary(m ChildOutcomes) string {
	if m.Total <= 0 {
		return "no child orders"
	}
	parts := make([]string, 0, 7)
	for _, class := range causePrecedence {
		if n := m.Count(class); n > 0 {
			parts = append(parts, fmt.Sprintf("%s %s", FormatCount(n), strings.ToLower(class.Label())))
		}
	}
	return strings.Join(parts, ", ")
}

// CauseCell renders the cause column for one episode.
//
// THE THREE STATES, and which is which here:
//
//	value  → a real mix, including the zero-order case. "No orders" is a
//	         MEASURED finding and the worst thing this page can say; rendering
//	         it as an absence would hide that worst case behind the
//	         styling reserved for "we did not hear".
//	nodata → the child-outcome read FAILED. Passed as ok=false. An episode
//	         whose mix could not be read must not render as a blank cell that
//	         reads like "nothing happened".
//	na     → does not occur. Every episode can be asked what became of its
//	         orders; there is no row for which the question does not apply.
func CauseCell(m ChildOutcomes, ok bool) (Cell, OutcomeClass) {
	if !ok {
		return NoData("the child-order outcome mix could not be read for this episode"), ""
	}
	if m.Total <= 0 {
		// NOT NoData. The query ran and found no children. Zero orders against a
		// real demand is what this surface exists to show.
		return Cell{
			Kind:  CellValue,
			Text:  "No orders",
			Title: "this episode has no child orders at all — a measured zero, not a missing read",
		}, ""
	}
	class, found := DominantOutcome(m)
	if !found {
		return NoData("the outcome mix totals " + FormatCount(m.Total) +
			" but no class holds any of them — this is a bug, not a floor condition"), ""
	}
	return Cell{
		Kind:  CellValue,
		Text:  class.Label(),
		Title: MixSummary(m),
	}, class
}

// AttachCauses fills the cause column on every row from the outcome mix.
//
// byOrigin is keyed by origin_id. A row with no entry is an episode with no
// child orders, so a missing key is the zero mix, not a failed read; ok carries
// a failed read for all rows at once, because the query either ran or it did
// not. Swapping the two would dash out every zero-order episode, or report the
// page's worst finding on every row of a plant running perfectly.
func AttachCauses(rows []EpisodeRow, byOrigin map[string]ChildOutcomes, ok bool) {
	for i := range rows {
		mix := byOrigin[rows[i].OriginID]
		cell, class := CauseCell(mix, ok)
		rows[i].Outcomes = mix
		rows[i].Cause = cell
		rows[i].CauseClass = string(class)
	}
}

// FoldChildCounts turns the store's raw (origin, status, reached-vendor) tally
// into one mix per episode.
//
// THE CLASSIFICATION HAPPENS HERE, ONCE, on the way out of the database and
// before anything renders — which is what keeps ClassifyChild the only place
// the rules exist. An episode with no children simply has no key, and
// AttachCauses reads that as the zero mix rather than as an unknown; see the
// note there on why those two must not be confused.
func FoldChildCounts(counts []domain.ChildStatusCount) map[string]ChildOutcomes {
	out := make(map[string]ChildOutcomes, len(counts))
	for _, c := range counts {
		// ReachedVendor is a bool on the wire but the classifier takes the raw
		// string, so that the "empty means never acknowledged" rule has exactly
		// one home. Reconstituting a sentinel here rather than adding a second
		// signature keeps that true.
		vendorID := ""
		if c.ReachedVendor {
			vendorID = "acknowledged"
		}
		mix := out[c.OriginID]
		mix.Add(ClassifyChild(c.Status, vendorID), c.Count)
		out[c.OriginID] = mix
	}
	return out
}

// CauseTotals is the page-level roll-up of the same mix: counts per class,
// rendered as separate figures, never stacked and never shown as shares of one
// bar ("four causes on one stack hide the one that is growing",
// docs/ui-style-guide/06-data-visualization.md).
type CauseTotals struct {
	Classes []CauseTotal
	Total   int
}

// CauseTotal is one class's page-level count.
type CauseTotal struct {
	Class OutcomeClass
	Label string
	Count int
}

// SummarizeCauses rolls every episode's mix into per-class totals.
//
// EVERY CLASS IS EMITTED, including the ones at zero, and that is deliberate:
// this is a fixed set of named buckets, so a class missing from the strip would
// read as "not applicable here" when it means "measured, none". The absence
// case is the whole strip being unavailable, which the handler renders instead.
func SummarizeCauses(byOrigin map[string]ChildOutcomes) CauseTotals {
	var agg ChildOutcomes
	for _, m := range byOrigin {
		agg.Consumed += m.Consumed
		agg.Skipped += m.Skipped
		agg.Failed += m.Failed
		agg.CancelledEarly += m.CancelledEarly
		agg.CancelledLate += m.CancelledLate
		agg.Live += m.Live
		agg.Other += m.Other
		agg.Total += m.Total
	}

	out := CauseTotals{Total: agg.Total}
	for _, class := range causePrecedence {
		out.Classes = append(out.Classes, CauseTotal{
			Class: class,
			Label: class.Label(),
			Count: agg.Count(class),
		})
	}
	// Stable order for the strip: by count descending, then by precedence, so
	// the strip reads worst-first like the table does but never reshuffles for
	// two equal counts.
	rank := map[OutcomeClass]int{}
	for i, class := range causePrecedence {
		rank[class] = i
	}
	sort.SliceStable(out.Classes, func(i, j int) bool {
		if out.Classes[i].Count != out.Classes[j].Count {
			return out.Classes[i].Count > out.Classes[j].Count
		}
		return rank[out.Classes[i].Class] < rank[out.Classes[j].Class]
	})
	return out
}
