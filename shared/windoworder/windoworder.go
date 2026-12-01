// Package windoworder decides what order a loader's windows come back in. It
// lives in shared/ because both sides need the same answer and they compute it
// in separate modules. If the two order the windows differently, a carrier goes
// to a window nobody expected. The operator's arrangement (Ordinal) wins;
// where ordinals tie, as all-zero from a Core that predates the field do,
// names sort number-aware, so W10 follows W2.
//
// The order is strict weak, not total: names that differ only by leading zeros
// (W2, W02) compare equal, and Core's input is sorted while the Edge's cache
// is not, so such a pair should be renamed.
// PIN: TestLeadingZeroNamesCompareEqual
package windoworder

import "strings"

// Window is the minimum needed to place a window in the order: where the
// operator put it, and what it is called.
type Window struct {
	Ordinal int
	Name    string
}

// Less reports whether a sorts before b.
func Less(a, b Window) bool {
	if a.Ordinal != b.Ordinal {
		return a.Ordinal < b.Ordinal
	}
	return LessName(a.Name, b.Name)
}

// LessName is the number-aware name comparison. Names compare as alternating
// text runs and digit runs: text as text, digits as numbers, so W2 sorts
// before W10 and SMN_003 before SMN_010. Leading zeros do not change a
// number, and there is no plain-text tiebreak, so SMN_03 and SMN_3 compare
// equal (the package doc says what that costs).
func LessName(a, b string) bool {
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		ad, bd := isDigit(a[i]), isDigit(b[j])
		if ad != bd {
			// One name has a digit where the other has text: compare the
			// bytes, so digits sort below letters as in ASCII.
			return a[i] < b[j]
		}
		if !ad {
			if a[i] != b[j] {
				return a[i] < b[j]
			}
			i++
			j++
			continue
		}
		// Both are at the start of a digit run. Compare the runs as numbers:
		// after stripping leading zeros, the longer run is the larger number,
		// and equal lengths compare left to right as text.
		aStart, bStart := i, j
		for i < len(a) && isDigit(a[i]) {
			i++
		}
		for j < len(b) && isDigit(b[j]) {
			j++
		}
		aRun := strings.TrimLeft(a[aStart:i], "0")
		bRun := strings.TrimLeft(b[bStart:j], "0")
		if len(aRun) != len(bRun) {
			return len(aRun) < len(bRun)
		}
		if aRun != bRun {
			return aRun < bRun
		}
	}
	// One name is a prefix of the other, or they are identical so far. The
	// shorter one sorts first; identical names compare as not-less either way.
	return len(a)-i < len(b)-j
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
