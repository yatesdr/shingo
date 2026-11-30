package protocol

import (
	"fmt"
	"time"
)

// FormatDuration renders a duration compound, not as decimal hours, at the
// precision the measurement supports: whole seconds under ten minutes and
// whole minutes above (the ladder of docs/ui-style-guide/06-data-visualization.md),
// then from a day on days and whole hours, where minutes carry nothing a reader
// acts on ("551h 26m" is no number anyone converts). The durations are
// differences between service clocks not synchronised to the millisecond, so
// it renders no sub-second digits; a negative duration renders as zero.
//
// It lives in protocol because FormatFaultSentence renders with it and crosses
// to the Edge; Core's www.FormatDuration delegates to it.
// PIN: TestFormatDuration_TheLadder
func FormatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	const day = 24 * time.Hour
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d s", int(d.Seconds()))
	case d < 10*time.Minute:
		// Compound, zero-padded seconds so the column stays aligned under
		// tabular-nums — "4m 07s", not "4m 7s".
		return fmt.Sprintf("%dm %02ds", int(d.Minutes()), int(d.Seconds())%60)
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < day:
		return fmt.Sprintf("%dh %02dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd %02dh", int(d/day), int(d.Hours())%24)
	}
}
