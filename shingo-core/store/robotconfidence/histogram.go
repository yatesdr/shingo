package robotconfidence

import "math"

// The confidence histogram makes a window answerable from the permanent
// record: percentiles do not re-aggregate and histograms do, so summing daily
// histograms element-wise gives a window's distribution exactly, and raw is
// kept fourteen days, so a 30-day or since-last-change window has no other
// source. Bin edges land on the vendor's band edges 0.30 and 0.80 (edges 15
// and 40 at width 0.02), so banded counts agree with the banded map. Index 0
// is the sentinel, "no estimate", a point and not a range: never
// interpolated, so a lane that produced nothing bands blind, not "poor but
// working". The whole array is the all-ticks population the map bands;
// without index 0 it is the good-ticks one the panel shows.
// PIN: TestHist_WindowSumAgreesWithRawPercentile
// PIN: TestHist_AllSentinelBandsExactlyZero
const (
	// HistBins is the number of VALUE bins over (0, 1].
	HistBins = 50
	// HistBinWidth is 0.02 — see the edge argument above.
	HistBinWidth = 1.0 / float64(HistBins)
	// HistLen is the stored length: the sentinel bin plus the value bins.
	HistLen = HistBins + 1
)

// Hist counts readings per confidence bin. Index 0 is the sentinel (no
// estimate); index 1+j counts genuine readings in [j*HistBinWidth,
// (j+1)*HistBinWidth), the top bin closed at 1.0. int32, not int16: a busy
// zone row can hold several hundred thousand readings in one bin at a
// 40-robot, 2-second plant, past smallint's 32,767, and a wrapped count is a
// wrong histogram that still renders. One type for lane and zone rows keeps
// the merge arithmetic one.
type Hist [HistLen]int32

// Add files one reading.
//
// The sentinel test is NoEstimate's, not a separate threshold: `<= 0` catches
// the negative zero the wire actually sends, and re-deriving that rule here is
// how the two drift apart. NaN is no estimate either.
//
// The top of the range is settled before the conversion to int, not after: a
// float too large for an int converts to a negative one.
// PIN: TestHist_AddNeverIndexesOutOfRange
func (h *Hist) Add(conf float64) {
	if conf <= 0 || math.IsNaN(conf) {
		h[0]++
		return
	}
	// 1.0 exactly, and anything above it, belongs in the top bin. The min on
	// the quotient is for a figure just under 1 whose division rounds up to it.
	j := min(int(min(conf, 1)/HistBinWidth), HistBins-1)
	h[1+j]++
}

// Merge adds another histogram into this one. This is the window operation.
func (h *Hist) Merge(o Hist) {
	for i := range o {
		h[i] += o[i]
	}
}

// Total is how many readings the histogram holds, sentinel included.
func (h Hist) Total() int {
	n := 0
	for _, c := range h {
		n += int(c)
	}
	return n
}

// SentinelCount is the readings that produced no estimate at all.
func (h Hist) SentinelCount() int { return int(h[0]) }

// PercentileEstimate returns the p-th percentile over every reading, counting
// a no-estimate as the zero it is, and reports whether there was anything to
// compute it from. An estimate, accurate to within HistBinWidth, since the
// histogram does not keep where in a bin a reading fell; the stored daily
// percentiles are nearest-rank, values some robot reported, and the two
// should not be presented as one. A rank landing in the sentinel bin returns
// exactly 0, so an all-miss lane bands blind.
func (h Hist) PercentileEstimate(p float64) (float64, bool) {
	total := h.Total()
	if total == 0 {
		return 0, false
	}
	// Nearest rank, matching Percentile's convention so the daily and windowed
	// figures answer the same question at the same rank.
	rank := int(math.Ceil(p*float64(total))) - 1
	if rank < 0 {
		rank = 0
	}
	if rank >= total {
		rank = total - 1
	}
	cum := 0
	for i, c := range h {
		next := cum + int(c)
		if rank < next {
			if i == 0 {
				return 0, true // the sentinel is a point, not a range
			}
			lo := float64(i-1) * HistBinWidth
			// Interpolate across the bin by the rank's position within it, so
			// a window whose readings are concentrated at one end does not
			// report the bin's midpoint.
			within := float64(rank-cum) / float64(c)
			return lo + within*HistBinWidth, true
		}
		cum = next
	}
	return 1.0, true
}

// GoodOnly returns the histogram with the sentinel bin cleared — the
// CONDITIONED distribution, which the panel shows and which must never be
// banded. Kept as its own call so a caller has to say which population it
// wants rather than getting one by default.
func (h Hist) GoodOnly() Hist {
	h[0] = 0
	return h
}

// Slice renders the histogram for storage as an INTEGER[].
func (h Hist) Slice() []int32 {
	out := make([]int32, HistLen)
	copy(out, h[:])
	return out
}

// HistFromSlice rebuilds a histogram from a stored row.
//
// A row of the wrong length is treated as ABSENT rather than padded or
// truncated: a partially-read histogram would produce a plausible percentile
// from a distribution nobody stored, and "we cannot answer this window" is the
// honest response. Rows written before this column existed are exactly that
// case.
func HistFromSlice(v []int32) (Hist, bool) {
	var h Hist
	if len(v) != HistLen {
		return h, false
	}
	copy(h[:], v)
	return h, true
}
