package protocol

import (
	"sort"
	"strings"
	"testing"
)

func TestStatusIsTerminal(t *testing.T) {
	t.Parallel()
	terminals := []Status{StatusConfirmed, StatusCancelled, StatusFailed, StatusSkipped}
	for _, s := range terminals {
		if !s.IsTerminal() {
			t.Errorf("%s.IsTerminal() = false, want true", s)
		}
	}
	nonTerminals := []Status{StatusPending, StatusDelivered, StatusInTransit, StatusStaged, StatusQueued}
	for _, s := range nonTerminals {
		if s.IsTerminal() {
			t.Errorf("%s.IsTerminal() = true, want false", s)
		}
	}
}

func TestStatusFaultedIsNonTerminal(t *testing.T) {
	t.Parallel()
	if StatusFaulted.IsTerminal() {
		t.Error("StatusFaulted.IsTerminal() = true, want false")
	}
}

func TestFaultedTransitions(t *testing.T) {
	t.Parallel()
	accepted := []struct{ from, to Status }{
		{StatusDispatched, StatusFaulted},
		{StatusAcknowledged, StatusFaulted},
		{StatusInTransit, StatusFaulted},
		{StatusStaged, StatusFaulted},
		{StatusFaulted, StatusInTransit},
		{StatusFaulted, StatusDelivered},
		{StatusFaulted, StatusFailed},
		{StatusFaulted, StatusCancelled},
	}
	for _, c := range accepted {
		if !c.from.CanTransitionTo(c.to) {
			t.Errorf("%s.CanTransitionTo(%s) = false, want true", c.from, c.to)
		}
	}

	rejected := []struct{ from, to Status }{
		{StatusQueued, StatusFaulted},
		{StatusPending, StatusFaulted},
		{StatusDelivered, StatusFaulted},
		{StatusConfirmed, StatusFaulted},
		{StatusFaulted, StatusQueued},
		{StatusFaulted, StatusDispatched},
		{StatusFaulted, StatusPending},
		{StatusFaulted, StatusConfirmed},
	}
	for _, c := range rejected {
		if c.from.CanTransitionTo(c.to) {
			t.Errorf("%s.CanTransitionTo(%s) = true, want false", c.from, c.to)
		}
	}
}
func TestStatusCanTransitionTo(t *testing.T) {
	t.Parallel()
	cases := []struct {
		from, to Status
		want     bool
	}{
		{StatusPending, StatusDispatched, true},
		{StatusPending, StatusSourcing, false}, // history only
		{StatusSourcing, StatusDispatched, true},
		{StatusDelivered, StatusConfirmed, true},
		{StatusConfirmed, StatusPending, false}, // terminal
		{StatusPending, StatusConfirmed, false}, // skip
	}
	for _, c := range cases {
		got := c.from.CanTransitionTo(c.to)
		if got != c.want {
			t.Errorf("%s.CanTransitionTo(%s) = %v, want %v", c.from, c.to, got, c.want)
		}
	}
}

func TestStatusString(t *testing.T) {
	t.Parallel()
	if got := StatusPending.String(); got != "pending" {
		t.Errorf("StatusPending.String() = %q, want %q", got, "pending")
	}
}

func TestStatusScanValue(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   any
		want Status
	}{
		{"string", "pending", StatusPending},
		{"bytes", []byte("delivered"), StatusDelivered},
		{"nil", nil, Status("")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var s Status
			if err := s.Scan(c.in); err != nil {
				t.Fatalf("Scan(%v): %v", c.in, err)
			}
			if s != c.want {
				t.Errorf("Scan(%v) = %q, want %q", c.in, s, c.want)
			}
		})
	}

	// Round-trip through Value
	for _, want := range AllStatuses() {
		v, err := want.Value()
		if err != nil {
			t.Fatalf("%s.Value(): %v", want, err)
		}
		var got Status
		if err := got.Scan(v); err != nil {
			t.Fatalf("Scan(%v): %v", v, err)
		}
		if got != want {
			t.Errorf("round-trip %s: got %s", want, got)
		}
	}
}

func TestStatusScanRejectsUnsupportedType(t *testing.T) {
	t.Parallel()
	var s Status
	if err := s.Scan(42); err == nil {
		t.Error("Scan(int) returned nil error, want failure")
	}
}

// ─── Predicate ↔ SQL projector drift tests ─────────────────────────────
//
// The projectors are derived from the predicates; these tests pin that each
// agrees with its predicate over the whole enum, so a hand edit of either
// side, or a refactor that breaks the derivation, fails.

// predicateProjectorPairs is the table of "this predicate should yield this
// SQL list". A new predicate with a projector gets a row here.
var predicateProjectorPairs = []struct {
	name      string
	predicate func(Status) bool
	projector func() string
}{
	{"IsTerminal", IsTerminal, TerminalStatusSQLList},
	{"NonTerminal", func(s Status) bool { return !IsTerminal(s) }, NonTerminalStatusSQLList},
	{"IsFailureTerminal", IsFailureTerminal, FailureTerminalStatusSQLList},
	{"IsVendorActive", IsVendorActive, VendorActiveStatusSQLList},
	{"IsVendorTracked", IsVendorTracked, VendorTrackedStatusSQLList},
	{"IsPreDispatch", IsPreDispatch, PreDispatchStatusSQLList},
	{"IsAcquiring", IsAcquiring, AcquiringStatusSQLList},
	{"IsWaiting", IsWaiting, WaitingStatusSQLList},
	{"CanHoldWait", CanHoldWait, CanHoldWaitStatusSQLList},
	{"IsRuntimeStuckCandidate", IsRuntimeStuckCandidate, RuntimeStuckCandidateStatusSQLList},
}

// TestBlockingStatusesAreTracked pins that every status that blocks a
// changeover is vendor-tracked: such an order moves only when the fleet poller
// watches it, and after a restart the poller watches what the boot query
// selects, so an untracked blocking status is a block nothing can clear.
//
// Scar: the boot query once selected IsVendorActive, which leaves out
// faulted. A faulted order that survived a restart was never polled again, so
// its grace period never expired; no sweep and no anomaly covered it, each by
// a defensible exclusion, and it blocked changeovers at its node until a
// person found it.
func TestBlockingStatusesAreTracked(t *testing.T) {
	t.Parallel()
	for _, s := range AllStatuses() {
		if !BlocksChangeoverStart(s) {
			continue
		}
		if !IsVendorTracked(s) {
			t.Errorf("status %q blocks a changeover but is not vendor-tracked.\n"+
				"Nothing polls it, so nothing can move it to a terminal state, so the block it creates never clears.\n"+
				"Either track it, or it must not block.", s)
		}
	}
}

// TestStatusSQLProjectorsAgreeWithPredicates is the drift detector. For
// every (predicate, projector) pair, walk the entire status enum and
// verify each status is present in the SQL list iff the predicate
// returns true. Catches any future drift between Go-side classification
// and SQL projection.
func TestStatusSQLProjectorsAgreeWithPredicates(t *testing.T) {
	t.Parallel()
	for _, pair := range predicateProjectorPairs {
		t.Run(pair.name, func(t *testing.T) {
			projected := pair.projector()
			for _, s := range AllStatuses() {
				token := "'" + string(s) + "'"
				inList := containsToken(projected, token)
				want := pair.predicate(s)
				if inList != want {
					t.Errorf("status %q: predicate=%v, in SQL list=%v (list=%q)",
						s, want, inList, projected)
				}
			}
		})
	}
}

// TestStatusSQLProjectorsAreSorted pins the lex-sorted ordering so any
// caller doing literal-string assertions against the projector output
// (drift tests, golden files, JS-side mirrors) has a stable target.
func TestStatusSQLProjectorsAreSorted(t *testing.T) {
	t.Parallel()
	for _, pair := range predicateProjectorPairs {
		t.Run(pair.name, func(t *testing.T) {
			parts := strings.Split(pair.projector(), ",")
			// An empty projector (no statuses matched) trips strings.Split
			// into a single-element [""] slice; that's vacuously sorted.
			if len(parts) == 1 && parts[0] == "" {
				return
			}
			sortedCopy := append([]string(nil), parts...)
			sort.Strings(sortedCopy)
			for i := range parts {
				if parts[i] != sortedCopy[i] {
					t.Errorf("%s: not lex-sorted: got %v", pair.name, parts)
					break
				}
			}
		})
	}
}

// TestEveryStatusClassifiedAsTerminalOrNot pins AllStatuses() against the
// declared constants by name: a status missing from AllStatuses() would be
// skipped by every projector.
func TestEveryStatusClassifiedAsTerminalOrNot(t *testing.T) {
	t.Parallel()
	// Every status constant declared in status.go: a new one goes here, and
	// the test fails until AllStatuses() includes it.
	declared := []Status{
		StatusPending, StatusSourcing, StatusQueued, StatusSubmitted,
		StatusDispatched, StatusAcknowledged, StatusInTransit, StatusStaged,
		StatusDelivered, StatusConfirmed, StatusFaulted, StatusFailed,
		StatusCancelled, StatusReshuffling, StatusSkipped,
	}
	enumerated := map[Status]bool{}
	for _, s := range AllStatuses() {
		enumerated[s] = true
	}
	for _, s := range declared {
		if !enumerated[s] {
			t.Errorf("status %q is declared as a constant but missing from AllStatuses() — SQL projectors will silently skip it", s)
		}
	}
}

// ─── Changeover-start classification ─────────────────────────────────────

// TestChangeoverStartActionIsExhaustive pins that every status is classified
// cancel, block or pass, the zero value being no answer, and that the default
// arm is reachable. It walks AllStatuses() rather than a list of its own,
// which TestEveryStatusClassifiedAsTerminalOrNot pins to the constants.
func TestChangeoverStartActionIsExhaustive(t *testing.T) {
	t.Parallel()
	for _, s := range AllStatuses() {
		if got := ChangeoverStartActionFor(s); got == ChangeoverStartUnclassified {
			t.Errorf("status %q has no changeover-start classification — add it to "+
				"ChangeoverStartActionFor (cancel / block / pass) rather than letting it "+
				"fall through to the most permissive answer by accident", s)
		}
	}
	// The guard is only worth having if the default arm is reachable. A status
	// the switch does not name must come back unclassified — otherwise the loop
	// above passes vacuously and a new status would slip through.
	if got := ChangeoverStartActionFor(Status("not-a-real-status")); got != ChangeoverStartUnclassified {
		t.Fatalf("unnamed status classified %s — the default arm is unreachable and "+
			"the exhaustiveness guard above is decorative", got)
	}
}

// TestCancelledStatusesCannotBeHoldingABin pins the safety property of the
// changeover classification: no status it cancels is one a robot may hold a
// bin for. It asserts against IsVendorActive, derived apart from the
// classifier, so it is a cross-check, not a restatement.
//
// Scar: at Hopkinsville two orders were carrying bins to the indexed
// positions while a changeover armed; its index legs claimed those bins a
// second after they landed. A sweep that cancelled the orders mid-delivery
// would have left the legs waiting for bins that were never coming, a
// permanent deadlock.
func TestCancelledStatusesCannotBeHoldingABin(t *testing.T) {
	t.Parallel()
	for _, s := range AllStatuses() {
		if ChangeoverStartActionFor(s) != ChangeoverStartCancel {
			continue
		}
		if IsVendorActive(s) || s == StatusFaulted {
			t.Errorf("status %q is classified cancel but a robot may be holding a bin "+
				"for it — cancelling it can strand the changeover that needs the bin "+
				"(HK 2026-07-28)", s)
		}
	}
}

// TestBlockedStatusesAreExactlyTheVendorActiveOnes pins the block arm against
// the independent predicate. BlocksChangeoverStart now delegates to the
// classifier, so asserting the two agree would be circular; IsVendorActive does
// not, which is what makes this worth running.
func TestBlockedStatusesAreExactlyTheVendorActiveOnes(t *testing.T) {
	t.Parallel()
	for _, s := range AllStatuses() {
		got := ChangeoverStartActionFor(s) == ChangeoverStartBlock
		want := IsVendorActive(s) || s == StatusFaulted
		if got != want {
			t.Errorf("status %q: classified block=%v but vendor-active-or-faulted=%v", s, got, want)
		}
	}
}

// TestBlocksChangeoverStartMembership pins the blocking set by name, literally
// rather than derived, so an edit to the predicate meets BlocksChangeoverStart's
// argument here before it lands.
func TestBlocksChangeoverStartMembership(t *testing.T) {
	t.Parallel()
	want := map[Status]bool{
		StatusDispatched: true, StatusInTransit: true, StatusStaged: true,
		StatusFaulted: true,
	}
	for _, s := range AllStatuses() {
		if got := BlocksChangeoverStart(s); got != want[s] {
			t.Errorf("BlocksChangeoverStart(%q) = %v, want %v", s, got, want[s])
		}
		if got := s.BlocksChangeoverStart(); got != want[s] {
			t.Errorf("method form %q = %v, want %v", s, got, want[s])
		}
	}
}

// TestChangeoverStartNeverCancelsOrBlocksATerminalOrder guards the property
// that makes the classification safe to run over a live order set: a terminal
// order is already done, so it can be neither cancelled nor waited on.
func TestChangeoverStartNeverCancelsOrBlocksATerminalOrder(t *testing.T) {
	t.Parallel()
	for _, s := range AllStatuses() {
		if !IsTerminal(s) {
			continue
		}
		if a := ChangeoverStartActionFor(s); a != ChangeoverStartPass {
			t.Errorf("terminal status %q classified %s, want pass", s, a)
		}
	}
}

// TestAcknowledgedAndSubmittedAreCancelledNotBlockedAndNotIgnored pins both
// halves of the decision for these two statuses. They do not block: nothing
// reaps them (Core cancels no order on a timer, the HMI has no order cancel),
// so a block would lock an operator out of changeover. And they are cancelled.
//
// Scar: at Springfield two complex orders for the outgoing style reached
// acknowledged seconds before an operator started a changeover. They rightly
// did not block, and were left alive, so the changeover raised orders for the
// incoming style at the same node and the line had two styles' deliveries in
// flight at once.
func TestAcknowledgedAndSubmittedAreCancelledNotBlockedAndNotIgnored(t *testing.T) {
	t.Parallel()
	for _, s := range []Status{StatusAcknowledged, StatusSubmitted} {
		if BlocksChangeoverStart(s) {
			t.Errorf("%q must not block changeover start: nothing reaps it and the "+
				"operator has no way to clear it", s)
		}
		if a := ChangeoverStartActionFor(s); a != ChangeoverStartCancel {
			t.Errorf("%q classified %s, want cancel — leaving it alive lets an order for "+
				"the outgoing style outlive the changeover (SPR SNF2 2026-07-30)", s, a)
		}
	}
}

// TestReshufflingIsCancelledAtChangeoverStart pins the one answer for a
// digging order: reshuffling, as the Edge's row reads while Core digs, is
// cancelled exactly as queued is.
//
// Scar: reshuffling was once passed, so an order whose row read it (an Edge
// that restarted while Core was digging took it from the boot snapshot)
// survived a changeover and later delivered the outgoing style to the line.
func TestReshufflingIsCancelledAtChangeoverStart(t *testing.T) {
	t.Parallel()
	if a := ChangeoverStartActionFor(StatusReshuffling); a != ChangeoverStartCancel {
		t.Errorf("reshuffling classified %s, want cancel", a)
	}
	if a, q := ChangeoverStartActionFor(StatusReshuffling), ChangeoverStartActionFor(StatusQueued); a != q {
		t.Errorf("reshuffling classified %s but queued %s — one order must get one answer", a, q)
	}
}

// containsToken reports whether the comma-separated quoted SQL list
// contains the exact token. Substring-safe: 'failed' must not match
// 'failed_x' or similar. The projector builds quoted tokens so we
// match the quotes literally.
func containsToken(list, token string) bool {
	if list == "" {
		return false
	}
	for _, p := range strings.Split(list, ",") {
		if p == token {
			return true
		}
	}
	return false
}

// TestAcquiringStatusesRaiseAnAnomaly pins that both acquiring statuses are
// runtime-stuck candidates, so a wedged one raises an anomaly for a person.
//
// Scar: at Springfield, queued was in neither the stuck sweep's set nor the
// anomaly set; 290 duplicate orders piled up at one window over three and a
// half hours, the system reported nothing, and a person found the pile by
// reading the board.
func TestAcquiringStatusesRaiseAnAnomaly(t *testing.T) {
	t.Parallel()
	for _, s := range AllStatuses() {
		if !IsAcquiring(s) {
			continue
		}
		if !IsRuntimeStuckCandidate(s) {
			t.Errorf("%s is acquiring but raises no stuck anomaly — a wedged order in this status is invisible, which is exactly how the SPR duplicate pile went unreported for 3.5h", s)
		}
	}
}

// TestAcquiringStatusSQLListIsByteUnchanged pins the exact string, not just
// the predicate that builds it: the pair table catches the two drifting apart,
// not both widened together. Its readers (Core's AcquiringSQL, among them the
// demand-ranked live order query, the reconciliation sweeps and a testdb
// assertion) mean "pre-dispatch, no robot committed". A page that wants a
// wider set (staged and reshuffling orders also wait) widens at the call
// site, as Core's orderIsWaiting does.
func TestAcquiringStatusSQLListIsByteUnchanged(t *testing.T) {
	t.Parallel()
	const want = `'pending','queued'`
	if got := AcquiringStatusSQLList(); got != want {
		t.Errorf("AcquiringStatusSQLList() = %s, want %s.\n"+
			"Acquiring means PRE-DISPATCH, NO ROBOT COMMITTED, and four readers depend on that "+
			"meaning: the demand-ranked live order query, soakstat's unattributed-wait count, and "+
			"two testdb assertions. If a display needs a wider set — and the orders page does, "+
			"because staged and reshuffling orders carry causes acquiring ones cannot — widen it "+
			"AT THE CALL SITE, not here.", got, want)
	}
}
