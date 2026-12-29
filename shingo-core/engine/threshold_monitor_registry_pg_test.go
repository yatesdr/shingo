//go:build docker

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/messaging"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/demands"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/payloads"
)

// TestThresholdMonitor_OnThresholdChanges_FiresImmediatelyWhenBelowThreshold:
// when a demand-registry sync adds (or raises) a threshold for a payload whose
// system UOP is already below the new value, the monitor makes its
// replenishment decision (fireSignalCached) during OnThresholdChanges, not on
// the next bin or bucket delta, which a zero-stock payload never gets.
//
// Scar: at Springfield a zero-stock payload stayed silent until a Core restart
// while OnThresholdChanges only reset the debounce.
func TestThresholdMonitor_OnThresholdChanges_FiresImmediatelyWhenBelowThreshold(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	eng := newTestEngine(t, db, simulator.New())

	const (
		stationID = "station-springfield"
		loader    = "MS-LOADER-1"
		payload   = "P-6883"
	)

	// No bins of this payload exist anywhere — system UOP for the
	// payload is 0. Simulates the Springfield case where the payload's
	// in-loop total is below any positive threshold.
	if _, err := db.SyncDemandRegistry(stationID, []demands.RegistryEntry{{
		StationUID:            stationID,
		CoreNodeName:          loader,
		Role:                  protocol.ClaimRoleConsume,
		PayloadCode:           payload,
		ReplenishUOPThreshold: 50,
	}}); err != nil {
		t.Fatalf("seed initial registry: %v", err)
	}

	// Count the decisions before OnThresholdChanges, so the assertion below
	// tells the new one from anything the startup sweep decided (its 3 s gate
	// should keep it out of this window anyway).
	fires := captureThresholdFires(t, eng)
	preCount := fires.count(stationID)

	// Drive OnThresholdChanges directly with a synthetic change list — the
	// same shape the loader config-edit path would produce after a real
	// SyncRegistry returned a non-empty change set. This isolates the
	// immediate-fire behavior without depending on the full config-edit path.
	eng.thresholdMonitor.OnThresholdChanges([]demands.RegistryChange{{
		StationID:    stationID,
		CoreNodeName: loader,
		PayloadCode:  payload,
		OldThreshold: 0,
		NewThreshold: 50,
	}})

	// OnThresholdChanges evaluates synchronously (evaluatePayloads), so one
	// read should suffice; a small retry window covers CI scheduling jitter.
	deadline := time.Now().Add(2 * time.Second)
	var hit *firedBinding
	for time.Now().Before(deadline) {
		if fires.count(stationID) > preCount {
			hit = fires.find(stationID)
			if hit != nil {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if hit == nil {
		t.Fatalf("expected immediate LoopBelowThresholdSignal to %s after OnThresholdChanges, outbox=%v",
			stationID, fires.fired)
	}
	if hit.PayloadCode != payload {
		t.Errorf("signal PayloadCode = %q, want %q", hit.PayloadCode, payload)
	}
	if hit.CoreNodeName != loader {
		t.Errorf("signal CoreNodeName = %q, want %q", hit.CoreNodeName, loader)
	}
	if hit.Threshold != 50 {
		t.Errorf("signal Threshold = %d, want 50", hit.Threshold)
	}
	if hit.CurrentUOP != 0 {
		t.Errorf("signal CurrentUOP = %d, want 0 (no bins of this payload)", hit.CurrentUOP)
	}
}

// TestThresholdMonitor_ReadsAuthoritativeSum_NotAStaleCache pins that an
// evaluation reflects the database (SystemUOPForPayload), with no stale
// below-threshold belief to fire against a stocked payload: threshold 50 and a
// bin holding 200 UOP, so a delta must not fire.
//
// Scar: the monitor's private tally drifted from the database at Springfield:
// stuck near 139 while the database read 31, so a threshold nudge fired
// nothing, and stuck high after a direct-DB reassign, suppressing orders.
func TestThresholdMonitor_ReadsAuthoritativeSum_NotAStaleCache(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	eng := newTestEngine(t, db, simulator.New())

	const (
		stationID = "station-authoritative"
		loader    = "MS-LOADER-AUTH"
		payload   = "P-AUTH"
	)

	if _, err := db.SyncDemandRegistry(stationID, []demands.RegistryEntry{{
		StationUID:            stationID,
		CoreNodeName:          loader,
		Role:                  protocol.ClaimRoleConsume,
		PayloadCode:           payload,
		ReplenishUOPThreshold: 50,
	}}); err != nil {
		t.Fatalf("seed registry: %v", err)
	}

	// DB truth: stocked well above threshold.
	seedBinWithUOP(t, db, payload, 200)

	// Engage the binding (as a real Resync/startup would) so the payload is
	// monitored, then drive a delta.
	m := eng.thresholdMonitor

	fires := captureThresholdFires(t, eng)
	preCount := fires.count(stationID)

	m.OnBinUOPDelta(payload, -1)
	eng.after.settle()

	if got := fires.count(stationID); got != preCount {
		t.Errorf("stocked payload (DB total 200 >= threshold 50) produced %d new signal(s); want 0 — the monitor must read DB truth, not a stale below-threshold cache (outbox=%v)",
			got-preCount, fires.fired)
	}
}

// TestThresholdMonitor_ReadsAuthoritativeSum_FiresWhenDBBelow is the positive
// twin: with DB truth genuinely below threshold, the same delta-driven path
// fires. Together with the test above this pins "the fire decision follows the
// authoritative read, in both directions."
func TestThresholdMonitor_ReadsAuthoritativeSum_FiresWhenDBBelow(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	eng := newTestEngine(t, db, simulator.New())

	const (
		stationID = "station-auth-below"
		loader    = "MS-LOADER-AUTH-BELOW"
		payload   = "P-AUTH-BELOW"
	)

	if _, err := db.SyncDemandRegistry(stationID, []demands.RegistryEntry{{
		StationUID:            stationID,
		CoreNodeName:          loader,
		Role:                  protocol.ClaimRoleConsume,
		PayloadCode:           payload,
		ReplenishUOPThreshold: 50,
	}}); err != nil {
		t.Fatalf("seed registry: %v", err)
	}

	// DB truth: 10 UOP, below the threshold of 50.
	seedBinWithUOP(t, db, payload, 10)

	m := eng.thresholdMonitor

	fires := captureThresholdFires(t, eng)
	preCount := fires.count(stationID)

	m.OnBinUOPDelta(payload, -1)

	deadline := time.Now().Add(2 * time.Second)
	var hit *firedBinding
	for time.Now().Before(deadline) {
		if fires.count(stationID) > preCount {
			hit = fires.find(stationID)
			if hit != nil {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if hit == nil {
		t.Fatalf("expected a signal — DB truth (10) is below threshold (50); outbox=%v", fires.fired)
	}
	if hit.CurrentUOP != 10 {
		t.Errorf("signal CurrentUOP = %d, want 10 (the authoritative DB read)", hit.CurrentUOP)
	}
}

// TestThresholdMonitor_SwapContradiction_RecordedWhenStocked pins that a
// manual swap request for a payload whose ledger reads fully stocked (>= its
// max binding threshold) records the contradiction (the stamp that throttles
// its manual_request_vs_ledger log) and fires nothing: the phantom on-hand
// shape, where the operator swaps while Core believes stocked.
func TestThresholdMonitor_SwapContradiction_RecordedWhenStocked(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	eng := newTestEngine(t, db, simulator.New())

	const (
		stationID = "station-c9-stocked"
		loader    = "MS-LOADER-C9"
		payload   = "P-C9-STOCKED"
	)

	if _, err := db.SyncDemandRegistry(stationID, []demands.RegistryEntry{{
		StationUID:            stationID,
		CoreNodeName:          loader,
		Role:                  protocol.ClaimRoleConsume,
		PayloadCode:           payload,
		ReplenishUOPThreshold: 50,
	}}); err != nil {
		t.Fatalf("seed registry: %v", err)
	}

	// DB truth: stocked at/above the threshold — nothing should fire.
	seedBinWithUOP(t, db, payload, 200)

	m := eng.thresholdMonitor

	fires := captureThresholdFires(t, eng)
	preCount := fires.count(stationID)

	m.NoteSwapRequestContradiction(payload)
	time.Sleep(200 * time.Millisecond)

	// The contradiction is recorded for this payload.
	m.mu.Lock()
	_, recorded := m.swapContradiction[payload]
	m.mu.Unlock()
	if !recorded {
		t.Error("expected the P2-C9 contradiction recorded for a swap requested against a stocked ledger")
	}

	// And NO order was created — the re-read reads stocked.
	if got := fires.count(stationID); got != preCount {
		t.Errorf("contradiction re-evaluation created %d signal(s); want 0 (C9 must never create an order)", got-preCount)
	}
}

// TestThresholdMonitor_SwapContradiction_NotRecordedWhenBelow pins the other
// half: a swap request for a genuinely below-threshold payload is the operator
// being right, not a contradiction — nothing is recorded. (A normal
// below-threshold signal may fire; that is the expected path and is covered
// elsewhere.)
func TestThresholdMonitor_SwapContradiction_NotRecordedWhenBelow(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	eng := newTestEngine(t, db, simulator.New())

	const (
		stationID = "station-c9-below"
		loader    = "MS-LOADER-C9-BELOW"
		payload   = "P-C9-BELOW"
	)

	if _, err := db.SyncDemandRegistry(stationID, []demands.RegistryEntry{{
		StationUID:            stationID,
		CoreNodeName:          loader,
		Role:                  protocol.ClaimRoleConsume,
		PayloadCode:           payload,
		ReplenishUOPThreshold: 50,
	}}); err != nil {
		t.Fatalf("seed registry: %v", err)
	}

	// DB truth: below threshold — the operator is right, no contradiction.
	seedBinWithUOP(t, db, payload, 10)

	m := eng.thresholdMonitor

	m.NoteSwapRequestContradiction(payload)
	time.Sleep(200 * time.Millisecond)

	m.mu.Lock()
	_, recorded := m.swapContradiction[payload]
	m.mu.Unlock()
	if recorded {
		t.Error("recorded a contradiction for a genuinely below-threshold payload; the operator is right, not contradicted")
	}
}

// TestThresholdMonitor_ReportBelowTheLedger_HoldsAndOpensADivergence pins that
// decisions read Core's count: the ledger reads stocked (a bound carrier at
// 150, threshold 100) while a fresh Edge report says it drained to 10. The
// report's arrival evaluates nothing, a delta judges the payload against 150
// and holds, and the disagreement is one open report_divergence episode for
// that carrier, Edge 10 against Core 150, which a count correction through
// the front door heals.
func TestThresholdMonitor_ReportBelowTheLedger_HoldsAndOpensADivergence(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	eng := newTestEngine(t, db, simulator.New())

	const (
		stationID = "station-r1-inverted"
		loader    = "MS-LOADER-R1"
		payload   = "P-R1-INVERTED"
	)

	if _, err := db.SyncDemandRegistry(stationID, []demands.RegistryEntry{{
		StationUID:            stationID,
		CoreNodeName:          loader,
		Role:                  protocol.ClaimRoleConsume,
		PayloadCode:           payload,
		ReplenishUOPThreshold: 100,
	}}); err != nil {
		t.Fatalf("seed registry: %v", err)
	}

	// Ledger truth: a bound carrier holding 150 at the line node — STOCKED.
	sd := testdb.SetupStandardData(t, db)
	bin := testdb.CreateBinAtNode(t, db, payload, sd.LineNode.ID, "BIN-R1")
	testutil.MustNoErr(t, func() error {
		_, err := db.DB.Exec(`UPDATE bins SET uop_remaining=150 WHERE id=$1`, bin.ID)
		return err
	}(), "set bin uop")
	var epoch int64
	testutil.MustNoErr(t, db.QueryRow(`SELECT delta_epoch FROM bins WHERE id=$1`, bin.ID).Scan(&epoch), "read epoch")

	fires := captureThresholdFires(t, eng)
	preCount := fires.count(stationID)

	// The Edge's report, through the real handler with the real monitor wired,
	// as the wire carries it: this carrier, this generation, nothing flushed
	// that Core has not applied, and a count of 10.
	svc := messaging.NewCoreDataService(db, messaging.NewCoreHandler(db, nil, "core", "", nil), service.EpochAnnounce{})
	svc.SetThresholdMonitor(eng.thresholdMonitor)
	var rep protocol.LinesideLevelReport
	testutil.MustNoErr(t, json.Unmarshal([]byte(fmt.Sprintf(
		`{"station":%q,"reported_at":%q,"entries":[{"core_node_name":%q,"payload_code":%q,"bin_count":1,"bin_uop":10,"bucket_qty":0,"bin_id":%d,"bin_epoch":%d,"flushed_seq":0}]}`,
		stationID, time.Now().UTC().Format(time.RFC3339Nano), sd.LineNode.Name, payload, bin.ID, epoch)), &rep), "decode report")
	svc.HandleLinesideLevelReport(&protocol.Envelope{
		Type: protocol.TypeData,
		Src:  protocol.Address{Role: protocol.RoleEdge, Station: stationID},
	}, &rep)

	// And a delta, which evaluates the payload against Core's count.
	eng.thresholdMonitor.OnBinUOPDelta(payload, -1)
	eng.after.settle()

	if got := fires.count(stationID); got != preCount {
		t.Errorf("fired %d signal(s); want 0 — the ledger reads 150 against a threshold of 100 and the report decides nothing (outbox=%v)",
			got-preCount, fires.fired)
	}

	var (
		class      string
		epBin      int64
		edge, core int
	)
	err := db.QueryRow(`SELECT op, bin_id, (detail->>'edge_count')::int, (detail->>'core_count')::int
		FROM bin_uop_exception
		WHERE kind = 'report_divergence' AND station_uid = $1 AND recovered_at IS NULL`, stationID).
		Scan(&class, &epBin, &edge, &core)
	testutil.MustNoErr(t, err, "no open report_divergence episode for the carrier")
	if class != "count" || epBin != bin.ID || edge != 10 || core != 150 {
		t.Errorf("episode = %s bin %d edge %d core %d, want count bin %d edge 10 core 150", class, epBin, edge, core, bin.ID)
	}
}

// TestThresholdMonitor_NegativeTotal_StillEmitsSignal pins, end to end, that a
// negative in-loop total still fires: a count goes negative when a press
// overpacks or parts arrive off the books, which is no reason to stop feeding
// the line, and the reading is too low.
//
// Scar: the monitor once refused to fire on a negative total; Springfield
// logged that refusal 1,119 times a day, the first link of a chain that ended
// with a changeover arming onto a dry source.
func TestThresholdMonitor_NegativeTotal_StillEmitsSignal(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	eng := newTestEngine(t, db, simulator.New())

	const (
		stationID = "station-negative"
		loader    = "MS-LOADER-NEG"
		payload   = "P-NEGATIVE"
	)

	if _, err := db.SyncDemandRegistry(stationID, []demands.RegistryEntry{{
		StationUID:            stationID,
		CoreNodeName:          loader,
		Role:                  protocol.ClaimRoleConsume,
		PayloadCode:           payload,
		ReplenishUOPThreshold: 50,
	}}); err != nil {
		t.Fatalf("seed registry: %v", err)
	}

	// DB truth is deeply negative (the Springfield SYN-PART07A.06 total): a bin
	// carrying -443 makes SystemUOPForPayload return -443.
	seedBinWithUOP(t, db, payload, -443)

	m := eng.thresholdMonitor

	fires := captureThresholdFires(t, eng)
	preCount := fires.count(stationID)

	// Drive the hot path the way a real delta would: the monitor re-reads the
	// authoritative sum (-443), which is below threshold and must be acted on.
	m.OnBinUOPDelta(payload, -1)
	eng.after.settle()

	if got := fires.count(stationID); got <= preCount {
		t.Errorf("negative in-loop total produced no LoopBelowThresholdSignal; want at least one — a wrong count must not starve the line (outbox=%v)",
			fires.fired)
	}
}

// TestThresholdMonitor_Resync_EngagesAndFiresSeededBinding pins the seed-ordering
// fix. A demand_registry binding written OUT-OF-BAND (seeddev writes it
// directly; the Edge pushes no claim config over the wire) is
// invisible to the monitor's one-shot startup sweep. Resync — called on Edge
// (re)connect — must engage that binding and fire it immediately when already
// below threshold, WITHOUT relying on a SyncDemandRegistry diff (the registry was
// already written, so there is none). Before the fix the binding stayed dark
// until Core restart — the exact dev-sim symptom.
func TestThresholdMonitor_Resync_EngagesAndFiresSeededBinding(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	eng := newTestEngine(t, db, simulator.New())

	const (
		stationID = "station-resync"
		loader    = "PLK-RESYNC"
		payload   = "BRKT-RESYNC"
	)

	// Seed the registry directly (the seed path), with NO OnThresholdChanges
	// notification — exactly how a fresh dev seed leaves the running monitor
	// stale. No bins of this payload exist → system UOP is 0, below threshold.
	if _, err := db.SyncDemandRegistry(stationID, []demands.RegistryEntry{{
		StationUID:            stationID,
		CoreNodeName:          loader,
		Role:                  protocol.ClaimRoleProduce,
		PayloadCode:           payload,
		ReplenishUOPThreshold: 50,
	}}); err != nil {
		t.Fatalf("seed registry: %v", err)
	}

	fires := captureThresholdFires(t, eng)
	preCount := fires.count(stationID)

	// The Edge (re)connects → Resync. No diff is available, so only Resync can
	// engage the binding and fire it.
	eng.thresholdMonitor.Resync(stationID)

	deadline := time.Now().Add(2 * time.Second)
	var hit *firedBinding
	for time.Now().Before(deadline) {
		if fires.count(stationID) > preCount {
			hit = fires.find(stationID)
			if hit != nil {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if hit == nil {
		t.Fatalf("expected Resync to fire LoopBelowThresholdSignal to %s, outbox=%v", stationID, fires.fired)
	}
	if hit.PayloadCode != payload || hit.CoreNodeName != loader || hit.Threshold != 50 {
		t.Errorf("signal = payload=%q node=%q threshold=%d, want %s/%s/50", hit.PayloadCode, hit.CoreNodeName, hit.Threshold, payload, loader)
	}

	// Station scoping: Resync of a DIFFERENT station must not fire this binding.
	base := fires.count(stationID)
	eng.thresholdMonitor.Resync("some-other-station")
	time.Sleep(200 * time.Millisecond)
	if got := fires.count(stationID); got != base {
		t.Errorf("Resync(other-station) fired %s's binding (%d → %d)", stationID, base, got)
	}
}

// The tests here watch the fire decision itself, through the monitor's hook:
// did it decide to replenish this binding, and with what reading. Reading the
// outbox for orders would tie every test to a full loader configuration, a
// payload capacity and free windows, so a fixture gap would read as "did not
// fire"; what happens downstream belongs to ReplenishLoader's own tests.

// firedBinding is one decision the monitor made.
type firedBinding struct {
	StationID    string
	CoreNodeName string
	PayloadCode  string
	Threshold    int
	CurrentUOP   int
	Reason       string
	OriginID     string
}

// fireLog records the monitor's decisions. Concurrency-safe: the startup sweep
// runs on its own goroutine.
type fireLog struct {
	mu    sync.Mutex
	fired []firedBinding
}

// captureThresholdFires installs the recorder on a started engine's monitor.
// Call after eng.Start(), before the action under test.
func captureThresholdFires(t *testing.T, eng *Engine) *fireLog {
	t.Helper()
	m := eng.ThresholdMonitor()
	if m == nil {
		t.Fatal("engine has no threshold monitor")
	}
	fl := &fireLog{}
	m.fireHook = func(b thresholdEntry, total int, reason, originID string) {
		fl.mu.Lock()
		defer fl.mu.Unlock()
		fl.fired = append(fl.fired, firedBinding{
			StationID: b.stationID, CoreNodeName: b.coreNodeName, PayloadCode: b.payloadCode,
			Threshold: b.threshold, CurrentUOP: total, Reason: reason, OriginID: originID,
		})
	}
	return fl
}

// count returns how many decisions have been made for a station.
func (f *fireLog) count(stationID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, b := range f.fired {
		if b.StationID == stationID {
			n++
		}
	}
	return n
}

// find returns the most recent decision for a station, or nil.
func (f *fireLog) find(stationID string) *firedBinding {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.fired) - 1; i >= 0; i-- {
		if f.fired[i].StationID == stationID {
			b := f.fired[i]
			return &b
		}
	}
	return nil
}

// TestThresholdMonitor_StartupSweep_NegativeTotal_StillEmitsSignal pins that
// the boot pass orders on a negative total too: restarting Core is what an
// operator reaches for because the counts look wrong, so a sweep that ordered
// nothing would keep a starving line starving. The sweep routes through
// checkBindings, one fire decision with one set of guards.
func TestThresholdMonitor_StartupSweep_NegativeTotal_StillEmitsSignal(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	eng := newTestEngine(t, db, simulator.New())

	const (
		stationID = "station-sweep-negative"
		loader    = "MS-LOADER-SWEEP"
		payload   = "P-SWEEP-NEG"
	)

	if _, err := db.SyncDemandRegistry(stationID, []demands.RegistryEntry{{
		StationUID:            stationID,
		CoreNodeName:          loader,
		Role:                  protocol.ClaimRoleConsume,
		PayloadCode:           payload,
		ReplenishUOPThreshold: 50,
	}}); err != nil {
		t.Fatalf("seed registry: %v", err)
	}

	// A bin carrying a deeply negative count is what makes the payload's
	// in-loop total negative — the Springfield SYN-PART07A.06 shape.
	seedBinWithUOP(t, db, payload, -443)

	fires := captureThresholdFires(t, eng)
	preCount := fires.count(stationID)

	// Drive the sweep directly rather than waiting out Run()'s 3s grace.
	eng.thresholdMonitor.startupSweep(context.Background())

	if got := fires.count(stationID); got <= preCount {
		t.Errorf("startup sweep emitted no signal on a negative in-loop total; want at least one — a restart is what an operator does BECAUSE the counts look wrong, and it must not leave the line unserved (outbox=%v)",
			fires.fired)
	}
}

// seedBinWithUOP creates one available bin carrying the given uop_remaining for
// a payload, so that payload's authoritative in-loop total (SystemUOPForPayload)
// reflects it. Used both to seed a negative total (bins go negative under the
// SME overpack/underpack lock; buckets cannot — CHECK qty >= 0 — so a negative
// TOTAL always means the bin count drifted) and to seed a stocked total that
// must NOT fire.
func seedBinWithUOP(t *testing.T, db *store.DB, payloadCode string, uop int) {
	t.Helper()
	sd := testdb.SetupStandardData(t, db)
	bin := testdb.CreateBinAtNode(t, db, payloadCode, sd.StorageNode.ID, "BIN-"+payloadCode)
	testutil.MustNoErr(t, func() error {
		_, err := db.DB.Exec(`UPDATE bins SET payload_code=$1, uop_remaining=$2 WHERE id=$3`, payloadCode, uop, bin.ID)
		return err
	}(), "seed bin with uop")
}

// TestThresholdMonitor_AFlaggedCarrierAtTheLoaderDoesNotHoldOffTheRefill pins
// that a carrier flagged undeclared_carrier_at (a press finished the part onto
// a carrier it may not ride) is not reorder stock: no sourcing reader fetches
// it, so the total excludes it, the place reads below its threshold, and
// replenishment fires at 0.
//
// Scar: counted, at a threshold equal to the carrier's count the total could
// never fall below it, so the loader never refired and the part left the
// plant.
func TestThresholdMonitor_AFlaggedCarrierAtTheLoaderDoesNotHoldOffTheRefill(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	eng := newTestEngine(t, db, simulator.New())
	sd := testdb.SetupStandardData(t, db)

	const (
		stationID = "station-flagged-carrier"
		payload   = "P-FLAGGED-CARRIER"
	)
	loader := sd.LineNode.Name

	fits := &bins.BinType{Code: "FC-FITS"}
	foreign := &bins.BinType{Code: "FC-FOREIGN"}
	for _, bt := range []*bins.BinType{fits, foreign} {
		testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type "+bt.Code)
	}
	part := &payloads.Payload{Code: payload, UOPCapacity: 40}
	testutil.MustNoErr(t, payloads.Create(db.DB, part), "create the part")
	testutil.MustNoErr(t, db.SetPayloadBinTypes(part.ID, []int64{fits.ID}), "the part rides FC-FITS only")

	if _, err := db.SyncDemandRegistry(stationID, []demands.RegistryEntry{{
		StationUID:            stationID,
		CoreNodeName:          loader,
		Role:                  protocol.ClaimRoleProduce,
		PayloadCode:           payload,
		ReplenishUOPThreshold: 40,
	}}); err != nil {
		t.Fatalf("seed registry: %v", err)
	}

	// The wrong carrier at the loader, finished by the press: lands, flagged.
	b := &bins.Bin{BinTypeID: foreign.ID, Label: "BIN-FC-WRONG", NodeID: &sd.LineNode.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(b), "the carrier at the loader")
	testutil.MustNoErr(t, eng.binManifest.RecordProducedBinFromTemplate(b.ID, payload, nil, "", nil, nil),
		"the press finishes the part onto it")
	var flagged bool
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT undeclared_carrier_at IS NOT NULL FROM bins WHERE id=$1`, b.ID).Scan(&flagged),
		"read the finding")
	if !flagged {
		t.Fatal("the press door did not flag the carrier; the chain this pins starts with the flag")
	}

	fires := captureThresholdFires(t, eng)
	preCount := fires.count(stationID)
	eng.thresholdMonitor.OnBinUOPDelta(payload, -1)

	deadline := time.Now().Add(2 * time.Second)
	var hit *firedBinding
	for time.Now().Before(deadline) && hit == nil {
		if fires.count(stationID) > preCount {
			hit = fires.find(stationID)
		}
		if hit == nil {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if hit == nil {
		t.Fatalf("the loader did not refire: the flagged carrier's 40 still count toward a threshold of 40, "+
			"and nothing can fetch them (outbox=%v)", fires.fired)
	}
	if hit.CurrentUOP != 0 {
		t.Errorf("fired at CurrentUOP %d, want 0: the flagged carrier's parts are not reorder stock", hit.CurrentUOP)
	}
}

// TestCountHandlers_ReturnWhileTheScanLockIsHeld: the inbound reader runs both
// count handlers, a station's log page and a pile level, and neither waits for
// the scan lock, though the refill the count makes due acquires under it. The refill is real: the monitor, the
// loader's decision, the order and its acquire. The order is born while the
// lock is still held, and acquired once it is let go.
//
// Scar: both handlers sat in AcquireOne until the lock was free, with every
// message of every station behind them.
func TestCountHandlers_ReturnWhileTheScanLockIsHeld(t *testing.T) {
	t.Parallel()
	const station = "edge.count-lock"
	for _, c := range []struct {
		name  string
		stock int // in bins, above the threshold of 100 with the pile
		pile  int
		count func(t *testing.T, db *store.DB, svc *messaging.CoreDataService, env *protocol.Envelope, part, seat string, binID int64)
	}{
		{"log page", 101, 0, func(t *testing.T, db *store.DB, svc *messaging.CoreDataService, env *protocol.Envelope, part, seat string, binID int64) {
			// The station on era 1, the cart landed at the seat at stamp 700,
			// and one stroke drawing 5 parts from it.
			in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: part,
				Parts: 5, CartPresent: true, CartPart: part, CartPartRecorded: true}
			body, err := json.Marshal(map[string]any{"seat": 1, "node": seat, "rule": protocol.CountRuleVersion,
				"in": in, "out": protocol.Stroke(in), "cart": binID, "told": 700})
			if err != nil {
				t.Errorf("a row body: %v", err)
				return
			}
			row, err := json.Marshal(protocol.LogRow{ID: 1, Kind: "draw", Body: body})
			if err != nil {
				t.Errorf("a row: %v", err)
				return
			}
			svc.HandleLogPage(env, &protocol.LogPage{Era: 1, First: 1, Rows: []json.RawMessage{row}})
		}},
		{"lineside bucket level", 40, 80, func(_ *testing.T, _ *store.DB, svc *messaging.CoreDataService, env *protocol.Envelope, part, seat string, _ int64) {
			svc.HandleLinesideBucketLevel(env, &protocol.LinesideBucketLevel{CoreNodeName: seat, PayloadCode: part,
				State: protocol.LinesideBucketActive, Qty: 50, SequenceID: 1, WindowEnd: time.Now().UTC()})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			sd := testdb.SetupStandardData(t, db)
			registerActiveEdge(t, db, station)
			const part = "COUNT-LOCK-PART"
			testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: part, UOPCapacity: 10}), "payload")
			market := &nodes.Node{Name: "COUNT-LOCK-MARKET", Enabled: true}
			testutil.MustNoErr(t, db.CreateNode(market), "market")
			window := &nodes.Node{Name: "COUNT-LOCK-W", Enabled: true}
			testutil.MustNoErr(t, db.CreateNode(window), "window")
			bin := testdb.CreateBinAtNode(t, db, part, sd.LineNode.ID, "COUNT-LOCK-BIN")
			_, err := db.Exec(`UPDATE bins SET uop_remaining=$1 WHERE id=$2`, c.stock, bin.ID)
			testutil.MustNoErr(t, err, "stock")
			if c.pile > 0 {
				_, err := db.Exec(`INSERT INTO lineside_buckets (station_uid, core_node_name, payload_code, state, qty)
					VALUES ($1, $2, $3, $4, $5)`, station, sd.LineNode.Name, part, string(protocol.LinesideBucketActive), c.pile)
				testutil.MustNoErr(t, err, "pile")
			}
			_, err = db.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 1, 0)`, station)
			testutil.MustNoErr(t, err, "the station at era 1")
			_, err = db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, to_node_id, to_station_uid, to_era, to_applied)
				VALUES (700, $1, 'arrival', $2, $3, 1, 0)`, bin.ID, sd.LineNode.ID, station)
			testutil.MustNoErr(t, err, "the cart's landing")
			ls := service.NewLoaderService(db, nil)
			loader, err := ls.CreateLoader(service.LoaderCreate{Name: "COUNT-LOCK-LOADER", Role: loaders.RoleProduce,
				InboundSource: market.Name, PulledDirectly: true})
			testutil.MustNoErr(t, err, "loader")
			testutil.MustNoErr(t, ls.SetHome(loader, window.ID, "", "", 0), "window row")
			testutil.MustNoErr(t, ls.SetPayload(loader, part, 100), "threshold")

			eng := newTestEngine(t, db, testdb.NewTrackingBackend())
			svc := messaging.NewCoreDataService(db, messaging.NewCoreHandler(db, nil, "core", "", nil), service.EpochAnnounce{})
			svc.SetThresholdMonitor(eng.thresholdMonitor)
			env := &protocol.Envelope{Type: protocol.TypeData,
				Src: protocol.Address{Role: protocol.RoleEdge, Station: station}}

			held, letGo := make(chan struct{}), make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(letGo) }) }
			t.Cleanup(release)
			go eng.fulfillment.Door(func() { close(held); <-letGo })
			<-held

			returned := make(chan struct{})
			go func() {
				c.count(t, db, svc, env, part, sd.LineNode.Name, bin.ID)
				close(returned)
			}()
			refill := func() (n, acquired int) {
				testutil.MustNoErr(t, db.QueryRow(`SELECT count(*), count(*) FILTER (WHERE status <> 'pending')
					FROM orders WHERE delivery_node = $1`, window.Name).Scan(&n, &acquired), "the refill")
				return n, acquired
			}
			waitFor := func(d time.Duration, ok func() bool) bool {
				for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
					if ok() {
						return true
					}
				}
				return false
			}
			born := waitFor(10*time.Second, func() bool { n, _ := refill(); return n == 1 })
			if !born {
				t.Fatal("fixture: the count made no refill, so this test holds the lock against nothing")
			}
			select {
			case <-returned:
			case <-time.After(2 * time.Second):
				t.Errorf("the %s handler had not returned 2 s after its refill was born: "+
					"the inbound reader is waiting for scanMu", c.name)
			}
			if n, acquired := refill(); acquired != 0 {
				t.Errorf("%d of %d refill orders were acquired while the scan lock was held", acquired, n)
			}
			release()
			<-returned
			if !waitFor(10*time.Second, func() bool { _, acquired := refill(); return acquired == 1 }) {
				t.Error("the refill was never acquired after the scan lock was let go")
			}
		})
	}
}
