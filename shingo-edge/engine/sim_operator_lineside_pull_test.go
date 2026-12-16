//go:build sim

package engine

import (
	"testing"
	"time"

	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/release"
	"shingoedge/store/catalog"
)

// The sim operator pulls lineside, as the floor does: at a consume release with
// the tracked count at or under LinesidePullPercent of the pack (rounded up),
// the remainder goes to the lineside pile through the operator's capture door
// and the bin is released empty; above it, a count release as before. The
// machine keeps cycling on the pile while its seat's carrier is at 0 or gone.

// steadyOffer is the offer of a steady consume release with parts left
// (release.OfferFor): PULL PARTS, and a count on RELEASE PARTIAL or BIN EMPTY.
var steadyOffer = release.Offer{Header: release.HeaderSteady, Pull: true, Count: true,
	Buttons: []release.Button{release.ButtonReleasePartial, release.ButtonBinEmpty}, Asks: true}

// pullFixture is machineFixture's consume node (ALN_003, PANEL-B, pack 30)
// with a fake Core reporting `tracked` on the carrier and the sim operator set
// to pull at `pct` percent.
func pullFixture(t *testing.T, tracked, pct int) (*simOperator, *machineFixture) {
	t.Helper()
	f := newMachineFixture(t)
	testutil.MustNoErr(t, f.db.UpsertPayloadCatalog(&catalog.CatalogEntry{
		ID: 1, Name: "PANEL-B", Code: "PANEL-B", UOPCapacity: 30,
	}), "catalog PANEL-B")
	eng := testEngine(t, f.db)
	core := newSCCore(t)
	bridgeCore(t, eng, core.srv.URL)
	eng.cfg.SimCoreAPI = core.srv.URL // the sim operator's oracle reads
	core.bind(t, eng)
	core.setCount("ALN_003", true, "PANEL-B", tracked)
	op := newTestSimOperator(clock.NewManual(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))
	op.e = eng
	op.ops.LinesidePullPercent = pct
	return op, f
}

func TestSimOperator_PullsTheLastFivePercentLineside(t *testing.T) {
	t.Parallel()
	// ceil(5% of 30) = 2: a count of 1 or 2 is pulled; 3 is released with its count.
	for _, tracked := range []int{1, 2} {
		op, f := pullFixture(t, tracked, 5)
		disp, ok := op.consumeDisposition(f.consumeID, steadyOffer)
		if !ok {
			t.Fatalf("tracked %d: not a consume node", tracked)
		}
		if disp.Mode != DispositionCaptureLineside {
			t.Errorf("tracked %d: mode %q, want %q (pull the remainder lineside, release empty)",
				tracked, disp.Mode, DispositionCaptureLineside)
			continue
		}
		if got := disp.LinesideCapture["PANEL-B"]; got != tracked || len(disp.LinesideCapture) != 1 {
			t.Errorf("tracked %d: capture %v, want {PANEL-B: %d}", tracked, disp.LinesideCapture, tracked)
		}
	}
}

func TestSimOperator_AboveThePullReleasesWithItsCount(t *testing.T) {
	t.Parallel()
	op, f := pullFixture(t, 3, 5)
	if disp, _ := op.consumeDisposition(f.consumeID, steadyOffer); disp.Mode != DispositionSendPartialBack {
		t.Errorf("tracked 3 of 30 at 5%%: mode %q, want %q", disp.Mode, DispositionSendPartialBack)
	}
}

func TestSimOperator_NoPullWhenTheKnobIsZero(t *testing.T) {
	t.Parallel()
	op, f := pullFixture(t, 1, 0)
	if disp, _ := op.consumeDisposition(f.consumeID, steadyOffer); disp.Mode != DispositionSendPartialBack {
		t.Errorf("tracked 1 with no pull configured: mode %q, want %q (today's count release)",
			disp.Mode, DispositionSendPartialBack)
	}
}

// At a changeover the cart goes back with its count: the release's offer has
// no PULL PARTS there (release.OfferFor; gate G9 refuses a pull), and a sim
// that pulled would be refused on every pass.
func TestSimOperator_AChangeoverCartGoesBackWithItsParts(t *testing.T) {
	t.Parallel()
	op, f := pullFixture(t, 2, 5)
	if disp, _ := op.consumeDisposition(f.consumeID, steadyOffer); disp.Mode != DispositionCaptureLineside {
		t.Fatalf("control: tracked 2 of 30 at 5%% on a steady release: mode %q, want %q", disp.Mode, DispositionCaptureLineside)
	}
	returns := steadyOffer
	returns.Header, returns.Pull = release.HeaderReturns, false
	if disp, _ := op.consumeDisposition(f.consumeID, returns); disp.Mode != DispositionSendPartialBack {
		t.Errorf("tracked 2 on a changeover's release: mode %q, want %q (the cart goes back with its parts)",
			disp.Mode, DispositionSendPartialBack)
	}
}

// A release whose offer takes no count (a TOOLING DONE: it sets the waiting
// bin down and lifts nothing) gets none from the sim, as from the station:
// the door would not apply it.
func TestSimOperator_AReleaseThatTakesNoCountSendsNone(t *testing.T) {
	t.Parallel()
	op, f := pullFixture(t, 2, 5)
	setsDown := release.Offer{Header: release.HeaderSetsDown, Buttons: []release.Button{release.ButtonRelease}, Asks: true}
	disp, ok := op.consumeDisposition(f.consumeID, setsDown)
	if !ok || disp.Mode != "" || len(disp.LinesideCapture) != 0 || disp.CalledBy != "sim-operator" {
		t.Errorf("a release that takes no count: %+v (consume %v), want the sim operator's name and no mode", disp, ok)
	}
}

func TestSimOperator_AnEmptyCarrierIsStillReleasedUnderpack(t *testing.T) {
	t.Parallel()
	op, f := pullFixture(t, 0, 5)
	if disp, _ := op.consumeDisposition(f.consumeID, steadyOffer); disp.Mode != DispositionReleaseUnderpack {
		t.Errorf("tracked 0: mode %q, want %q", disp.Mode, DispositionReleaseUnderpack)
	}
}

func TestSimMachineReady_ConsumeAtZeroRunsOnThePile(t *testing.T) {
	t.Parallel()
	f := newMachineFixture(t)
	f.setRuntime(t, f.consumeID, consumeClaimID(t, f), 23, 0)
	if SimMachineReady(f.db.DB, f.processID, f.styleID, false) {
		t.Fatal("control: a consume seat at 0 with no pile read as ready")
	}
	_, err := f.db.CaptureLinesideBucket(f.consumeID, "PANEL-B", 2)
	testutil.MustNoErr(t, err, "pile 2 PANEL-B")
	if !SimMachineReady(f.db.DB, f.processID, f.styleID, false) {
		t.Error("a consume seat at 0 with 2 on the pile read as NOT ready: the weld runs on the bucket")
	}
}

func TestSimMachineReady_ConsumeWithNoCarrierRunsOnThePile(t *testing.T) {
	t.Parallel()
	f := newMachineFixture(t)
	f.setRuntime(t, f.consumeID, consumeClaimID(t, f), 0, 0)
	_, err := f.db.CaptureLinesideBucket(f.consumeID, "PANEL-B", 2)
	testutil.MustNoErr(t, err, "pile 2 PANEL-B")
	if !SimMachineReady(f.db.DB, f.processID, f.styleID, false) {
		t.Error("a consume seat with no carrier and 2 on the pile read as NOT ready")
	}
}

func TestSimMachineReady_AnotherPartsPileDoesNotFeedTheSeat(t *testing.T) {
	t.Parallel()
	f := newMachineFixture(t)
	f.setRuntime(t, f.consumeID, consumeClaimID(t, f), 0, 0)
	_, err := f.db.CaptureLinesideBucket(f.consumeID, "OTHER-PART", 2)
	testutil.MustNoErr(t, err, "pile 2 OTHER-PART")
	if SimMachineReady(f.db.DB, f.processID, f.styleID, false) {
		t.Error("a pile of another part fed a PANEL-B seat")
	}
}

// consumeClaimID is the stored claim id of the fixture's consume node.
func consumeClaimID(t *testing.T, f *machineFixture) int64 {
	t.Helper()
	var id int64
	testutil.MustNoErr(t, f.db.DB.QueryRow(
		`SELECT id FROM style_node_claims WHERE style_id = ? AND core_node_name = 'ALN_003'`, f.styleID).Scan(&id),
		"consume claim id")
	return id
}
