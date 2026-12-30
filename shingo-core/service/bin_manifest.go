package service

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"sync/atomic"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"

	"shingocore/domain"
	"shingocore/store"
	"shingocore/store/audit"
	"shingocore/store/bins"
	"shingocore/store/messaging"
	"shingocore/store/reservations"
	"shingocore/store/stationlog"
)

// BinManifestService manages bin manifest lifecycle mutations, so validation,
// audit logging and event emission sit in one place. Its db is the
// BinManifestStore interface (bin_manifest_store.go), which *store.DB
// satisfies.
type BinManifestService struct {
	db       BinManifestStore
	announce messaging.EpochAnnounce
	// binChanged is called after a station door's write to a bin commits
	// (bin_changed.go).
	binChanged atomic.Pointer[func(binID int64)]
}

// EpochAnnounce is re-exported here so call sites that only import service can
// name it. The type lives in store/messaging (EpochAnnounce's comment says
// why).
type EpochAnnounce = messaging.EpochAnnounce

func NewBinManifestService(db BinManifestStore, announce EpochAnnounce) *BinManifestService {
	return &BinManifestService{db: db, announce: announce}
}

// readBinUOPInTx returns the bin's uop_remaining inside tx, for a
// bin_uop_ledger row's before_uop, or nil when the bin row does not exist.
func readBinUOPInTx(tx *sql.Tx, binID int64) (*int, error) {
	var v int
	if err := tx.QueryRow(`SELECT uop_remaining FROM bins WHERE id=$1`, binID).Scan(&v); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("read uop bin %d: %w", binID, err)
	}
	return &v, nil
}

// beginDeclaring begins a transaction that declares a count of each of binIDs
// (audit.DeclarationOps) and takes the stations those counts anchor at first
// (audit.LockAnchorsTx), before any bins row lock: the house order a counted
// page apply keeps. Every door here that declares on its own transaction
// begins with it.
// PIN: TestDeclaration_EveryDoorAtCoreWaitsForTheStationBeforeItHoldsTheCart
func beginDeclaring(db interface{ Begin() (*sql.Tx, error) }, binIDs ...int64) (*sql.Tx, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	if err := audit.LockAnchorsTx(tx, binIDs...); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// binTypeCodeInTx looks up a bin type's code by ID inside an open tx.
// Best-effort only (returns "" on zero id or scan failure); callers use it
// for audit-detail enrichment, not correctness decisions.
func binTypeCodeInTx(tx *sql.Tx, id int64) string {
	if id == 0 {
		return ""
	}
	var code string
	_ = tx.QueryRow(`SELECT code FROM bin_types WHERE id=$1`, id).Scan(&code)
	return code
}

// bumpEpochRaw increments a bin's delta_epoch inside the caller's tx and
// returns, from that one statement, the new generation, the part on the bin, the
// node it is at ("" at none) and where the announcement may go
// (bins.LifecycleAddressSQL). Only bumpEpoch calls it.
// PIN: TestEveryBumpGoesThroughTheAnnouncingWrapper
func bumpEpochRaw(tx *sql.Tx, binID int64) (epoch int64, payload, nodeName string, addr bins.LifecycleAddress, err error) {
	addrDest, address := bins.ScanLifecycleAddress()
	if err := tx.QueryRow(
		`UPDATE bins SET delta_epoch=delta_epoch+1 WHERE id=$1
		 RETURNING delta_epoch, COALESCE(payload_code, ''),
		           COALESCE((SELECT n.name FROM nodes n WHERE n.id = bins.node_id), ''),
		           `+bins.LifecycleAddressSQL,
		binID).Scan(append([]any{&epoch, &payload, &nodeName}, addrDest...)...); err != nil {
		return 0, "", "", bins.LifecycleAddress{}, fmt.Errorf("bump delta_epoch bin %d: %w", binID, err)
	}
	return epoch, payload, nodeName, address(), nil
}

// bumpEpoch ends a bin's count generation, starts the next and tells the
// station holding it, in the caller's transaction, so no reset path can bump
// without announcing; a reset that did not bump left late ticks looking live.
// PIN: TestEveryBumpGoesThroughTheAnnouncingWrapper
// The announcement is an outbox row that commits or rolls back with the bump.
// PIN: TestSetForProduction_AnnouncementRollsBackWithTheReset
// It carries the count, since a reset is a declaration: told, as of the row of a
// station's log the reset's count was declared at (the caller's
// audit.AppendBinUOPDeclared, which therefore runs first) or as settleTx has
// it, fenced at the new generation's start (newGenerationFence). by is required:
// it decides whether the station may bind an empty slot to the carrier
// (protocol.Declarer). It is addressed as a placement with no order is
// (announceLifecycle).
// PIN: TestAnnouncement_EveryCountMadeAtCoreNamesItsDeclarationsRow
func (s *BinManifestService) bumpEpoch(tx *sql.Tx, binID int64, by protocol.Declarer, told toldCount) (int64, error) {
	epoch, payload, nodeName, addr, err := bumpEpochRaw(tx, binID)
	if err != nil {
		return 0, err
	}
	if nodeName == "" {
		// The carrier is not at a node, so there is no station modelling it and
		// nothing to tell. It learns the generation when it is next delivered.
		return epoch, nil
	}
	if !s.announce.Wired() {
		// Unwired: logged, so a bump no station hears is visible.
		log.Printf("bin_manifest: bin %d bumped to epoch %d at node %s with no announce topic wired — "+
			"the station is not told the new generation's count",
			binID, epoch, nodeName)
		return epoch, nil
	}
	adj := &protocol.UOPAdjustment{
		BinID:        binID,
		CoreNodeName: nodeName,
		NewRemaining: told.n,
		Epoch:        epoch,
		Actor:        by.Actor(),
	}
	// A person's reset names what the carrier now holds, so the station should
	// count it as that part (on the old stream, deltas tagged with the old part
	// were refused as a mismatch). A lifecycle reset names nothing: its landing
	// or departure names it.
	// PIN: TestExecuteBinAction_LoadPayload_AnnouncesOnceAsAPerson
	// Scar: service-restamp-keeps-old-part
	if by == protocol.DeclaredByPerson {
		adj.PayloadCode, adj.PayloadKnown = payload, true
	}
	if err := announceLifecycle(s.announce, tx, addr, "epoch", adj, countStand{row: told.row, fence: newGenerationFence}); err != nil {
		return 0, fmt.Errorf("announce epoch %d for bin %d: %w", epoch, binID, err)
	}
	return epoch, nil
}

// resolveBinUOPContext builds a bin_uop_ledger row's context inside the
// caller's tx: the bin's current node and the loader that owns it, through
// bin_loader_homes.position_node_id (unique, so one loader per position). The
// loader_id stamped at event time groups loads and unloads per loader; it is
// NULL away from a loader position. The callers' manifest UPDATEs do not write
// node_id, so the order of the two does not matter. detail is passed through.
func resolveBinUOPContext(tx *sql.Tx, binID int64, detail json.RawMessage) (audit.BinUOPContext, error) {
	var nodeID, loaderID sql.NullInt64
	err := tx.QueryRow(`SELECT b.node_id, h.loader_id
		FROM bins b
		LEFT JOIN bin_loader_homes h ON h.position_node_id = b.node_id
		WHERE b.id=$1`, binID).Scan(&nodeID, &loaderID)
	if err != nil && err != sql.ErrNoRows {
		return audit.BinUOPContext{Detail: detail}, fmt.Errorf("resolve bin_uop context bin %d: %w", binID, err)
	}
	ctx := audit.BinUOPContext{Detail: detail}
	if nodeID.Valid {
		v := nodeID.Int64
		ctx.NodeID = &v
	}
	if loaderID.Valid {
		v := loaderID.Int64
		ctx.LoaderID = &v
	}
	return ctx, nil
}

// emptiedCarrierSET is what emptying a carrier writes, shared by
// ClearForReuseAtTx, clearAndClaimTx and syncOrClearForReleased's zero arm.
// PIN: TestEmptyingStatements_ColumnLists
// undeclared_carrier_at goes with the payload: an empty carrier holds nothing
// it could be undeclared for. held_since goes with the count: an emptied
// carrier is not an unfinished one held in a partial home. totes_on_cart goes
// to unknown, not 0: nobody has said what stands on an emptied cart, and a
// person declares it with the CLEAR (DeclareTotesTx).
// PIN: TestEmptyingStatements_AFullBuiltOnTopsAndBottomsReadsUnknownOnceEmptied
const emptiedCarrierSET = `payload_code='', manifest=NULL, uop_remaining=0,
	manifest_confirmed=false, loaded_at=NULL, undeclared_carrier_at=NULL, totes_on_cart=NULL,
	held_since=NULL`

// Beside is what a caller commits with a bin's write, the trip out of a loader's
// window that a tap owes its cart among them. The zero value adds no statement.
type Beside struct {
	// First runs before anything of the bin is read or locked, after the shares
	// the declaration takes on its stations (beginDeclaring). It names the order
	// it issued for the bin (0 for none), whose hold is no reason to refuse a
	// LOAD. Its error undoes the write.
	First func(*sql.Tx) (issued int64, err error)
	// Pressed is the row a station's CLEAR or LOAD was pressed at, where the count
	// it declares stands; nil for none.
	// PIN: TestScenario_CarriedCount_StrokesBeforeAPressMoveNothingAfterIt (integration/scenarios)
	Pressed *LogAnchor
	// Then runs after the last write, on what was written; its error undoes it.
	Then func(*sql.Tx, Written) error
}

func (b Beside) first(tx *sql.Tx) (issued int64, err error) {
	if b.First == nil {
		return 0, nil
	}
	return b.First(tx)
}

func (b Beside) then(tx *sql.Tx, w Written) error {
	if b.Then == nil {
		return nil
	}
	return b.Then(tx, w)
}

// ClearForReuseResolved empties a bin's manifest in a transaction of its own
// (clearTx), at the row beside names, settled there (settleTx),
// and returns the new delta_epoch. The type to stamp is resolve's, asked inside
// it (nil leaves bin_type_id): the marker a stage-1 CLEAR stamps is derived from
// the cart's type as it stands then (bins.ResolveBareStampTx).
//
// layers is the height a person declared with the CLEAR, nil when none was:
// written after the clear and the stamp (DeclareTotesTx).
func (s *BinManifestService) ClearForReuseResolved(binID int64, resolve func(*sql.Tx) (*int64, error), by protocol.Declarer, layers *int, beside Beside) (int64, error) {
	tx, err := beginDeclaring(s.db, binID)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	if _, err := beside.first(tx); err != nil {
		return 0, err
	}
	binTypeID, err := resolve(tx)
	if err != nil {
		return 0, err
	}
	gone, err := heldAtTx(tx, binID, beside.Pressed)
	if err != nil {
		return 0, err
	}
	declared, err := clearTx(tx, binID, binTypeID, audit.OpClearForReuse, "service/bin_manifest.go:ClearForReuse", beside.Pressed, &gone)
	if err != nil {
		return 0, err
	}
	told, err := settleTx(tx, binID, 0, beside.Pressed, declared, true)
	if err != nil {
		return 0, err
	}
	epoch, err := s.bumpEpoch(tx, binID, by, told)
	if err != nil {
		return 0, err
	}
	if layers != nil {
		if err := s.DeclareTotesTx(tx, binID, *layers, "service/bin_manifest.go:ClearForReuse"); err != nil {
			return 0, err
		}
	}
	if err := beside.then(tx, Written{Epoch: epoch, Told: told.n, AsOf: told.row, Gone: gone}); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return epoch, nil
}

// ClearForReuseAtTx clears the manifest on the caller's transaction (clearTx)
// and bumps the generation, whose announcement tells the station (bumpEpoch); it
// returns the new delta_epoch. Its caller should lock the stations its count
// anchors at before its first bins row lock (audit.LockAnchorsTx), as
// beginDeclaring does, or a counted page on the bin can deadlock with it.
// PIN: TestCountFromLog_EachEffectWritesTheApplierRows
func (s *BinManifestService) ClearForReuseAtTx(tx *sql.Tx, binID int64, binTypeID *int64, op, source string,
	by protocol.Declarer, at *audit.LogAnchor, held *int) (int64, error) {
	declared, err := clearTx(tx, binID, binTypeID, op, source, at, held)
	if err != nil {
		return 0, err
	}
	return s.bumpEpoch(tx, binID, by, toldCount{row: declared})
}

// clearTx clears the manifest on the caller's transaction, sets uop_remaining to
// 0 and declares it, at the row at names where that is a station's own row
// (LogAnchor.AtRow), else at Core, no earlier than the row of the press at
// names; it returns the row. op and source tag the ledger row
// (released_capture_empty, clear_for_reuse); binTypeID nil leaves the bin's.
// held is what the bin held, for the ledger row; nil reads the bin's.
func clearTx(tx *sql.Tx, binID int64, binTypeID *int64, op, source string, at *LogAnchor, held *int) (*LogAnchor, error) {
	before := held
	if held == nil {
		var err error
		if before, err = readBinUOPInTx(tx, binID); err != nil {
			return nil, err
		}
	}
	// Capture the old bin_type_id before the UPDATE so the audit row can
	// record the from→to transition. Only paid when the caller supplies a
	// new type; the common nil path skips this read entirely.
	var oldTypeID sql.NullInt64
	if binTypeID != nil {
		_ = tx.QueryRow(`SELECT bin_type_id FROM bins WHERE id=$1`, binID).Scan(&oldTypeID)
	}
	// COALESCE($2, bin_type_id) leaves the type when binTypeID is nil. The
	// emptying columns are emptiedCarrierSET's, so the finding leaves with the
	// payload in this statement and no sweeper is needed.
	if _, err := tx.Exec(`UPDATE bins SET `+emptiedCarrierSET+`,
		bin_type_id=COALESCE($2, bin_type_id), updated_at=NOW()
		WHERE id=$1`, binID, binTypeID); err != nil {
		return nil, fmt.Errorf("clear manifest bin %d: %w", binID, err)
	}
	// THE CLEAR UNLOCKS THE HOLD. An emptied cart is for reuse, and a cart
	// still holding would sit unsourced: the hold's lock leaves with the
	// manifest, in this transaction (only a hold lock is touched - a person's
	// lock is theirs, bins.UnlockHoldTx). PIN: TestBinHold_TheRideThroughTheDoors
	if err := bins.UnlockHoldTx(tx, binID); err != nil {
		return nil, fmt.Errorf("clear manifest bin %d: %w", binID, err)
	}
	uopCtx, err := resolveBinUOPContext(tx, binID, nil)
	if err != nil {
		return nil, err
	}
	// Record from→to bin-type codes in the audit detail so a floating
	// carrier's dunnage history is reconstructable from bin_uop_ledger rows.
	if binTypeID != nil {
		fromCode := binTypeCodeInTx(tx, oldTypeID.Int64) // "" when NULL or missing
		toCode := binTypeCodeInTx(tx, *binTypeID)
		uopCtx.Detail, _ = json.Marshal(map[string]string{
			"dunnage_from": fromCode,
			"dunnage_to":   toCode,
		})
	}
	// A pull-parts clear of a cart below zero is an overpack, as a release of
	// one is: the row is released_overpack, detail {"declared": -N,
	// "overpack": N}. The clear, its bump, its announcement and its boundary
	// row are unchanged.
	if op == audit.OpReleasedCaptureEmpty && before != nil && *before < 0 {
		op = audit.OpReleasedOverpack
		uopCtx.Detail = json.RawMessage(fmt.Sprintf(`{"declared":%d,"overpack":%d}`, *before, -*before))
		uopCtx.Boundary = true
	}
	uopCtx.Log = at
	return audit.AppendBinUOPDeclared(tx, binID, before, 0, op, source, nil, "", "", uopCtx)
}

// DeclareTotesTx writes the height a person declared with the CLEAR: the
// cart's totes become layers × the totes per layer of the type the cart has
// now, so after a stamp it reads the stamped type. A type with no totes per
// layer gets no write and no ledger row; layers 0 declares tops & bottoms, and
// a negative is refused. It runs after the clear, in its transaction, so the
// totes it replaces are unknown (emptiedCarrierSET) and are not recorded.
// PIN: TestBinClear_DeclaresTheHeight
func (s *BinManifestService) DeclareTotesTx(tx *sql.Tx, binID int64, layers int, source string) error {
	if layers < 0 {
		return fmt.Errorf("declare totes on bin %d: %d layers is not a height", binID, layers)
	}
	var (
		totes, perLayer, uop int
		payloadCode          string
		nodeID               sql.NullInt64
	)
	err := tx.QueryRow(`UPDATE bins b SET totes_on_cart = $2 * bt.totes_per_layer, updated_at = NOW()
		FROM bin_types bt
		WHERE b.id = $1 AND bt.id = b.bin_type_id AND bt.totes_per_layer IS NOT NULL
		RETURNING b.totes_on_cart, bt.totes_per_layer, b.uop_remaining, b.payload_code, b.node_id`,
		binID, layers).Scan(&totes, &perLayer, &uop, &payloadCode, &nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("declare totes on bin %d: %w", binID, err)
	}
	detail, err := json.Marshal(map[string]int{"layers": layers, "totes_per_layer": perLayer, "totes_on_cart": totes})
	if err != nil {
		return err
	}
	ctx := audit.BinUOPContext{Detail: detail}
	if nodeID.Valid {
		ctx.NodeID = &nodeID.Int64
	}
	return audit.AppendBinUOP(tx, binID, &uop, uop, audit.OpTotesDeclared, source, nil, payloadCode, "", ctx)
}

// SyncUOP was removed: the count from a station's log syncs a partial count
// (store/stationlog) and SyncUOPAndClaim a claimed one; audit.OpSyncUOP stays
// for historical rows.

// SetFromTemplate resolves a payload template (resolveTemplateManifest) and
// writes the bin through SetForProduction, so the load leaves a ledger row,
// and returns the new delta_epoch. Its caller is BinService.LoadPayload, a
// person's load (DeclaredByPerson), so an undeclared carrier is refused; the
// produce ingest's template load is RecordProducedBinFromTemplate, flagged
// instead (judgeBinTypeCarriesPayload). uopOverride is written as given
// (standardPackUOP; nil, the standard pack, only the tests send): LoadPayload
// hands down the count loadCount checked, so a count under 1 never reaches it.
func (s *BinManifestService) SetFromTemplate(binID int64, payloadCode string, uopOverride *int, by protocol.Declarer) (int64, error) {
	manifestJSON, uop, err := s.resolveTemplateManifest(payloadCode, uopOverride)
	if err != nil {
		return 0, err
	}
	return s.SetForProduction(binID, manifestJSON, payloadCode, uop, by)
}

// resolveTemplateManifest resolves a payload template into a marshalled manifest
// JSON and the UOP to write (*uopOverride, or the template's UOPCapacity when
// uopOverride is nil). Shared by SetFromTemplate and RecordProducedBinFromTemplate.
func (s *BinManifestService) resolveTemplateManifest(payloadCode string, uopOverride *int) (string, int, error) {
	p, err := s.db.GetPayloadByCode(payloadCode)
	if err != nil {
		return "", 0, fmt.Errorf("payload template %q: %w", payloadCode, err)
	}
	items, err := s.db.ListPayloadManifest(p.ID)
	if err != nil {
		return "", 0, fmt.Errorf("payload manifest: %w", err)
	}
	// The manifest records which parts, not how many: the count is derived
	// from uop_remaining (protocol.ManifestItem's count rule), so a bin
	// loaded at 5 of 24 answers 5.
	manifest := domain.Manifest{Items: make([]domain.ManifestEntry, len(items))}
	for i, item := range items {
		manifest.Items[i] = domain.ManifestEntry{PartNumber: item.PartNumber}
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return "", 0, fmt.Errorf("marshal manifest: %w", err)
	}
	uop, err := standardPackUOP(p.UOPCapacity, uopOverride)
	if err != nil {
		return "", 0, err
	}
	return string(manifestJSON), uop, nil
}

// SetForProduction sets a bin's manifest and UOP in its own transaction
// (setForProductionTx) and bumps delta_epoch, so the load gets its own dedup
// space; it returns the new delta_epoch. Its one caller is SetFromTemplate.
// by decides the carrier rule's consequence too (carrierNoFor). Produce
// finalize (RecordProducedBin) and the loader's LOAD (LoadAtLine) do not come
// through here.
func (s *BinManifestService) SetForProduction(binID int64, manifestJSON, payloadCode string, uop int, by protocol.Declarer) (int64, error) {
	tx, err := beginDeclaring(s.db, binID)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	newEpoch, err := s.setForProductionTx(tx, binID, manifestJSON, payloadCode, uop, by)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return newEpoch, nil
}

// carrierNo is what a write door does with the carrier rule's "no": land the
// write and flag the carrier, or refuse it. See judgeBinTypeCarriesPayload.
type carrierNo uint8

const (
	// flagUndeclared: the parts are already in the carrier (a press, a tick, an
	// ingest); the write lands and the carrier carries the finding.
	flagUndeclared carrierNo = iota
	// refuseUndeclared: a person declared the load; it is refused and nothing
	// is written.
	refuseUndeclared
)

// carrierNoFor is the consequence a door's Declarer implies: a person's
// declaration is refused, anything else is flagged. Written as "== person" so
// a third Declarer value, if one is ever added, lands on the flagging side and
// keeps the record of a load that physically happened.
func carrierNoFor(by protocol.Declarer) carrierNo {
	if by == protocol.DeclaredByPerson {
		return refuseUndeclared
	}
	return flagUndeclared
}

// setForProductionTx is SetForProduction's body against a caller-provided tx, so
// the manifest write can commit in the SAME transaction as the confirm (see
// RecordProducedBin). Writes the OpSetForProduction audit row and bumps the
// delta_epoch; returns the new epoch. The carrier verdict follows `by`. Its one
// door is the admin Load Payload (SetFromTemplate), a LOAD, so a carrier a live
// order holds is refused.
func (s *BinManifestService) setForProductionTx(tx *sql.Tx, binID int64, manifestJSON, payloadCode string, uop int, by protocol.Declarer) (int64, error) {
	declared, err := s.writeProductionTx(tx, binID, manifestJSON, payloadCode, uop, carrierNoFor(by), refuseHeld, 0, nil)
	if err != nil {
		return 0, err
	}
	return s.bumpEpoch(tx, binID, by, toldCount{n: uop, row: declared})
}

// heldRule is what a contents write does about a carrier a live order holds,
// and by that which statement writes the bin (writeProductionTx). Every caller
// names one, so a new door cannot reach the write without saying which it is.
type heldRule uint8

const (
	// refuseHeld: a LOAD. A carrier a live order holds is refused
	// (refuseHeldCarrierTx) and nothing is written. Every LOAD door.
	refuseHeld heldRule = iota
	// producedInPlace: the record of parts a press already put in the carrier
	// (RecordProducedBin), often landing after the removal order lifted it;
	// refusing would write down that a fill which happened did not. It writes
	// through the produce writer (bins.RecordProducedTx), exempt from the check.
	// PIN: TestBinContentsWriters_TheLoadWriteRunsTheCheck
	producedInPlace
)

// writeProductionTx is the write itself; no is the carrier verdict's
// consequence. It declares the count and returns the row that stands at
// (audit.AppendBinUOPDeclared); its caller ends the load that was on the bin and
// tells the stations the new one (bumpEpoch) once its last count is declared.
//
// `held` is the held-carrier rule (heldRule): a LOAD door passes refuseHeld and
// the check runs here, in the write's transaction, before anything is written.
// producedInPlace skips it and writes through the produce writer instead. own is
// the order issued in this transaction for the bin (Beside.First), 0 for none.
// at anchors the count it declares (nil: none).
func (s *BinManifestService) writeProductionTx(tx *sql.Tx, binID int64, manifestJSON, payloadCode string, uop int, no carrierNo, held heldRule, own int64, at *LogAnchor) (*LogAnchor, error) {
	if held == refuseHeld {
		if err := refuseHeldCarrierTx(tx, binID, own); err != nil {
			return nil, err
		}
	}
	undeclared, err := judgeBinTypeCarriesPayload(tx, binID, payloadCode, no)
	if err != nil {
		return nil, err
	}
	before, err := readBinUOPInTx(tx, binID)
	if err != nil {
		return nil, err
	}
	// The finding rides the payload's statement; ELSE clears a stale one, and
	// COALESCE keeps the first stamp, since the stamp says how long the carrier
	// has been wrong. A LOAD writes here; produce finalize writes the same
	// columns through bins.RecordProducedTx.
	// PIN: TestProduceFinalize_TheFlagKeepsItsFirstStamp
	var werr error
	if held == refuseHeld {
		_, werr = tx.Exec(`UPDATE bins SET payload_code=$1, manifest=$2, uop_remaining=$3,
			manifest_confirmed=false, updated_at=NOW(),
			undeclared_carrier_at = CASE WHEN $5 THEN COALESCE(undeclared_carrier_at, NOW()) ELSE NULL END
			WHERE id=$4`,
			payloadCode, manifestJSON, uop, binID, undeclared)
	} else {
		werr = bins.RecordProducedTx(tx, binID, payloadCode,
			bins.Produced{Manifest: &manifestJSON, Count: &uop, Undeclared: &undeclared})
	}
	if werr != nil {
		return nil, fmt.Errorf("set manifest bin %d: %w", binID, werr)
	}
	uopCtx, err := resolveBinUOPContext(tx, binID, nil)
	if err != nil {
		return nil, err
	}
	uopCtx.Log = at
	return audit.AppendBinUOPDeclared(tx, binID, before, uop,
		audit.OpSetForProduction, "service/bin_manifest.go:SetForProduction",
		nil, payloadCode, "", uopCtx)
}

// judgeBinTypeCarriesPayload is the bin-type rule at the write end, under
// every door that loads a payload (writeProductionTx): it reports whether the
// bin's carrier is undeclared for payloadCode. A payload with payload_bin_types
// rows rides only those types; one with none rides any and is never flagged
// (helpers.PayloadBinTypeRuleArm, helpers.UndeclaredCarrierRuleSQL), decided
// in one query. no is the consequence: a person's declaration is refused with
// *CarrierRefusedError; Core's record of what a press, tick or ingest already
// did lands and the carrier carries the finding, since refusing would write
// down that a fill which happened did not. Sourcing refuses the carrier either
// way (helpers.BinSourceableSQL). An empty payloadCode is a CLEAR: no finding.
// PIN: TestProduceFinalize_LandsAndFlagsACarrierThePartMayNotTravelIn
// PIN: TestOperatorLoadPayload_StillRefuses
// PIN: TestProduceFinalize_UndescribedPayloadConstrainsNothing
func judgeBinTypeCarriesPayload(tx *sql.Tx, binID int64, payloadCode string, no carrierNo) (bool, error) {
	if payloadCode == "" {
		return false, nil
	}
	var (
		binTypeCode string
		hasRules    bool
		permitted   bool
	)
	err := tx.QueryRow(`
		SELECT COALESCE(bt.code, ''),
		       EXISTS (
		         SELECT 1 FROM payload_bin_types pbt
		         JOIN payloads p ON p.id = pbt.payload_id
		         WHERE p.code = $2
		       ),
		       EXISTS (
		         SELECT 1 FROM payload_bin_types pbt
		         JOIN payloads p ON p.id = pbt.payload_id
		         WHERE p.code = $2 AND pbt.bin_type_id = b.bin_type_id
		       )
		FROM bins b
		LEFT JOIN bin_types bt ON bt.id = b.bin_type_id
		WHERE b.id = $1`, binID, payloadCode).Scan(&binTypeCode, &hasRules, &permitted)
	if err != nil {
		// Fail closed, no-rows included, at both doors: an unread bin does not
		// pass, and a failed read is not a finding about the plant.
		return false, fmt.Errorf("check bin %d carrier against payload %q: %w", binID, payloadCode, err)
	}
	if !hasRules || permitted {
		return false, nil
	}
	if no != refuseUndeclared {
		// Anything but a refusal flags: the parts are already in the bin, so
		// the write lands and the carrier holds the finding (carrierNoFor).
		return true, nil
	}

	allowed, aErr := listPayloadBinTypeCodesTx(tx, payloadCode)
	if aErr != nil {
		allowed = nil
	}
	return false, &CarrierRefusedError{Payload: payloadCode, BinType: binTypeCode, Allowed: allowed}
}

// CarrierRefusedError is the carrier rule's "no" to a person's declaration: the
// payload, the carrier it was declared onto, and the carriers it may ride (nil
// when that list could not be read). Typed so a door can answer it as a
// conflict with its own instructions rather than as a server failure; Error()
// is the sentence both person doors return.
type CarrierRefusedError struct {
	Payload string
	BinType string
	Allowed []string
}

func (e *CarrierRefusedError) Error() string {
	if e.Allowed == nil {
		return fmt.Sprintf("payload %q may not be loaded into bin type %q", e.Payload, e.BinType)
	}
	return fmt.Sprintf("payload %q not compatible with bin type %q (allowed: %v)", e.Payload, e.BinType, e.Allowed)
}

// listPayloadBinTypeCodesTx names the carriers a payload IS allowed in, for the
// refusal message. Separate from the decision so a failure to build the
// sentence cannot change the verdict.
func listPayloadBinTypeCodesTx(tx *sql.Tx, payloadCode string) ([]string, error) {
	rows, err := tx.Query(`
		SELECT bt.code
		FROM payload_bin_types pbt
		JOIN payloads p   ON p.id  = pbt.payload_id
		JOIN bin_types bt ON bt.id = pbt.bin_type_id
		WHERE p.code = $1
		ORDER BY bt.code`, payloadCode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var codes []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		codes = append(codes, c)
	}
	return codes, rows.Err()
}

// Confirm marks a bin's manifest as confirmed by an operator or automated
// process, with a manifest_confirmed bin_uop_ledger row in the same
// transaction whose detail carries loaded_at. after_uop is the unchanged
// uop_remaining: a confirm is a lifecycle event, not a count change.
func (s *BinManifestService) Confirm(binID int64, producedAt string) error {
	tx, err := beginDeclaring(s.db, binID)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := s.confirmTx(tx, binID, producedAt, nil); err != nil {
		return err
	}
	return tx.Commit()
}

// confirmTx is Confirm's body against a caller-provided tx, so a produce
// finalize can set-and-confirm atomically (see RecordProducedBin). Writes the
// OpManifestConfirmed audit row; loaded_at resolves to producedAt when present,
// server time when blank. at anchors the count it declares (nil: none), which it
// returns.
func (s *BinManifestService) confirmTx(tx *sql.Tx, binID int64, producedAt string, at *LogAnchor) (int, error) {
	before, err := readBinUOPInTx(tx, binID)
	if err != nil {
		return 0, err
	}
	// A correction keeps the carrier's place in line (fifo_date.go).
	kept, why := keptLoadedAt(tx, binID, producedAt)
	if kept != nil {
		producedAt = kept.UTC().Format(time.RFC3339Nano)
	}
	loadedAt, uop, payloadCode, err := bins.ConfirmManifestTx(tx, binID, producedAt)
	if err != nil {
		return 0, err
	}
	detail, _ := json.Marshal(struct {
		LoadedAt time.Time `json:"loaded_at"`
		Kept     string    `json:"kept,omitempty"`
	}{loadedAt, why})
	uopCtx, err := resolveBinUOPContext(tx, binID, detail)
	if err != nil {
		return 0, err
	}
	uopCtx.Log = at
	return uop, audit.AppendBinUOP(tx, binID, before, uop,
		audit.OpManifestConfirmed, "service/bin_manifest.go:Confirm",
		nil, payloadCode, "", uopCtx)
}

// RecordProducedBin writes a produced bin's manifest and confirms it in one
// transaction (recordProduced): the set (payload, count, manifest, ledger row,
// epoch bump) and the confirm (loaded_at from producedAt or server time)
// commit together, so the produce ingest cannot leave a counted but
// unconfirmed bin, which no source finder takes
// (helpers.BinCarriesSourceableStockSQL). An undeclared carrier lands and is
// flagged (judgeBinTypeCarriesPayload). full is a station's declaration that
// the bin left full (nil: none); see stampDeclaredFullTx. at is the row of the
// station's log the count was read at, the anchor of the counts the
// transaction declares (nil: none).
// PIN: TestBinManifestService_RecordProducedBin_AtomicCountAndConfirm
func (s *BinManifestService) RecordProducedBin(binID int64, manifestJSON, payloadCode string, uop int, producedAt string, full *DeclaredFull, at *LogAnchor) error {
	// A press finishing a carrier, often after a robot lifted it: the
	// announcement is lifecycle (recordProduced), so it invites no bind.
	_, err := s.recordProduced(production{binID: binID, manifestJSON: manifestJSON, payloadCode: payloadCode, uop: uop,
		producedAt: producedAt, no: flagUndeclared, held: producedInPlace, full: full, at: at})
	if err != nil {
		return err
	}
	s.notifyBinChanged(binID)
	return nil
}

// DeclaredFull is a station's RELEASE of a strict produce bin it counted short
// of its pack by no more than the claim's miscount tolerance (the Edge decides
// that; outside it nothing is declared and the count ships alone), as the
// ingest carries it (protocol.OrderIngestRequest.DeclaredQty, CalledBy,
// OrderID), with the pack the caller resolved for the bin's booked part. The
// count is booked as counted and stamped up to Pack with a row; nothing is
// stamped when Pack does not exceed the count, so no count is written down.
// PIN: TestRecordProducedBin_DeclarationNotAboveTheCountStampsNothing
type DeclaredFull struct {
	// Pack is the catalog pack (uop_capacity, in the bin's count) of the
	// part the bin is booked under: the count a stamp writes. <= 0 is no
	// pack: the count stands and the row says DeclaredFullNoPack.
	Pack int
	// DeclaredQty is what the station declared (the departing order's pack),
	// kept in the row's detail; it is not the count stamped.
	DeclaredQty int
	// DeclaredPart is the part the declaration was made for (the ingest's),
	// kept in the row's detail beside the booked part, which can differ
	// (ApplyIngestManifest keeps the part a bin was counted as).
	DeclaredPart string
	// CalledBy is who declared it: the stamp row's actor.
	CalledBy string
	// OrderUUID is the departing order's Edge UUID; "" names none.
	OrderUUID string
	// Node is the seat the bin was counted at (the ingest's source node).
	Node string
}

// DeclaredFullNoPack is the release_declared_full row's detail reason when
// the booked part has no pack to stamp to (no catalog capacity): the row is
// written from the count to the count, so the declaration is listed with the
// stamps and the bin leaves at what was counted.
const DeclaredFullNoPack = "no_pack"

// production is one set-and-confirm (recordProduced).
type production struct {
	binID                     int64
	manifestJSON, payloadCode string
	uop                       int
	producedAt                string
	// no is what the carrier rule does with a "no" (judgeBinTypeCarriesPayload):
	// the press door flags, a LOAD refuses. held likewise (heldRule): the press
	// door records in place, a LOAD refuses a held carrier.
	no   carrierNo
	held heldRule
	// full is the produce ingest's declared-full stamp; a LOAD writes none.
	// PIN: TestLoadAtLine_NeverStamps
	full *DeclaredFull
	at   *LogAnchor // the row the ingest's counts are declared at; a LOAD's is Beside.Pressed
	// atHome is a LOAD in a partial home of its part (LineLoad): the declaration
	// is the moment the carrier is held from (StampHeldSinceDeclaredTx).
	// PIN: TestDoors_AFaultIsNeverARefusal (www)
	atHome bool
	// beside is what the caller commits with it. before runs between beside's
	// First and the set and answers what it took from the bin (Written.Gone);
	// nil runs nothing, and an error undoes all of it.
	beside Beside
	before func(*sql.Tx) (gone int, err error)
}

// recordProduced is the set-and-confirm in one transaction, returning the new
// delta_epoch for the caller that has to hand it back to the Edge. Every count
// it declares stands at one row; after the last the bin is written folded from
// it. A person's LOAD is told as settleTx has it, and refused where a person
// counted the bin at Core after it was pressed (standsLast); an ingest is told
// as it was counted, a declared-full stamp over that being Core's own. Its
// announcement is lifecycle.
// PIN: TestDeclaration_AnActsCountStandsAtItsRow
// PIN: TestRecordProducedBin_AtItsLogRowStrokesAfterTheRowCountOnce
func (s *BinManifestService) recordProduced(p production) (int64, error) {
	tx, err := beginDeclaring(s.db, p.binID)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	own, err := p.beside.first(tx)
	if err != nil {
		return 0, err
	}
	if err := standsLast(tx, p.binID, p.beside.Pressed); err != nil {
		return 0, err
	}
	var gone int
	if p.before != nil {
		if gone, err = p.before(tx); err != nil {
			return 0, err
		}
	}
	at := cmp.Or(p.at, p.beside.Pressed)
	declared, err := s.writeProductionTx(tx, p.binID, p.manifestJSON, p.payloadCode, p.uop, p.no, p.held, own, at)
	if err != nil {
		return 0, err
	}
	if err := stampDeclaredFullTx(tx, p.binID, p.payloadCode, p.uop, p.full, at); err != nil {
		return 0, err
	}
	booked, err := s.confirmTx(tx, p.binID, p.producedAt, at)
	if err != nil {
		return 0, err
	}
	told := toldCount{n: p.uop, row: declared}
	if p.at != nil {
		_, err = foldAtLogRowTx(tx, p.binID, booked, false)
	} else {
		told, err = settleTx(tx, p.binID, p.uop, at, declared, false)
	}
	if err != nil {
		return 0, err
	}
	epoch, err := s.bumpEpoch(tx, p.binID, protocol.DeclaredByLifecycle, told)
	if err != nil {
		return 0, err
	}
	if p.atHome {
		if err := store.StampHeldSinceDeclaredTx(tx, p.binID); err != nil {
			return 0, fmt.Errorf("held-since bin %d: %w", p.binID, err)
		}
	}
	if err := p.beside.then(tx, Written{Epoch: epoch, Told: told.n, AsOf: told.row, Gone: gone}); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return epoch, nil
}

// stampDeclaredFullTx writes a station's declaration over the count just
// booked, on the caller's transaction: past the count, uop_remaining becomes
// full.Pack with one release_declared_full row (actor the declarer); with no
// pack (full.Pack <= 0) the count stands and the row says DeclaredFullNoPack;
// at or below the count, nothing. The row is under the booked part; its detail
// carries the declared part and quantity. Its order_id is Core's id for
// full.OrderUUID, read only when a row is written and an order is named, NULL
// when not found. It does not bump the epoch: the count is inside the binding
// the set just started. at anchors the stamp's count (nil: none).
// PIN: TestReleaseDeclaredFullIsNeitherBumpNorUnload
func stampDeclaredFullTx(tx *sql.Tx, binID int64, payloadCode string, counted int, full *DeclaredFull, at *LogAnchor) error {
	if full == nil {
		return nil
	}
	noPack := full.Pack <= 0
	if !noPack && full.Pack <= counted {
		return nil
	}
	after, reason := full.Pack, ""
	if noPack {
		after, reason = counted, DeclaredFullNoPack
	}
	var orderID *int64
	unresolved := false
	if full.OrderUUID != "" {
		var id int64
		switch err := tx.QueryRow(`SELECT id FROM orders WHERE edge_uuid = $1`, full.OrderUUID).Scan(&id); {
		case err == nil:
			orderID = &id
		case errors.Is(err, sql.ErrNoRows):
			unresolved = true
		default:
			return fmt.Errorf("resolve order %q for the declared-full stamp on bin %d: %w", full.OrderUUID, binID, err)
		}
	}
	detail, err := json.Marshal(struct {
		Counted         int    `json:"counted"`
		Pack            int    `json:"pack,omitempty"`
		DeclaredQty     int    `json:"declared_qty"`
		DeclaredPart    string `json:"declared_part,omitempty"`
		Reason          string `json:"reason,omitempty"`
		Node            string `json:"node,omitempty"`
		OrderUUID       string `json:"order_uuid,omitempty"`
		OrderUnresolved bool   `json:"order_unresolved,omitempty"`
	}{counted, max(full.Pack, 0), full.DeclaredQty, full.DeclaredPart, reason, full.Node, full.OrderUUID, unresolved})
	if err != nil {
		return fmt.Errorf("marshal the declared-full stamp on bin %d: %w", binID, err)
	}
	if !noPack {
		if _, err := tx.Exec(`UPDATE bins SET uop_remaining=$2, updated_at=NOW() WHERE id=$1`, binID, after); err != nil {
			return fmt.Errorf("stamp bin %d declared full: %w", binID, err)
		}
	}
	uopCtx, err := resolveBinUOPContext(tx, binID, detail)
	if err != nil {
		return err
	}
	uopCtx.Log = at
	return audit.AppendBinUOP(tx, binID, &counted, after,
		audit.OpReleaseDeclaredFull, "service/bin_manifest.go:recordProduced",
		orderID, payloadCode, full.CalledBy, uopCtx)
}

// ErrUnknownPayload marks a load refused because Core has no template for the
// payload code, so a handler can answer the caller's error rather than 500.
var ErrUnknownPayload = errors.New("unknown payload")

// ErrCountRequired refuses a LOAD that declares no count at a window inside a
// partial home of the part. The standard pack is the default everywhere else;
// here a carrier may hold any count, and one written as full would not be
// called back to be finished.
var ErrCountRequired = errors.New("a load here must say how many it holds")

// ErrNegativeCount refuses a declared count below zero at a template load
// (standardPackUOP), which the produce ingest reaches; a person's LOAD refuses
// one as a count under 1 (loadCount, ErrLoadOfZero). The system's own counting
// may still take a bin below zero; a declaration may not.
var ErrNegativeCount = errors.New("a count is 0 or more")

// ErrLoadOfZero refuses a LOAD that declares a count under 1, at both LOAD doors
// (loadCount, which LineLoad and BinService.LoadPayload ask), before anything
// is written: a carrier with nothing in it is an empty bin, and CLEAR is what
// records one. The ingest keeps its declared 0 (standardPackUOP). The sentence
// is spelled as shared/testdata/load-refusals.json spells it.
// PIN: TestBinLoadDoor_Arms
// PIN: TestExecuteBinAction_LoadPayload_DeclaredZeroIsRefused
// PIN: TestLoadRefusalSentences
var ErrLoadOfZero = errors.New("a LOAD needs 1 or more; to mark it empty, CLEAR it")

// ErrNoStandardPack refuses a LOAD that declares no count for a part with no
// standard pack (uop_capacity 0, which the payload importer admits), at both
// LOAD doors (loadCount), before anything is written: the standard pack would
// load the carrier at 0. The sentence tells the person what to do instead; the
// pages and the Edge should show it as Core sends it, not spell it again
// (shared/testdata/load-refusals.json).
// PIN: TestBinLoadDoor_Arms
// PIN: TestExecuteBinAction_LoadPayload_NoStandardPackNeedsACount
// PIN: TestLoadRefusalSentences
var ErrNoStandardPack = errors.New("this part has no standard pack: type the count")

// LoadAtLine is the bin-load telemetry door's write: an operator's LOAD at a
// loader window, relayed by the Edge, with the parts it named and the count it
// declared, if any. A person declared it, so an undeclared carrier is refused
// (*CarrierRefusedError), as is a carrier a live order holds
// (*HeldCarrierError) and an unknown payload; the count is LineLoad's. The
// announcement is lifecycle, so it binds nothing to an empty slot, as a person's
// would; a seat with the carrier takes the LOAD from it or from this call's
// reply, whichever is first (the Edge's takeCount). The carrier a bare cart now
// has (StampCarrierForLoadTx), the check, the set and the confirm commit with what
// beside writes (recordProduced). Returns the new epoch and the count written.
// PIN: TestLoadAtLine_RefusesACarrierThePartMayNotRide
// PIN: TestLoadAtLine_AnnouncesAsLifecycle
func (s *BinManifestService) LoadAtLine(binID int64, manifestJSON, payloadCode string, declared *int64, beside Beside) (int64, int, error) {
	uop, atHome, err := s.LineLoad(binID, payloadCode, declared)
	if err != nil {
		return 0, 0, err
	}
	epoch, err := s.recordAtLine(production{binID: binID, manifestJSON: manifestJSON, payloadCode: payloadCode, uop: uop,
		atHome: atHome, beside: beside, before: func(tx *sql.Tx) (int, error) { return 0, bins.StampCarrierForLoadTx(tx, binID) }})
	if err != nil {
		return 0, 0, err
	}
	return epoch, uop, nil
}

// recordAtLine commits a person's LOAD at a loader window (recordProduced: an
// undeclared carrier and a held one are refused).
func (s *BinManifestService) recordAtLine(p production) (int64, error) {
	p.no, p.held = refuseUndeclared, refuseHeld
	epoch, err := s.recordProduced(p)
	if err != nil {
		return 0, err
	}
	s.notifyBinChanged(p.binID)
	return epoch, nil
}

// LineLoad is what a LOAD at a loader window will write, decided before
// anything is: the count, and whether the carrier stands in a partial home of
// the part. The payload must be known. A partial home holds carriers of any
// count, so the standard pack cannot stand for one there: the person declares
// it, and the declaration is the moment the carrier is held from
// (production.atHome). Elsewhere an undeclared count is the standard pack. A
// count that comes to 0, typed or not, is refused (loadCount), on the replace
// too. Shared by LoadAtLine and ReplaceAtLine.
func (s *BinManifestService) LineLoad(binID int64, payloadCode string, declared *int64) (int, bool, error) {
	p, err := s.db.GetPayloadByCode(payloadCode)
	switch {
	case errors.Is(err, sql.ErrNoRows), err == nil && p == nil:
		return 0, false, fmt.Errorf("%w: payload template %q not found", ErrUnknownPayload, payloadCode)
	case err != nil:
		return 0, false, fmt.Errorf("read payload %q: %w", payloadCode, err)
	}
	bin, err := s.db.GetBin(binID)
	if err != nil {
		return 0, false, err
	}
	atHome := false
	if bin.NodeID != nil {
		if atHome, err = s.db.InPartialHomeOf(*bin.NodeID, payloadCode); err != nil {
			return 0, false, err
		}
	}
	if atHome && declared == nil {
		return 0, false, fmt.Errorf("%w: %s is a partial home for %s", ErrCountRequired, bin.NodeName, payloadCode)
	}
	var d *int
	if declared != nil {
		v := int(*declared)
		d = &v
	}
	uop, err := loadCount(p.UOPCapacity, d)
	if err != nil {
		return 0, false, err
	}
	return uop, atHome, nil
}

// ReplaceAtLine is the LOAD that replaces a tote (protocol.LoadExpectReplace):
// the old count leaves the spot (clear_for_reuse to 0) and a new count arrives
// (set_for_production), confirmed with a fresh FIFO date, under LoadAtLine's
// rules. One transaction, since a clear committed without its load records a
// full tote as empty for a robot to carry off; beside is what the caller commits
// with the replace (recordProduced), the old tote's CMS departure among it
// (Written.Gone; engine.ReplaceAndBookDeparture). The confirm is given the time,
// since keepFIFODate would read the clear and set as a correction and keep the
// old date. Returns the set's epoch and the count.
// PIN: TestBinLoadDoor_Arms
func (s *BinManifestService) ReplaceAtLine(binID int64, manifestJSON, payloadCode string, declared *int64, beside Beside) (int64, int, error) {
	uop, atHome, err := s.LineLoad(binID, payloadCode, declared)
	if err != nil {
		return 0, 0, err
	}
	epoch, err := s.recordAtLine(production{binID: binID, manifestJSON: manifestJSON, payloadCode: payloadCode, uop: uop,
		producedAt: clock.Now().UTC().Format(time.RFC3339Nano), atHome: atHome, beside: beside,
		before: func(tx *sql.Tx) (int, error) {
			gone, err := heldAtTx(tx, binID, beside.Pressed)
			if err != nil {
				return 0, err
			}
			_, err = s.ClearForReuseAtTx(tx, binID, nil, audit.OpClearForReuse,
				"service/bin_manifest.go:ReplaceAtLine", protocol.DeclaredByLifecycle, beside.Pressed, &gone)
			return gone, err
		}})
	if err != nil {
		return 0, 0, err
	}
	return epoch, uop, nil
}

// HeldCarrierError is a LOAD's refusal of a carrier a live order holds, naming
// the order. Typed so a door answers it as a conflict rather than as a server
// failure. Error() is the one sentence every LOAD door shows: the holding
// order, whether a robot has the bin for it, and the way through, with no admin
// bypass; cancelling the order is the audited override.
type HeldCarrierError struct {
	OrderID int64
	Waiting bool // that order has no robot yet
}

// heldCarrierRefusal is that sentence, the one spelling of it.
const heldCarrierRefusal = "Order %d holds this bin (%s) — cancel it first, or load after it leaves."

func (e *HeldCarrierError) Error() string {
	robot := "robot on its way"
	if e.Waiting {
		robot = "no robot sent yet"
	}
	return fmt.Sprintf(heldCarrierRefusal, e.OrderID, robot)
}

// refuseHeldCarrierTx refuses the LOAD of a carrier a live order holds by hard
// claim (bins.claimed_by, while its holder is live, as
// helpers.EvictStaleGhostBinsTx reads it) or soft hold (the pending
// reservation reservations.BinSpokenForByOrderSQL names, the finders' own row
// set). own is the order the LOAD itself issued for the carrier, whose hold
// refuses nothing. The operator lock is not a hold: a LOAD accepts a locked
// bin. Every LOAD door asks it through writeProductionTx's heldRule; the produce
// writer (bins.RecordProducedTx) is the one exemption. One statement, with the
// row locked as the write locks it, so no claim lands between the two.
// PIN: TestApiBinLoad_AHeldCarrierIsRefused
// PIN: TestExecuteBinAction_LoadPayload_AHeldCarrierIsRefused
// PIN: TestBinContentsWriters_EveryLoadDoorRunsTheHeldCheck
func refuseHeldCarrierTx(tx *sql.Tx, binID, own int64) error {
	var claimant, spoken sql.NullInt64
	err := tx.QueryRow(`
		SELECT (SELECT o.id FROM orders o WHERE o.id = b.claimed_by
		           AND o.status NOT IN (`+protocol.TerminalStatusSQLList()+`)),
		       `+reservations.BinSpokenForByOrderSQL+`
		FROM bins b WHERE b.id = $1
		FOR NO KEY UPDATE OF b`, binID).Scan(&claimant, &spoken)
	if err != nil {
		return fmt.Errorf("read the holds on bin %d: %w", binID, err)
	}
	switch {
	case claimant.Valid:
		return &HeldCarrierError{OrderID: claimant.Int64}
	case spoken.Valid && spoken.Int64 != own:
		return &HeldCarrierError{OrderID: spoken.Int64, Waiting: true}
	}
	return nil
}

// LoadRefusalFor is the sentence a LOAD of b would be refused with, or "" when
// it would be accepted: refuseHeldCarrierTx's rule over what a bin read
// already carries, so the bins page can withhold Load Payload without a read
// of its own. claimant is the order b.ClaimedBy names (nil when none); it
// holds while live, and one that could not be read counts as live. Else the
// pending reservation's holder holds (PendingReservedBy, the same row set the
// write asks).
// PIN: TestBinDetail_LoadRefusalAgreesWithTheLoadDoors
func LoadRefusalFor(b *domain.Bin, claimant *domain.Order) string {
	if b == nil {
		return ""
	}
	if b.ClaimedBy != nil && (claimant == nil || !protocol.IsTerminal(claimant.Status)) {
		return (&HeldCarrierError{OrderID: *b.ClaimedBy}).Error()
	}
	if b.PendingReservedBy != nil {
		return (&HeldCarrierError{OrderID: *b.PendingReservedBy, Waiting: true}).Error()
	}
	return ""
}

// standardPackUOP is the one statement of the standard-pack rule: no declared
// count means a full bin, the payload's uop_capacity in the bin's own count
// (protocol.ManifestItem). A declared count is kept as given, zero included,
// and a negative is refused (ErrNegativeCount). The template loads
// (resolveTemplateManifest) and the LOAD's count (loadCount) reach it.
// PIN: TestStandardPackUOP
func standardPackUOP(capacity int, declared *int) (int, error) {
	if declared == nil {
		return capacity, nil
	}
	if *declared < 0 {
		return 0, fmt.Errorf("%w: %d", ErrNegativeCount, *declared)
	}
	return *declared, nil
}

// loadCount is the count a person's LOAD writes: standardPackUOP's answer,
// which must be 1 or more, typed or not, since a carrier holding nothing is an
// empty bin, which CLEAR records. A typed count under 1, 0 or a negative, is
// ErrLoadOfZero; no count for a part whose standard pack is not 1 or more is
// ErrNoStandardPack. Both LOAD doors ask it before anything is written
// (LineLoad, BinService.LoadPayload); the produce ingest does not, and keeps
// standardPackUOP's 0.
// PIN: TestLoadCount
func loadCount(capacity int, declared *int) (int, error) {
	if declared != nil && *declared < 1 {
		return 0, ErrLoadOfZero
	}
	uop, err := standardPackUOP(capacity, declared)
	if err != nil {
		return 0, err
	}
	if uop < 1 {
		return 0, ErrNoStandardPack
	}
	return uop, nil
}

// RecordProducedBinFromTemplate is RecordProducedBin for the no-manifest ingest
// path: it resolves the payload template (like SetFromTemplate) then sets and
// confirms the bin in one transaction. uopOverride nil = template capacity;
// full and at as RecordProducedBin.
func (s *BinManifestService) RecordProducedBinFromTemplate(binID int64, payloadCode string, uopOverride *int, producedAt string, full *DeclaredFull, at *LogAnchor) error {
	manifestJSON, uop, err := s.resolveTemplateManifest(payloadCode, uopOverride)
	if err != nil {
		return err
	}
	return s.RecordProducedBin(binID, manifestJSON, payloadCode, uop, producedAt, full, at)
}

// RecordIngestRefused writes the audit row for a produce ingest refused on its
// epoch fence (OpIngestStaleEpochRefused). The bin is unchanged.
func (s *BinManifestService) RecordIngestRefused(binID int64, payloadCode string, uop int, wireEpoch, binEpoch, quantity int64) error {
	meta, err := json.Marshal(struct {
		WireEpoch int64 `json:"wire_epoch"`
		BinEpoch  int64 `json:"bin_epoch"`
		Quantity  int64 `json:"quantity"`
	}{wireEpoch, binEpoch, quantity})
	if err != nil {
		return fmt.Errorf("marshal ingest refusal bin %d: %w", binID, err)
	}
	return audit.AppendBinUOPOverride(s.db, binID, uop, uop, audit.OpIngestStaleEpochRefused,
		"service/bin_manifest.go:RecordIngestRefused", nil, payloadCode, "", "", meta)
}

// Unconfirm clears a bin's manifest confirmation flag and writes its
// manifest_unconfirmed ledger row in the same transaction, Confirm's mirror,
// so a bin's ledger does not end on "confirmed" for a bin since taken out of
// the drain population. after_uop is the unchanged uop_remaining.
// PIN: TestBinManifestService_Unconfirm_WritesItsLedgerRow
func (s *BinManifestService) Unconfirm(binID int64) error {
	tx, err := beginDeclaring(s.db, binID)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	before, err := readBinUOPInTx(tx, binID)
	if err != nil {
		return fmt.Errorf("unconfirm manifest bin %d: %w", binID, err)
	}
	var uop int
	var payloadCode string
	// updated_at from clock.Now(); the rest of this file uses the database's
	// NOW().
	if err := tx.QueryRow(`UPDATE bins SET manifest_confirmed=false, updated_at=$2
		WHERE id=$1 RETURNING uop_remaining, COALESCE(payload_code, '')`, binID, clock.Now().UTC()).Scan(&uop, &payloadCode); err != nil {
		return fmt.Errorf("unconfirm manifest bin %d: %w", binID, err)
	}
	uopCtx, err := resolveBinUOPContext(tx, binID, nil)
	if err != nil {
		return err
	}
	if err := audit.AppendBinUOP(tx, binID, before, uop,
		audit.OpManifestUnconfirmed, "service/bin_manifest.go:Unconfirm",
		nil, payloadCode, "", uopCtx); err != nil {
		return err
	}
	return tx.Commit()
}

// ClearAndClaim atomically clears manifest and claims the bin for an order.
// Closes the TOCTOU race where ClaimBin + the manifest clear are separate txns.
func (s *BinManifestService) ClearAndClaim(binID, orderID int64) error {
	tx, err := beginDeclaring(s.db, binID)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.clearAndClaimTx(tx, binID, orderID, nil); err != nil {
		return err
	}
	return tx.Commit()
}

// clearAndClaimTx is ClearAndClaim's body against a caller-provided tx, so the
// claim can commit in the SAME transaction as the reservation confirm. at is
// the row of a station's log the clear is declared at, nil for none
// (ConfirmClaimAtLogRowTx): at a row nothing bumps, and the carrier is written
// folded from its 0 (foldAtLogRowTx).
func (s *BinManifestService) clearAndClaimTx(tx *sql.Tx, binID, orderID int64, at *LogAnchor) error {
	before, err := readBinUOPInTx(tx, binID)
	if err != nil {
		return err
	}
	// The guard: the order holds the bin's reservation and is live, the bin is
	// its named one, and it is unclaimed or already this order's, so a re-claim
	// heals (as bins.Claim and nodes.ClaimSlotTx do). The owner test is taken
	// before this UPDATE's row lock, the first but its stations' share locks
	// (beginDeclaring), which no terminalize takes (reservations.OwnerLiveSQL).
	var live, named bool
	var n int
	err = tx.QueryRow(`WITH live AS (SELECT `+reservations.OwnerLiveSQL(1)+` AS ok),
		named AS (SELECT `+reservations.NamedBinSQL(1, 2)+` AS ok),
		upd AS (
		  UPDATE bins SET `+emptiedCarrierSET+`,
			claimed_by=$1, updated_at=NOW()
		  WHERE id=$2 AND locked=false AND (claimed_by IS NULL OR claimed_by=$1)
		    AND `+reservations.HeldByOwnerSQL(reservations.KindBin, 1, 2)+`
		    AND (SELECT ok FROM live) AND (SELECT ok FROM named)
		  RETURNING 1)
		SELECT (SELECT ok FROM live), (SELECT ok FROM named), (SELECT count(*) FROM upd)`,
		orderID, binID).Scan(&live, &named, &n)
	if err != nil {
		return fmt.Errorf("clear+claim bin %d: %w", binID, err)
	}
	if !live {
		return reservations.ErrOwnerEnded
	}
	if !named {
		return reservations.ErrNotTheNamedBin
	}
	if n == 0 {
		return fmt.Errorf("bin %d is locked, already claimed, or does not exist", binID)
	}
	uopCtx, err := resolveBinUOPContext(tx, binID, nil)
	if err != nil {
		return err
	}
	uopCtx.Log = at
	declared, err := audit.AppendBinUOPDeclared(tx, binID, before, 0,
		audit.OpClearAndClaim, "service/bin_manifest.go:ClearAndClaim",
		&orderID, "", "", uopCtx)
	if err != nil {
		return err
	}
	if at != nil {
		_, err = foldAtLogRowTx(tx, binID, 0, true)
		return err
	}
	// Dispatch claiming a carrier for an order: lifecycle on the wire — the
	// clear is a consequence of the claim — so the station must not bind an
	// empty slot to it. A clear at a row of the station's log bumps nothing.
	_, err = s.bumpEpoch(tx, binID, protocol.DeclaredByLifecycle, toldCount{row: declared})
	return err
}

// SyncUOPAndClaim atomically syncs remaining UOP and claims the bin.
// For partial consumption: manifest preserved, uop_remaining set, and the
// bin's generation bumped and announced (see syncUOPAndClaimTx).
func (s *BinManifestService) SyncUOPAndClaim(binID, orderID int64, remainingUOP int) error {
	tx, err := beginDeclaring(s.db, binID)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.syncUOPAndClaimTx(tx, binID, orderID, remainingUOP, nil); err != nil {
		return err
	}
	return tx.Commit()
}

// syncUOPAndClaimTx is SyncUOPAndClaim's body against a caller-provided tx. at
// is the row of a station's log the count is declared at, nil for none
// (ConfirmClaimAtLogRowTx).
func (s *BinManifestService) syncUOPAndClaimTx(tx *sql.Tx, binID, orderID int64, remainingUOP int, at *LogAnchor) error {
	before, err := readBinUOPInTx(tx, binID)
	if err != nil {
		return err
	}
	// Demoted-CAS guard + owner-idempotent: mirrors clearAndClaimTx.
	// As clearAndClaimTx: the owner test is taken before this UPDATE's row lock,
	// the transaction's first but for its stations' share locks.
	var live, named bool
	var n int
	err = tx.QueryRow(`WITH live AS (SELECT `+reservations.OwnerLiveSQL(2)+` AS ok),
		named AS (SELECT `+reservations.NamedBinSQL(2, 3)+` AS ok),
		upd AS (
		  UPDATE bins SET
			uop_remaining=$1, claimed_by=$2, updated_at=NOW()
		  WHERE id=$3 AND locked=false AND (claimed_by IS NULL OR claimed_by=$2)
		    AND `+reservations.HeldByOwnerSQL(reservations.KindBin, 2, 3)+`
		    AND (SELECT ok FROM live) AND (SELECT ok FROM named)
		  RETURNING 1)
		SELECT (SELECT ok FROM live), (SELECT ok FROM named), (SELECT count(*) FROM upd)`,
		remainingUOP, orderID, binID).Scan(&live, &named, &n)
	if err != nil {
		return fmt.Errorf("sync+claim bin %d: %w", binID, err)
	}
	if !live {
		return reservations.ErrOwnerEnded
	}
	if !named {
		return reservations.ErrNotTheNamedBin
	}
	if n == 0 {
		return fmt.Errorf("bin %d is locked, already claimed, or does not exist", binID)
	}
	uopCtx, err := resolveBinUOPContext(tx, binID, nil)
	if err != nil {
		return err
	}
	uopCtx.Log = at
	declared, err := audit.AppendBinUOPDeclared(tx, binID, before, remainingUOP,
		audit.OpSyncUOPAndClaim, "service/bin_manifest.go:SyncUOPAndClaim",
		&orderID, "", "", uopCtx)
	if err != nil {
		return err
	}
	// The count set absolutely ends the generation (a delta stamped before it
	// would land on top), as lifecycle: the station must not bind an empty
	// slot to it. At a row of the station's log nothing bumps: the count
	// stands at the row, the strokes Core holds after it kept once.
	if at == nil {
		_, err = s.bumpEpoch(tx, binID, protocol.DeclaredByLifecycle, toldCount{n: remainingUOP, row: declared})
		return err
	}
	_, err = foldAtLogRowTx(tx, binID, remainingUOP, false)
	return err
}

// ClaimForDispatch is the fused reserve-then-confirm: it acquires a pending
// reservation (the unique index on reservations.bin_id picks one winner),
// hard-claims and confirms in one transaction (claimAndConfirm), and releases
// the reservation on any failure after the acquire. It hard-claims at once, so
// no dispatch path uses it: they hold the bin soft (ReserveForDispatch) and
// claim at dispatch (ConfirmClaimTx), as docs/reservations.md describes; tests
// use it for the fused op. remainingUOP takes claimUnderReservationTx's arms.
// A pending row a failed Release leaves is reaped once its order is terminal
// (ReapOrphanedReservations); nothing expires a hold by age.
func (s *BinManifestService) ClaimForDispatch(binID, orderID int64, remainingUOP *int) error {
	if err := reservations.Acquire(s.db, orderID, s.laneOwnerOf(orderID), binID, "ClaimForDispatch"); err != nil {
		// ErrReservationConflict, ErrLaneDugByAnother, or a transient DB error —
		// all three surface as codeClaimFailed and all three retry next tick.
		return err
	}
	if err := s.claimAndConfirm(binID, orderID, remainingUOP); err != nil {
		if rErr := reservations.Release(s.db, orderID, binID); rErr != nil {
			log.Printf("dispatch: reservation-release failed (ClaimForDispatch rollback) order=%d bin=%d: %v", orderID, binID, rErr)
		}
		return err
	}
	return nil
}

// claimUnderReservationTx runs the correct hard-claim UPDATE for the bin's
// remainingUOP disposition inside tx — the three-flavored primitive:
//
//   - remainingUOP == nil: plain claim (no manifest change)
//   - *remainingUOP <= 0:  clear manifest + claim (depleted)
//   - *remainingUOP > 0:   sync UOP + claim (partial consumption)
//
// All three carry the same demoted-CAS + owner-idempotent seatbelt. It does NOT
// confirm the reservation — callers pair it with reservations.Confirm in the SAME
// tx (see claimAndConfirm) so the claim and the pending→confirmed flip commit
// atomically. at is the row of a station's log a count is declared at, nil for
// none (ConfirmClaimAtLogRowTx); a plain claim declares nothing and ignores it.
func (s *BinManifestService) claimUnderReservationTx(tx *sql.Tx, binID, orderID int64, remainingUOP *int, at *LogAnchor) error {
	switch {
	case remainingUOP != nil && *remainingUOP <= 0:
		return s.clearAndClaimTx(tx, binID, orderID, at)
	case remainingUOP != nil:
		return s.syncUOPAndClaimTx(tx, binID, orderID, *remainingUOP, at)
	default:
		return bins.ClaimTx(tx, binID, orderID)
	}
}

// claimAndConfirm hard-claims the bin (claimUnderReservationTx) and flips its
// reservation pending→confirmed in one transaction, so a failure between the
// two cannot leave the bin claimed under a pending reservation; with the
// owner-idempotent claim, a retry heals any such half-state.
func (s *BinManifestService) claimAndConfirm(binID, orderID int64, remainingUOP *int) error {
	// A plain claim (nil remainingUOP) declares no count, and locks no station.
	var counted []int64
	if remainingUOP != nil {
		counted = append(counted, binID)
	}
	tx, err := beginDeclaring(s.db, counted...)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.ConfirmClaimTx(tx, binID, orderID, remainingUOP); err != nil {
		return err
	}
	return tx.Commit()
}

// ConfirmClaimTx is ConfirmClaim on the caller's transaction: the hard claim (per
// the remainingUOP disposition) and the reservation's pending → confirmed flip,
// committed or rolled back with the rest of the caller's work, so a bin
// confirmed before a refused lane or slot is not left claimed. A non-nil
// remainingUOP declares a count: the caller should lock the stations it
// anchors at first, as for ClearForReuseAtTx. It declares the count at Core and
// bumps: ConfirmClaimAtLogRowTx with no row, which dispatch's hand
// (takeHandTx) calls with the order's.
func (s *BinManifestService) ConfirmClaimTx(tx *sql.Tx, binID, orderID int64, remainingUOP *int) error {
	return s.ConfirmClaimAtLogRowTx(tx, binID, orderID, remainingUOP, nil)
}

// ConfirmClaimAtLogRowTx is ConfirmClaimTx for a count a station wrote as a
// row of its log, at (the Material page's: protocol.OrderRequest.LogEra and
// LogID, under the order's station); nil, one naming no station, or one Core
// cannot count at (countsAtLogRowTx) takes ConfirmClaimTx's path. A count at a
// row is declared there, bumps nothing and announces nothing; a partial, or an
// emptied carrier's 0, is written folded from it (foldAtLogRowTx), so a stroke
// after the row counts once whichever reaches Core first. Dispatch's takeHandTx
// claims with the order's row (countRowOf).
// PIN: TestConfirmClaim_AtItsLogRowTheCountStandsThereAndNothingBumps
// PIN: TestConfirmClaim_ARowCountsWhereItsStationCountsFromItsLogForItsCart
// PIN: TestPersonsCount_AClaimAndThePageDeclareTheCountOnce
func (s *BinManifestService) ConfirmClaimAtLogRowTx(tx *sql.Tx, binID, orderID int64, remainingUOP *int, at *LogAnchor) error {
	if at != nil && at.Station == "" {
		at = nil
	}
	if at != nil && remainingUOP != nil {
		ok, err := countsAtLogRowTx(tx, binID, at, stationlog.KindCount)
		if err != nil {
			return err
		}
		if !ok {
			at = nil
		} else if *remainingUOP > 0 {
			// A partial whose row already holds a count for the cart (the
			// page apply's person's count) stands: the claim writes none.
			declared, err := stationlog.DeclaredAtRow(tx, binID, at.Station, at.Era, at.ID)
			if err != nil {
				return err
			}
			if declared {
				remainingUOP = nil
			}
		}
	}
	if err := s.claimUnderReservationTx(tx, binID, orderID, remainingUOP, at); err != nil {
		return err
	}
	return reservations.Confirm(tx, orderID, binID)
}

// ConfirmClaim hard-claims an already-reserved bin and confirms its
// reservation in one transaction (claimAndConfirm); the pending reservation was
// placed by the plan-time reserve (Allocator.reserveComplexPlan), so it does
// not Acquire. When the claim matches no row (the reservation was reaped, or
// another order claimed the bin) it returns the claim error and the caller
// requeues; it does not release, since the reconcile owns the reservation. A
// re-run on a bin this order already claimed heals to confirmed.
func (s *BinManifestService) ConfirmClaim(binID, orderID int64, remainingUOP *int) error {
	return s.claimAndConfirm(binID, orderID, remainingUOP)
}

// ReserveForDispatch places a pending reservation on binID for orderID — the
// plan-time soft hold the reserve/reconcile acquires before it can confirm.
// Returns reservations.ErrReservationConflict when an active reservation already
// exists on the bin (the caller treats it as a lost race and retries next tick).
// The hold has no expiry: reaping keys on the owning order's liveness, so a held
// partial survives across ticks until the order sources or terminalizes.
func (s *BinManifestService) ReserveForDispatch(binID, orderID int64) error {
	return reservations.Acquire(s.db, orderID, s.laneOwnerOf(orderID), binID, "reserveForDispatch")
}

// ReserveForDispatchAndPoint is ReserveForDispatch that also points the order at
// the bin in the same statement (reservations.AcquireAndPoint), so no pointer
// is stamped on a bin the order holds no row on.
func (s *BinManifestService) ReserveForDispatchAndPoint(binID, orderID int64) error {
	return reservations.AcquireAndPoint(s.db, orderID, s.laneOwnerOf(orderID), binID, "reserveForDispatch")
}

// laneOwnerOf resolves the order that would hold a lane mouth row on orderID's
// behalf: its compound parent, or orderID itself when it has none, as
// Dispatcher.laneOwnerFor does, so a child inside its parent's dug lane is
// exempted through the parent. An unreadable parent answers orderID: that only
// makes the dig arm stricter (the child retries next tick), where guessing a
// parent would hand an unrelated order a dig's exemption inside an excavation,
// the collision reservations.Acquire's dig arm stops.
func (s *BinManifestService) laneOwnerOf(orderID int64) int64 {
	var parent sql.NullInt64
	if err := s.db.QueryRow(
		`SELECT parent_order_id FROM orders WHERE id = $1`, orderID).Scan(&parent); err != nil {
		return orderID
	}
	if parent.Valid {
		return parent.Int64
	}
	return orderID
}

// SyncOrClearForReleased applies the operator's release-time count to a bin
// orderID already claims (HandleOrderRelease): the count of consumed parts is
// known only at the release click. nil changes nothing; 0 or below clears the
// manifest and keeps the claim; above 0 syncs the count and keeps the manifest
// and claim. kind sets the zero path's ledger op (DispositionReleaseUnderpack
// writes released_underpack, else released_empty; the positive path writes
// released_partial). actor is the audit identity, "system" when empty. The
// UPDATE requires claimed_by = orderID and locked = false, so a stale release
// cannot stomp a reassigned bin, and a retry writes the same row.
// PIN: TestBinManifestService_SyncOrClearForReleased_WrongOrderRejected
// PIN: TestBinManifestService_SyncOrClearForReleased_IdempotentRetry
func (s *BinManifestService) SyncOrClearForReleased(binID, orderID int64, remainingUOP *int, kind protocol.UOPDispositionKind, actor string) error {
	return s.syncOrClearForReleased(binID, orderID, remainingUOP, kind, actor, false, nil)
}

// ReleaseFence is a release's fence as Core applies it: its stream position
// (protocol.ReleaseFence, OrderRelease.AsOf) plus the station whose delta
// scope it fences, which is the release envelope's sender, not a field the
// message names; and the RELEASE's row in that station's log. A fence with a
// row and no stream position is a release at its log row (atLogRow).
type ReleaseFence struct {
	Station string
	protocol.ReleaseFence
	// Log is the RELEASE's row in the station's log (UOPDisposition's
	// LogEra and LogID), the anchor of the count it declares; nil for none.
	Log *LogAnchor
}

// atLogRow reports whether f is a release's fence at its log row: a row named
// and no stream position, the release of a station on the log, whose strokes
// should reach Core as rows of its log, not as bin deltas.
func (f *ReleaseFence) atLogRow() bool {
	return f != nil && f.Log != nil && f.Log.Station != "" && f.ReleaseFence == (protocol.ReleaseFence{})
}

// LogAnchor is where an Edge's count stands in its station's log
// (audit.LogAnchor), the anchor of the count it declares.
type LogAnchor = audit.LogAnchor

// logAnchorOf is the fence's log anchor, nil for none or no fence.
func logAnchorOf(fence *ReleaseFence) *LogAnchor {
	if fence == nil {
		return nil
	}
	return fence.Log
}

// bumpedReleaseRow is the row a release that bumps announces its count at:
// its declaration's (declared, the row Core had applied of the station
// claiming the node), but none where the release named a row of its own
// (fence.Log): a release that bumps there is one Core does not count the
// station from its log at (countsAtLogRowTx), written as stated.
func bumpedReleaseRow(declared *LogAnchor, fence *ReleaseFence) *LogAnchor {
	if logAnchorOf(fence) != nil {
		return nil
	}
	return declared
}

// SyncOrClearForReleasedFenced is SyncOrClearForReleased for a release with a
// fence. One for the bin's current generation (OrderRelease.AsOf) writes the
// declared count with NO bump and moves the station's dedup cursor for (bin,
// epoch) to it in the same transaction (applyReleaseFence); the binding ends
// at the lift (audit.OpLifted). One at the release's log row
// (ReleaseFence.atLogRow), where Core counts the station from its log there
// (countsAtLogRowTx), declares the count at the row, bumps nothing and writes
// it folded from there (foldAtLogRowTx). Any other bumps as an unfenced
// release does: a no-bump write would apply the in-flight windows a second
// time.
// PIN: TestRelease_AFencedReleaseBumpsNothingAndMovesTheCursor
// PIN: TestRelease_AtItsLogRowTheCountStandsThereAndNothingBumps
// PIN: TestRelease_AtItsLogRowOnlyWhereItsStationCountsFromItsLog
func (s *BinManifestService) SyncOrClearForReleasedFenced(binID, orderID int64, remainingUOP *int, kind protocol.UOPDispositionKind, actor string, fence *ReleaseFence) error {
	return s.syncOrClearForReleased(binID, orderID, remainingUOP, kind, actor, false, fence)
}

// SyncOrClearForReleasedNoOwnerFenced is the source-node fallback with a
// fence; see SyncOrClearForReleasedFenced.
func (s *BinManifestService) SyncOrClearForReleasedNoOwnerFenced(binID, orderID int64, remainingUOP *int, actor string, fence *ReleaseFence) error {
	return s.syncOrClearForReleased(binID, orderID, remainingUOP, "", actor, true, fence)
}

// applyReleaseFence moves the station's dedup cursor for (bin, epoch) to the
// fence inside the release's transaction, in one statement: last_seq to at
// least AsOfSeq, applied_net to AsOfNet and the applied window end to AsOfAt;
// a count stated later in the generation is fenced at it (cursorFences). It
// returns the drift: the net of windows Core already applied past the fence,
// which the declared count takes again and the cursor keeps (an older Edge's
// fencedCount, from the other side). 0 when nothing passed the fence or the
// scope's row carries no net.
func applyReleaseFence(tx *sql.Tx, binID int64, f *ReleaseFence) (int, error) {
	var (
		lastSeq int64
		net     sql.NullInt64
	)
	if err := tx.QueryRow(`
		INSERT INTO inventory_delta_dedup (station_uid, scope_kind, scope_key, epoch, last_seq, applied_net, applied_window_end, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
		ON CONFLICT (station_uid, scope_kind, scope_key, epoch)
		DO UPDATE SET
			applied_net = CASE WHEN inventory_delta_dedup.last_seq > EXCLUDED.last_seq
			                    AND inventory_delta_dedup.applied_net IS NOT NULL
			                   THEN inventory_delta_dedup.applied_net ELSE EXCLUDED.applied_net END,
			last_seq = GREATEST(inventory_delta_dedup.last_seq, EXCLUDED.last_seq),
			applied_window_end = GREATEST(inventory_delta_dedup.applied_window_end, EXCLUDED.applied_window_end),
			updated_at = NOW()
		RETURNING last_seq, applied_net`,
		f.Station, protocol.InvDeltaScopeBin, strconv.FormatInt(binID, 10), f.Epoch, f.AsOfSeq, f.AsOfNet,
		sql.NullTime{Time: f.AsOfAt, Valid: !f.AsOfAt.IsZero()},
	).Scan(&lastSeq, &net); err != nil {
		return 0, fmt.Errorf("fence the stream for released bin %d (station %s, epoch %d): %w", binID, f.Station, f.Epoch, err)
	}
	if lastSeq > f.AsOfSeq && net.Valid {
		return int(net.Int64 - f.AsOfNet), nil
	}
	return 0, nil
}

// countsAtLogRowTx reports whether binID's count, which a station wrote at
// row at of its log, can stand at that row; elsewhere each caller takes the
// path of a count Core cannot place in the log:
//   - the station counts from its log at the row (stationlog.CountsFromLogAt,
//     the rule countDraws counts its draws by).
//   - the row, when Core holds it and kind is set, is a row of kind naming
//     binID: the Material page's count (stationlog.KindCount;
//     ConfirmClaimAtLogRowTx, DeclarePersonsCountTx) or a RELEASE's
//     (stationlog.KindRelease; syncOrClearForReleased). A row Core does not
//     hold yet (its page not applied) is taken on the order's or the release's
//     word: the Edge writes the row before it sends the message naming it. The
//     count door's row (kind "", RecordCountAtLogRow) is the station's head,
//     any row.
//
// Two statements, three where the station has no cutover row.
// PIN: TestConfirmClaim_ARowCountsWhereItsStationCountsFromItsLogForItsCart
// PIN: TestConfirmClaim_ACutoverRowAtOrAboveAnEraCloseIsStillTheStationsCutover
// PIN: TestRelease_AtItsLogRowOnlyWhereItsStationCountsFromItsLog
// PIN: TestRecordCount_AtItsLogRowOnlyWhereItsStationCountsFromItsLog
func countsAtLogRowTx(tx *sql.Tx, binID int64, at *LogAnchor, kind string) (bool, error) {
	var ofCart bool
	if err := tx.QueryRow(`SELECT COALESCE((SELECT $4 = '' OR (r.kind = $4 AND COALESCE(r.body->'cart' = to_jsonb($5::bigint), false))
		FROM station_log r WHERE r.station_uid = $1 AND r.era = $2 AND r.id = $3), true)`,
		at.Station, at.Era, at.ID, kind, binID).Scan(&ofCart); err != nil {
		return false, fmt.Errorf("read whether bin %d's count counts at %s's row %d/%d: %w", binID, at.Station, at.Era, at.ID, err)
	}
	if !ofCart {
		return false, nil
	}
	return stationlog.CountsFromLogAt(tx, at.Station, at.Era, at.ID)
}

// foldAtLogRowTx writes binID's count, in tx, as folded from its latest
// declaration (stationlog.Fold), for a count just declared at a row of a
// station's log at declared: a stroke above the row that Core applied and
// judged before the count reached it is kept, once, and one at or below the
// row is inside the count. A later declaration (a higher row, a later stay)
// is the one folded from, but for a cart just cleared (emptied): its contents
// are gone, so it stays at 0 where its fold starts from another count, and
// /inventory's doubt list names it (stationlog.FoldBins). It returns the count
// written: two statements, three when the fold moves it.
// PIN: TestRelease_AClearBehindALaterCountStaysAtZeroAndIsNamed
func foldAtLogRowTx(tx *sql.Tx, binID int64, declared int, emptied bool) (int, error) {
	f, err := stationlog.Fold(tx, binID)
	if err != nil {
		return 0, fmt.Errorf("fold bin %d from its count at a log row: %w", binID, err)
	}
	if !f.Declared || f.Count == declared || (emptied && f.From.Count != 0) {
		return declared, nil
	}
	if _, err := tx.Exec(`UPDATE bins SET uop_remaining=$2, updated_at=NOW() WHERE id=$1`, binID, f.Count); err != nil {
		return 0, fmt.Errorf("write bin %d's count folded from its log row: %w", binID, err)
	}
	return f.Count, nil
}

// SyncOrClearForReleasedNoOwner is SyncOrClearForReleased for a bin the order
// does not claim, found by the release through its source node: the same
// routing and ledger rows, without the claimed_by guard (it would always
// fail), keeping locked = false. orderID still names the release on the audit
// row. A retry with the same arguments writes the same row.
func (s *BinManifestService) SyncOrClearForReleasedNoOwner(binID, orderID int64, remainingUOP *int, actor string) error {
	return s.syncOrClearForReleased(binID, orderID, remainingUOP, "", actor, true, nil)
}

// syncOrClearForReleased is the exported variants' shared body:
// sourceNodeFallback drops the claimed_by guard and switches the ledger ops and
// error strings, and kind is read on the owner path only. A fence for the bin's
// current generation writes the declared count with no bump and moves the
// dedup cursor; the binding ends at the lift. One at the release's log row,
// where Core counts the station from its log there, declares there with no
// bump, a partial's count folded from it. Any other bumps in the release's
// transaction, since a write with no bump would apply the windows in flight
// on top of the declaration a second time. Every release logs which it was
// (logRelease).
// PIN: TestRelease_UnfencedReleaseStillBumps
// PIN: TestRelease_AtItsLogRowTheCountStandsThereAndNothingBumps
// PIN: TestRelease_AtItsLogRowOnlyWhereItsStationCountsFromItsLog
func (s *BinManifestService) syncOrClearForReleased(binID, orderID int64, remainingUOP *int, kind protocol.UOPDispositionKind, actor string, sourceNodeFallback bool, fence *ReleaseFence) error {
	if remainingUOP == nil {
		return nil
	}
	if actor == "" {
		actor = "system"
	}
	// A count below 0 is a cart the line drew past its count: an empty cart,
	// written as 0 by the empty branch, its row released_overpack with detail
	// {"declared": -N, "overpack": N}; so is a cart released empty while the bin
	// reads below 0. The fence moves as for any count.
	// PIN: TestPinOverpack_ANegativeReleaseIsWrittenAsZeroAndRecorded
	overpack := 0
	if *remainingUOP < 0 {
		overpack = -*remainingUOP
	}

	// Per-variant strings: the owner and source-node paths differ only here.
	errSuffix := ""
	tagSuffix := ""
	finalMsgSuffix := ""
	sourceLabel := "service/bin_manifest.go:SyncOrClearForReleased"
	notFoundErr := fmt.Errorf("bin %d not claimed by order %d (or locked)", binID, orderID)
	if sourceNodeFallback {
		errSuffix = " (no-owner fallback)"
		tagSuffix = "_fallback"
		finalMsgSuffix = " (source-node fallback)"
		sourceLabel = "service/bin_manifest.go:SyncOrClearForReleasedNoOwner"
		notFoundErr = fmt.Errorf("bin %d not found or locked (no-owner fallback)", binID)
	}

	tx, err := beginDeclaring(s.db, binID)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	before, err := readBinUOPInTx(tx, binID)
	if err != nil {
		return err
	}
	// Capture the part code before the zero-path clears payload_code, so the
	// release audit row names the part (the per-bin audit timeline shows it).
	// Best-effort: a missing bin surfaces below via the UPDATE's 0-rows guard.
	// The generation rides the same read (+0): a fence counts only for the
	// generation it was read under.
	var (
		releasedPayloadCode string
		currentEpoch        int64
	)
	_ = tx.QueryRow(`SELECT COALESCE(payload_code, ''), delta_epoch FROM bins WHERE id=$1`, binID).Scan(&releasedPayloadCode, &currentEpoch)
	fenced := fence != nil && fence.Station != "" && fence.BinID == binID && fence.Epoch == currentEpoch
	// A release at its log row is from a station whose strokes should reach
	// Core only as rows of its log: no stream to fence, no delta for a bump.
	// Where Core does not count the station from its log at the row, it bumps.
	var atRow *LogAnchor
	if !fenced && fence.atLogRow() {
		ok, err := countsAtLogRowTx(tx, binID, fence.Log, stationlog.KindRelease)
		if err != nil {
			return err
		}
		if ok {
			atRow = fence.Log
		} else {
			log.Printf("bin_manifest: release of bin %d at %s's row %d/%d: Core does not count the station from "+
				"its log there — bumping at the release", binID, fence.Log.Station, fence.Log.Era, fence.Log.ID)
		}
	}
	bumps := !fenced && atRow == nil
	if fence != nil && bumps {
		log.Printf("bin_manifest: release of bin %d carries a fence for bin %d epoch %d (station %q); the bin is at epoch %d — "+
			"bumping at the release, as an unfenced release does", binID, fence.BinID, fence.Epoch, fence.Station, currentEpoch)
	}
	drift := 0
	if fenced {
		if drift, err = applyReleaseFence(tx, binID, fence); err != nil {
			return err
		}
	}

	if *remainingUOP <= 0 {
		// Clear manifest, preserve claim (if applicable). The claimed_by guard
		// is added only for the owner variant.
		clearSQL := `
			UPDATE bins SET ` + emptiedCarrierSET + `,
				updated_at=NOW()
			WHERE id=$1 AND locked=false`
		var res sql.Result
		if sourceNodeFallback {
			res, err = tx.Exec(clearSQL, binID)
		} else {
			res, err = tx.Exec(clearSQL+` AND claimed_by=$2`, binID, orderID)
		}
		if err != nil {
			return fmt.Errorf("clear manifest for released bin %d%s: %w", binID, errSuffix, err)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return notFoundErr
		}
		op := audit.OpReleasedEmpty
		legacyTag := "released_empty"
		timeline := fmt.Sprintf("order=%d%s", orderID, finalMsgSuffix)
		var detail json.RawMessage
		if overpack == 0 && before != nil && *before < 0 {
			overpack = -*before
		}
		switch {
		case overpack > 0:
			op = audit.OpReleasedOverpack
			legacyTag = "released_overpack"
			timeline = fmt.Sprintf("released at 0 (overpack %d) order=%d%s", overpack, orderID, finalMsgSuffix)
			detail = json.RawMessage(fmt.Sprintf(`{"declared":%d,"overpack":%d}`, *remainingUOP, overpack))
		case sourceNodeFallback:
			op = audit.OpReleasedEmptyFallback
		case kind == protocol.DispositionReleaseUnderpack:
			op = audit.OpReleasedUnderpack
			legacyTag = "released_underpack"
		}
		uopCtx, err := resolveBinUOPContext(tx, binID, detail)
		uopCtx.Log = logAnchorOf(fence)
		if err != nil {
			return err
		}
		declared, err := audit.AppendBinUOPDeclared(tx, binID, before, 0,
			op, sourceLabel,
			&orderID, releasedPayloadCode, actor, uopCtx)
		if err != nil {
			return err
		}
		// Lifecycle on the wire, though actor is a person's (the audit row's): a
		// release is a carrier leaving, and a person's declaration would invite the
		// station to bind an empty slot to it (protocol.Declarer). Unfenced only: a
		// fenced release, or one at its log row, declares inside the generation,
		// which a lift does not end (bins.LiftToTransitTx).
		if bumps {
			if _, err := s.bumpEpoch(tx, binID, protocol.DeclaredByLifecycle, toldCount{row: bumpedReleaseRow(declared, fence)}); err != nil {
				return err
			}
		}
		written := 0
		if atRow != nil {
			if written, err = foldAtLogRowTx(tx, binID, 0, true); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit clear-for-released bin %d%s: %w", binID, errSuffix, err)
		}
		logRelease(binID, orderID, currentEpoch, fenced, atRow, *remainingUOP, 0, written)
		if bumps {
			s.notifyBinChanged(binID)
		}
		s.db.AppendAudit("bin", binID, legacyTag+tagSuffix, "", timeline, actor)
		return nil
	}
	// Positive: sync the count ($1) and rewrite the part list to the payload
	// template's lines, which downstream keys against part_number, keeping the
	// claim. The CASE guards keep the prior manifest when there is no payload or
	// no template line; HAVING makes an empty template NULL, not {"items": null},
	// and the ORDER BY keeps the list stable across re-releases.
	// PIN: TestBinManifestService_SyncOrClearForReleased_PositiveSyncsUOP
	// PIN: TestBinManifestService_SyncOrClearForReleased_NoTemplatePreservesManifest
	syncSQL := `
		UPDATE bins SET
			uop_remaining=$1,
			manifest=CASE
				WHEN COALESCE(payload_code, '') = '' THEN manifest
				ELSE COALESCE((
					SELECT jsonb_build_object('items',
						jsonb_agg(jsonb_build_object('part_number', pm.part_number)
							ORDER BY pm.part_number))
					  FROM payload_manifest pm
					  JOIN payloads p ON p.id = pm.payload_id
					 WHERE p.code = bins.payload_code
					HAVING count(*) > 0
				), manifest)
			END,
			updated_at=NOW()
		WHERE id=$2 AND locked=false`
	// The count written is the declaration plus any windows Core applied
	// past the fence before the release reached it (applyReleaseFence's
	// drift; 0 unfenced and almost always 0 fenced). At its log row the
	// strokes past the row join it once declared (foldAtLogRowTx).
	written := *remainingUOP + drift
	var res sql.Result
	if sourceNodeFallback {
		res, err = tx.Exec(syncSQL, written, binID)
	} else {
		res, err = tx.Exec(syncSQL+` AND claimed_by=$3`, written, binID, orderID)
	}
	if err != nil {
		return fmt.Errorf("sync UOP for released bin %d%s: %w", binID, errSuffix, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return notFoundErr
	}
	op := audit.OpReleasedPartial
	if sourceNodeFallback {
		op = audit.OpReleasedPartialFallback
	}
	uopCtx, err := resolveBinUOPContext(tx, binID, nil)
	uopCtx.Log = logAnchorOf(fence)
	if err != nil {
		return err
	}
	declared, err := audit.AppendBinUOPDeclared(tx, binID, before, written,
		op, sourceLabel,
		&orderID, releasedPayloadCode, actor, uopCtx)
	if err != nil {
		return err
	}
	// The partial-release branch of the same departure: lifecycle as at the
	// empty branch, and unfenced only.
	if bumps {
		if _, err := s.bumpEpoch(tx, binID, protocol.DeclaredByLifecycle, toldCount{n: written, row: bumpedReleaseRow(declared, fence)}); err != nil {
			return err
		}
	}
	if atRow != nil {
		if written, err = foldAtLogRowTx(tx, binID, written, false); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit sync-for-released bin %d%s: %w", binID, errSuffix, err)
	}
	logRelease(binID, orderID, currentEpoch, fenced, atRow, *remainingUOP, drift, written)
	if bumps {
		s.notifyBinChanged(binID)
	}
	s.db.AppendAudit("bin", binID, "released_partial"+tagSuffix,
		"", fmt.Sprintf("uop=%d order=%d%s", *remainingUOP, orderID, finalMsgSuffix), actor)
	return nil
}

// logRelease is the release's one line, fenced, at its log row (atRow) or
// neither: the bin, its generation at the release, the count declared, the
// drift applied past a stream fence, and the count written, which at a log
// row is folded from it. An unfenced release bumped the generation in its
// transaction.
func logRelease(binID, orderID, epoch int64, fenced bool, atRow *LogAnchor, declared, drift, written int) {
	switch {
	case fenced:
		log.Printf("bin_manifest: release of bin %d (order %d) fenced at epoch %d: declared %d, drift %+d, written %d",
			binID, orderID, epoch, declared, drift, written)
		return
	case atRow != nil:
		log.Printf("bin_manifest: release of bin %d (order %d) at row %d of station %s's log era %d, epoch %d: declared %d, written %d",
			binID, orderID, atRow.ID, atRow.Station, atRow.Era, epoch, declared, written)
		return
	}
	log.Printf("bin_manifest: release of bin %d (order %d) unfenced at epoch %d: declared %d, written %d, the generation bumped",
		binID, orderID, epoch, declared, written)
}

// AuditReleaseOverride records where the operator's release-time values
// (Count, Captures) differ from the suggested ones (CountSuggested,
// CapturesSuggested): one bin_uop_ledger row per divergence, written whether
// or not the manifest sync after it succeeds (HandleOrderRelease calls it
// first). A nil disposition, a nil suggestion and RELEASE EMPTY write nothing;
// a PULL PARTS part in only one map is a divergence. Each row's metadata
// carries the kind and both full maps.
func (s *BinManifestService) AuditReleaseOverride(binID, orderID int64, disposition *protocol.UOPDisposition, actor string) error {
	if disposition == nil {
		return nil
	}
	if actor == "" {
		actor = "system"
	}

	switch disposition.Kind {
	case protocol.DispositionReleasePartial:
		if disposition.CountSuggested == nil {
			return nil
		}
		suggested := *disposition.CountSuggested
		operator := disposition.Count
		if suggested == operator {
			return nil
		}
		meta, err := json.Marshal(map[string]any{
			"kind":           string(disposition.Kind),
			"auto_count":     suggested,
			"operator_count": operator,
		})
		if err != nil {
			return fmt.Errorf("marshal override metadata bin=%d: %w", binID, err)
		}
		return audit.AppendBinUOPOverride(s.db, binID, suggested, operator,
			audit.OpOperatorOverrideReleasePartial,
			"service/bin_manifest.go:AuditReleaseOverride",
			&orderID, "", actor, "", meta)

	case protocol.DispositionPullParts:
		if len(disposition.CapturesSuggested) == 0 {
			return nil
		}
		// Stable order so audit rows / tests don't depend on map iteration.
		parts := make([]string, 0, len(disposition.CapturesSuggested)+len(disposition.Captures))
		seen := make(map[string]struct{}, len(parts))
		add := func(k string) {
			if _, ok := seen[k]; ok {
				return
			}
			seen[k] = struct{}{}
			parts = append(parts, k)
		}
		for k := range disposition.CapturesSuggested {
			add(k)
		}
		for k := range disposition.Captures {
			add(k)
		}
		sort.Strings(parts)

		for _, part := range parts {
			suggested := disposition.CapturesSuggested[part]
			operator := disposition.Captures[part]
			if suggested == operator {
				continue
			}
			meta, err := json.Marshal(map[string]any{
				"kind":              string(disposition.Kind),
				"part_number":       part,
				"auto_qty":          suggested,
				"operator_qty":      operator,
				"auto_captures":     disposition.CapturesSuggested,
				"operator_captures": disposition.Captures,
			})
			if err != nil {
				return fmt.Errorf("marshal override metadata bin=%d part=%q: %w", binID, part, err)
			}
			if err := audit.AppendBinUOPOverride(s.db, binID, suggested, operator,
				audit.OpOperatorOverridePullParts,
				"service/bin_manifest.go:AuditReleaseOverride",
				&orderID, part, actor, "", meta); err != nil {
				return err
			}
		}
		return nil

	default:
		return nil
	}
}
