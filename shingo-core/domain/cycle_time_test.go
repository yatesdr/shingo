package domain

import (
	"math"
	"math/rand"
	"testing"
	"time"
)

var t0 = time.Date(2026, 7, 28, 6, 0, 0, 0, time.UTC)

func at(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }

func ev(station, payload, dir string, sec int) CycleEvent {
	return CycleEvent{CycleKey: CycleKey{Station: station, Payload: payload, Direction: dir}, At: at(sec)}
}

// TestGapsNeverCrossAKeyBoundary pins the invariant the surface rests on. Two
// parts at one station interleave in the stream, and differencing the
// interleaved slice reads the gap from one part's tick to the other's: a cycle
// of nothing that halves both takts.
//
// MUTATION: difference the events slice instead of the per-key partitions:
// every gap reads 10 s (the interleave) instead of two 20 s series.
func TestGapsNeverCrossAKeyBoundary(t *testing.T) {
	events := []CycleEvent{
		ev("SPR", "PART-A", CycleDirectionProduce, 0),
		ev("SPR", "PART-B", CycleDirectionProduce, 10),
		ev("SPR", "PART-A", CycleDirectionProduce, 20),
		ev("SPR", "PART-B", CycleDirectionProduce, 30),
		ev("SPR", "PART-A", CycleDirectionProduce, 40),
		ev("SPR", "PART-B", CycleDirectionProduce, 50),
	}
	series, unattributable := BuildCycleSeries(events)
	if unattributable != 0 {
		t.Fatalf("unattributable = %d, want 0 — every event here has a full key", unattributable)
	}
	if len(series) != 2 {
		t.Fatalf("got %d series, want 2 (one per part)", len(series))
	}
	for _, s := range series {
		if len(s.Gaps) != 2 {
			t.Errorf("%s: %d gaps, want 2", s.Key.Payload, len(s.Gaps))
		}
		for _, g := range s.Gaps {
			if g != 20*time.Second {
				t.Errorf("%s: gap %s — a 10 s gap here is the INTERLEAVE between the two "+
					"parts, not a cycle of either", s.Key.Payload, g)
			}
		}
	}
}

// TestDirectionIsPartOfTheKeyNotAFilter pins Direction in the key: a press
// filling a tote and a cell draining one are two processes with two takts, and
// folded together they interleave as two parts do.
//
// MUTATION: drop Direction from CycleKey: one series of four 15 s gaps instead
// of two series of 30 s.
func TestDirectionIsPartOfTheKeyNotAFilter(t *testing.T) {
	events := []CycleEvent{
		ev("SPR", "PART-A", CycleDirectionProduce, 0),
		ev("SPR", "PART-A", CycleDirectionConsume, 15),
		ev("SPR", "PART-A", CycleDirectionProduce, 30),
		ev("SPR", "PART-A", CycleDirectionConsume, 45),
		ev("SPR", "PART-A", CycleDirectionProduce, 60),
	}
	series, _ := BuildCycleSeries(events)
	if len(series) != 2 {
		t.Fatalf("got %d series, want 2 — produce and consume are different processes", len(series))
	}
	for _, s := range series {
		for _, g := range s.Gaps {
			if g != 30*time.Second {
				t.Errorf("%s %s: gap %s, want 30s", s.Key.Payload, s.Key.Direction, g)
			}
		}
	}
}

// TestBlankPayloadIsReportedNotBucketed pins that a delta row with no payload
// code is counted and returned as unattributable: an "unknown" key would invent
// a distribution from every part's rows, and a silent drop would leave the
// page's sample counts unexplainable.
//
// MUTATION: remove the blank-payload guard: a second series appears with an
// empty Payload and unattributable reads 0.
func TestBlankPayloadIsReportedNotBucketed(t *testing.T) {
	events := []CycleEvent{
		ev("SPR", "PART-A", CycleDirectionProduce, 0),
		ev("SPR", "", CycleDirectionProduce, 5),
		ev("SPR", "PART-A", CycleDirectionProduce, 20),
		ev("SPR", "", CycleDirectionProduce, 25),
	}
	series, unattributable := BuildCycleSeries(events)
	if unattributable != 2 {
		t.Errorf("unattributable = %d, want 2", unattributable)
	}
	for _, s := range series {
		if s.Key.Payload == "" {
			t.Errorf("a series was built for a blank payload — its gaps are intervals " +
				"between rows from parts nobody can name")
		}
	}
	if len(series) != 1 || len(series[0].Gaps) != 1 || series[0].Gaps[0] != 20*time.Second {
		t.Errorf("the attributable series is wrong: %+v", series)
	}
}

// TestQuantileIsAnObservationNotAnInterpolation pins nearest rank.
// Springfield's gaps are trimodal at 20, 25 and 30 s, and interpolating between
// two order statistics that straddle modes prints a duration that never
// occurred as though it had been measured.
//
// MUTATION: replace the nearest-rank body with linear interpolation (type 7,
// most stats libraries' default): the p90 of this input reads 70.5 s, a value
// not in the data.
func TestQuantileIsAnObservationNotAnInterpolation(t *testing.T) {
	// A dense trimodal body and a sparse heavy tail. Between two equal body
	// values interpolation returns an observed value by luck, so a body-only
	// fixture would let type 7 pass; between 45 s and 300 s the methods differ:
	// type 7 reports a 70.5 s p90 where the 9th of 10 by rank is 45 s.
	sorted := []time.Duration{
		20 * time.Second, 20 * time.Second, 25 * time.Second, 25 * time.Second,
		25 * time.Second, 25 * time.Second, 25 * time.Second, 30 * time.Second,
		45 * time.Second, 300 * time.Second,
	}
	obs := map[time.Duration]bool{}
	for _, d := range sorted {
		obs[d] = true
	}
	for _, q := range []float64{0.05, 0.25, 0.5, 0.75, 0.9, 0.95, 0.99, 1.0} {
		got, ok := Quantile(sorted, q)
		if !ok {
			t.Fatalf("q=%g: no value from a 10-element slice", q)
		}
		if !obs[got] {
			t.Errorf("q=%g returned %s, which is not a duration actually observed — a "+
				"quantile of this data must be a measurement that happened, not a point "+
				"invented between two of them", q, got)
		}
	}
	if got, _ := Quantile(sorted, 0.9); got != 45*time.Second {
		t.Errorf("p90 = %s, want 45s (the 9th of 10 by rank). An interpolating "+
			"implementation reports 70.5s here", got)
	}
}

// TestQuantileOfNothingHasNoValue pins that an empty slice and an out-of-range
// q have no quantile: a zero Duration there is absence coalesced into zero at
// the arithmetic layer, where no styling can recover it.
//
// MUTATION: return (0, true) for the empty case: a 0 s p50 is accepted as a
// real value.
func TestQuantileOfNothingHasNoValue(t *testing.T) {
	if _, ok := Quantile(nil, 0.5); ok {
		t.Error("Quantile of an empty slice reported a value")
	}
	if _, ok := Quantile([]time.Duration{}, 0.5); ok {
		t.Error("Quantile of a zero-length slice reported a value")
	}
	// An out-of-range q is also not a value, rather than a clamp.
	if _, ok := Quantile([]time.Duration{time.Second}, 0); ok {
		t.Error("Quantile at q=0 reported a value")
	}
	if _, ok := Quantile([]time.Duration{time.Second}, 1.5); ok {
		t.Error("Quantile at q>1 reported a value")
	}
}

// TestCycleBandsAreSymmetricAboutTheMedian pins that 1.0 sits strictly inside
// one band, with as many bands below it as above, at four widths: a
// distribution drawn in units of its own median reads only when 1.0 is
// mid-band.
//
// MUTATION: tile the bands from zero (edges at 0, w, 2w, ...): 1.0 lands on an
// edge and HoldsMedian moves to the band above it.
func TestCycleBandsAreSymmetricAboutTheMedian(t *testing.T) {
	for _, width := range []float64{0.1, 0.2, 0.25, 0.5} {
		bands := CycleBands(60*time.Second, width)
		if len(bands) < 3 {
			t.Fatalf("width %g: only %d bands", width, len(bands))
		}
		medianIdx := -1
		for i, b := range bands {
			if b.HoldsMedian {
				if medianIdx >= 0 {
					t.Fatalf("width %g: two bands claim the median", width)
				}
				medianIdx = i
			}
			if b.LoMul >= b.HiMul {
				t.Errorf("width %g band %d: inverted edges [%g,%g)", width, i, b.LoMul, b.HiMul)
			}
		}
		if medianIdx < 0 {
			t.Fatalf("width %g: no band holds the median", width)
		}
		mb := bands[medianIdx]
		// 1.0 must be strictly INSIDE the band, not on its lower edge.
		if !(mb.LoMul < 1 && 1 < mb.HiMul) {
			t.Errorf("width %g: the median band is [%g,%g) — 1.0 sits on an edge, so the "+
				"distribution is tiled from zero rather than centred on its own median",
				width, mb.LoMul, mb.HiMul)
		}
		below, above := medianIdx, len(bands)-medianIdx-1
		if below != above {
			t.Errorf("width %g: %d bands below the median band and %d above — the window is "+
				"1.0 ± 1.0 and must have the same number each side", width, below, above)
		}
	}
}

// TestBandWidthSeparatesTheThreeMeasuredModes pins that the default width
// (0.25) keeps Springfield's three modes, 20, 25 and 30 s (about 57% of its
// intervals), in three bands: merging two erases the trimodality. The raw values
// are used (24.995826 s, not 25): only 29 of 219,465 real intervals are exact
// multiples of five, so a band that rounded or compared for equality would
// find nothing.
//
// MUTATION: tile from zero: 1.0 sits on an edge, and the 20 s and 25 s modes
// (0.80x and 0.9998x) share [0.75,1.00).
func TestBandWidthSeparatesTheThreeMeasuredModes(t *testing.T) {
	const width = 0.25 // display.cycle_band_width
	median := 25 * time.Second
	bands := CycleBands(median, width)

	modes := []time.Duration{
		19998 * time.Millisecond,    // ~20 s
		24995826 * time.Microsecond, // the measured raw value
		29999909 * time.Microsecond, // the measured raw value
	}
	seen := map[int]time.Duration{}
	for _, m := range modes {
		mul := float64(m) / float64(median)
		idx := -1
		for i, b := range bands {
			if mul >= b.LoMul && mul < b.HiMul {
				idx = i
				break
			}
		}
		if idx < 0 {
			t.Fatalf("%s (%.4f×) fell in no band", m, mul)
		}
		if prev, dup := seen[idx]; dup {
			t.Errorf("%s and %s both landed in band %d [%g,%g) — at width %g the measured "+
				"modes must not merge, or the trimodality disappears into the bucketing",
				prev, m, idx, bands[idx].LoMul, bands[idx].HiMul, width)
		}
		seen[idx] = m
	}
}

// TestTailCutIsNotComputableWithoutSpread pins that p90 == median gives no
// tail cut: median + k×0 is the median, which flags about half of every key's
// cycles, and zero would be the reassuring answer where nothing is known.
//
// MUTATION: return (median, true, "") from the zero-spread branch: the zero
// spread produces a cut.
func TestTailCutIsNotComputableWithoutSpread(t *testing.T) {
	if _, ok, why := CycleTailCut(25*time.Second, 25*time.Second, 3); ok {
		t.Error("a zero spread produced a tail cut")
	} else if why == "" {
		t.Error("a not-computable tail cut came back with no reason — an absence with no " +
			"stated reason is exactly what the style guide forbids")
	}
	if _, ok, _ := CycleTailCut(0, 10*time.Second, 3); ok {
		t.Error("a zero median produced a tail cut")
	}
	got, ok, _ := CycleTailCut(25*time.Second, 40*time.Second, 3)
	if !ok || got != 70*time.Second {
		t.Errorf("CycleTailCut(25s, 40s, 3) = %s ok=%v, want 70s true", got, ok)
	}
}

// TestTailCutAdaptsToTheKeysOwnDispersion pins the spread-based cut against a
// percentage of takt. Dispersion inverts between Springfield's two payload
// families: the slow one (70-80 s median) is the steadiest at CV 0.27-0.32, the
// fast one (20-31 s) the noisiest at CV 0.42-0.86, so one percentage
// over-triggers on the fast lines and under-triggers on the slow. The test
// builds both families and asserts the percentage cut diverges across them
// while the spread cut does not.
//
// MUTATION: make CycleTailCut return median × multiple: the two families'
// flagged shares diverge and the assertions fire.
func TestTailCutAdaptsToTheKeysOwnDispersion(t *testing.T) {
	rng := rand.New(rand.NewSource(20260728))

	// Log-normal-ish gaps with a given median and coefficient of variation.
	family := func(medianSec, cv float64, n int) []time.Duration {
		sigma := math.Sqrt(math.Log(1 + cv*cv))
		out := make([]time.Duration, n)
		for i := range out {
			v := medianSec * math.Exp(sigma*rng.NormFloat64())
			out[i] = time.Duration(v * float64(time.Second))
		}
		return out
	}

	share := func(gaps []time.Duration, cut time.Duration) float64 {
		n := 0
		for _, g := range gaps {
			if g >= cut {
				n++
			}
		}
		return float64(n) / float64(len(gaps)) * 100
	}

	fast := family(25, 0.86, 4000) // the noisiest measured fast payload
	slow := family(75, 0.30, 4000) // the steadiest measured slow payload

	stats := func(gaps []time.Duration) (median, p90 time.Duration) {
		sorted := append([]time.Duration(nil), gaps...)
		for i := 1; i < len(sorted); i++ {
			for j := i; j > 0 && sorted[j] < sorted[j-1]; j-- {
				sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
			}
		}
		median, _ = Quantile(sorted, 0.5)
		p90, _ = Quantile(sorted, 0.90)
		return median, p90
	}

	fm, fp := stats(fast)
	sm, sp := stats(slow)

	// The naive cut: a fixed percentage of each key's takt.
	const naiveMultiple = 1.5
	naiveFast := share(fast, time.Duration(naiveMultiple*float64(fm)))
	naiveSlow := share(slow, time.Duration(naiveMultiple*float64(sm)))

	// The shipped cut: median + k × (p90 − median), k from config.
	const k = 3.0
	cutFast, okF, _ := CycleTailCut(fm, fp, k)
	cutSlow, okS, _ := CycleTailCut(sm, sp, k)
	if !okF || !okS {
		t.Fatal("both synthetic families have real spread; the cut must be computable")
	}
	adaptiveFast := share(fast, cutFast)
	adaptiveSlow := share(slow, cutSlow)

	naiveGap := math.Abs(naiveFast - naiveSlow)
	adaptiveGap := math.Abs(adaptiveFast - adaptiveSlow)

	t.Logf("percentage-of-takt cut: fast %.2f%% vs slow %.2f%% (gap %.2f)", naiveFast, naiveSlow, naiveGap)
	t.Logf("spread-based cut:       fast %.2f%% vs slow %.2f%% (gap %.2f)", adaptiveFast, adaptiveSlow, adaptiveGap)

	if naiveGap < 5 {
		t.Fatalf("the percentage-of-takt cut flagged %.2f%% and %.2f%% — this test's premise "+
			"is that it diverges across the two families, and it did not, so the comparison "+
			"below proves nothing", naiveFast, naiveSlow)
	}
	if adaptiveGap >= naiveGap {
		t.Errorf("the spread-based cut is no more even-handed than a percentage of takt "+
			"(%.2f vs %.2f points apart). Its entire justification is that it neutralises "+
			"the inverted dispersion between the fast and slow families", adaptiveGap, naiveGap)
	}
	if adaptiveGap > 3 {
		t.Errorf("the spread-based cut flagged %.2f%% of the fast family and %.2f%% of the "+
			"slow one — %.2f points apart, which is too wide to call dispersion-neutral",
			adaptiveFast, adaptiveSlow, adaptiveGap)
	}
}

// TestP90IsWithheldBelowTheSampleFloor asserts the arithmetic the floor comes
// from: the nearest-rank p90 index is ceil(0.9n), which is n for every n up to
// 9, so below the floor a p90 column would print the largest gap.
//
// MUTATION: pass minSamples 1 below: HaveTailQuantiles is true at n=9 and the
// p90 is the 300 s outlier, the maximum.
func TestP90IsWithheldBelowTheSampleFloor(t *testing.T) {
	// First: prove the arithmetic the floor is derived from.
	for n := 1; n <= 9; n++ {
		if got := int(math.Ceil(0.9 * float64(n))); got != n {
			t.Fatalf("n=%d: ceil(0.9n) = %d, not n — the derivation of the floor is wrong", n, got)
		}
	}
	if got := int(math.Ceil(0.9 * 10)); got != 9 {
		t.Fatalf("n=10: ceil(0.9n) = %d, want 9 — 10 is where p90 and max first separate", got)
	}

	gaps := make([]time.Duration, 0, 9)
	for i := 0; i < 8; i++ {
		gaps = append(gaps, 25*time.Second)
	}
	gaps = append(gaps, 300*time.Second)

	st := SummarizeCycles(CycleSeries{Key: CycleKey{Station: "SPR", Payload: "P", Direction: CycleDirectionProduce}, Gaps: gaps},
		10, 3, 0.25, 5*time.Second)
	if st.HaveTailQuantiles {
		t.Errorf("p90 reported at n=%d — at that size it is the maximum (%s) wearing a "+
			"percentile's label", st.Samples, 300*time.Second)
	}
	if st.HaveTail {
		t.Error("a tail cut was derived from a p90 that could not be computed")
	}
	if st.TailReason == "" {
		t.Error("no reason given for the withheld tail")
	}
	if !st.HaveMedian || st.Median != 25*time.Second {
		t.Errorf("the median is still a real order statistic and must be reported: %+v", st)
	}
	if !st.Underpowered {
		t.Error("the row was not marked underpowered")
	}
}

// TestFlushBoundMedianIsMarked pins that a median at or below the Edge's flush
// cadence is marked flush-bound: it measures the transport, not the cell.
//
// MUTATION: delete the FlushBound assignment: a 4 s median renders as a 4 s
// takt with nothing saying otherwise.
func TestFlushBoundMedianIsMarked(t *testing.T) {
	flush := 5 * time.Second
	mk := func(gap time.Duration) CycleStats {
		gaps := make([]time.Duration, 40)
		for i := range gaps {
			gaps[i] = gap
		}
		return SummarizeCycles(CycleSeries{Key: CycleKey{Station: "S", Payload: "P", Direction: CycleDirectionProduce}, Gaps: gaps},
			10, 3, 0.25, flush)
	}
	if !mk(4 * time.Second).FlushBound {
		t.Error("a 4 s median was not marked flush-bound against a 5 s flush")
	}
	if !mk(5 * time.Second).FlushBound {
		t.Error("a median exactly at the flush cadence was not marked — the boundary is " +
			"inclusive, because a median that IS the flush interval is the clearest case " +
			"of the artefact this flag exists to name")
	}
	if mk(25 * time.Second).FlushBound {
		t.Error("a 25 s median was marked flush-bound")
	}
}

// TestSummarizeIsDrivenByItsConstants pins that no display constant is a
// literal at a use site: the output moves when each parameter does, which a
// test that only reads the config cannot show.
//
// MUTATION: hardcode 10, 3 and 0.25 inside SummarizeCycles: the three
// sub-assertions on them fire.
func TestSummarizeIsDrivenByItsConstants(t *testing.T) {
	// A body of 90 gaps spread over 20–30 s (median 25 s, p90 30 s, so a real
	// 5 s spread) plus ten long ones. Deliberately NOT a flat body: with every
	// gap identical the p90 equals the median, the tail cut is not computable at
	// any k, and this test would pass vacuously against a hardcoded constant.
	gaps := make([]time.Duration, 0, 100)
	for i := 0; i < 90; i++ {
		gaps = append(gaps, time.Duration(20+i%11)*time.Second)
	}
	for i := 0; i < 10; i++ {
		gaps = append(gaps, time.Duration(40+i*7)*time.Second)
	}
	series := CycleSeries{Key: CycleKey{Station: "S", Payload: "P", Direction: CycleDirectionProduce}, Gaps: gaps}

	base := SummarizeCycles(series, 10, 3, 0.25, 5*time.Second)

	if wider := SummarizeCycles(series, 10, 8, 0.25, 5*time.Second); wider.TailCount >= base.TailCount {
		t.Errorf("raising the spread multiple from 3 to 8 did not shrink the tail count "+
			"(%d then %d) — the constant is not reaching the arithmetic",
			base.TailCount, wider.TailCount)
	}
	if narrow := SummarizeCycles(series, 10, 3, 0.5, 5*time.Second); len(narrow.Bands) >= len(base.Bands) {
		t.Errorf("doubling the band width did not reduce the band count (%d then %d)",
			len(base.Bands), len(narrow.Bands))
	}
	if strict := SummarizeCycles(series, 500, 3, 0.25, 5*time.Second); strict.HaveTailQuantiles {
		t.Error("raising the sample floor above n did not withhold the tail quantiles")
	}
	if loose := SummarizeCycles(series, 10, 3, 0.25, time.Hour); !loose.FlushBound {
		t.Error("raising the flush interval above the median did not mark the row flush-bound")
	}
}

// TestBandCountsAccountForEveryGap pins that every gap lands in exactly one
// band: a histogram that drops values pictures a subset nothing names.
//
// MUTATION: open the band scan's lower bound (m > LoMul): the zero gap and the
// 12.5 s gap, on an edge, land in no band and the total reads 5 of 7.
func TestBandCountsAccountForEveryGap(t *testing.T) {
	gaps := []time.Duration{
		0,                    // exactly zero: the open low band
		5 * time.Second,      //
		20 * time.Second,     // the median (nearest rank, 4th of 7)
		25 * time.Second,     // 1.25x
		30 * time.Second,     //
		25 * time.Second / 2, // 0.625x, a band edge at width 0.25
		400 * time.Second,    // far into the open high band
	}
	st := SummarizeCycles(CycleSeries{Key: CycleKey{Station: "S", Payload: "P", Direction: CycleDirectionProduce}, Gaps: gaps},
		1, 3, 0.25, 5*time.Second)
	total := 0
	for _, b := range st.Bands {
		total += b.Count
	}
	if total != len(gaps) {
		t.Errorf("bands hold %d of %d gaps — every value must land in exactly one half-open band",
			total, len(gaps))
	}
}
