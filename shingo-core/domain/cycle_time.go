package domain

import (
	"math"
	"sort"
	"time"

	"shingo/protocol"
)

// Cycle time from the strokes that moved a cart's count, read by
// audit.ListCycleEvents (stationlog.DrawsSQL): the deltas Core's deleted
// delta applier applied before a station's log, and the log's draws Core
// placed on a cart (a reading names no part, so it cannot attribute a cycle to
// a part). Everything here is a pure
// function of the events and the caller's parameters, tested without
// Postgres. A cycle is one gap between consecutive ticks of one key; an
// unpartitioned stream's median reads the Edge's flush cadence
// (protocol.InventoryDeltaFlushWindow).
//
// There is no dedup pass: a repeated log page writes no row (PIN:
// TestApplyPage_ARepeatedPageIsANoOp), so a pass would discard real events.

// ── The grain ────────────────────────────────────────────────────────────────

// The cycle directions, taken from the wire's reasons so that a protocol
// rename is a compile error rather than an empty page. These two are the
// cycles audit.ListCycleEvents reads: capture_reduction, operator_correction
// and ab_fallthrough are a person's or a carrier's act, not a part crossing a
// station on its own cadence.
const (
	CycleDirectionProduce = string(protocol.ReasonProduceTick)
	CycleDirectionConsume = string(protocol.ReasonConsumeTick)
)

// CycleKey is what a distribution is drawn per. Its grain is the station, not
// the node: the ledger's node_id is NULL on every row written before the node
// stamp, so a node grain would put that history under one null key
// (audit.ListCycleEvents).
type CycleKey struct {
	Station string
	Payload string

	// Direction is produce_tick or consume_tick. It is part of the KEY, not a
	// filter: a press filling a tote and a cell draining one are two different
	// processes with two different takts, and interleaving them halves the
	// apparent cycle time of both.
	Direction string
}

// CycleEvent is one truth-path delta row reduced to what a cycle needs.
type CycleEvent struct {
	CycleKey
	At time.Time
}

// CycleSeries is one key's gaps, in the order they happened.
type CycleSeries struct {
	Key  CycleKey
	Gaps []time.Duration

	// First and Last bound the observed span. Carried so a reader can tell a key
	// with 40 samples over ten minutes from one with 40 over a week — the same
	// n, and nothing like the same claim.
	First, Last time.Time
}

// BuildCycleSeries partitions events by key, sorts each partition by time and
// differences it. It returns the series in key order and the number of events
// it could not attribute (a blank station, payload or direction): those are
// counted, never bucketed or folded into a neighbour, because the count is a
// finding about the ingest path (PIN: TestBlankPayloadIsReportedNotBucketed).
//
// A gap never crosses a key boundary (PIN: TestGapsNeverCrossAKeyBoundary).
func BuildCycleSeries(events []CycleEvent) (series []CycleSeries, unattributable int) {
	byKey := map[CycleKey][]time.Time{}
	for _, e := range events {
		if e.Payload == "" || e.Station == "" || e.Direction == "" {
			unattributable++
			continue
		}
		byKey[e.CycleKey] = append(byKey[e.CycleKey], e.At)
	}

	series = make([]CycleSeries, 0, len(byKey))
	for k, times := range byKey {
		sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
		s := CycleSeries{Key: k, First: times[0], Last: times[len(times)-1]}
		for i := 1; i < len(times); i++ {
			d := times[i].Sub(times[i-1])
			if d < 0 {
				// Two service clocks disagreeing. Clamp rather than carry a
				// negative into a quantile, where it would sort below every real
				// value and drag the low end of the distribution with it.
				d = 0
			}
			s.Gaps = append(s.Gaps, d)
		}
		series = append(series, s)
	}
	// Deterministic order in, deterministic order out — the caller sorts for
	// display, but a map iteration must never be the thing that decides it.
	sort.Slice(series, func(i, j int) bool {
		a, b := series[i].Key, series[j].Key
		if a.Station != b.Station {
			return a.Station < b.Station
		}
		if a.Payload != b.Payload {
			return a.Payload < b.Payload
		}
		return a.Direction < b.Direction
	})
	return series, unattributable
}

// ── Quantiles ────────────────────────────────────────────────────────────────

// Quantile returns the nearest-rank quantile of an ascending-sorted slice, and
// false for an empty slice or a q outside (0, 1], so an absent quantile never
// reads as a zero duration (PIN: TestQuantileOfNothingHasNoValue).
//
// Nearest rank, not interpolation: between the modes of a multimodal
// distribution interpolation returns durations that never occurred, and an
// order statistic is one that did (PIN:
// TestQuantileIsAnObservationNotAnInterpolation).
func Quantile(sorted []time.Duration, q float64) (time.Duration, bool) {
	n := len(sorted)
	if n == 0 || q <= 0 || q > 1 {
		return 0, false
	}
	rank := int(math.Ceil(q * float64(n)))
	if rank < 1 {
		rank = 1
	}
	if rank > n {
		rank = n
	}
	return sorted[rank-1], true
}

// ── The distribution ─────────────────────────────────────────────────────────

// CycleBand is one bucket of a key's distribution, in multiples of the key's
// own median rather than in seconds, so keys with different takts share one
// axis on which 1.0 is "this key's normal". Bands are half-open float ranges:
// measured gaps sit just off whole seconds, so rounding or an equality test
// would find nothing (PIN: TestBandWidthSeparatesTheThreeMeasuredModes).
type CycleBand struct {
	// LoMul and HiMul are the band's edges as multiples of the key's median.
	// HiMul is +Inf on the top band. The range is half-open: [LoMul, HiMul).
	LoMul, HiMul float64

	// Lo and Hi are the same edges in wall time, for the tooltip. Hi is zero
	// when HiMul is infinite; OpenHigh says so rather than a sentinel duration.
	Lo, Hi time.Duration

	Count int

	// HoldsMedian marks the band holding 1.0, so the median is marked on the
	// distribution itself.
	HoldsMedian bool

	OpenLow, OpenHigh bool
}

// CycleStats is one key's fully-computed distribution.
//
// Every "Have" flag is load-bearing. A statistic that could not be computed is
// NOT reported as zero: a p90 of zero and a p90 we had no basis to compute are
// different claims, and the second one is the interesting one on the day the
// feed breaks.
type CycleStats struct {
	Key     CycleKey
	Samples int

	First, Last time.Time

	// Median is the takt. HaveMedian is false only with no samples at all.
	Median     time.Duration
	HaveMedian bool

	// Underpowered marks a median computed from fewer than minSamples gaps. The
	// value is real and is still shown — it is just not load-bearing, which is a
	// different claim from absent.
	Underpowered bool

	// P90 and P99 need minSamples gaps. At n <= 9 the nearest-rank p90 is the
	// maximum (ceil(0.9n) == n), the largest gap under a p90's label (PIN:
	// TestP90IsWithheldBelowTheSampleFloor).
	P90, P99          time.Duration
	HaveTailQuantiles bool

	// Spread is P90 - Median: a ROBUST dispersion estimate taken from the key's
	// own history, with no mean anywhere in it. See CycleTailCut.
	Spread time.Duration

	// TailCut is where a gap stops being a slow cycle and starts being a stop.
	// TailCount and TailShare are the gaps at or past it.
	TailCut   time.Duration
	TailCount int
	TailShare float64
	HaveTail  bool

	// TailReason says WHY there is no tail figure, when there is none. It is the
	// text a no-data cell needs; an absence with no stated reason is the shape
	// the style guide forbids.
	TailReason string

	// FlushBound marks a key whose median is at or below the Edge accumulator's
	// flush interval. Such a median is measuring the transport, not the cell, and
	// the row says so in words rather than being quietly rendered as a takt.
	FlushBound bool

	Bands     []CycleBand
	HaveBands bool
}

// CycleTailCut is where one key's tail begins, Median + k × (P90 − Median), or
// false and the reason when it cannot be computed. The spread term is the key's
// own dispersion, so one constant widens the cut on a noisy line and tightens it
// on a steady one, where a percentage of takt over-triggers on the first and
// under-triggers on the second (PIN: TestTailCutAdaptsToTheKeysOwnDispersion).
// A quantile cut would flag the same share of every key and never read zero.
//
// With P90 == Median there is no spread and the cut would flag about half the
// cycles, so it is not computable rather than zero (PIN:
// TestTailCutIsNotComputableWithoutSpread).
func CycleTailCut(median, p90 time.Duration, multiple float64) (time.Duration, bool, string) {
	if median <= 0 {
		return 0, false, "the median cycle is zero, so there is no scale to measure a tail against"
	}
	if multiple <= 0 {
		return 0, false, "the configured spread multiple is not positive"
	}
	spread := p90 - median
	if spread <= 0 {
		return 0, false, "p90 and the median are the same value in this window, so this key has " +
			"no measurable spread — a tail cut derived from it would flag about half of all cycles"
	}
	return median + time.Duration(multiple*float64(spread)), true, ""
}

// CycleBands builds one key's band edges: a centre band holding 1.0, as many
// whole bands of the given width below it as fit above zero and as many above,
// and an open band at each end; nil for a non-positive median or width. 1.0
// sits mid-band, never on an edge (PIN:
// TestCycleBandsAreSymmetricAboutTheMedian): tiled from zero at width 0.25,
// 1.0× and 1.2× would share [1.00,1.25) (PIN:
// TestBandWidthSeparatesTheThreeMeasuredModes).
func CycleBands(median time.Duration, width float64) []CycleBand {
	if median <= 0 || width <= 0 {
		return nil
	}
	half := width / 2

	mul := func(m float64) time.Duration { return time.Duration(m * float64(median)) }

	// Degenerate: a band so wide its lower edge is already at or below zero. One
	// centre band and one overflow; still symmetric in the only sense available,
	// since there is nothing below zero to be symmetric with.
	if 1-half <= 0 {
		return []CycleBand{
			{LoMul: 0, HiMul: 1 + half, Lo: 0, Hi: mul(1 + half), HoldsMedian: true, OpenLow: true},
			{LoMul: 1 + half, HiMul: math.Inf(1), Lo: mul(1 + half), OpenHigh: true},
		}
	}

	// How many whole bands fit between the centre band's lower edge and zero.
	steps := 0
	for lo := 1 - half; lo-width > 0; lo -= width {
		steps++
	}

	bottom := 1 - half - float64(steps)*width // lower edge of the lowest middle band
	total := 2*steps + 1                      // steps below centre, centre, steps above

	bands := make([]CycleBand, 0, total+2)
	bands = append(bands, CycleBand{
		LoMul: 0, HiMul: bottom, Lo: 0, Hi: mul(bottom), OpenLow: true,
	})
	for i := 0; i < total; i++ {
		lo := bottom + float64(i)*width
		hi := lo + width
		bands = append(bands, CycleBand{
			LoMul: lo, HiMul: hi, Lo: mul(lo), Hi: mul(hi),
			HoldsMedian: lo <= 1 && 1 < hi,
		})
	}
	top := bottom + float64(total)*width
	bands = append(bands, CycleBand{
		LoMul: top, HiMul: math.Inf(1), Lo: mul(top), OpenHigh: true,
	})
	return bands
}

// SummarizeCycles computes one key's whole distribution. minSamples,
// spreadMultiple, bandWidth and flushInterval are parameters, not constants
// here: each is display config with its provenance in config/provenance.go,
// and retuning one changes the output (PIN: TestSummarizeIsDrivenByItsConstants).
func SummarizeCycles(s CycleSeries, minSamples int, spreadMultiple, bandWidth float64, flushInterval time.Duration) CycleStats {
	st := CycleStats{
		Key:     s.Key,
		Samples: len(s.Gaps),
		First:   s.First,
		Last:    s.Last,
	}
	if st.Samples == 0 {
		st.TailReason = "no cycles observed for this key in the window"
		return st
	}

	sorted := make([]time.Duration, len(s.Gaps))
	copy(sorted, s.Gaps)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

	st.Median, st.HaveMedian = Quantile(sorted, 0.5)
	st.Underpowered = st.Samples < minSamples
	st.FlushBound = st.HaveMedian && flushInterval > 0 && st.Median <= flushInterval

	if st.Underpowered {
		st.TailReason = "too few cycles in this window for a p90 to mean anything — below the " +
			"minimum, the nearest-rank p90 is simply the largest gap observed"
	} else {
		st.P90, _ = Quantile(sorted, 0.90)
		st.P99, _ = Quantile(sorted, 0.99)
		st.HaveTailQuantiles = true

		st.Spread = st.P90 - st.Median

		st.TailCut, st.HaveTail, st.TailReason = CycleTailCut(st.Median, st.P90, spreadMultiple)
		if st.HaveTail {
			for _, g := range sorted {
				if g >= st.TailCut {
					st.TailCount++
				}
			}
			st.TailShare = float64(st.TailCount) / float64(st.Samples) * 100
		}
	}

	if st.HaveMedian && st.Median > 0 {
		st.Bands = CycleBands(st.Median, bandWidth)
		st.HaveBands = len(st.Bands) > 0
		for _, g := range sorted {
			m := float64(g) / float64(st.Median)
			for i := range st.Bands {
				if m >= st.Bands[i].LoMul && m < st.Bands[i].HiMul {
					st.Bands[i].Count++
					break
				}
			}
		}
	}

	return st
}
