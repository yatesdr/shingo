package www

import (
	"fmt"
	"sort"
	"time"

	"shingocore/config"
	"shingocore/domain"
)

// The material-flags page's view model: three sections, each with its own
// heading, selector and owner, and no combined score.
//
//   - episodes:   an open demand episode past the worry line (SelectMaterialFlags)
//   - bindings:   a bound carrier whose binding is old or unknowable (BuildBindingRows)
//   - undeclared: a carrier holding a payload its type does not declare (SelectUndeclaredCarriers)
//
// The ledger selects nothing: a negative UOP is a cycle count (an overpacked
// carrier, or parts off the books), not downtime, and its depth does not track
// binding age. No row names a cause, no summary sums durations, every absence
// carries its reason, and every row links somewhere to look. All pure functions.
// PIN: TestBindingSelectionIgnoresTheLedgerSign
// PIN: TestNoDurationTotalOnTheSummary

// ── The episode half: the flag ────────────────────────────────────────────────

// MaterialFlagSummary is the episode half's context strip.
//
// COUNTS AND ONE LONGEST, AND NOTHING THAT ACCUMULATES. There is no
// "total minutes waiting" here and there must never be: a sum over durations is
// the artefact a scorecard is built from, it is trivially comparable between
// shifts and cells, and the data underneath it does not record whether anybody
// was actually waiting. A point-in-time count cannot be accumulated into a grade
// from this page, which is the property being protected.
type MaterialFlagSummary struct {
	// OpenTotal is how many episodes are open right now, at any duration. A real
	// measured count including zero.
	OpenTotal int
	// PastWorry / PastConcern are the two configured bands, counted. Both are
	// subsets of OpenTotal, printed beside it so the reader can see the flagged
	// rows as a share of what is open rather than as a bare alarm count.
	PastWorry   int
	PastConcern int

	// Longest is the longest OPEN episode's duration. NoData when nothing is open
	// — the longest of no episodes is not "0 s", and 0 s is the most reassuring
	// thing this tile could print.
	Longest Cell
}

// SelectMaterialFlags returns the open episodes past the worry line, longest
// first, plus the summary over the whole open population.
//
// It takes already-built EpisodeRows, so the duration, band, ramp step and
// every absence are the values /demand-episodes renders. Closed episodes are
// not flags; filtering here rather than in SQL keeps OpenTotal counting every
// open episode, including the calm ones this list does not show.
func SelectMaterialFlags(rows []EpisodeRow) ([]EpisodeRow, MaterialFlagSummary) {
	var s MaterialFlagSummary
	out := make([]EpisodeRow, 0, len(rows))
	var longest time.Duration
	var anyOpen bool

	for _, r := range rows {
		if !r.Open {
			continue
		}
		s.OpenTotal++
		anyOpen = true
		if r.Duration > longest {
			longest = r.Duration
		}
		switch r.Band {
		case BandConcern:
			s.PastConcern++
			s.PastWorry++
			out = append(out, r)
		case BandWorry:
			s.PastWorry++
			out = append(out, r)
		}
	}

	if anyOpen {
		s.Longest = Value(FormatDuration(longest))
	} else {
		s.Longest = NoData("no episodes are open, so there is no longest one — " +
			"this is not a duration of zero")
	}

	// LONGEST FIRST, which is a different question from the browser's ratio sort
	// and deliberately not SortRows. The browser asks "which demand cost the most
	// orders"; this asks "which place has been asking longest", and the answer to
	// the second is the one someone walks to.
	sort.SliceStable(out, func(i, j int) bool { return out[i].Duration > out[j].Duration })
	return out, s
}

// ── The ledger half: stale-binding candidates ────────────────────────────────

// LedgerReading is which of four things a carrier's ledger is saying.
//
// IT CLASSIFIES AND SELECTS NOTHING. Nothing in BuildBindingRows filters on it.
type LedgerReading string

const (
	// ReadingSettled — the ledger is zero or positive. There is no negative to
	// account for. NOT "healthy": a settled ledger on a three-week-old binding is
	// exactly the case the binding half exists to surface.
	ReadingSettled LedgerReading = "settled"

	// ReadingOverpack — negative, but within one carrier-load of zero. Explicable
	// as a single overpacked carrier: more parts went in than the payload declares.
	// A cycle count.
	ReadingOverpack LedgerReading = "overpack"

	// ReadingBeyondBinload — negative by more than the configured multiple of the
	// carrier's own capacity. One overpack cannot account for it; more than a
	// binload of parts moved without ShinGo seeing it. Still a cycle count.
	ReadingBeyondBinload LedgerReading = "beyond"

	// ReadingUnsized — negative, and the bound payload has no UOP capacity
	// recorded, so the depth cannot be expressed in binloads at all. An absence,
	// and it must not render as either of the two sized readings.
	ReadingUnsized LedgerReading = "unsized"
)

// Label is the PRINTED name. Crossing the overpack line takes its own channel —
// text plus a ring — never colour alone, the same rule the duration band follows.
func (r LedgerReading) Label() string {
	switch r {
	case ReadingSettled:
		return "Settled"
	case ReadingOverpack:
		return "Within one binload"
	case ReadingBeyondBinload:
		return "Beyond one binload"
	case ReadingUnsized:
		return "Cannot size"
	default:
		// A reading this build does not know renders as itself, never as
		// settled, the reassuring one.
		return humanizeUnknown(string(r))
	}
}

// ClassifyLedger says which reading a carrier's ledger is, and how many binloads
// below zero it sits.
//
// The bool reports whether the binload figure exists at all. A (0, false) that a
// caller could ignore would render "we cannot size this negative" as "zero
// binloads below zero", which is the settled reading with the evidence removed.
func ClassifyLedger(c domain.CarrierBinding, k config.DisplayConfig) (LedgerReading, float64, bool) {
	if c.UOPRemaining >= 0 {
		return ReadingSettled, 0, false
	}
	if c.UOPCapacity == nil || *c.UOPCapacity <= 0 {
		return ReadingUnsized, 0, false
	}
	binloads := float64(-c.UOPRemaining) / float64(*c.UOPCapacity)
	if binloads >= k.OverpackBinloads {
		return ReadingBeyondBinload, binloads, true
	}
	return ReadingOverpack, binloads, true
}

// BindingRow is one stale-binding candidate, fully rendered.
type BindingRow struct {
	BinID   int64
	Label   string
	Payload string
	Node    Cell

	// Age is the binding's measured age. AgeCell carries the rendering: a value
	// when known, no-data when the audit trail holds no boundary for this carrier.
	Age     time.Duration
	AgeCell Cell

	// BoundAt is the boundary row's timestamp, printed beside the age so the
	// reading is checkable against bin_uop_ledger rather than merely asserted.
	// No-data when there is no boundary row.
	BoundAt Cell

	// Ledger is the live count. ALWAYS A MEASURED VALUE, including zero and
	// including negatives — there is no absence case for this column, because
	// bins.uop_remaining is NOT NULL and every carrier has one.
	Ledger     int
	LedgerCell Cell
	// LedgerParts is the ledger's parts, said small beside the cell above the
	// part's ratio of 1, where the cell shows its whole UoP (showLedgersInUoP);
	// "" at 1.
	LedgerParts string

	// Reading and Binloads are the two channels of the same classification: the
	// printed name and the sized figure. Binloads is not-applicable on a settled
	// ledger and no-data when the payload has no capacity — two different
	// absences, and they render differently.
	Reading      LedgerReading
	ReadingClass string
	ReadingCell  Cell
	Binloads     Cell

	// LastCounted is how long ago someone physically counted this carrier.
	// No-data when never — a measured fact about the carrier, stated as an
	// absence of a count rather than as an age of zero.
	LastCounted Cell

	// Anomaly is the carrier's anomaly flag (bins.anomaly_at), which a count
	// clears (bins.RecordCount). Its writers: a payload rebound over inventory
	// (bins.Produced.FlagAnomaly), a carrier lost off a robot (the engine's
	// strandedAnomaly), and a stale carrier moved off a node to _TRANSIT
	// (helpers.EvictStaleGhostBinsTx); the deleted delta applier also set it
	// on a refused delta. A measured "None" when clear, not an absence: dashing
	// out a real negative result hides the finding from the other direction.
	Anomaly Cell

	// SortGroup floats the rows the age column cannot rank. See sortBindings.
	SortGroup int
}

// Binding sort groups. Lower sorts first.
const (
	// bindingGroupUnknownAge — bound, but no boundary row exists, so the binding
	// age is unknowable. It cannot be ranked against the rows below, and ranking
	// it beneath them would assert it is younger than all of them, which is not
	// something the data says. Same rule as sortGroupNoRatio on the browser.
	bindingGroupUnknownAge = 0
	// bindingGroupRanked — everything the age column can order.
	bindingGroupRanked = 1
)

// BindingSummary is the ledger half's context strip: the whole carrier
// population, partitioned by what can be said about each one.
//
// THE THREE ABSENCE CATEGORIES ARE COUNTED SEPARATELY AND PRINTED SEPARATELY.
// Unbound carriers have NO binding to age (not-applicable); bound carriers with
// no boundary row have one that cannot be aged (no-data); the rest are measured.
// Folding the first two into the third would make the candidate list look
// complete when it is not, and folding them into each other would say a carrier
// holding nothing is a carrier whose history is missing.
type BindingSummary struct {
	// Carriers is every carrier ShinGo knows about.
	Carriers int
	// Bound is how many hold a payload, and therefore have a binding at all.
	Bound int
	// Unbound is how many hold none. NOT candidates however long they have sat
	// there: an empty carrier's count cannot have drifted from anything.
	Unbound int
	// UnknownAge is bound carriers with no EpochBumpOps row in the audit trail.
	// These ARE listed as candidates — an unknowable age cannot be ruled out, and
	// dropping them would be an absence the page can never say it had.
	UnknownAge int
	// Candidates is how many rows the table below shows.
	Candidates int

	// Oldest is the longest KNOWN binding age across the whole fleet, flagged or
	// not. NoData when no carrier's age is knowable.
	Oldest Cell
}

// BuildBindingRows turns the carrier population into the candidate list and its
// summary. A carrier is a candidate when it is bound and either
//
//   - its binding is at least k.StaleBindingAfter old, or
//   - its binding age is not knowable (the bind predates the audit trail).
//
// The ledger appears nowhere in that rule: it is rendered on every row, as what
// kind of cycle count to expect, and says nothing reliable about staleness. The
// unknowable rows are included, floated to the top and labelled, so the surface
// does not under-report the carriers whose history is thinnest.
func BuildBindingRows(cs []domain.CarrierBinding, now time.Time, k config.DisplayConfig) ([]BindingRow, BindingSummary) {
	var s BindingSummary
	var oldest time.Duration
	var anyKnown bool
	out := make([]BindingRow, 0, len(cs))

	for _, c := range cs {
		s.Carriers++
		if c.PayloadCode == "" {
			s.Unbound++
			continue
		}
		s.Bound++

		age, known := c.BindingAge(now)
		if known {
			if age > oldest {
				oldest = age
			}
			anyKnown = true
		} else {
			s.UnknownAge++
		}

		if known && age < k.StaleBindingAfter {
			continue
		}
		out = append(out, buildBindingRow(c, age, known, k))
	}

	s.Candidates = len(out)
	if anyKnown {
		s.Oldest = Value(FormatDuration(oldest))
	} else {
		s.Oldest = NoData("no carrier has a load, clear or release row in the audit " +
			"trail, so no binding age is knowable — not a fleet of fresh bindings")
	}

	sortBindings(out)
	return out, s
}

// showLedgersInUoP restates each row's ledger above its part's ratio of 1
// (ratios: PayloadService.UOPRatios, which carries only parts above 1): the
// whole UoP in the cell, its parts said beside it (countShown). The reading,
// the binloads and their titles stay in parts against the pack, which is in
// parts too. Every other row, and every row at a ratio-1 plant, is as
// BuildBindingRows made it.
func showLedgersInUoP(rows []BindingRow, ratios map[string]int) {
	for i := range rows {
		shown, parts := countShown(rows[i].Ledger, ratios[rows[i].Payload])
		if parts == "" {
			continue
		}
		rows[i].LedgerCell.Text = FormatCount(shown)
		rows[i].LedgerParts = parts
	}
}

func buildBindingRow(c domain.CarrierBinding, age time.Duration, known bool, k config.DisplayConfig) BindingRow {
	r := BindingRow{
		BinID:   c.BinID,
		Label:   c.Label,
		Payload: c.PayloadCode,
		Age:     age,
		Ledger:  c.UOPRemaining,
		// The ledger is NOT NULL on every carrier, so it is always a measurement.
		// Zero prints as zero and a negative prints with its sign.
		LedgerCell: Value(FormatCount(c.UOPRemaining)),
	}

	if c.NodeName != "" {
		r.Node = Value(c.NodeName)
	} else {
		// A carrier not at a node is in transit or unplaced. The question "where"
		// has an answer that is simply not recorded at this instant, which is an
		// absence and not a blank.
		r.Node = NoData("no node recorded for this carrier — in transit, or never placed")
	}

	if known {
		r.SortGroup = bindingGroupRanked
		r.AgeCell = Value(FormatDuration(age))
		r.BoundAt = Value(c.BoundAt.In(plantLocation).Format("2006-01-02 15:04 MST"))
	} else {
		r.SortGroup = bindingGroupUnknownAge
		r.AgeCell = NoData("no load, clear or release row exists for this carrier — the " +
			"binding predates the audit trail, so its age is unknown. NOT a new binding")
		r.BoundAt = NoData("no boundary row in bin_uop_ledger for this carrier")
	}

	reading, binloads, sized := ClassifyLedger(c, k)
	r.Reading = reading
	r.ReadingClass = string(reading)
	switch reading {
	case ReadingSettled:
		r.ReadingCell = Value(reading.Label())
		r.Binloads = NA("the ledger is zero or positive, so there is no negative to size")
	case ReadingUnsized:
		// The reading is a value and the figure is the absence: "Cannot size" is
		// something this row knows (a negative ledger, no capacity to measure it
		// against). An em dash would read as "nothing was examined", so the
		// absence sits one column along, where the number does not exist.
		r.ReadingCell = Value(reading.Label())
		r.ReadingCell.Title = fmt.Sprintf(
			"the ledger reads %s, but %s has no UOP capacity recorded, so the depth cannot "+
				"be expressed in binloads and this negative cannot be told apart from an "+
				"overpack. Set the payload's capacity and it can",
			FormatCount(c.UOPRemaining), c.PayloadCode)
		r.Binloads = NoData("no UOP capacity recorded for this payload, so there is no " +
			"figure to print — the ledger beside it is still a measurement")
	default:
		r.ReadingCell = Value(reading.Label())
		r.ReadingCell.Title = fmt.Sprintf(
			"%s against a nominal %s per carrier. A negative is a CYCLE COUNT, not an "+
				"outage: more parts went in than were declared, or parts arrived off the "+
				"books. It does not suppress replenishment.",
			FormatCount(c.UOPRemaining), FormatCount(*c.UOPCapacity))
	}
	if sized {
		r.Binloads = Value(FormatRatio(binloads))
		r.Binloads.Title = fmt.Sprintf("%s below zero against a nominal %s per carrier",
			FormatCount(-c.UOPRemaining), FormatCount(*c.UOPCapacity))
	}

	if c.LastCountedAt != nil {
		r.LastCounted = Value(c.LastCountedAt.In(plantLocation).Format("2006-01-02"))
	} else {
		r.LastCounted = NoData("this carrier has never been cycle counted — there is no " +
			"count to age, which is a fact about the carrier and not a read failure")
	}

	if c.AnomalyAt != nil {
		r.Anomaly = Value("Flagged")
		r.Anomaly.Title = "Core flagged this carrier for a count: its payload was rebound over " +
			"inventory it still held, it was lost off a robot whose order ended, or another " +
			"carrier placed at its node moved it off to _TRANSIT (a flag set before the " +
			"station log counted can also be a refused delta). A count clears it. Visibility " +
			"only — it gates no claim and no dispatch"
	} else {
		// A measured negative result, printed plainly: we looked, and the answer
		// is none ("Do not over-rotate", docs/ui-style-guide/06-data-visualization.md).
		r.Anomaly = Value("None")
	}

	return r
}

// sortBindings puts the unrankable rows first, then oldest binding first.
//
// The floated group is the same doctrine as SortRows on the browser: an absence
// must never sort as though it were the smallest value. A carrier whose binding
// age is unknown, ordered beneath a two-day binding, is a claim that its binding
// is younger than two days — which is precisely what nobody knows.
func sortBindings(rows []BindingRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.SortGroup != b.SortGroup {
			return a.SortGroup < b.SortGroup
		}
		if a.Age != b.Age {
			return a.Age > b.Age
		}
		// Deeper ledger breaks a tie between two equally-old bindings. A tiebreak
		// only — the ledger still selects nothing.
		return a.Ledger < b.Ledger
	})
}

// ── The carrier-rule half: findings the produce door recorded ────────────────
//
// Its own heading, selector and owner: the binding half selects on a binding's
// age (a count may have drifted); this selects on the carrier rule (a carrier
// cannot be fetched). The produce door accepts a finalize onto an undeclared
// carrier and records a finding, because the parts are already in the bin. The
// bin is unfetchable while listed (the bin-type arm of
// helpers.BinSourceableSQL), so the row says what to do.

// UndeclaredCarrierRow is one carrier holding a payload its type is not
// declared to carry, fully rendered.
type UndeclaredCarrierRow struct {
	BinID   int64
	Label   string
	Payload string

	// BinType is the carrier it is IN and Declared names the carriers it is
	// allowed in. Both are values, never absences: a row is only here because
	// the payload HAS declared carriers and this is not one of them, so the
	// question "which ones then" always has an answer.
	BinType  string
	Declared Cell

	// Node is where to walk to. NoData when the carrier is in transit or
	// unplaced — the same absence the binding half states, for the same reason.
	Node Cell

	// Since is how long the finding has stood, and FlaggedAt is the stamp it is
	// computed from, printed beside it so the reading is checkable.
	Since     time.Duration
	SinceCell Cell
	FlaggedAt Cell
}

// UndeclaredCarrierSummary is the carrier-rule half's context strip.
//
// THE DENOMINATOR IS EVERY CARRIER, deliberately. "3 flagged" alone is a number
// with no scale; "3 of 412 carriers" is a reading. Same shape as the binding
// half's "Carriers examined".
type UndeclaredCarrierSummary struct {
	// Carriers is every carrier ShinGo knows about — the same population the
	// binding half counts, because it is the same read.
	Carriers int
	// Flagged is how many carry a payload their type is not declared for. A
	// measured count including zero.
	Flagged int
	// Longest is how long the oldest standing finding has been standing.
	// NoData when nothing is flagged — the longest of no findings is not "0 s".
	Longest Cell
}

// SelectUndeclaredCarriers returns the flagged carriers, longest-standing
// first, plus the summary over the whole carrier population.
//
// It takes the same []domain.CarrierBinding the binding half takes: one read,
// two selectors, so the sections cannot disagree about how many carriers exist.
// It selects on the stamp, bins.undeclared_carrier_at, which /inventory's count
// and the sourcing reason also read (helpers.BinInUndeclaredCarrierSQL); a
// re-derived rule here would be a private opinion. A payload with no declared
// carriers constrains nothing and is never flagged.
func SelectUndeclaredCarriers(cs []domain.CarrierBinding, now time.Time) ([]UndeclaredCarrierRow, UndeclaredCarrierSummary) {
	var s UndeclaredCarrierSummary
	out := make([]UndeclaredCarrierRow, 0)
	var longest time.Duration

	for _, c := range cs {
		s.Carriers++
		if c.UndeclaredCarrierAt == nil {
			continue
		}
		s.Flagged++
		since := now.Sub(*c.UndeclaredCarrierAt)
		if since < 0 {
			// Clock skew between the writer and the reader. Clamp for arithmetic;
			// the cell's title says the direction rather than the number lying
			// about it.
			since = 0
		}
		if since > longest {
			longest = since
		}
		out = append(out, buildUndeclaredCarrierRow(c, since))
	}

	if s.Flagged > 0 {
		s.Longest = Value(FormatDuration(longest))
	} else {
		s.Longest = NoData("no carrier is flagged, so there is no longest-standing " +
			"finding — this is not a duration of zero")
	}

	// LONGEST-STANDING FIRST. A finding that has stood for three weeks is a
	// finding nobody has acted on, and it is the one to walk to.
	sort.SliceStable(out, func(i, j int) bool { return out[i].Since > out[j].Since })
	return out, s
}

func buildUndeclaredCarrierRow(c domain.CarrierBinding, since time.Duration) UndeclaredCarrierRow {
	r := UndeclaredCarrierRow{
		BinID:     c.BinID,
		Label:     c.Label,
		Payload:   c.PayloadCode,
		BinType:   c.BinTypeCode,
		Since:     since,
		SinceCell: Value(FormatDuration(since)),
		FlaggedAt: Value(c.UndeclaredCarrierAt.In(plantLocation).Format("2006-01-02 15:04 MST")),
	}

	if c.DeclaredBinTypes != "" {
		r.Declared = Value(c.DeclaredBinTypes)
	} else {
		// UNREACHABLE BY THE RULE, AND STATED ANYWAY: a flagged carrier's payload
		// has declared carriers by definition. An empty set means the stamp and
		// payload_bin_types have parted (a rule edited outside
		// payloads.SetBinTypes, which recomputes).
		r.Declared = NoData("the payload has no declared carriers, yet this carrier is " +
			"flagged — the stamp and payload_bin_types have parted, which should not " +
			"be possible; report it")
	}

	if c.NodeName != "" {
		r.Node = Value(c.NodeName)
	} else {
		r.Node = NoData("no node recorded for this carrier — in transit, or never placed")
	}
	return r
}
