package engine

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"shingocore/service"
	"shingocore/store/bins"
	"shingocore/store/orders"
)

// TestShouldBeZeroTalliesDoNotMatchThemselves: a periodic tally line must not
// quote the marker it tells the reader to grep for, or the grep counts tally
// lines plus events, a number that climbs with uptime as the tally re-emits
// every sweep while non-zero. A new instrument adds a row; the markers are
// exported constants so the emitter, the summariser and this test agree on the
// string.
//
// Scar: `grep -c "WARN: arrival refused at"` once returned 148 against a true
// count of 2, after the same trap had been found on `bypass_events=157`.
//
// serial: it resets, writes and reads arrivalRefusalTally, the process-wide tally any engine's arrival guard writes
func TestShouldBeZeroTalliesDoNotMatchThemselves(t *testing.T) {
	lines, svc := captureTallyLines(t)

	cases := []struct {
		instrument string
		marker     string
	}{
		{"burial-shadow bypass", service.BurialBypassMarker},
		{"arrival-guard refusals", ArrivalRefusalMarker},
	}

	for _, tc := range cases {
		t.Run(tc.instrument, func(t *testing.T) {
			if tc.marker == "" {
				t.Fatal("marker constant is empty — the guard would pass vacuously")
			}
			for _, line := range lines {
				if strings.Contains(line, tc.marker) {
					t.Errorf("a tally line contains %q, the exact string it points the reader at, so "+
						"grepping that string counts this line too and the should-be-zero can never "+
						"read zero again (PLAN §R.9). Split the pattern in the tally.\n  line: %s",
						tc.marker, line)
				}
			}
		})
	}

	// The guard is only worth having if the lines it inspects actually exist —
	// otherwise a refactor that stops emitting them turns this test green for the
	// wrong reason.
	if len(lines) < 3 {
		t.Fatalf("captured %d tally lines, want at least 3 (bypass, churn, refusals): %v",
			len(lines), lines)
	}
	_ = svc
}

// captureTallyLines forces every should-be-zero counter non-zero and returns the
// periodic lines the reconciliation sweep emits for them.
func captureTallyLines(t *testing.T) ([]string, *ReconciliationService) {
	t.Helper()
	resetArrivalRefusalTally()
	t.Cleanup(resetArrivalRefusalTally)

	var mu sync.Mutex
	var lines []string
	logFn := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}

	// An arrival refusal, through the real recorder.
	eng := &Engine{logFn: logFn}
	node := int64(7)
	eng.recordArrivalRefusal(refuseArrival(
		&orders.Order{ID: 3},
		&bins.Bin{ID: 5, NodeID: &node},
		9, arrivalSiteDelivery))

	svc := &ReconciliationService{logFn: logFn}
	svc.burialTally = func() service.BurialTally {
		return service.BurialTally{Bypass: 3, Churn: 4, Soft: 1}
	}

	// Only the periodic lines matter for this question, so the per-event lines
	// captured above are dropped: they are SUPPOSED to contain the markers.
	mu.Lock()
	lines = nil
	mu.Unlock()

	svc.logBurialShadow()
	svc.logArrivalRefusals()

	mu.Lock()
	defer mu.Unlock()
	out := make([]string, len(lines))
	copy(out, lines)
	return out, svc
}
