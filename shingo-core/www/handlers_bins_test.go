//go:build docker

package www

import (
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"shingo/protocol"
	"shingo/protocol/debuglog"
	"shingo/protocol/testutil"
	"shingocore/config"
	"shingocore/engine"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/audit"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/plantclaims"
)

// testHandlers creates a Handlers struct backed by a real Postgres database and a
// real Engine (with background goroutines). This is heavier than strictly needed for
// DB+audit tests, but follows the shingo-core convention: real DB via testdb.Open,
// simulator for fleet, no handrolled mocks. The interface a lighter stub would
// implement already exists — Handlers holds ServiceAccess and EngineOrchestration
// (engine_iface.go; router.go's engine and orchestration fields) — and these tests
// use the real Engine behind it by choice, not for want of a seam.
func testHandlers(t *testing.T) (*Handlers, *store.DB) {
	t.Helper()
	db := testdb.Open(t)
	return handlersOver(t, db), db
}

// handlersOver is testHandlers over a store the test opened.
func handlersOver(t *testing.T, db *store.DB) *Handlers {
	t.Helper()
	sim := simulator.New()

	cfg := config.Defaults()
	cfg.Messaging.StationID = "test-www"

	// The engine's log goes quiet when the test ends: Engine.Stop does not wait
	// for the after-queue's goroutine, so a job still running (a threshold
	// recheck after a count) logs after the test, and t.Logf would race its end.
	// A line after cleanup is dropped; the lock makes drop and send exclusive.
	var logMu sync.Mutex
	ended := false
	logf := func(format string, args ...any) {
		logMu.Lock()
		defer logMu.Unlock()
		if !ended {
			t.Logf(format, args...)
		}
	}
	t.Cleanup(func() {
		logMu.Lock()
		ended = true
		logMu.Unlock()
	})

	eng := engine.New(engine.Config{
		AppConfig: cfg,
		DB:        db,
		Fleet:     sim,
		MsgClient: nil,
		LogFunc:   logf,
	})
	eng.Start()
	t.Cleanup(func() { eng.Stop() })

	hub := NewEventHub()
	hub.Start()
	t.Cleanup(func() { hub.Stop() })

	dbgLog, _ := debuglog.New(64, nil)

	h := &Handlers{
		engine:        eng,
		orchestration: eng,
		sessions:      newSessionStore("test-secret"),
		tmpls:         make(map[string]*template.Template),
		eventHub:      hub,
		debugLog:      dbgLog,
	}
	return h
}

// setupBinForAction creates standard data and a bin at the storage node.
// Returns the handlers, db, standard data, and the bin.
func setupBinForAction(t *testing.T) (*Handlers, *store.DB, *testdb.StandardData, *bins.Bin) {
	t.Helper()
	h, db := testHandlers(t)
	sd := testdb.SetupStandardData(t, db)
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-ACTION-1")
	return h, db, sd, bin
}

// mustJSON marshals v to json.RawMessage; panics on error.
func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	testutil.MustNoErr(t, err, "mustJSON")
	return b
}

// requireAudit asserts that the most recent audit entry for a bin matches the expected fields.
func requireAudit(t *testing.T, db *store.DB, binID int64, action, oldVal, newVal, actor string) {
	t.Helper()
	entries, err := db.ListEntityAudit("bin", binID)
	testutil.MustNoErr(t, err, "list audit")
	// The engine wiring (wiring.go) writes a second audit entry on
	// EventBinUpdated, actor "system", newer than the handler's (the bus is
	// synchronous); some actions match the handler's ("locked", "counted",
	// "cleared"), so the handler's entry is found by action and actor.
	var found *audit.Entry
	for _, e := range entries {
		if e.Action == action && e.Actor == actor {
			found = e
			break
		}
	}
	if found == nil {
		t.Fatalf("expected audit entry with action %q for bin %d, got %d entries: %v", action, binID, len(entries), auditActions(entries))
		return
	}
	e := found
	if e.Action != action {
		t.Errorf("audit action: got %q, want %q", e.Action, action)
	}
	if e.OldValue != oldVal {
		t.Errorf("audit old_value: got %q, want %q", e.OldValue, oldVal)
	}
	if e.NewValue != newVal {
		t.Errorf("audit new_value: got %q, want %q", e.NewValue, newVal)
	}
	if e.Actor != actor {
		t.Errorf("audit actor: got %q, want %q", e.Actor, actor)
	}
}

// auditActions returns a summary of audit entry actions for error messages.
func auditActions(entries []*audit.Entry) []string {
	actions := make([]string, len(entries))
	for i, e := range entries {
		actions[i] = e.Action
	}
	return actions
}

// findAuditByAction returns the first audit entry matching the given action, or nil.
func findAuditByAction(entries []*audit.Entry, action string) *audit.Entry {
	for _, e := range entries {
		if e.Action == action {
			return e
		}
	}
	return nil
}

// --- Simple status transitions ---

func TestExecuteBinAction_Activate(t *testing.T) {
	t.Parallel()
	h, db, _, bin := setupBinForAction(t)

	// Set bin to a non-available status first so activate is meaningful.
	db.UpdateBinStatus(bin.ID, "flagged")

	testutil.MustNoErr(t, h.executeBinAction(bin, "activate", nil), "activate")

	got, _ := db.GetBin(bin.ID)
	if got.Status != "available" {
		t.Errorf("status after activate: got %q, want %q", got.Status, "available")
	}
	requireAudit(t, db, bin.ID, "status", "available", "available", "ui")
}

func TestExecuteBinAction_Flag(t *testing.T) {
	t.Parallel()
	h, db, _, bin := setupBinForAction(t)

	testutil.MustNoErr(t, h.executeBinAction(bin, "flag", nil), "flag")

	got, _ := db.GetBin(bin.ID)
	if got.Status != "flagged" {
		t.Errorf("status after flag: got %q, want %q", got.Status, "flagged")
	}
	requireAudit(t, db, bin.ID, "status", "available", "flagged", "ui")
}

func TestExecuteBinAction_Maintenance(t *testing.T) {
	t.Parallel()
	h, db, _, bin := setupBinForAction(t)

	testutil.MustNoErr(t, h.executeBinAction(bin, "maintenance", nil), "maintenance")

	got, _ := db.GetBin(bin.ID)
	if got.Status != "maintenance" {
		t.Errorf("status after maintenance: got %q, want %q", got.Status, "maintenance")
	}
	requireAudit(t, db, bin.ID, "status", "available", "maintenance", "ui")
}

func TestExecuteBinAction_Retire(t *testing.T) {
	t.Parallel()
	h, db, _, bin := setupBinForAction(t)

	testutil.MustNoErr(t, h.executeBinAction(bin, "retire", nil), "retire")

	got, _ := db.GetBin(bin.ID)
	if got.Status != "retired" {
		t.Errorf("status after retire: got %q, want %q", got.Status, "retired")
	}
	requireAudit(t, db, bin.ID, "status", "available", "retired", "ui")
}

// --- Complex actions ---

func TestExecuteBinAction_Lock(t *testing.T) {
	t.Parallel()
	h, db, _, bin := setupBinForAction(t)

	params := mustJSON(t, map[string]string{"actor": "maintenance-tech"})
	testutil.MustNoErr(t, h.executeBinAction(bin, "lock", params), "lock")

	got, _ := db.GetBin(bin.ID)
	if !got.Locked {
		t.Error("bin should be locked after lock action")
	}
	if got.LockedBy != "maintenance-tech" {
		t.Errorf("locked_by: got %q, want %q", got.LockedBy, "maintenance-tech")
	}
	requireAudit(t, db, bin.ID, "locked", "", "maintenance-tech", "maintenance-tech")
}

func TestExecuteBinAction_Lock_NoExplicitActor(t *testing.T) {
	t.Parallel()
	h, db, _, bin := setupBinForAction(t)

	// No actor param — resolveActor("") returns "ui", which passes the
	// `if actor == ""` guard. Lock succeeds with actor "ui".
	testutil.MustNoErr(t, h.executeBinAction(bin, "lock", nil), "lock with no explicit actor should succeed (resolves to 'ui')")

	got, _ := db.GetBin(bin.ID)
	if !got.Locked {
		t.Error("bin should be locked")
	}
	if got.LockedBy != "ui" {
		t.Errorf("locked_by: got %q, want %q", got.LockedBy, "ui")
	}
}

func TestExecuteBinAction_Unlock(t *testing.T) {
	t.Parallel()
	h, db, _, bin := setupBinForAction(t)

	// Lock first, then unlock.
	db.LockBin(bin.ID, "someone")
	bin.LockedBy = "someone" // update the in-memory copy to match

	testutil.MustNoErr(t, h.executeBinAction(bin, "unlock", nil), "unlock")

	got, _ := db.GetBin(bin.ID)
	if got.Locked {
		t.Error("bin should be unlocked after unlock action")
	}
	requireAudit(t, db, bin.ID, "unlocked", "someone", "", "ui")
}

func TestExecuteBinAction_Release(t *testing.T) {
	t.Parallel()
	h, db, _, bin := setupBinForAction(t)

	// Stage the bin first so release actually transitions staged → available.
	db.StageBin(bin.ID, nil)
	bin.Status = "staged" // keep in-memory copy in sync (executeBinAction reads b.Status for oldStatus)

	testutil.MustNoErr(t, h.executeBinAction(bin, "release", nil), "release")

	got, _ := db.GetBin(bin.ID)
	if got.Status != "available" {
		t.Errorf("status after release: got %q, want %q", got.Status, "available")
	}
	if got.StagedAt != nil {
		t.Error("staged_at should be nil after release")
	}
	requireAudit(t, db, bin.ID, "status", "staged", "available", "ui")
}

// TestExecuteBinAction_Release_RefusesNonStaged: release is for a STAGED bin.
// A release aimed at a bin in any other status is refused, leaves the status
// exactly as it was, and writes no status audit line. Before, it wrote
// available over the bin and audited "staged -> available" whatever the bin
// really was.
func TestExecuteBinAction_Release_RefusesNonStaged(t *testing.T) {
	t.Parallel()
	h, db, _, bin := setupBinForAction(t)

	testutil.MustNoErr(t, db.UpdateBinStatus(bin.ID, "flagged"), "flag the bin")
	bin.Status = "flagged"

	if err := h.executeBinAction(bin, "release", nil); err == nil {
		t.Error("release of a flagged bin returned nil, want a not-staged error")
	}
	got, _ := db.GetBin(bin.ID)
	if got.Status != "flagged" {
		t.Errorf("status after a refused release = %q, want %q — a release must not flatten a status it does not own", got.Status, "flagged")
	}
	entries, _ := db.ListEntityAudit("bin", bin.ID)
	for _, e := range entries {
		if e.Action == "status" && e.NewValue == "available" {
			t.Errorf("audit recorded a release (%q -> %q) that did not happen", e.OldValue, e.NewValue)
		}
	}
}

// --- Payload actions ---

func TestExecuteBinAction_LoadPayload(t *testing.T) {
	t.Parallel()
	h, db, sd, _ := setupBinForAction(t)

	// Create a clean bin without manifest for loading.
	bt, _ := db.GetBinTypeByCode("DEFAULT")
	nodeID := sd.StorageNode.ID
	cleanBin := &bins.Bin{BinTypeID: bt.ID, Label: "BIN-LOAD-1", NodeID: &nodeID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(cleanBin), "create clean bin")
	cleanBin, _ = db.GetBin(cleanBin.ID)

	params := mustJSON(t, map[string]any{
		"payload_code": sd.Payload.Code,
		"uop_override": 50,
	})
	testutil.MustNoErr(t, h.executeBinAction(cleanBin, "load_payload", params), "load_payload")

	got, _ := db.GetBin(cleanBin.ID)
	if got.PayloadCode != sd.Payload.Code {
		t.Errorf("payload_code: got %q, want %q", got.PayloadCode, sd.Payload.Code)
	}
	requireAudit(t, db, cleanBin.ID, "loaded", "", sd.Payload.Code, "ui")
}

// adjustmentsForBin drains the outbox and returns every UOPAdjustment naming
// this bin. It returns them ALL rather than the one the caller wants, because
// the count is half of what these tests assert: this door announced twice for
// one load until the declarer landed, and a helper that filtered would have
// hidden that.
func adjustmentsForBin(t *testing.T, db *store.DB, binID int64) []protocol.UOPAdjustment {
	t.Helper()
	msgs, err := db.ListPendingOutbox(20)
	testutil.MustNoErr(t, err, "list outbox")
	var out []protocol.UOPAdjustment
	for _, m := range msgs {
		if m.MsgType != "data."+protocol.SubjectUOPAdjustment {
			continue
		}
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "unmarshal envelope")
		var d protocol.Data
		testutil.MustNoErr(t, json.Unmarshal(env.Payload, &d), "unmarshal data wrapper")
		var a protocol.UOPAdjustment
		testutil.MustNoErr(t, json.Unmarshal(d.Body, &a), "unmarshal uop adjustment")
		if a.BinID == binID {
			out = append(out, a)
		}
	}
	return out
}

// TestExecuteBinAction_LoadPayload_AnnouncesOnceAsAPerson pins that an admin
// load tells the Edge what the tile holds, once, declared by a person, as the
// epoch bump's own announcement (the in-transaction half is
// TestSetForProduction_AnnouncementRollsBackWithTheReset). No OrderDelivered
// names an admin-loaded bin, so without it the station never binds the slot.
//
// Scar: two admin loads at Springfield sat unbound for about seven hours, their
// PLC ticks piling into pending_uop_delta, until someone cycle-counted them.
func TestExecuteBinAction_LoadPayload_AnnouncesOnceAsAPerson(t *testing.T) {
	t.Parallel()
	h, db, sd, _ := setupBinForAction(t)

	btRaw, err := db.GetBinTypeByCode("DEFAULT")
	bt := testutil.Must(t, btRaw, err, `db.GetBinTypeByCode("DEFAULT")`)
	// A load is addressed like the landing (not sent at storage), so the bin
	// stands at the line seat a station claims.
	nodeID := sd.LineNode.ID
	claimSeatFor(t, db, "stn-www", sd.LineNode.Name)
	cleanBin := &bins.Bin{BinTypeID: bt.ID, Label: "BIN-LOAD-BIND-1", NodeID: &nodeID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(cleanBin), "create clean bin")
	freshRaw, err := db.GetBin(cleanBin.ID)
	cleanBin = testutil.Must(t, freshRaw, err, "db.GetBin(cleanBin.ID)")

	params := mustJSON(t, map[string]any{
		"payload_code": sd.Payload.Code,
		"uop_override": 50,
	})
	testutil.MustNoErr(t, h.executeBinAction(cleanBin, "load_payload", params), "load_payload")

	loadedRaw, err := db.GetBin(cleanBin.ID)
	loaded := testutil.Must(t, loadedRaw, err, "db.GetBin after the load")
	adjs := adjustmentsForBin(t, db, cleanBin.ID)
	if len(adjs) != 1 {
		t.Fatalf("load enqueued %d UOPAdjustments for bin %d, want exactly 1 — zero means the "+
			"station never binds it and the bin sits not counting; more than one means the door "+
			"is announcing beside the bump again, and the extra one is the copy that is not in "+
			"the load's transaction", len(adjs), cleanBin.ID)
	}
	adj := adjs[0]
	if protocol.IsLifecycleActor(adj.Actor) {
		t.Errorf("Actor = %q, which the station reads as machine and will not bind an empty "+
			"slot from — the load would announce itself and change nothing", adj.Actor)
	}
	if adj.CoreNodeName != loaded.NodeName {
		t.Errorf("CoreNodeName: got %q, want %q (the bin's node)", adj.CoreNodeName, loaded.NodeName)
	}
	if adj.NewRemaining != 50 {
		t.Errorf("NewRemaining: got %d, want 50 (the override)", adj.NewRemaining)
	}
	if adj.Epoch != loaded.DeltaEpoch {
		t.Errorf("Epoch: got %d, want %d (the bin's delta_epoch) — a bind seeded with the wrong "+
			"generation emits deltas Core drops, re-detaching the stream this repairs",
			adj.Epoch, loaded.DeltaEpoch)
	}
	if adj.Released {
		t.Error("Released = true, want false — the bin did not leave the node")
	}
	if !adj.PayloadKnown || adj.PayloadCode != sd.Payload.Code {
		t.Errorf("PayloadCode/PayloadKnown = %q/%v, want %q/true — a person's load names the part, or "+
			"the station keeps counting the carrier as the part it last knew and Core refuses every count",
			adj.PayloadCode, adj.PayloadKnown, sd.Payload.Code)
	}
}

// TestExecuteBinAction_Clear_AnnouncesOnceAsAPerson is the load's mirror: the
// clear announces once, as a person, a count of zero, which is what binds a
// staged carrier the station never bound.
//
// Scar: the admin clear once announced a release, unbinding a seat whose
// carrier was still on the node: ticks piled into pending_uop_delta against no
// bin, and on a node already unbound the correction was refused outright, so
// at Hopkinsville the operator's instinctive fix guaranteed no recovery.
func TestExecuteBinAction_Clear_AnnouncesOnceAsAPerson(t *testing.T) {
	t.Parallel()
	h, db, sd, _ := setupBinForAction(t)

	btRaw, err := db.GetBinTypeByCode("DEFAULT")
	bt := testutil.Must(t, btRaw, err, `db.GetBinTypeByCode("DEFAULT")`)
	// As the load test above, the bin stands at a seat a station claims, where
	// the clear is announced.
	nodeID := sd.LineNode.ID
	claimSeatFor(t, db, "stn-www", sd.LineNode.Name)
	loadedBin := &bins.Bin{BinTypeID: bt.ID, Label: "BIN-CLEAR-ONCE-1", NodeID: &nodeID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(loadedBin), "create bin")
	madeRaw, err := db.GetBin(loadedBin.ID)
	loadedBin = testutil.Must(t, madeRaw, err, "db.GetBin(loadedBin.ID)")
	params := mustJSON(t, map[string]any{"payload_code": sd.Payload.Code, "uop_override": 12})
	testutil.MustNoErr(t, h.executeBinAction(loadedBin, "load_payload", params), "load_payload")

	afterLoadRaw, err := db.GetBin(loadedBin.ID)
	loadedBin = testutil.Must(t, afterLoadRaw, err, "db.GetBin after the load")
	before := len(adjustmentsForBin(t, db, loadedBin.ID))
	testutil.MustNoErr(t, h.executeBinAction(loadedBin, "clear", nil), "clear")

	adjs := adjustmentsForBin(t, db, loadedBin.ID)
	if len(adjs) != before+1 {
		t.Fatalf("clear enqueued %d UOPAdjustments (total %d, was %d), want exactly 1 more",
			len(adjs)-before, len(adjs), before)
	}
	adj := adjs[len(adjs)-1]
	if protocol.IsLifecycleActor(adj.Actor) {
		t.Errorf("Actor = %q, which the station reads as machine — an already-unbound slot would "+
			"stay unbound, which is the trap where the operator's instinctive fix guaranteed no "+
			"recovery", adj.Actor)
	}
	if adj.NewRemaining != 0 {
		t.Errorf("NewRemaining: got %d, want 0 — a clear declares the carrier empty", adj.NewRemaining)
	}
	if adj.Released {
		t.Error("Released = true, want false — a clear moves nothing; the carrier is still on the node")
	}
	if !adj.PayloadKnown || adj.PayloadCode != "" {
		t.Errorf("PayloadCode/PayloadKnown = %q/%v, want \"\"/true — a person's clear names the carrier empty",
			adj.PayloadCode, adj.PayloadKnown)
	}
}

// TestExecuteBinAction_LoadPayload_DeclaredZeroIsRefused: a carrier is loaded
// with 1 or more, so a Load Payload declaring 0 is refused with the LOAD's
// sentence and the bin is unchanged. A blank count is still the standard pack
// (absent is not 0: uop_override is a pointer).
func TestExecuteBinAction_LoadPayload_DeclaredZeroIsRefused(t *testing.T) {
	t.Parallel()
	h, db, sd, _ := setupBinForAction(t)
	bt, err := db.GetBinTypeByCode("DEFAULT")
	bt = testutil.Must(t, bt, err, `db.GetBinTypeByCode("DEFAULT")`)
	nodeID := sd.StorageNode.ID
	clean := &bins.Bin{BinTypeID: bt.ID, Label: "BIN-LOAD-ZERO", NodeID: &nodeID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(clean), "create clean bin")
	before, err := db.GetBin(clean.ID)
	before = testutil.Must(t, before, err, "read the bin")

	err = h.executeBinAction(before, "load_payload", mustJSON(t, map[string]any{
		"payload_code": sd.Payload.Code, "uop_override": 0}))
	if err == nil || err.Error() != loadOfZero {
		t.Errorf("load_payload with a count of 0 answered %v, want %q", err, loadOfZero)
	}
	after, err := db.GetBin(clean.ID)
	after = testutil.Must(t, after, err, "re-read the bin")
	if after.PayloadCode != before.PayloadCode || after.UOPRemaining != before.UOPRemaining ||
		after.DeltaEpoch != before.DeltaEpoch {
		t.Errorf("the refused load wrote the bin: payload %q uop %d epoch %d, was %q %d %d",
			after.PayloadCode, after.UOPRemaining, after.DeltaEpoch,
			before.PayloadCode, before.UOPRemaining, before.DeltaEpoch)
	}
}

// TestExecuteBinAction_LoadPayload_NoStandardPackNeedsACount: a blank count is
// the standard pack, and a part with none (uop_capacity 0, which the payload
// importer admits) would be loaded at 0, so the Load Payload is refused with a
// sentence that says to type the count, and the bin is unchanged. The count,
// typed, then loads.
func TestExecuteBinAction_LoadPayload_NoStandardPackNeedsACount(t *testing.T) {
	t.Parallel()
	h, db, sd, _ := setupBinForAction(t)
	sd.Payload.UOPCapacity = 0
	testutil.MustNoErr(t, db.UpdatePayload(sd.Payload), "a part with no standard pack")
	bt, err := db.GetBinTypeByCode("DEFAULT")
	bt = testutil.Must(t, bt, err, `db.GetBinTypeByCode("DEFAULT")`)
	nodeID := sd.StorageNode.ID
	clean := &bins.Bin{BinTypeID: bt.ID, Label: "BIN-LOAD-NOPACK", NodeID: &nodeID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(clean), "create clean bin")
	before, err := db.GetBin(clean.ID)
	before = testutil.Must(t, before, err, "read the bin")

	err = h.executeBinAction(before, "load_payload", mustJSON(t, map[string]any{"payload_code": sd.Payload.Code}))
	if err == nil || err.Error() != noStandardPack {
		t.Errorf("load_payload with no count of a part with no standard pack answered %v, want %q", err, noStandardPack)
	}
	after, err := db.GetBin(clean.ID)
	after = testutil.Must(t, after, err, "re-read the bin")
	if after.PayloadCode != before.PayloadCode || after.UOPRemaining != before.UOPRemaining ||
		after.DeltaEpoch != before.DeltaEpoch {
		t.Errorf("the refused load wrote the bin: payload %q uop %d epoch %d, was %q %d %d",
			after.PayloadCode, after.UOPRemaining, after.DeltaEpoch,
			before.PayloadCode, before.UOPRemaining, before.DeltaEpoch)
	}

	testutil.MustNoErr(t, h.executeBinAction(after, "load_payload", mustJSON(t, map[string]any{
		"payload_code": sd.Payload.Code, "uop_override": 40})), "load_payload with the count typed")
	typed, err := db.GetBin(clean.ID)
	typed = testutil.Must(t, typed, err, "re-read the loaded bin")
	if typed.PayloadCode != sd.Payload.Code || typed.UOPRemaining != 40 {
		t.Errorf("the typed count loaded payload %q uop %d, want %q 40", typed.PayloadCode, typed.UOPRemaining, sd.Payload.Code)
	}
}

func TestExecuteBinAction_LoadPayload_MissingCode(t *testing.T) {
	t.Parallel()
	h, _, _, bin := setupBinForAction(t)

	params := mustJSON(t, map[string]string{"payload_code": ""})
	err := h.executeBinAction(bin, "load_payload", params)
	if err == nil {
		t.Fatal("load_payload with empty code should error")
	}
}

func TestExecuteBinAction_LoadPayload_UnknownCode(t *testing.T) {
	t.Parallel()
	h, _, _, bin := setupBinForAction(t)

	params := mustJSON(t, map[string]string{"payload_code": "NONEXISTENT-XYZ"})
	err := h.executeBinAction(bin, "load_payload", params)
	if err == nil {
		t.Fatal("load_payload with unknown code should error")
	}
}

func TestExecuteBinAction_Clear(t *testing.T) {
	t.Parallel()
	h, db, _, bin := setupBinForAction(t)

	// bin from setupBinForAction already has a manifest (CreateBinAtNode sets one).
	oldCode := bin.PayloadCode

	testutil.MustNoErr(t, h.executeBinAction(bin, "clear", nil), "clear")

	got, _ := db.GetBin(bin.ID)
	if got.PayloadCode != "" {
		t.Errorf("payload_code after clear: got %q, want empty", got.PayloadCode)
	}
	requireAudit(t, db, bin.ID, "cleared", oldCode, "", "ui")
}

func TestExecuteBinAction_ConfirmManifest(t *testing.T) {
	t.Parallel()
	h, db, _, bin := setupBinForAction(t)

	// Unconfirm first so we can test confirm.
	db.UnconfirmBinManifest(bin.ID)
	bin.ManifestConfirmed = false

	testutil.MustNoErr(t, h.executeBinAction(bin, "confirm_manifest", nil), "confirm_manifest")

	got, _ := db.GetBin(bin.ID)
	if !got.ManifestConfirmed {
		t.Error("manifest should be confirmed after confirm_manifest")
	}
	requireAudit(t, db, bin.ID, "confirmed", "unconfirmed", "confirmed", "ui")
}

func TestExecuteBinAction_ConfirmManifest_NoManifest(t *testing.T) {
	t.Parallel()
	h, db, sd, _ := setupBinForAction(t)

	// Create a bin with no manifest.
	bt, _ := db.GetBinTypeByCode("DEFAULT")
	nodeID := sd.StorageNode.ID
	emptyBin := &bins.Bin{BinTypeID: bt.ID, Label: "BIN-NOMANI-1", NodeID: &nodeID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(emptyBin), "create empty bin")
	emptyBin, _ = db.GetBin(emptyBin.ID)

	err := h.executeBinAction(emptyBin, "confirm_manifest", nil)
	if err == nil {
		t.Fatal("confirm_manifest on bin with no manifest should error")
	}
}

func TestExecuteBinAction_UnconfirmManifest(t *testing.T) {
	t.Parallel()
	h, db, _, bin := setupBinForAction(t)

	// bin from setup is already confirmed.
	testutil.MustNoErr(t, h.executeBinAction(bin, "unconfirm_manifest", nil), "unconfirm_manifest")

	got, _ := db.GetBin(bin.ID)
	if got.ManifestConfirmed {
		t.Error("manifest should be unconfirmed after unconfirm_manifest")
	}
	requireAudit(t, db, bin.ID, "unconfirmed", "confirmed", "unconfirmed", "ui")
}

// --- Move ---

func TestExecuteBinAction_Move(t *testing.T) {
	t.Parallel()
	h, db, sd, bin := setupBinForAction(t)

	// Move bin from storage node to line node.
	params := mustJSON(t, map[string]any{"node_id": sd.LineNode.ID})
	testutil.MustNoErr(t, h.executeBinAction(bin, "move", params), "move")

	got, _ := db.GetBin(bin.ID)
	if got.NodeID == nil || *got.NodeID != sd.LineNode.ID {
		t.Errorf("node_id after move: got %v, want %d", got.NodeID, sd.LineNode.ID)
	}
	requireAudit(t, db, bin.ID, "moved", sd.StorageNode.Name, sd.LineNode.Name, "ui")

	// The node the bin left is told once, by the Released the move wrote in
	// its own transaction with its placement stamp (service
	// TestMoveByHand_TellsTheNodeItLeftWithTheMovesStamp). This door used to
	// send its own, unstamped, after the commit.
	adjs := adjustmentsForBin(t, db, bin.ID)
	if len(adjs) != 1 || !adjs[0].Released || adjs[0].CoreNodeName != sd.StorageNode.Name || adjs[0].PlacedSeq == 0 {
		t.Errorf("the move enqueued %+v, want exactly one Released of %s, stamped", adjs, sd.StorageNode.Name)
	}
}

func TestExecuteBinAction_Move_MissingNodeID(t *testing.T) {
	t.Parallel()
	h, _, _, bin := setupBinForAction(t)

	err := h.executeBinAction(bin, "move", nil)
	if err == nil {
		t.Fatal("move with no node_id should error")
	}
}

func TestExecuteBinAction_Move_UnknownNode(t *testing.T) {
	t.Parallel()
	h, _, _, bin := setupBinForAction(t)

	params := mustJSON(t, map[string]any{"node_id": 999999})
	err := h.executeBinAction(bin, "move", params)
	if err == nil {
		t.Fatal("move to unknown node should error")
	}
}

// TestExecuteBinAction_Move_SameNode pins the same-node guard.
//
// Scar: binMove() once had no guard against same-node moves, and the dropdown
// offered the bin's current location as a destination.
func TestExecuteBinAction_Move_SameNode(t *testing.T) {
	t.Parallel()
	h, _, sd, bin := setupBinForAction(t)

	// Attempt to move the bin to the storage node where it already lives.
	params := mustJSON(t, map[string]any{"node_id": sd.StorageNode.ID})
	err := h.executeBinAction(bin, "move", params)
	if err == nil {
		t.Fatal("move to current node should error")
	}
	if err.Error() != "bin is already at this location" {
		t.Errorf("unexpected error: %v", err)
	}
}

// Bug 4 (4/14): moving a bin to a node that already has a bin must be rejected.
// The move path had no destination-occupancy guard, so an admin could move a
// bin on top of another bin. Downstream code that assumes one-bin-per-node
// (ListBinsByNode consumers doing bins[0]) silently picked one and ignored
// the rest. This asserts the new guard refuses the move with a clear error.
func TestExecuteBinAction_Move_RefusesOccupiedDestination(t *testing.T) {
	t.Parallel()
	h, db, sd, bin := setupBinForAction(t)

	// Place a second bin at the line node so the move destination is occupied.
	testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.LineNode.ID, "BIN-OCC-1")

	params := mustJSON(t, map[string]any{"node_id": sd.LineNode.ID})
	err := h.executeBinAction(bin, "move", params)
	if err == nil {
		t.Fatal("move to occupied destination should error")
	}
	// The refusal names the node and the bin on it ("node 27
	// already has 1 bin(s)" could not be matched to the cart on the floor).
	if want := sd.LineNode.Name + " already has BIN-OCC-1; move or retire it first"; err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}

	// Verify the moved bin stayed at its original node
	after, _ := db.GetBin(bin.ID)
	if after.NodeID == nil || *after.NodeID != sd.StorageNode.ID {
		t.Errorf("bin should have stayed at storage node %d; got node=%v",
			sd.StorageNode.ID, after.NodeID)
	}
}

// lockedLog collects the process logger's lines while the engine's own
// goroutines write beside the test.
type lockedLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestBinAction_Move_ABinALiveOrderHoldsIsRefusedNamingTheOrder: the bins
// page's move of a cart a live order still counts on is refused with the
// order, its status and its route named, never an instruction to cancel it
// (the never-cancel rule, store/reconciliation), and the refusal is logged: who, what,
// which bin, why.
//
// Scar: at Springfield a morning's refusals left no trace.
//
// Not parallel: it swaps the process-global logger.
func TestBinAction_Move_ABinALiveOrderHoldsIsRefusedNamingTheOrder(t *testing.T) {
	h, db, sd, bin := setupBinForAction(t)
	holder := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status, o.SourceNode, o.DeliveryNode = protocol.StatusStaged, sd.StorageNode.Name, sd.LineNode.Name
	})
	testdb.HoldCart(t, db, holder.ID, bin.ID)

	logged := &lockedLog{}
	prev := log.Writer()
	log.SetOutput(logged)
	t.Cleanup(func() { log.SetOutput(prev) })

	rec := postJSON(t, h.apiBinAction, "/api/bins/action", map[string]any{
		"id": bin.ID, "action": "move", "params": map[string]any{"node_id": sd.LineNode.ID},
	})
	log.SetOutput(prev)

	want := fmt.Sprintf("cannot move: bin is committed to order %d (%s, %s → %s)",
		holder.ID, protocol.StatusStaged, sd.StorageNode.Name, sd.LineNode.Name)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), want) {
		t.Fatalf("answer %d %s, want 400 saying %q", rec.Code, rec.Body.String(), want)
	}
	if strings.Contains(strings.ToLower(rec.Body.String()), "cancel") {
		t.Errorf("answer %s tells the person to cancel the order: a stuck order is looked at, never cancelled", rec.Body.String())
	}
	if line := fmt.Sprintf("bin action refused: actor=%s action=move bin=%d (%s): %s",
		protocol.AuditActorUI, bin.ID, bin.Label, want); !strings.Contains(logged.String(), line) {
		t.Errorf("log has no line %q; got:\n%s", line, logged.String())
	}
	if after, err := db.GetBin(bin.ID); err != nil || after.NodeID == nil || *after.NodeID != sd.StorageNode.ID {
		t.Errorf("bin moved despite the refusal: %+v (%v)", after, err)
	}
}

// TestBinAction_Move_AForeignCarrierTypeWarnsAndMoves: a hand move onto a line
// whose part takes another carrier type answers with a warning naming the line,
// its part, the types it takes and the bin's own, and the move stands: a person
// recording where a cart is is believed. A type the
// part takes, or a part with no carrier rows, says nothing.
//
// Scar: at Springfield a 45x48 cart was recorded by hand at a line whose part
// takes only a 32x30x34, and nothing said so. The move stands and the page
// warns (BinService.CarrierTypeWarning).
func TestBinAction_Move_AForeignCarrierTypeWarnsAndMoves(t *testing.T) {
	t.Parallel()
	narrow := func(t *testing.T, db *store.DB, _ *testdb.StandardData) []int64 {
		nt := &bins.BinType{Code: "C3-NARROW", Description: "the line's carrier"}
		testutil.MustNoErr(t, db.CreateBinType(nt), "the line's carrier type")
		return []int64{nt.ID}
	}
	// twoStyles mirrors the line under two styles: activePart under the
	// running one and idlePart under the other, or neither running when
	// noneActive. PART-A takes only C3-NARROW (narrow); PART-ANY has no
	// carrier rows, so it takes any type (only the running part counts).
	twoStyles := func(activePart, idlePart string, noneActive bool) func(sd *testdb.StandardData) ([]plantclaims.StyleRow, []plantclaims.ClaimRow) {
		return func(sd *testdb.StandardData) ([]plantclaims.StyleRow, []plantclaims.ClaimRow) {
			claim := func(style, part string) plantclaims.ClaimRow {
				return plantclaims.ClaimRow{ProcessID: "PROC-C3", StyleID: style, CoreNodeName: sd.LineNode.Name,
					Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeSimple, PayloadCode: part}
			}
			return []plantclaims.StyleRow{
					{ProcessID: "PROC-C3", StyleID: "RUN", ConfigGen: 1, IsActive: !noneActive},
					{ProcessID: "PROC-C3", StyleID: "IDLE", ConfigGen: 1, IsActive: false}},
				[]plantclaims.ClaimRow{claim("RUN", activePart), claim("IDLE", idlePart)}
		}
	}
	for _, tc := range []struct {
		name  string
		takes func(t *testing.T, db *store.DB, sd *testdb.StandardData) []int64
		plant func(sd *testdb.StandardData) ([]plantclaims.StyleRow, []plantclaims.ClaimRow)
		warn  string
	}{
		{name: "a type the part does not take: warned", takes: narrow,
			warn: "LINE1-IN runs PART-A, which takes C3-NARROW; BIN-ACTION-1 is DEFAULT"},
		{name: "a type the part takes: silent", takes: func(t *testing.T, _ *store.DB, sd *testdb.StandardData) []int64 {
			return []int64{sd.BinType.ID}
		}},
		{name: "a part with no carrier rows: silent", takes: func(*testing.T, *store.DB, *testdb.StandardData) []int64 {
			return nil
		}},
		{name: "only an inactive style's part takes the type: warned", takes: narrow,
			plant: twoStyles("PART-A", "PART-ANY", false),
			warn:  "LINE1-IN runs PART-A, which takes C3-NARROW; BIN-ACTION-1 is DEFAULT"},
		{name: "the running part takes the type, an inactive one does not: silent", takes: narrow,
			plant: twoStyles("PART-ANY", "PART-A", false)},
		{name: "no style running at the line: silent", takes: narrow,
			plant: twoStyles("PART-A", "PART-A", true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, db, sd, bin := setupBinForAction(t)
			if ids := tc.takes(t, db, sd); ids != nil {
				testutil.MustNoErr(t, db.SetPayloadBinTypes(sd.Payload.ID, ids), "the part's carrier rule")
			}
			styles := []plantclaims.StyleRow{{ProcessID: "PROC-C3", StyleID: "STY", ConfigGen: 1, IsActive: true}}
			claims := []plantclaims.ClaimRow{{ProcessID: "PROC-C3", StyleID: "STY", CoreNodeName: sd.LineNode.Name,
				Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeSimple, PayloadCode: sd.Payload.Code}}
			if tc.plant != nil {
				styles, claims = tc.plant(sd)
			}
			testutil.MustNoErr(t, db.ReplacePlantClaims("PROC-C3", styles, claims, 0), "the line's claims")

			rec := postJSON(t, h.apiBinAction, "/api/bins/action", map[string]any{
				"id": bin.ID, "action": "move", "params": map[string]any{"node_id": sd.LineNode.ID},
			})
			var answer struct {
				Status  string `json:"status"`
				Warning string `json:"warning"`
			}
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &answer) != nil || answer.Status != "ok" {
				t.Fatalf("answer %d %s, want 200 ok: the check never refuses", rec.Code, rec.Body.String())
			}
			if answer.Warning != tc.warn {
				t.Errorf("warning = %q, want %q", answer.Warning, tc.warn)
			}
			if after, err := db.GetBin(bin.ID); err != nil || after.NodeID == nil || *after.NodeID != sd.LineNode.ID {
				t.Errorf("bin not at %s after the move: %+v (%v)", sd.LineNode.Name, after, err)
			}
		})
	}
}

// --- Record count ---

func TestExecuteBinAction_RecordCount(t *testing.T) {
	t.Parallel()
	h, db, _, bin := setupBinForAction(t)

	// bin.UOPRemaining is 100 (set by CreateBinAtNode).
	params := mustJSON(t, map[string]any{
		"actual_uop": 95,
		"actor":      "counter-1",
	})
	testutil.MustNoErr(t, h.executeBinAction(bin, "record_count", params), "record_count")

	got, _ := db.GetBin(bin.ID)
	if got.UOPRemaining != 95 {
		t.Errorf("uop_remaining: got %d, want 95", got.UOPRemaining)
	}
	if got.LastCountedBy != "counter-1" {
		t.Errorf("last_counted_by: got %q, want %q", got.LastCountedBy, "counter-1")
	}

	// Three audit entries: handler "counted", "note:count" (discrepancy),
	// engine "counted" (from EventBinUpdated subscriber in wiring.go).
	entries, _ := db.ListEntityAudit("bin", bin.ID)
	if len(entries) < 3 {
		t.Fatalf("expected at least 3 audit entries (count + note + engine), got %d", len(entries))
	}
	noteEntry := findAuditByAction(entries, "note:count")
	if noteEntry == nil {
		t.Fatal("expected note:count audit entry for discrepancy")
	}
	requireAudit(t, db, bin.ID, "counted", "100", "95", "counter-1")
	// Verify the discrepancy note mentions the expected/actual values.
	if noteEntry.NewValue == "" {
		t.Error("discrepancy note should contain a message")
	}
}

func TestExecuteBinAction_RecordCount_NoDiscrepancy(t *testing.T) {
	t.Parallel()
	h, db, _, bin := setupBinForAction(t)

	// Count matches expected — no discrepancy note.
	params := mustJSON(t, map[string]any{
		"actual_uop": 100,
		"actor":      "counter-2",
	})
	testutil.MustNoErr(t, h.executeBinAction(bin, "record_count", params), "record_count no discrepancy")

	entries, _ := db.ListEntityAudit("bin", bin.ID)
	// No note:count entry — just handler "counted" and engine "counted".
	noteEntry := findAuditByAction(entries, "note:count")
	if noteEntry != nil {
		t.Error("expected no note:count audit entry when counts match")
	}
	requireAudit(t, db, bin.ID, "counted", "100", "100", "counter-2")
}

// --- Add note (unique: no audit/SSE, returns directly) ---

func TestExecuteBinAction_AddNote(t *testing.T) {
	t.Parallel()
	h, db, _, bin := setupBinForAction(t)

	params := mustJSON(t, map[string]any{
		"note_type": "damage",
		"message":   "Crack observed on corner",
		"actor":     "operator-5",
	})
	testutil.MustNoErr(t, h.executeBinAction(bin, "add_note", params), "add_note")

	// add_note calls AddBinNote which appends "note:damage" audit.
	entries, _ := db.ListEntityAudit("bin", bin.ID)
	if len(entries) == 0 {
		t.Fatal("expected audit entry from add_note")
	}
	if entries[0].Action != "note:damage" {
		t.Errorf("audit action: got %q, want %q", entries[0].Action, "note:damage")
	}
	if entries[0].NewValue != "Crack observed on corner" {
		t.Errorf("audit new_value: got %q, want message text", entries[0].NewValue)
	}
}

func TestExecuteBinAction_AddNote_DefaultNoteType(t *testing.T) {
	t.Parallel()
	h, db, _, bin := setupBinForAction(t)

	// Omit note_type — should default to "general".
	params := mustJSON(t, map[string]any{
		"message": "General observation",
	})
	testutil.MustNoErr(t, h.executeBinAction(bin, "add_note", params), "add_note default type")

	entries, _ := db.ListEntityAudit("bin", bin.ID)
	if entries[0].Action != "note:general" {
		t.Errorf("expected note:general, got %q", entries[0].Action)
	}
}

func TestExecuteBinAction_AddNote_MissingMessage(t *testing.T) {
	t.Parallel()
	h, _, _, bin := setupBinForAction(t)

	params := mustJSON(t, map[string]any{"note_type": "damage"})
	err := h.executeBinAction(bin, "add_note", params)
	if err == nil {
		t.Fatal("add_note with empty message should error")
	}
}

// --- Update ---

func TestExecuteBinAction_Update(t *testing.T) {
	t.Parallel()
	h, db, _, bin := setupBinForAction(t)

	newLabel := "RELABELED-BIN"
	newDesc := "Updated description"
	params := mustJSON(t, map[string]any{
		"label":       newLabel,
		"description": newDesc,
	})
	testutil.MustNoErr(t, h.executeBinAction(bin, "update", params), "update")

	got, _ := db.GetBin(bin.ID)
	if got.Label != newLabel {
		t.Errorf("label: got %q, want %q", got.Label, newLabel)
	}
	if got.Description != newDesc {
		t.Errorf("description: got %q, want %q", got.Description, newDesc)
	}
	requireAudit(t, db, bin.ID, "updated", "", "", "ui")
}

func TestExecuteBinAction_Update_PartialFields(t *testing.T) {
	t.Parallel()
	h, db, _, bin := setupBinForAction(t)
	origLabel := bin.Label

	// Only update description, leave label unchanged.
	params := mustJSON(t, map[string]any{"description": "New desc only"})
	testutil.MustNoErr(t, h.executeBinAction(bin, "update", params), "update partial")

	got, _ := db.GetBin(bin.ID)
	if got.Label != origLabel {
		t.Errorf("label should be unchanged: got %q, want %q", got.Label, origLabel)
	}
	if got.Description != "New desc only" {
		t.Errorf("description: got %q, want %q", got.Description, "New desc only")
	}
}

// --- Create-bin occupancy guard (Bug 4, 4/14) ---

// handleBinCreate must refuse to create a bin at a node that already has one.
// Before the guard, admins could create a second bin at an occupied node via
// the web form, and downstream bins[0]-indexing code would silently break.
func TestHandleBinCreate_RefusesOccupiedNode(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	sd := testdb.SetupStandardData(t, db)
	// Storage node is occupied by this bin
	existing := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-EXISTING")
	_ = existing

	bt, _ := db.GetBinTypeByCode("DEFAULT")
	form := url.Values{}
	form.Set("bin_type_id", fmt.Sprintf("%d", bt.ID))
	form.Set("quantity", "1")
	form.Set("label_prefix", "BIN-NEW-")
	form.Set("status", "available")
	form.Set("node_id", fmt.Sprintf("%d", sd.StorageNode.ID))

	req := httptest.NewRequest(http.MethodPost, "/bins/create", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.handleBinCreate(rec, req)

	if rec.Code != http.StatusConflict {
		t.Errorf("expected 409 Conflict creating bin at occupied node, got %d: %s",
			rec.Code, rec.Body.String())
	}

	// Verify no new bin was created at that node
	count, _ := db.CountBinsByNode(sd.StorageNode.ID)
	if count != 1 {
		t.Errorf("expected 1 bin at storage node (the original); got %d", count)
	}
}

// handleBinCreate must refuse multi-bin create targeting a physical node.
// Creating N bins at a single physical node is never valid (one bin per node).
func TestHandleBinCreate_RefusesMultiBinAtPhysicalNode(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	sd := testdb.SetupStandardData(t, db)

	bt, _ := db.GetBinTypeByCode("DEFAULT")
	form := url.Values{}
	form.Set("bin_type_id", fmt.Sprintf("%d", bt.ID))
	form.Set("quantity", "3")
	form.Set("label_prefix", "BIN-MULTI-")
	form.Set("status", "available")
	// Target an empty non-synthetic node
	form.Set("node_id", fmt.Sprintf("%d", sd.LineNode.ID))

	req := httptest.NewRequest(http.MethodPost, "/bins/create", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.handleBinCreate(rec, req)

	if rec.Code != http.StatusConflict {
		t.Errorf("expected 409 Conflict on multi-bin create at physical node, got %d: %s",
			rec.Code, rec.Body.String())
	}

	count, _ := db.CountBinsByNode(sd.LineNode.ID)
	if count != 0 {
		t.Errorf("expected 0 bins at line node after rejected create; got %d", count)
	}
}

// handleBinCreate should succeed when the target node is empty (baseline).
// Guards against over-restrictive guards breaking the normal flow.
func TestHandleBinCreate_AllowsEmptyNode(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	sd := testdb.SetupStandardData(t, db)

	bt, _ := db.GetBinTypeByCode("DEFAULT")
	form := url.Values{}
	form.Set("bin_type_id", fmt.Sprintf("%d", bt.ID))
	form.Set("quantity", "1")
	form.Set("label_prefix", "BIN-OK-")
	form.Set("status", "available")
	form.Set("node_id", fmt.Sprintf("%d", sd.LineNode.ID))

	req := httptest.NewRequest(http.MethodPost, "/bins/create", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.handleBinCreate(rec, req)

	// Redirect indicates success (handler redirects to /bins on success)
	if rec.Code != http.StatusSeeOther {
		t.Errorf("expected 303 See Other on successful create, got %d: %s",
			rec.Code, rec.Body.String())
	}

	count, _ := db.CountBinsByNode(sd.LineNode.ID)
	if count != 1 {
		t.Errorf("expected 1 bin at line node after create; got %d", count)
	}
}

// --- Unknown action ---

func TestExecuteBinAction_UnknownAction(t *testing.T) {
	t.Parallel()
	h, _, _, bin := setupBinForAction(t)

	err := h.executeBinAction(bin, "nonexistent_action", nil)
	if err == nil {
		t.Fatal("unknown action should return error")
	}
	if err.Error() != "unknown action: nonexistent_action" {
		t.Errorf("error message: got %q", err.Error())
	}
}

// TestBinAction_Retire_AtANodeAStationClaimsSaysToRemoveTheBin: a retire of a
// bin standing at a node a station claims (as its claim's own node or its
// paired one) answers with one line naming the node and saying to remove the
// bin, on the Actions tab's answer and on each bulk result alike: Core now
// reads the node empty, and the next delivery can be sent there. The node and
// the claim are what the retire read in its own transaction. A bin at a node
// no station claims, or in storage, answers with none; the retire stands
// either way.
func TestBinAction_Retire_AtANodeAStationClaimsSaysToRemoveTheBin(t *testing.T) {
	t.Parallel()
	const note = "Bin is at %s. Remove it from the floor before the next delivery."
	pairedClaim := func(t *testing.T, db *store.DB, sd *testdb.StandardData) int64 {
		pair := &nodes.Node{Name: "LINE1-PAIR", Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(pair), "the line's paired node")
		const process = "PROC-RT-PAIR"
		_, err := db.ReplacePlantClaimsFromStation(process, "stn-rt-pair",
			[]plantclaims.StyleRow{{ProcessID: process, StyleID: "RUN", IsActive: true}},
			[]plantclaims.ClaimRow{{ProcessID: process, StyleID: "RUN", CoreNodeName: sd.LineNode.Name,
				PairedCoreNode: pair.Name, Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeTwoRobot,
				UOPCapacity: 100}}, nil, 0)
		testutil.MustNoErr(t, err, "the claim naming the paired node")
		return pair.ID
	}
	for _, tc := range []struct {
		name  string
		at    func(t *testing.T, db *store.DB, sd *testdb.StandardData) int64
		where string
	}{
		{name: "the claim's own node: said", where: "LINE1-IN",
			at: func(t *testing.T, db *store.DB, sd *testdb.StandardData) int64 {
				claimSeatFor(t, db, "stn-rt-line", sd.LineNode.Name)
				return sd.LineNode.ID
			}},
		{name: "the claim's paired node: said", where: "LINE1-PAIR", at: pairedClaim},
		{name: "a node no station claims: silent",
			at: func(_ *testing.T, _ *store.DB, sd *testdb.StandardData) int64 { return sd.LineNode.ID }},
		{name: "storage: silent",
			at: func(_ *testing.T, _ *store.DB, sd *testdb.StandardData) int64 { return sd.StorageNode.ID }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, db, sd, _ := setupBinForAction(t)
			at := tc.at(t, db, sd)
			want := ""
			if tc.where != "" {
				want = fmt.Sprintf(note, tc.where)
			}
			one := testdb.CreateBinAtNode(t, db, sd.Payload.Code, at, "BIN-RT-ONE")
			rec := postJSON(t, h.apiBinAction, "/api/bins/action", map[string]any{"id": one.ID, "action": "retire"})
			var answer struct {
				Status  string `json:"status"`
				Warning string `json:"warning"`
			}
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &answer) != nil || answer.Status != "ok" {
				t.Fatalf("answer %d %s, want 200 ok: the note never refuses", rec.Code, rec.Body.String())
			}
			if answer.Warning != want {
				t.Errorf("the retire's answer says %q, want %q", answer.Warning, want)
			}

			bulk := testdb.CreateBinAtNode(t, db, sd.Payload.Code, at, "BIN-RT-BULK")
			stored := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-RT-STOR")
			rec = postJSON(t, h.apiBulkBinAction, "/api/bins/bulk-action", map[string]any{
				"ids": []int64{bulk.ID, stored.ID}, "action": "retire"})
			var results struct {
				Results []struct {
					ID      int64  `json:"id"`
					OK      bool   `json:"ok"`
					Warning string `json:"warning"`
				} `json:"results"`
			}
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &results) != nil || len(results.Results) != 2 {
				t.Fatalf("bulk answer %d %s, want 200 with two results", rec.Code, rec.Body.String())
			}
			if r := results.Results[0]; r.ID != bulk.ID || !r.OK || r.Warning != want {
				t.Errorf("the bulk retire's result for the bin = %+v, want ok saying %q", r, want)
			}
			if r := results.Results[1]; r.ID != stored.ID || !r.OK || r.Warning != "" {
				t.Errorf("the bulk retire's result for the stored bin = %+v, want ok saying nothing", r)
			}
			for _, id := range []int64{one.ID, bulk.ID, stored.ID} {
				if got := testdb.RequireBin(t, db, id); got.Status != "retired" || got.NodeID != nil {
					t.Errorf("bin %d after the retire = status %q node %v, want retired and no node", id, got.Status, got.NodeID)
				}
			}
		})
	}
}
