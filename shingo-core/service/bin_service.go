// Package service is Core's validated write layer over the store: a service
// per domain (BinService, NodeService, OrderService, PayloadService,
// LoaderService, InventoryService, ...), each built by the engine on its
// *store.DB. www, which may not import the store (the www-no-direct-store
// depguard rule in .golangci.yml), reaches it through these and the engine. A
// bin move goes through BinService.Move, whose occupancy fail-close a raw
// store move would skip (the forbidigo bin-move rules there).
package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/domain"
	"shingocore/store"
	"shingocore/store/audit"
	"shingocore/store/bins"
	"shingocore/store/inventory"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/plantclaims"
	"shingocore/store/stationlog"
)

// BinService centralizes bin validation and mutation: handlers call it for
// create, move, load, lock and status changes instead of touching *store.DB
// directly. The cart words and count announcements it owes are written in its
// transactions (sendCartWord, announceCount).
type BinService struct {
	db       *store.DB
	manifest *BinManifestService
	// burials is the burial shadow instrument's since-boot tally
	// (burial_shadow.go). It rides on BinService because ApplyArrival is the
	// order-driven arrival funnel; it observes and does not gate.
	burials burialShadow
	// FeedDoors: a bin type or family write goes through the plant-wide door
	// after it: every station's node list carries each type's family and each
	// payload's carrier types.
	FeedDoors
}

func NewBinService(db *store.DB, manifest *BinManifestService) *BinService {
	return &BinService{db: db, manifest: manifest}
}

// Manifest returns the bin manifest service. BinService composes the
// manifest service so callers that already hold a *BinService don't have
// to plumb both references through the handler layer.
func (s *BinService) Manifest() *BinManifestService { return s.manifest }

// --- Creation --------------------------------------------------------------

// Create inserts a single bin. If the bin is placed at a physical (non-
// synthetic) node, the destination must be free (refuseOccupied). Synthetic
// nodes (LANE, NGRP) hold bins via their children and are not subject to the
// one-bin-per-node rule. A bin made at a seat lands there: its landing is
// written in the create's transaction (bins.CreateAt, LandingHook).
// PIN: TestCreate_AtASeatLandsThere
func (s *BinService) Create(b *bins.Bin) error {
	if b.NodeID != nil {
		if err := s.ensurePhysicalNodeEmpty(*b.NodeID); err != nil {
			return err
		}
	}
	return s.db.CreateBinsAt([]*bins.Bin{b}, s.LandingHook(0))
}

// CreateBatch inserts `count` bins sharing a template (bin type, node,
// status, description), all-or-nothing in a single transaction. Label
// handling (see batchLabels): with count==1 the entered label is used
// verbatim; with count>1 a trailing digit run is incremented preserving
// zero-pad width, and a label with no trailing digits falls back to the
// historical label+NNNN scheme starting at 0001. Physical nodes may only
// receive one bin; synthetic nodes may receive many. A bin made at a seat
// lands there, as Create's does.
// PIN: TestCreate_AtASeatLandsThere
func (s *BinService) CreateBatch(template bins.Bin, label string, count int) error {
	if count <= 0 {
		count = 1
	}
	if template.NodeID != nil {
		if count > 1 {
			node, err := s.db.GetNode(*template.NodeID)
			if err != nil {
				return fmt.Errorf("node %d not found", *template.NodeID)
			}
			if !node.IsSynthetic {
				return fmt.Errorf("cannot create multiple bins at a single physical node")
			}
		} else if err := s.ensurePhysicalNodeEmpty(*template.NodeID); err != nil {
			return err
		}
	}

	labels := batchLabels(label, count)

	// Friendly pre-check: report every colliding label up front ("created
	// none") instead of failing on the first duplicate with a raw constraint
	// error. The partial unique index plus the transaction below are the
	// actual atomicity guarantee against a concurrent racer; this is UX only.
	existing, err := s.existingLabels(labels)
	if err != nil {
		return fmt.Errorf("check existing labels: %w", err)
	}
	if len(existing) > 0 {
		return fmt.Errorf("label(s) already exist, created none: %s", strings.Join(existing, ", "))
	}

	made := make([]*bins.Bin, len(labels))
	for i, lbl := range labels {
		made[i] = &bins.Bin{BinTypeID: template.BinTypeID, Label: lbl, Description: template.Description,
			NodeID: template.NodeID, Status: template.Status}
	}
	return s.db.CreateBinsAt(made, s.LandingHook(0))
}

// trailingDigits captures a label's leading text and its final run of digits.
var trailingDigits = regexp.MustCompile(`^(.*?)(\d+)$`)

// batchLabels expands a starting label into `count` labels. count<=1 yields
// the label verbatim. For count>1 a trailing digit run is incremented from
// its parsed value, preserving zero-pad width — %0*d widens automatically on
// carry (e.g. "BIN98" → BIN98, BIN99, BIN100). A label with no trailing
// digits (or an unparseable run) falls back to label+NNNN starting at 0001.
func batchLabels(label string, count int) []string {
	if count <= 1 {
		return []string{label}
	}
	labels := make([]string, 0, count)
	if m := trailingDigits.FindStringSubmatch(label); m != nil {
		if start, err := strconv.Atoi(m[2]); err == nil {
			head, width := m[1], len(m[2])
			for i := 0; i < count; i++ {
				labels = append(labels, head+fmt.Sprintf("%0*d", width, start+i))
			}
			return labels
		}
	}
	for i := 0; i < count; i++ {
		labels = append(labels, label+fmt.Sprintf("%04d", i+1))
	}
	return labels
}

// existingLabels returns the subset of the given labels already present in the
// bins table, matching the idx_bins_label_unique predicate (non-empty labels).
func (s *BinService) existingLabels(labels []string) ([]string, error) {
	placeholders := make([]string, 0, len(labels))
	args := make([]any, 0, len(labels))
	for _, l := range labels {
		placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)+1))
		args = append(args, l)
	}
	rows, err := s.db.Query(
		`SELECT label FROM bins WHERE label != '' AND label IN (`+strings.Join(placeholders, ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []string
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			return nil, err
		}
		found = append(found, l)
	}
	return found, rows.Err()
}

// ensurePhysicalNodeEmpty is refuseOccupied for a node known only by id, for a
// bin not yet born (create): it has no claim of its own.
func (s *BinService) ensurePhysicalNodeEmpty(nodeID int64) error {
	node, err := s.db.GetNode(nodeID)
	if err != nil {
		return fmt.Errorf("node %d not found", nodeID)
	}
	return s.refuseOccupied(node, nil)
}

// refuseOccupied refuses a person putting bin b (nil at create) on a physical
// node that is not free, at create, the hand move and recovery. Free is the
// dropoff-capacity gate's answer (nodes.DropOccupancy: no bin on the node and no
// order with a bin that takes it), so a person cannot fill a node a robot is
// heading to or holds its bin at. The order b is claimed by is left out: a
// cart is not refused its own order's drop. A synthetic node (LANE, NGRP) holds its bins
// through its children and is not refused. The sentence names the node and what
// fills it; "already has" stays in it for httpStatusForCreate's conflict.
// Scar: service-occupied-refusal-names-the-bin
// PIN: TestRefuseOccupied_ALiveDeliveryHeadingThereIsRefusedAtEveryDoor
// PIN: TestRefuseOccupied_AnOrderStillToSetABinDownThereIsRefusedAtEveryDoor
func (s *BinService) refuseOccupied(node *nodes.Node, b *bins.Bin) error {
	if node.IsSynthetic {
		return nil
	}
	var claimer int64
	if b != nil && b.ClaimedBy != nil {
		claimer = *b.ClaimedBy
	}
	standing, inbound, err := nodes.DropOccupancy(s.db, node, node.Name, claimer)
	switch {
	case err != nil:
		return fmt.Errorf("check what is at %s or on its way to it: %w", node.Name, err)
	case standing > 0:
		return s.refuseBinsOn(node)
	case inbound > 0:
		return s.refuseOrdersTo(node, claimer)
	}
	return nil
}

// refuseBinsOn is refuseOccupied's sentence for a node with bins standing on it:
// every one, by label.
func (s *BinService) refuseBinsOn(node *nodes.Node) error {
	held, err := s.db.ListBinsByNode(node.ID)
	if err != nil {
		return fmt.Errorf("check what is at %s: %w", node.Name, err)
	}
	labels := make([]string, len(held))
	for i, b := range held {
		labels[i] = b.Label
	}
	what, them := strings.Join(labels, ", "), "it"
	switch {
	case len(held) == 0: // landed and gone between the gate's count and this read
		what = "a bin"
	case len(held) > 1:
		them = "them"
	}
	return fmt.Errorf("%s already has %s; move or retire %s first", node.Name, what, them)
}

// refuseOrdersTo is refuseOccupied's sentence for a node orders are on their way
// to take: each by id but the claimer, one that goes on elsewhere from there with
// where to, and that its robot only holds its bin there.
func (s *BinService) refuseOrdersTo(node *nodes.Node, claimer int64) error {
	coming, err := orders.ListTakingSpot(s.db.DB, node.Name)
	if err != nil {
		return fmt.Errorf("check what is on its way to %s: %w", node.Name, err)
	}
	var ids, onward []string
	for _, in := range coming {
		if in.OrderID == claimer {
			continue
		}
		ids = append(ids, strconv.FormatInt(in.OrderID, 10))
		does := "order %d sets a bin down there before going on to %s"
		if in.Holds {
			does = "the robot of order %d holds a bin there before it goes on to %s"
		}
		if in.DeliveryNode != node.Name {
			onward = append(onward, fmt.Sprintf(does, in.OrderID, in.DeliveryNode))
		}
	}
	what, their, those := "order "+strings.Join(ids, ", "), "its", "that order"
	switch {
	case len(ids) == 0: // landed between the gate's count and this read
		what = "an order"
	case len(ids) > 1:
		what, their, those = "orders "+strings.Join(ids, ", "), "their", "those orders"
	}
	why := ""
	if len(onward) > 0 {
		why = " (" + strings.Join(onward, "; ") + ")"
	}
	return fmt.Errorf("%s already has %s on %s way to it%s; put the bin somewhere else, or cancel %s first",
		node.Name, what, their, why, those)
}

// --- Status transitions ---------------------------------------------------

// ChangeStatus updates a bin's status without additional validation.
//
// Validation is intentionally omitted: operators occasionally need to set
// off-spec states during incident recovery.
func (s *BinService) ChangeStatus(binID int64, status domain.BinStatus) error {
	return s.db.UpdateBinStatus(binID, status)
}

// Release moves a staged bin back to the available state. released=false means
// the bin was not staged, and it was left exactly as it was.
func (s *BinService) Release(binID int64) (released bool, err error) {
	return s.db.ReleaseStagedBin(binID)
}

// Stage marks a bin as staged with no TTL. Operator-driven path used by
// the bin Actions panel toggle; arrivals go through ApplyArrival which
// also writes staged_expires_at from the destination's staging policy.
func (s *BinService) Stage(binID int64) error {
	return s.db.StageBin(binID, nil)
}

// Lock acquires a lock on the bin for the given actor. Actor is required.
func (s *BinService) Lock(binID int64, actor string) error {
	if actor == "" {
		return fmt.Errorf("actor is required for lock")
	}
	return s.db.LockBin(binID, actor)
}

// Unlock releases the lock on a bin.
func (s *BinService) Unlock(binID int64) error {
	return s.db.UnlockBin(binID)
}

// --- Payload loading ------------------------------------------------------

// LoadPayload checks that the payload code and the bin exist, then sets the
// bin's manifest from the payload template through
// BinManifestService.SetFromTemplate, which writes the ledger row and judges
// the carrier (judgeBinTypeCarriesPayload: payload_bin_types is an allow-list
// when it has rows). uopOverride nil is the standard pack; non-nil is the
// operator's declared count. A count under 1, typed or not, is refused before
// anything is written (loadCount: ErrLoadOfZero, ErrNoStandardPack), and the
// count loadCount answers is the one SetFromTemplate is handed to write. It
// returns no epoch: the station learns the load from the announcement the bump
// enqueues in the load's transaction (bumpEpoch).
// PIN: TestExecuteBinAction_LoadPayload_AnnouncesOnceAsAPerson
// PIN: TestExecuteBinAction_LoadPayload_NoStandardPackNeedsACount
func (s *BinService) LoadPayload(binID int64, payloadCode string, uopOverride *int, by protocol.Declarer) error {
	if payloadCode == "" {
		return fmt.Errorf("payload_code is required")
	}
	// Both lookups are validation: they turn an unknown code or bin into this
	// door's own sentence rather than a template-resolution error.
	p, err := s.db.GetPayloadByCode(payloadCode)
	if err != nil {
		return fmt.Errorf("payload template %q not found", payloadCode)
	}
	if _, err := s.db.GetBin(binID); err != nil {
		return fmt.Errorf("bin not found")
	}
	uop, err := loadCount(p.UOPCapacity, uopOverride)
	if err != nil {
		return err
	}
	// The carrier rule is judged under every door that writes a payload
	// (judgeBinTypeCarriesPayload); by is DeclaredByPerson here, so it refuses
	// rather than flags. The count loadCount checked is the count written.
	_, err = s.manifest.SetFromTemplate(binID, payloadCode, &uop, by)
	return err
}

// --- Movement -------------------------------------------------------------

// MoveResult describes the destination a bin was moved to so callers can
// write audit entries and emit events without re-fetching the node.
type MoveResult struct {
	DestNode *nodes.Node
}

// MoveByHand is Move for a person on the bins page, and refuses the two nodes
// that are not places, `_TRANSIT` and a robot's carrier node: a bin reaches
// either only by a robot lifting it, and the stranded inference reads a bin
// there as one a robot dropped. The engine's carrier parking calls Move
// directly. The node the bin left is told in the move's transaction
// (releasedFrom), with the move's placement stamp.
// PIN: TestBinService_MoveByHand_RefusesTransit
// PIN: TestMoveByHand_TellsTheNodeItLeftWithTheMovesStamp
func (s *BinService) MoveByHand(b *bins.Bin, toNodeID int64) (*MoveResult, error) {
	if dest, err := s.db.GetNode(toNodeID); err == nil && wasUnlocated(dest.Name) {
		return nil, fmt.Errorf("%s is not a location — a bin goes there only when a robot picks it up; "+
			"to take a bin out of a slot, move it to where it physically went", dest.Name)
	}
	return s.move(b, toNodeID, store.PlacedByHandMove, s.releasedFrom(b))
}

// releasedFrom is the hand move's word for the node the bin left, as the
// move's transaction read it (Placed.FromNode, not b's earlier read): the
// Released (sendReleased), on the move's transaction, carrying the move's
// placement stamp, which comes back from the move's own UPDATE
// (helpers.ArrivalReturningSQL). A landing after the move, the carrier brought
// back, is stamped after it. The hand move reads no judgement of the node it
// left, so that node is told whatever it is; a bin that stood at no node tells
// nobody.
// PIN: TestMoveByHand_AReleasedThatCannotBeWrittenRefusesTheMove
func (s *BinService) releasedFrom(b *bins.Bin) store.OnPlaced {
	return func(tx *sql.Tx, p store.Placed) error {
		if p.FromNode == "" {
			return nil
		}
		return s.sendCartWord(tx, cartWord{
			left:  []store.Left{{BinID: b.ID, NodeName: p.FromNode, PlacedSeq: p.PlacedSeq}},
			actor: protocol.AuditActorUI,
		})
	}
}

// CarrierTypeWarning is the hand move's carrier check: a sentence when no part
// the node runs now (its claims under the style active there) may travel in
// the bin's type, and "" when one may, when the node runs none or no style is
// active, or when a part there names no carrier types. The rule is the
// dispatch doors' own (domain.BinTypeRule), by type, not carrier family. It
// warns and never refuses: a person recording where a cart is states a
// physical fact and is believed, so it is asked after the move.
// PIN: TestBinAction_Move_AForeignCarrierTypeWarnsAndMoves
func (s *BinService) CarrierTypeWarning(b *bins.Bin) (string, error) {
	if b == nil || b.NodeName == "" {
		return "", nil
	}
	parts, err := plantclaims.PayloadCarriersAt(s.db.DB, b.NodeName)
	if err != nil {
		return "", err
	}
	if len(parts) == 0 {
		return "", nil
	}
	runs := make([]string, 0, len(parts))
	for _, p := range parts {
		if p.PayloadCode == "" || domain.NewBinTypeRule(p.BinTypeIDs, nil).Permits(b.BinTypeID) {
			return "", nil
		}
		runs = append(runs, p.PayloadCode+", which takes "+strings.Join(p.BinTypeCodes, " or "))
	}
	return fmt.Sprintf("%s runs %s; %s is %s", b.NodeName, strings.Join(runs, ", and "), b.Label, b.BinTypeCode), nil
}

// Move relocates a bin to a new node. Validates:
//   - bin is not already at the destination
//   - destination node exists
//   - destination is either synthetic or free (refuseOccupied)
func (s *BinService) Move(b *bins.Bin, toNodeID int64) (*MoveResult, error) {
	return s.move(b, toNodeID, store.PlacedByMove, nil)
}

// move is Move with left, when not nil, run on the move's transaction after
// the landing: what the node the bin left is told (MoveByHand's releasedFrom).
// source is the writer the move's placement names.
func (s *BinService) move(b *bins.Bin, toNodeID int64, source string, left store.OnPlaced) (*MoveResult, error) {
	if toNodeID == 0 {
		return nil, fmt.Errorf("node_id is required")
	}
	if b.NodeID != nil && *b.NodeID == toNodeID {
		return nil, fmt.Errorf("bin is already at this location")
	}
	if err := s.guardNoOrphanedOrder(b.ID, "move"); err != nil {
		return nil, err
	}
	destNode, err := s.db.GetNode(toNodeID)
	if err != nil {
		return nil, fmt.Errorf("node not found")
	}
	if err := s.refuseOccupied(destNode, b); err != nil {
		return nil, err
	}
	// A hand Move bypasses the arrival paths that re-derive staging, so a staged
	// bin landing on a storage slot is unstaged here, in the same tx.
	clearStaging := b.Status == domain.BinStatusStaged && IsStorageSlot(s.db, destNode)
	// A bin coming off _TRANSIT or a deck is no longer lost, so its anomaly stamp
	// and note go with the move (as RecoverToNode does). An ordinary node-to-node
	// move leaves an anomaly alone: a count-refusal stamp is still live.
	// Scar: service-move-off-transit-clears-the-anomaly
	offTransit := wasUnlocated(b.NodeName) && !destNode.IsSynthetic
	// The landing, in the move's transaction. The engine's carrier parking also
	// comes through here, onto a robot's synthetic deck node, where nothing is
	// sent.
	onPlaced := func(tx *sql.Tx, p store.Placed) error {
		if err := s.sendCartWord(tx, cartWord{placed: &p}); err != nil {
			return err
		}
		if left == nil {
			return nil
		}
		return left(tx, p)
	}
	if err := s.db.MoveBinByHandAnnounced(b.ID, toNodeID, clearStaging, offTransit, source, onPlaced); err != nil {
		return nil, err
	}
	return &MoveResult{DestNode: destNode}, nil
}

// wasUnlocated reports whether a bin's source node is one of the two that mean
// "not on the floor": `_TRANSIT` (picked up, location unknown) and a per-robot
// carrier node (riding a deck).
func wasUnlocated(nodeName string) bool {
	return nodeName == domain.TransitNodeName || strings.HasPrefix(nodeName, bins.CarrierNodePrefix)
}

// IsStorageSlot reports whether a bin set down at node lands available
// (storage) rather than staged (lineside). A robot arrival (engine
// resolveNodeStaging), a recovery reapply and a hand Move all ask it, so a bin
// ends in the same state however it got there. Storage is a LANE, NGRP or
// STOR node, a direct child of a LANE or NGRP, or a parentless node with a
// bin_loader_homes row; a STOR node is storage to dispatch wherever it stands
// (storageDropoffOf). The loader check comes before the parentless answer,
// since a parentless loader position looks like a lineside cell. Everything
// else stages. It is not the not-a-seat judgement (helpers.NodeNotASeatSQL).
// PIN: TestMove_StagedBinOntoDedicatedLoaderHomeArrivesAvailable
// PIN: TestMove_StagedBinOntoAStandaloneStorNodeArrivesAvailable
func IsStorageSlot(db *store.DB, node *nodes.Node) bool {
	switch node.NodeTypeCode {
	case protocol.NodeClassLANE, protocol.NodeClassNGRP, protocol.NodeClassSTOR:
		return true
	}
	if node.ParentID == nil {
		home, err := db.GetLoaderHomeByPositionNode(node.ID)
		return err == nil && home != nil
	}
	parent, err := db.GetNode(*node.ParentID)
	if err != nil {
		return false
	}
	return parent.NodeTypeCode == protocol.NodeClassLANE || parent.NodeTypeCode == protocol.NodeClassNGRP
}

// --- Counting -------------------------------------------------------------

// CountResult reports the outcome of a cycle count so callers can log
// discrepancies in the audit trail.
type CountResult struct {
	Expected    int
	Actual      int
	Discrepancy bool
	// Warning is set (and surfaced to the operator on the bin tab) when the
	// recorded count exceeded the payload's UOP capacity. The count is still
	// accepted; the warning flags a possible mis-set capacity config.
	Warning string
	// Epoch is the bin's delta_epoch the count was written into.
	Epoch int64
	// Again is a second copy of a count Core has (standsLast): nothing written.
	Again bool
	// stand is where the count stands for each station (countStand): its
	// declaration's row, and each station's fence (cursorFences), read in the
	// count's transaction; FenceFor answers from it.
	stand countStand
}

// FenceFor is the fence this count carries for station's own stream: the one
// its announcement to that station carries (announceCount; see
// protocol.UOPAdjustment.AsOfNet). The line door returns it in its reply, and
// the Edge takes a fenced reply as stated, one with none at the row it asked
// at (RecordBinCount). No fence (nil, nil, "") for no station, a count made at
// Core's bins page with no stream to ask about, for a station whose cursor
// carries no running net, and for the station whose log row a count stands at
// (countStand.fenceFor).
func (r *CountResult) FenceFor(station string) (net, seq *int64, asOfStation string) {
	if station == "" {
		return nil, nil, ""
	}
	f := r.stand.fenceFor(station)
	return f.net, f.seq, f.station
}

// RecordCount writes a cycle count for the bin and returns the expected vs.
// actual counts, with an OpCycleCount bin_uop_ledger row in the same
// transaction (before the pre-count uop_remaining, after actualUOP), so the
// ledger shows each operator-versus-system divergence. The caller writes any
// discrepancy note, so its actor matches the handler's audit actor.
// PIN: TestBinService_RecordCount_WritesAuditRow
func (s *BinService) RecordCount(b *bins.Bin, actualUOP int, actor string) (*CountResult, error) {
	return s.RecordCountAt(b, actualUOP, actor, nil)
}

// RecordCountAt is RecordCount anchored at a row of a station's log (log; nil
// for a count made at Core, declared at the row Core had applied of the one
// log station claiming the node, which its announcement to that station
// names): the declaration's anchor (audit.AppendBinUOP), with the count
// written as stated and every station fenced at its cursor. The line's count
// door takes RecordCountAtLogRow.
func (s *BinService) RecordCountAt(b *bins.Bin, actualUOP int, actor string, log *LogAnchor) (*CountResult, error) {
	return s.recordCount(b, actualUOP, actor, log, false)
}

// RecordCountAtLogRow is RecordCountAt for a count from a station on the log:
// the count stands at the row it names (at). The bin is written at the count
// folded from that row (foldAtLogRowTx), a stroke above it that Core applied
// first kept once; the count stated (CountResult.Actual, and the announcement
// but behind a correction, stationlog.CountToldPast) is the person's, to the
// asking station naming the row with no stream fence, to any other with its
// cursor's. A nil at is a count made at Core; an at where Core does not count
// the station from its log (countsAtLogRowTx) is RecordCountAt's. One pressed
// before a person counted the bin at Core is refused (standsLast).
// PIN: TestRecordCount_AtItsLogRowStrokesAfterTheRowCountOnce
// PIN: TestRecordCount_AtItsLogRowOnlyWhereItsStationCountsFromItsLog
func (s *BinService) RecordCountAtLogRow(b *bins.Bin, actualUOP int, actor string, at *LogAnchor) (*CountResult, error) {
	return s.recordCount(b, actualUOP, actor, at, at != nil)
}

// DeclarePersonsCountTx declares a person's count the page apply read from a
// station's log (stationlog.PersonsCount) at its row, as RecordCountAtLogRow
// declares the line's count door's: where the station counts from its log at
// the row (countsAtLogRowTx), the cart's count set (bins.RecordCount), its
// ledger row cycle_count by the person declared at the row, then the cart
// written folded from the row (foldAtLogRowTx). No generation bump and no
// announcement: the station that wrote the row holds the count. It answers
// the count written and whether it declared.
// PIN: TestPersonsCount_ARowOfTheLogIsDeclaredAtItsRowOnce
func DeclarePersonsCountTx(tx *sql.Tx, c stationlog.PersonsCount) (int, bool, error) {
	at := &LogAnchor{Station: c.Station, Era: c.Era, ID: c.ID}
	if ok, err := countsAtLogRowTx(tx, c.Cart, at, stationlog.KindCount); err != nil || !ok {
		return 0, false, err
	}
	if _, _, _, err := bins.RecordCount(tx, c.Cart, c.Count, c.By); err != nil {
		return 0, false, fmt.Errorf("record bin %d's count at %s's row %d/%d: %w", c.Cart, c.Station, c.Era, c.ID, err)
	}
	uopCtx, err := resolveBinUOPContext(tx, c.Cart, nil)
	if err != nil {
		return 0, false, err
	}
	uopCtx.Log = at
	before := c.Before
	if err := audit.AppendBinUOP(tx, c.Cart, &before, c.Count, audit.OpCycleCount,
		"service/bin_service.go:DeclarePersonsCountTx", nil, c.Payload, c.By, uopCtx); err != nil {
		return 0, false, fmt.Errorf("audit bin %d's count at %s's row %d/%d: %w", c.Cart, c.Station, c.Era, c.ID, err)
	}
	n, err := foldAtLogRowTx(tx, c.Cart, c.Count, false)
	return n, err == nil, err
}

// RecordCatchUpAbsorbedTx records what a catch-up's split took as used from
// the bin at its seat when the stop began (stationlog.Absorption), in the page
// apply's transaction: an audit.OpCatchUpAbsorbed observation row on that bin
// at its count, which it does not change, naming the station that reported it
// and where the parts went. A bin Core does not hold is recorded nowhere.
// CoreDataService.HandleLogPage hands it to the apply as Page.Absorbed.
// PIN: TestApiAuditDiscrepancies_ThePartsASplitTookAsUsedAreNotMissing
func RecordCatchUpAbsorbedTx(tx *sql.Tx, a stationlog.Absorption) error {
	var (
		count int
		part  string
	)
	err := tx.QueryRow(`SELECT uop_remaining, COALESCE(payload_code, '') FROM bins WHERE id = $1`, a.Bin).Scan(&count,
		&part)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("read bin %d for what a catch-up took from it: %w", a.Bin, err)
	}
	meta, err := json.Marshal(map[string]any{"station": a.Station, "era": a.Era, "row": a.ID, "node": a.Node,
		"release_row": a.Release, "parts": a.Parts, "charged_to": a.ChargedTo, "rest": a.Rest})
	if err != nil {
		return err
	}
	return audit.AppendBinUOPOverride(tx, a.Bin, count, count, audit.OpCatchUpAbsorbed,
		"service/bin_service.go:RecordCatchUpAbsorbedTx", nil, part, "", a.Station, meta)
}

// CountAnchor is where station's count req stands: the row of its log it names,
// with when it was pressed and whether it was asked before; nil, a count made at
// Core, for one that names none.
func CountAnchor(station string, req protocol.BinCountRequest) *LogAnchor {
	if req.LogEra == 0 && req.LogID == 0 {
		return nil
	}
	at := &LogAnchor{Station: station, Era: req.LogEra, ID: req.LogID, Again: req.Again}
	if req.PressedAt != nil {
		at.Pressed = *req.PressedAt
	}
	return at
}

// PressAnchor is the row station made a press at, which the count the press
// declares at Core stands at or after (audit.LogAnchor.Floor); nil for an older
// station's, which names none.
func PressAnchor(station string, row protocol.PressRow) *LogAnchor {
	if row == (protocol.PressRow{}) {
		return nil
	}
	return &LogAnchor{Station: station, Era: row.LogEra, ID: row.LogID, Floor: true}
}

// CountedSinceError refuses a station's count that is not the last: a person
// counted the bin at Core after it was pressed.
type CountedSinceError struct {
	Label string
	// Count and At are the count made at Core, on Core's clock.
	Count int
	At    time.Time
}

func (e *CountedSinceError) Error() string {
	return fmt.Sprintf("bin %s was counted at %d at Core after that count was made", e.Label, e.Count)
}

// standsLast is the one rule for whether a station's count of b, n as of at and
// pressed at at.Pressed on the station's clock, is the last: a
// *CountedSinceError where a person counted the bin at Core after the press
// while it stood where it stands, and again for one asked before (at.Again) that
// is the bin's latest declaration already. Neither for a press that names no time, nor the
// first for a station whose clock Core has not read. Core's count is read on the
// station's clock by the offset the station measured
// (protocol.EdgeHeartbeat.ClockOffsetMS), as stationlog.placeCounts reads it.
// One statement, none for no time.
// PIN: TestScenario_LastCount_AHeartbeatTriedAcrossTheReconnect (integration/scenarios)
// PIN: TestRecordCount_OnePressedBeforeACountAtCoreIsRefused
// PIN: TestScenario_CarriedCount_ThePressAfterItTakesItsNumber (integration/scenarios)
func standsLast(q interface {
	QueryRow(query string, args ...any) *sql.Row
}, b *bins.Bin, n int, at *LogAnchor) (again bool, err error) {
	if at == nil || at.Pressed.IsZero() {
		return false, nil
	}
	since := CountedSinceError{Label: b.Label}
	err = q.QueryRow(`SELECT d.edge, d.count, d.declared_at FROM bin_declarations d JOIN edge_registry e ON e.station_uid = $2
		 WHERE d.bin_id = $1 AND d.op = $3
		   AND (NOT d.edge AND d.declared_at + e.clock_offset_ms * interval '1 millisecond' > $4
		    OR $5 AND d.edge AND (d.station_uid, d.era, d.anchor, d.count) = ($2, $6, $7, $8)
		       AND d.id = (SELECT max(id) FROM bin_declarations WHERE bin_id = $1))
		   AND d.stamp = COALESCE((SELECT max(seq) FROM bin_placements WHERE bin_id = $1), 0)
		 ORDER BY d.id DESC LIMIT 1`, b.ID, at.Station, audit.OpCycleCount, at.Pressed, at.Again, at.Era, at.ID, n).Scan(&again,
		&since.Count, &since.At)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("read whether bin %d was counted since: %w", b.ID, err)
	case again:
		return true, nil
	}
	return false, &since
}

// countable is the capacity a count of b is held against, or why b takes no
// count of actualUOP.
func (s *BinService) countable(b *bins.Bin, actualUOP int) (capacity int, err error) {
	if b.PayloadCode == "" {
		return 0, fmt.Errorf("cannot validate UOP capacity — bin %d has no payload", b.ID)
	}
	pl, err := s.db.GetPayloadByCode(b.PayloadCode)
	if err != nil {
		return 0, fmt.Errorf("lookup payload %q: %w", b.PayloadCode, err)
	}
	if pl.UOPCapacity <= 0 {
		return 0, fmt.Errorf("cannot validate UOP capacity — payload %q has no UOP capacity set", b.PayloadCode)
	}
	// Only a negative count is refused. A count above the payload's capacity
	// records (a bin can be overpacked, and a block would stop the operator
	// telling the truth) and is flagged in the response and the ledger, so a
	// persistently high count shows a mis-set capacity.
	if actualUOP < 0 {
		return 0, fmt.Errorf("actual UOP must be 0 or more")
	}
	return pl.UOPCapacity, nil
}

// recordCount is the count doors' shared body, countTx in a transaction of its
// own.
func (s *BinService) recordCount(b *bins.Bin, actualUOP int, actor string, log *LogAnchor, atRow bool) (*CountResult, error) {
	capacity, err := s.countable(b, actualUOP)
	if err != nil {
		return nil, err
	}
	tx, err := beginDeclaring(s.db, b.ID)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result, err := s.countTx(tx, b, capacity, actualUOP, actor, log, atRow)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit cycle count bin %d: %w", b.ID, err)
	}
	s.manifest.notifyBinChanged(b.ID)
	return result, nil
}

// countTx writes a person's count of b, whose part's capacity is capacity
// (countable), in tx, where it is the last (standsLast); atRow is
// RecordCountAtLogRow's count, standing at the row log names.
func (s *BinService) countTx(tx *sql.Tx, b *bins.Bin, capacity, actualUOP int, actor string, log *LogAnchor, atRow bool) (*CountResult, error) {
	expected := b.UOPRemaining
	overCapacity := actualUOP > capacity
	again, err := standsLast(tx, b, actualUOP, log)
	if err != nil {
		return nil, err
	}
	if again {
		return &CountResult{Expected: expected, Actual: actualUOP, Epoch: b.DeltaEpoch, Again: true, stand: countStand{row: log}}, nil
	}
	if atRow {
		// Where Core does not count the station from its log at the row, the
		// count is RecordCountAt's, anchored there.
		if atRow, err = countsAtLogRowTx(tx, b.ID, log, ""); err != nil {
			return nil, err
		}
	}

	epoch, nodeName, addr, err := bins.RecordCount(tx, b.ID, actualUOP, actor)
	if err != nil {
		return nil, fmt.Errorf("record count bin %d: %w", b.ID, err)
	}
	fences, err := cursorFences(tx, b.ID, epoch)
	if err != nil {
		return nil, fmt.Errorf("record count bin %d: %w", b.ID, err)
	}
	expectedCopy := expected
	uopCtx, err := resolveBinUOPContext(tx, b.ID, nil)
	if err != nil {
		return nil, fmt.Errorf("resolve audit context bin %d: %w", b.ID, err)
	}
	uopCtx.Log = log
	declared, err := audit.AppendBinUOPDeclared(tx, b.ID, &expectedCopy, actualUOP,
		audit.OpCycleCount, "service/bin_service.go:RecordCount",
		nil, b.PayloadCode, actor, uopCtx)
	if err != nil {
		return nil, fmt.Errorf("audit cycle count bin %d: %w", b.ID, err)
	}
	// The count stands at its declaration's row: a count made at Core at the
	// row it had applied of the one log station claiming the node, the line's
	// at its row. One the line asked at a row where Core does not count the
	// station from its log is written as stated and stands at no row.
	stand := countStand{fence: fences}
	if log == nil || atRow {
		stand.row = declared
	}
	if overCapacity {
		meta, _ := json.Marshal(map[string]int{"count": actualUOP, "capacity": capacity})
		if err := audit.AppendBinUOPOverride(tx, b.ID, capacity, actualUOP,
			audit.OpCycleCountOverCapacity, "service/bin_service.go:RecordCount",
			nil, b.PayloadCode, actor, "", meta); err != nil {
			return nil, fmt.Errorf("audit over-capacity count bin %d: %w", b.ID, err)
		}
	}
	told := actualUOP
	if atRow {
		held, err := foldAtLogRowTx(tx, b.ID, actualUOP, false)
		if err != nil {
			return nil, err
		}
		// Rows of the station's that came first, with a count of the bin as of
		// one after this count's row, leave the seat no use for this one at its
		// row: it is told what the bin holds as of the last row Core has.
		era, id, past, err := stationlog.CountToldPast(tx, declared.Station, nodeName, b.ID, declared.Era, declared.ID)
		if err != nil {
			return nil, err
		}
		if past {
			told, stand.row = held, &LogAnchor{Station: declared.Station, Era: era, ID: id}
		}
	}
	if err := s.announceCount(tx, b.ID, nodeName, addr, told, epoch, actor, stand); err != nil {
		return nil, err
	}
	// A count declared at a partial home makes the carrier held from now (or
	// keeps its place, if it already was): the person's declaration at the
	// station is one of the two moments a partial enters its home.
	if err := store.StampHeldSinceDeclaredTx(tx, b.ID); err != nil {
		return nil, fmt.Errorf("held-since bin %d: %w", b.ID, err)
	}
	result := &CountResult{
		Expected:    expected,
		Actual:      actualUOP,
		Discrepancy: expected != actualUOP,
		Epoch:       epoch,
		stand:       stand,
	}
	if overCapacity {
		result.Warning = fmt.Sprintf(
			"recorded count %d is above the payload's UOP capacity of %d — the count was accepted; check the payload's capacity setting",
			actualUOP, capacity)
	}
	return result, nil
}

// countFenceValue is where in one station's stream Core was when it stated a
// count (protocol.UOPAdjustment.AsOfNet). The zero value is "no fence": the
// station takes the number as is.
type countFenceValue struct {
	net, seq *int64
	station  string
}

// countFences is the fence of each station a count is stated to, by station:
// cursorFences for a count written into a running generation,
// newGenerationFence for a reset. Read through countStand.fenceFor.
type countFences func(station string) countFenceValue

// countStand is where a count Core states stands for each station it is
// stated to (announceLifecycle, CountResult.FenceFor): row, the row of a
// station's log the count was declared at (audit.AppendBinUOPDeclared), nil
// for none, or a later one Core tells it as of (countTx); and fence, each
// station's stream fence.
type countStand struct {
	row   *LogAnchor
	fence countFences
}

// at is the row of station's log the count stands at, nil for none: row, for
// the station whose log it is, where the wire can name it. A count declared before the station's first page stands at era 0, row 0
// (audit's appendDeclaration), which names no row: UOPAdjustment's log_era and
// log_id are omitempty and the Edge applies at a row only when one is set
// (HandleUOPAdjustment), so that copy keeps the station's fence (fenceFor).
// PIN: TestAnnouncement_EveryCountMadeAtCoreNamesItsDeclarationsRow
func (c countStand) at(station string) *LogAnchor {
	if c.row == nil || c.row.Station != station || c.row.Era == 0 {
		return nil
	}
	return c.row
}

// fenceFor is the stream fence station's copy carries: none where the copy
// names its row (at), since the station applies it there (the Edge's
// countAtRow; CS41 took the count fence away at log stations), else the
// station's fence. A copy naming no row keeps it: an Edge below the floor
// rebases on it (its fencedCount), and a current Edge reads it as a current
// Core's word (RecordBinCount, the lifecycle guard in HandleUOPAdjustment).
// PIN: TestAnnouncement_EveryCountMadeAtCoreNamesItsDeclarationsRow
func (c countStand) fenceFor(station string) countFenceValue {
	if c.at(station) != nil || c.fence == nil {
		return countFenceValue{}
	}
	return c.fence(station)
}

// cursorFences reads the fences of a count written into the carrier's
// generation epoch, inside the transaction that writes it: Core's cursor for
// every station counting the carrier there (inventory.BinCursors, one
// statement). Each station is fenced at its own:
//
//   - a cursor: its applied_net and last_seq;
//   - no cursor: net 0 at seq 0, since Core has applied none of the station's
//     messages in this generation and each lands on top of the stated number;
//   - a cursor with no applied_net (an Edge built before the running net): no
//     fence, and the station takes the number as is.
//
// Nothing advances a bin cursor since the delta applier was deleted, so each
// fence names the cursor as the station's last applied delta left it.
// PIN: TestRecordCount_TwoCountingStationsEachIsFencedAtItsOwn
func cursorFences(tx *sql.Tx, binID, epoch int64) (countFences, error) {
	cursors, err := inventory.BinCursors(tx, binID, epoch)
	if err != nil {
		return nil, err
	}
	return func(station string) countFenceValue {
		cur, ok := cursors[station]
		if !ok {
			return newGenerationFence(station)
		}
		if cur.AppliedNet == nil {
			return countFenceValue{}
		}
		seq := cur.LastSeq
		return countFenceValue{net: cur.AppliedNet, seq: &seq, station: station}
	}, nil
}

// newGenerationFence is a reset's fence, for every station: net 0 at seq 0 of
// the generation the reset has just started (bumpEpoch). Core has applied
// nothing under a generation it made in the same transaction. A station that
// already holds that generation (from its own act's reply, or from an epoch
// refresh that overtook the declaration) rebases the declared count by what it
// has counted there since; one still on the ended generation takes the count
// with the generation, as before (an older Edge's fencedCount declines on the
// epoch).
func newGenerationFence(station string) countFenceValue {
	net, seq := int64(0), int64(0)
	return countFenceValue{net: &net, seq: &seq, station: station}
}

// announceCount enqueues the count's UOPAdjustment in the count's transaction:
// the number n, the generation it was written into, and where it stands for
// each addressed station (stand). Both doors that count (the bins page and
// the line) come through here, so a count is announced once and its rows
// commit or roll back with it. It is addressed as bumpEpoch's announcement is
// (announceLifecycle), from the address the count's own UPDATE read
// (bins.RecordCount).
func (s *BinService) announceCount(tx *sql.Tx, binID int64, nodeName string, addr bins.LifecycleAddress, n int, epoch int64, actor string, stand countStand) error {
	if nodeName == "" || s.manifest == nil {
		return nil
	}
	if !s.manifest.announce.Wired() {
		log.Printf("bin_service: count on bin %d at node %s with no announce topic wired — "+
			"the stations modelling the node keep their old count", binID, nodeName)
		return nil
	}
	if err := announceLifecycle(s.manifest.announce, tx, addr, "count", &protocol.UOPAdjustment{
		BinID:        binID,
		CoreNodeName: nodeName,
		NewRemaining: n,
		Epoch:        epoch,
		Actor:        actor,
	}, stand); err != nil {
		return fmt.Errorf("announce count for bin %d: %w", binID, err)
	}
	return nil
}

// --- Notes ----------------------------------------------------------------

// AddNote validates message presence and attaches a note to the bin.
// noteType defaults to "general" when empty.
func (s *BinService) AddNote(binID int64, noteType, message, actor string) error {
	if message == "" {
		return fmt.Errorf("message is required")
	}
	if noteType == "" {
		noteType = "general"
	}
	return s.db.AddBinNote(binID, noteType, message, actor)
}

// --- Update ---------------------------------------------------------------

// Update applies partial field updates to a bin. Nil pointers mean "leave
// this field alone". Fields supported: Label, Description, BinTypeID and the
// count of totes on the cart, and only those reach the database: node_id and
// status are not written from b, which the caller read at some earlier moment
// (bins.Update). A re-type blanks the count of totes. b is updated in place to
// match what was written.
// PIN: TestBinService_Update_WritesOnlyWhatItEdits
func (s *BinService) Update(b *bins.Bin, label, description *string, binTypeID *int64, totes *bins.TotesEdit) error {
	if err := s.db.UpdateBin(b.ID, label, description, binTypeID, totes); err != nil {
		return err
	}
	switch {
	case binTypeID != nil && *binTypeID != b.BinTypeID:
		b.TotesOnCart = nil
	case totes != nil:
		b.TotesOnCart = totes.To
	}
	if label != nil {
		b.Label = *label
	}
	if description != nil {
		b.Description = *description
	}
	if binTypeID != nil {
		b.BinTypeID = *binTypeID
	}
	return nil
}

// --- Queries --------------------------------------------------------------

// GetBin loads a bin by ID.
func (s *BinService) GetBin(id int64) (*bins.Bin, error) {
	return s.db.GetBin(id)
}

// CartsOfOrder is the carts an order carries (its rows), read fresh, in the
// order its rows lift them.
func (s *BinService) CartsOfOrder(orderID int64) ([]*bins.Bin, error) {
	return s.db.CartsOfOrder(orderID)
}

// ListBins returns every bin in the store.
func (s *BinService) ListBins() ([]*bins.Bin, error) {
	return s.db.ListBins()
}

// Delete removes a bin row outright, for admin recovery where the caller has
// made sure no foreign key points at it. The bins page retires instead
// (Retire).
func (s *BinService) Delete(id int64) error {
	return s.db.DeleteBin(id)
}

// Retire marks the bin retired and vacates its node (bins.Retire, one UPDATE:
// status 'retired', node_id NULL), for a carrier out of service that has
// history a DELETE would trip over. The bin leaves operational queries
// (CountByAllNodes reads node_id IS NOT NULL; ListByClaim excludes retired;
// the finders take available bins only) and its history rows stay. The seat it
// left is told in the retire's transaction (leftHook), as a person's act. It
// refuses a bin a live order still holds (guardNoOrphanedOrder). It returns
// the node the bin stood at when a station claims it, "" otherwise
// (bins.Retire): a carrier Core now reads gone that still stands in a
// station's way.
// PIN: TestRetire_AtASeatTellsTheNodeItLeft
func (s *BinService) Retire(id int64) (string, error) {
	if err := s.guardNoOrphanedOrder(id, "retire"); err != nil {
		return "", err
	}
	return s.db.RetireBin(id, s.leftHook(protocol.AuditActorUI))
}

// guardNoOrphanedOrder refuses a manual retire or Move of a bin a live order
// still has a row for (every cart it carries, a swap's second cart on the
// robot included), not just one bins.claimed_by names: ApplyArrival clears
// the claim on landing. It refuses rather than cancels: a cancel would free
// the slot budget while stale bins rows still read the slot occupied, trading
// a stall for a collision. The sentence names the order, its status and its
// route, and does not tell the person to cancel: a stuck order is stuck
// because something on the floor is.
// PIN: TestBinService_Retire_RefusesWhenBinBoundToLiveOrder
// PIN: TestBinService_Move_RefusesWhenBinBoundToLiveOrder
func (s *BinService) guardNoOrphanedOrder(binID int64, action string) error {
	active, err := s.db.ActiveOrdersByBin(binID)
	if err != nil {
		return fmt.Errorf("check bin %d for active orders: %w", binID, err)
	}
	if len(active) == 0 {
		return nil
	}
	o := active[0]
	return fmt.Errorf("cannot %s: bin is committed to order %d (%s, %s); that order still counts on this bin, "+
		"so look at it first — a %s now would leave it pointing at a bin that is not there",
		action, o.ID, o.Status, orderRoute(o), action)
}

// orderRoute is an order's plan as the nodes it visits, in order, for a
// sentence a person reads: "SMN_001 → ALN_011". A step that names no node is
// left out, and an order whose plan names none says so.
func orderRoute(o *domain.Order) string {
	var stops []string
	for _, st := range domain.OrderPlan(o) {
		if st.Node != "" && (len(stops) == 0 || stops[len(stops)-1] != st.Node) {
			stops = append(stops, st.Node)
		}
	}
	if len(stops) == 0 {
		return "no route recorded"
	}
	return strings.Join(stops, " → ")
}

// HasNotes returns a map indicating which of the supplied bin IDs have
// any notes attached.
func (s *BinService) HasNotes(binIDs []int64) (map[int64]bool, error) {
	return s.db.BinHasNotes(binIDs)
}

// --- Bin types ------------------------------------------------------------

// CreateBinType inserts a new bin type row.
func (s *BinService) CreateBinType(bt *bins.BinType) error {
	return s.typesWritten(s.db.CreateBinType(bt))
}

// GetBinType loads a bin type by ID.
func (s *BinService) GetBinType(id int64) (*bins.BinType, error) {
	return s.db.GetBinType(id)
}

// ErrBareTypeInPayloadRule refuses a bare marker in a payload rule. A marker
// holds no container, so a part cannot be declared to travel in it, and the
// rule catalog is also what the Edge's PUSH AS picker offers — a marker there
// would let stage 2 "correct" a cart back to bare.
var ErrBareTypeInPayloadRule = errors.New("a bare bin type cannot be in a payload's carrier rules: it holds no container, so no part travels in it")

// UpdateBinType persists changes to a bin type row. Bare is not writable
// here: it is derived from bare_of, which only the stage-1 CLEAR writes
// (bins.EnsureBareMarkerTx).
func (s *BinService) UpdateBinType(bt *bins.BinType) error {
	return s.typesWritten(s.db.UpdateBinType(bt))
}

// SetBinTypeFamilyByCode moves a type and its bare marker to the family of this code, making the
// family when it is new. Blank leaves the type where it stands: a new type stands in a family of
// one, and a form that does not carry the field changes nothing.
func (s *BinService) SetBinTypeFamilyByCode(typeID int64, code string) error {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil
	}
	family, err := s.db.EnsureCarrierFamily(code)
	if err != nil {
		return err
	}
	return s.typesWritten(s.db.SetBinTypeFamily(typeID, family))
}

// typesWritten goes through the plant-wide door after a bin type or family
// write that succeeded, and returns err untouched.
func (s *BinService) typesWritten(err error) error {
	if err == nil {
		s.FeedsChangedPlantWide()
	}
	return err
}

// ListCarrierFamilies is every family and its members, for the Bin Types page's picker.
func (s *BinService) ListCarrierFamilies() ([]bins.CarrierFamily, error) {
	return s.db.ListCarrierFamilies()
}

// DeleteBinType removes a bin type row.
func (s *BinService) DeleteBinType(id int64) error {
	return s.typesWritten(s.db.DeleteBinType(id))
}

// ListBinTypes returns every bin type in the store.
func (s *BinService) ListBinTypes() ([]*bins.BinType, error) {
	return s.db.ListBinTypes()
}

// RealTypeCode is the bin's cart type as an operator knows it: the carrier
// when the bin is bare, so a page shows no marker code.
func (s *BinService) RealTypeCode(binID int64) (string, error) {
	return s.db.BinRealTypeCode(binID)
}

// GetBinTypeByCode fetches a bin type by its unique code.
func (s *BinService) GetBinTypeByCode(code string) (*bins.BinType, error) {
	return s.db.GetBinTypeByCode(code)
}

// GetEffectiveBinTypesForNode returns the bin types valid at a node based on
// its bin_type_mode property. An empty result means no restriction (mode="all"
// or unconfigured) — callers should treat nil/empty as "allow everything."
func (s *BinService) GetEffectiveBinTypesForNode(nodeID int64) ([]*bins.BinType, error) {
	return s.db.GetEffectiveBinTypes(nodeID)
}

// CountBinsByAllNodes returns a map of node_id -> bin count for every
// node that has at least one bin.
func (s *BinService) CountBinsByAllNodes() (map[int64]int, error) {
	return s.db.CountBinsByAllNodes()
}

// ── Lookups ──────────────────────────────────────────────────────────

// GetByLabel resolves a bin by its human-readable label.
func (s *BinService) GetByLabel(label string) (*bins.Bin, error) {
	return s.db.GetBinByLabel(label)
}

// ── Arrivals ─────────────────────────────────────────────────────────

// ApplyArrival is the handoff arrival: in one transaction it moves a claimed
// bin to its destination, unclaims it and sets its staging state. For a
// set-down the order comes back for, ApplyIntermediateStore keeps the claim.
// It returns the ids of stale ghosts the destination recorded and that were
// evicted to _TRANSIT, for the caller to surface; an arrival onto an empty
// slot returns none. placedByOrder is the order whose placement this is; the
// burial instrument uses it, and only it, to tell a guarded placement from a
// dig leg's (applyArrival).
func (s *BinService) ApplyArrival(binID, toNodeID int64, staged bool, expiresAt *time.Time, placedByOrder int64) ([]int64, error) {
	return s.applyArrival(binID, toNodeID, staged, expiresAt, true, placedByOrder)
}

// ApplyIntermediateStore places a bin mid-plan and keeps the order's claim
// on it, otherwise as ApplyArrival. A store is not a handoff: the order stays
// responsible for the bin it sets down and picks up again, so the claim, and
// the bin reservation that lives as long as it, survive the set-down. The
// delivery path's teleport guard refuses an unclaimed bin, rightly: unclaimed
// means no order vouches for where it is.
// PIN: TestHandleStoreBlockCompleted_RecordsIntermediateStore
func (s *BinService) ApplyIntermediateStore(binID, toNodeID int64, staged bool, expiresAt *time.Time, placedByOrder int64) ([]int64, error) {
	return s.applyArrival(binID, toNodeID, staged, expiresAt, false, placedByOrder)
}

// applyArrival is the shared placement body. releaseClaim distinguishes a
// handoff (true) from a mid-plan set-down (false); ghost eviction, the move,
// the destination slot's claim and reservation release, staging state and the
// burial instrument are the same for both.
func (s *BinService) applyArrival(binID, toNodeID int64, staged bool, expiresAt *time.Time, releaseClaim bool, placedByOrder int64) ([]int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	// One placement, shared with store.ApplyMultiBinArrival and
	// recovery.RepairConfirmedOrderCompletion (helpers.PlaceBinTx, reached
	// through the *store.DB delegate since service/ cannot import store/internal).
	// releaseClaim is the one thing this body still decides.
	placed, err := s.db.PlaceBinTx(tx, store.BinPlacement{
		BinID:                  binID,
		ToNodeID:               toNodeID,
		PlacedByOrder:          placedByOrder,
		ReleaseClaim:           releaseClaim,
		ReleaseDestinationSlot: true,
		Staged:                 staged,
		ExpiresAt:              expiresAt,
	})
	if err != nil {
		return nil, err
	}
	// The landing, in this transaction, for the handoff and the set-down alike.
	if err := s.sendCartWord(tx, cartWord{placed: &placed, order: placedByOrder}); err != nil {
		return nil, err
	}
	evictedGhosts := placed.Evicted

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit arrival bin %d: %w", binID, err)
	}

	// The burial shadow instrument, after the commit and with its result
	// discarded: the placement is durable, so nothing here can refuse it
	// (burial_shadow.go).
	s.NoteBurialShadow(binID, toNodeID, placedByOrder)
	return evictedGhosts, nil
}

// ── In transit ───────────────────────────────────────────────────────

// MoveToTransit moves a bin to the synthetic `_TRANSIT` node, marking it in
// flight while keeping its `claimed_by`, so the owning order still owns it;
// the source slot is free once this commits. A bin already at `_TRANSIT`
// returns nil with no change (a pickup retry). It leaves `status` alone:
// location and readiness are separate, and ApplyArrival writes the status at
// the destination. It is the lift with no pickup notice (Lift): only the
// stations of the seat it left are told (sendPickup with no order station).
// PIN: TestMoveToTransit_PreservesClaim
// PIN: TestMoveToTransit_Idempotent
func (s *BinService) MoveToTransit(binID int64) error {
	_, err := s.Lift(binID, PickupNotice{})
	return err
}

// PickupNotice is the lifting order's part of the pickup a lift writes in its
// own transaction: Station is the order's station, told beside the stations of
// the seat the carrier left (sendPickup); "" is no order station
// (MoveToTransit). OrderID is the lifting order, for the ledger row.
type PickupNotice struct {
	Station   string
	OrderUUID string
	OrderID   int64
	Location  string
}

// Lift moves a bin to _TRANSIT. It ends no generation (bins.LiftToTransitTx):
// the cart keeps its load. One transaction:
//
//   - the lift's UPDATE (bins.LiftToTransitTx);
//   - for a lift off a seat, the ledger op `lifted`, a binding boundary
//     (audit.EpochBumpOps);
//   - the pickup message, by place and by order (sendPickup), carrying Epoch
//     (the cart's generation), PickedUpAt (the lift's time) and PlacedSeq,
//     the placement stamp the lift's UPDATE drew.
//
// A bin already at _TRANSIT (a pickup retry) moves nothing and still tells
// the order's station, with the bin's generation and no stamp.
// PIN: TestLift_EndsNoGenerationOffASeatOrStorage, TestLift_ThePickupCarriesTheLiftsOwnStamp
// PIN: TestLift_ASeatLiftWritesLiftedBumpedOrNot
func (s *BinService) Lift(binID int64, n PickupNotice) (bins.Lift, error) {
	transitNode, err := s.db.GetNodeByName(domain.TransitNodeName)
	if err != nil {
		return bins.Lift{}, fmt.Errorf("lookup transit node %q: %w", domain.TransitNodeName, err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return bins.Lift{}, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()
	l, err := s.liftTx(tx, binID, transitNode.ID, n)
	if err != nil {
		return bins.Lift{}, err
	}
	if err := tx.Commit(); err != nil {
		return bins.Lift{}, fmt.Errorf("commit lift bin %d: %w", binID, err)
	}
	return l, nil
}

// liftTx is Lift's body, on the caller's transaction.
func (s *BinService) liftTx(tx *sql.Tx, binID, transitID int64, n PickupNotice) (bins.Lift, error) {
	now := clock.Now().UTC()
	l, err := s.db.LiftBinToTransitTx(tx, binID, transitID, now)
	if err != nil {
		return bins.Lift{}, fmt.Errorf("move bin %d to transit: %w", binID, err)
	}
	switch {
	case l.Moved && !l.From.NotASeat:
		// A seat lift ends the binding.
		var orderID *int64
		if n.OrderID != 0 {
			orderID = &n.OrderID
		}
		count := l.Count
		// The notice's station is the lifting order's requester: a station's uid
		// goes in station_uid, and a Core actor's name is the actor, with no station.
		liftStation, liftActor := domain.SplitRequester(n.Station)
		if liftActor == "" {
			liftActor = "system"
		}
		if err := audit.AppendBinUOP(tx, binID, &count, count, audit.OpLifted,
			"service/bin_service.go:Lift", orderID, l.PayloadCode, liftActor,
			audit.BinUOPContext{StationUID: liftStation}); err != nil {
			return bins.Lift{}, err
		}
	case !l.Moved && n.Station != "":
		if err := tx.QueryRow(`SELECT delta_epoch FROM bins WHERE id=$1`, binID).Scan(&l.Epoch); err != nil {
			return bins.Lift{}, fmt.Errorf("read bin %d for a repeated pickup: %w", binID, err)
		}
	}
	if err := s.sendCartWord(tx, cartWord{lift: &liftWord{binID: binID, lift: l, notice: n, pickedUpAt: now}}); err != nil {
		return bins.Lift{}, err
	}
	return l, nil
}

// HandSetDown is a person setting down, with a robot they are driving, the bin
// they had lifted with it (engine's followHandMoves).
type HandSetDown struct {
	BinID int64
	// From is the node Core has the bin on, where it was lifted.
	From int64
	// To is the node it came down on, 0 when the robot named none.
	To     int64
	Staged bool
	// Holder is the live order that claims the bin, 0 for none; it keeps the
	// claim. OwnDrop: To is where that order sets this bin down last, so the
	// landing is its delivery to the station and names it. Anywhere else the
	// landing names no order, since a station reads the one it names as having
	// brought the bin (the Edge's HandleBinLanded).
	Holder  int64
	OwnDrop bool
	// EndTrips ends the trip that waits to take the bin off From, a loader's
	// window; nil anywhere else and for a bin an order claims. It runs on the
	// set-down's transaction ahead of every row lock but the stations', and its
	// error undoes the set-down.
	EndTrips func(*sql.Tx) error
	// Moved and Lost are the record's sentence for either outcome, Note the lost
	// bin's.
	Moved, Lost, Note string
}

// SetDownResult is what SetDownByHand did with the bin.
type SetDownResult int

const (
	// SetDownStale: the bin is no longer where it was lifted; nothing written.
	SetDownStale SetDownResult = iota
	// SetDownBooked: the bin is recorded where it came down.
	SetDownBooked
	// SetDownLost: off its old node, and lost (helpers.LostByHandSQL).
	SetDownLost
)

// HandMoveAction is the recovery_actions verb of a person's set-down, on the
// order that claims the bin, or on the bin when none does. It is a record: the
// order's page shows it, and nothing decides by it.
const HandMoveAction = "bin_moved_by_hand"

// SetDownByHand books a person's set-down in one transaction: the bin is lifted
// off From (liftTx), so that seat hears it left, then placed on To. It moves no
// other bin's record aside, as a robot's own arrival does: a person parks beside
// a full spot, so a To Core shows full leaves the bin lost, as no To does. A bin
// no order claims gives up a waiting order's soft hold, as at any placement.
// Its locks, in order: the stations of both nodes, the bin's trips out of a
// loader's window (EndTrips), the bin.
// PIN: TestHandMove_EachPlaceItComesDown
// PIN: TestHandMove_ASetDownMeetsAPushOrTheHand
// PIN: TestHandMove_AFullSpotIsLostWithTheNote
func (s *BinService) SetDownByHand(d HandSetDown) (SetDownResult, error) {
	fail := func(err error) (SetDownResult, error) {
		return SetDownStale, fmt.Errorf("bin %d set down by hand: %w", d.BinID, err)
	}
	transit, err := s.db.GetNodeByName(domain.TransitNodeName)
	if err != nil {
		return fail(err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback()
	// Both nodes' stations before the first bins write (placements.go).
	moves, err := store.LockMovesTx(tx, store.MoveIntent{BinID: d.BinID, To: d.To})
	if err != nil {
		return fail(err)
	}
	from := moves.From(d.BinID)
	if from.ID != d.From {
		return SetDownStale, nil
	}
	if d.EndTrips != nil {
		if err := d.EndTrips(tx); err != nil {
			return fail(err)
		}
	}
	if stands, err := moves.HoldTx(tx, d.BinID); err != nil {
		return fail(err)
	} else if !stands {
		return SetDownStale, nil
	}
	result, target, targetID, said := SetDownLost, "bin", d.BinID, d.Lost
	if d.To != 0 {
		var full bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM bins WHERE node_id=$1 AND status<>'retired')`, d.To).Scan(&full); err != nil {
			return fail(err)
		}
		if !full {
			result, said = SetDownBooked, d.Moved
		}
	}
	if _, err := s.liftTx(tx, d.BinID, transit.ID, PickupNotice{Location: from.Name}); err != nil {
		return fail(err)
	}
	if result == SetDownBooked {
		err = s.placeByHandTx(tx, moves, d)
	} else {
		_, err = tx.Exec(`UPDATE bins SET anomaly_at=last_lift_at, anomaly_note=$2 WHERE id=$1`, d.BinID, d.Note)
	}
	if err != nil {
		return fail(err)
	}
	if d.Holder != 0 {
		target, targetID = "order", d.Holder
	}
	if err := s.db.RecordRecoveryActionTx(tx, HandMoveAction, target, targetID, said, InferredActor); err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return result, nil
}

// placeByHandTx is SetDownByHand's placement and its landing.
func (s *BinService) placeByHandTx(tx *sql.Tx, moves *store.Moves, d HandSetDown) error {
	placed, err := s.db.PlaceBinTx(tx, store.BinPlacement{
		BinID:                  d.BinID,
		ToNodeID:               d.To,
		PlacedByOrder:          d.Holder,
		ReleaseClaim:           d.Holder == 0,
		ReleaseDestinationSlot: d.Holder != 0,
		Staged:                 d.Staged,
		Source:                 store.PlacedByObserved,
		Moves:                  moves,
	})
	if err != nil {
		return err
	}
	word := cartWord{placed: &placed}
	if d.OwnDrop {
		word.order = d.Holder
	}
	return s.sendCartWord(tx, word)
}

// MarkAnomaly stamps `bins.anomaly_at = NOW()` for the given bin. Repeated
// calls move the stamp, which says "still unresolved". Prefer
// MarkAnomalyWithPosition: an anomaly with no position is a lost bin someone
// has to go and find. TerminalizeOrderWithReason stamps anomaly_at in its own
// SQL for a still-claimed _TRANSIT bin and does not call this.
func (s *BinService) MarkAnomaly(binID int64) error {
	if err := s.db.MarkBinAnomaly(binID); err != nil {
		return fmt.Errorf("mark bin %d anomaly: %w", binID, err)
	}
	return nil
}

// MarkAnomalyWithPosition stamps the anomaly and records where the robot
// carrying the bin last was, so the operator gets a map pin instead of a search.
//
// This is the stranded-transit inference's branch C. The note is free text for a
// human — coordinates, station names, what the deck reported — and nothing
// queries it.
func (s *BinService) MarkAnomalyWithPosition(binID int64, note string) error {
	if err := s.db.MarkBinAnomalyWithNote(binID, note); err != nil {
		return fmt.Errorf("mark bin %d anomaly: %w", binID, err)
	}
	return nil
}

// ListAnomalies returns bins parked at _TRANSIT with no live order
// claim — the binary anomaly signal. Wraps store/bins.ListAnomalousTransitBins.
func (s *BinService) ListAnomalies() ([]*bins.Bin, error) {
	return s.db.ListAnomalousTransitBins()
}

// ClearAnomaly clears `anomaly_at`. Called by the operator recovery
// action after a bin has been physically located and reassigned to a
// real node.
func (s *BinService) ClearAnomaly(binID int64) error {
	if err := s.db.ClearBinAnomaly(binID); err != nil {
		return fmt.Errorf("clear bin %d anomaly: %w", binID, err)
	}
	return nil
}

// InferredActor is the actor the stranded-bin inference records on a placement
// it made without a human walking out to confirm it (PlaceObserved), so the
// audit row reads as what it is.
const InferredActor = "system:inferred"

// PlaceObserved records a bin where a robot was seen setting it down: the jack
// watch's placement. It is an arrival, the same fact a finished drop block is,
// so it runs every delivery's placement (PlaceBinTx) and evicts a stale record
// at that node rather than refusing it, returning the evicted ids. The
// destination slot's own claim and reservation belong to whatever order is
// driving there and are left alone. The bin's anomaly flag and note are
// cleared in the same transaction, and the recovery_actions row names
// InferredActor with evidence, what the watch saw.
func (s *BinService) PlaceObserved(binID, toNodeID int64, staged bool, placedByOrder int64, evidence string) ([]int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()
	placed, err := s.db.PlaceBinTx(tx, store.BinPlacement{
		BinID:         binID,
		ToNodeID:      toNodeID,
		PlacedByOrder: placedByOrder,
		ReleaseClaim:  true,
		Staged:        staged,
		Source:        store.PlacedByObserved,
	})
	if err != nil {
		return nil, err
	}
	evicted := placed.Evicted
	if _, err := tx.Exec(`UPDATE bins SET anomaly_at=NULL, anomaly_note='' WHERE id=$1`, binID); err != nil {
		return nil, fmt.Errorf("clear anomaly on bin %d: %w", binID, err)
	}
	// An arrival Core inferred is an arrival: the seat hears of it like any
	// other drop.
	if err := s.sendCartWord(tx, cartWord{placed: &placed, order: placedByOrder}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit observed placement of bin %d: %w", binID, err)
	}
	if err := s.db.RecordRecoveryAction("transit_anomaly_recover", "bin", binID, evidence, InferredActor); err != nil {
		return evicted, fmt.Errorf("record recovery action: %w", err)
	}
	return evicted, nil
}

// TakeOffDeck moves a bin recorded on a robot's carrier node back to _TRANSIT,
// reporting whether it was on one: the deck has been read empty, so the bin is
// not on it. A bin on any other node is untouched.
func (s *BinService) TakeOffDeck(binID int64) (bool, error) {
	transitNode, err := s.db.GetNodeByName(domain.TransitNodeName)
	if err != nil {
		return false, fmt.Errorf("lookup transit node %q: %w", domain.TransitNodeName, err)
	}
	moved, err := s.db.TakeBinOffDeck(binID, transitNode.ID)
	if err != nil {
		return false, fmt.Errorf("take bin %d off its deck: %w", binID, err)
	}
	return moved, nil
}

// RecoverTransitAnomaly is the operator's "I found this bin and put it at node
// X": it moves the bin out of _TRANSIT to that node and clears the anomaly.
// The destination must be physical and free (refuseOccupied), since a person
// must not overwrite a record without seeing it. actor names the operator on
// the recovery_actions row, written after the move: if it fails, the move
// stands and the error is returned.
func (s *BinService) RecoverTransitAnomaly(binID, toNodeID int64, actor string) error {
	if actor == "" {
		return fmt.Errorf("actor is required for recovery")
	}
	// The source is guarded too: a bin on a carrier node rides a robot's deck,
	// and the jack watch records its set-down (PlaceObserved). The anomaly list
	// does not offer one (ListAnomalousTransitBins); a request here is stale.
	// PIN: TestRecoverTransitAnomaly_RefusesABinOnACarrierNode
	src, err := s.db.GetBin(binID)
	if err == nil && src != nil && strings.HasPrefix(src.NodeName, bins.CarrierNodePrefix) {
		return fmt.Errorf("bin %d is on %s — it is riding a robot, not lost; "+
			"it is placed automatically when the deck reports empty", binID, src.NodeName)
	}
	dest, err := s.db.GetNode(toNodeID)
	if err != nil {
		return fmt.Errorf("destination node %d not found: %w", toNodeID, err)
	}
	if dest.Name == "_TRANSIT" {
		return fmt.Errorf("recovery destination cannot be _TRANSIT")
	}
	if dest.IsSynthetic {
		return fmt.Errorf("recovery destination must be a physical node, got synthetic %q", dest.Name)
	}
	if err := s.refuseOccupied(dest, src); err != nil {
		return err
	}

	// The person who found the carrier placed it; the seat hears of it in the
	// move's transaction.
	onPlaced := func(tx *sql.Tx, p store.Placed) error {
		return s.sendCartWord(tx, cartWord{placed: &p})
	}
	if err := s.db.RecoverBinToNode(binID, toNodeID, onPlaced); err != nil {
		return fmt.Errorf("move bin to recovery node: %w", err)
	}
	if err := s.db.RecordRecoveryAction(
		"transit_anomaly_recover", "bin", binID, "recovered to node "+dest.Name, actor); err != nil {
		return fmt.Errorf("record recovery action: %w", err)
	}
	return nil
}

// IsHeldPartial reports whether a bin is held: an unfinished carrier standing in
// a partial home of its own part, waiting to be called back. The clear refuses
// one unless the person says unload.
func (s *BinService) IsHeldPartial(binID int64) (bool, error) {
	return s.db.IsHeldPartial(binID)
}

// HeldPartialInfo is a held carrier's board line (store.DB.HeldPartialInfo).
func (s *BinService) HeldPartialInfo(binID int64) (time.Time, string, bool, error) {
	return s.db.HeldPartialInfo(binID)
}

// ListHeldPartials is every held partial of a part, oldest held first.
func (s *BinService) ListHeldPartials(payloadCode string) ([]protocol.HeldPartial, error) {
	return s.db.ListHeldPartials(payloadCode)
}

// PushBin clears the bin hold: the operator sent the cart on its way. It
// returns the bin when a hold came off, nil when the bin held none; the
// caller emits its bin-update event (engine.HoldUnlockedEvent).
func (s *BinService) PushBin(binID int64) (*bins.HoldRelease, error) {
	return bins.UnlockHold(s.db.DB, binID)
}
