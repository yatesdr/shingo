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
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/plantclaims"
)

// BinService centralizes bin validation and mutation. Handlers call BinService
// for create/move/load/lock/status changes instead of touching *store.DB
// directly; audit logging and event emission stay at the handler layer (same
// boundary BinManifestService established).
//
// Stage 3 of the architecture plan introduces BinService as the pilot for
// the service layer. The scope is deliberately narrow: move the validation
// and mutation logic out of www/handlers_bins.go so www/ can be migrated
// off direct store calls in Stage 4 alongside OrderService / NodeService.
type BinService struct {
	db       *store.DB
	manifest *BinManifestService
	// burials is the burial shadow instrument's since-boot tally
	// (burial_shadow.go). It rides on BinService because ApplyArrival is the
	// order-driven arrival funnel and therefore the seam; it observes and never
	// gates.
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
// synthetic) node, the destination must be empty. Synthetic nodes (LANE,
// NGRP) hold bins via their children and are not subject to the one-bin-
// per-node rule.
func (s *BinService) Create(b *bins.Bin) error {
	if b.NodeID != nil {
		if err := s.ensurePhysicalNodeEmpty(*b.NodeID); err != nil {
			return err
		}
	}
	return s.db.CreateBin(b)
}

// CreateBatch inserts `count` bins sharing a template (bin type, node,
// status, description), all-or-nothing in a single transaction. Label
// handling (see batchLabels): with count==1 the entered label is used
// verbatim; with count>1 a trailing digit run is incremented preserving
// zero-pad width, and a label with no trailing digits falls back to the
// historical label+NNNN scheme starting at 0001. Physical nodes may only
// receive one bin; synthetic nodes may receive many.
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

	var nodeArg any
	if template.NodeID != nil {
		nodeArg = *template.NodeID
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()
	for _, lbl := range labels {
		if _, err := tx.Exec(
			`INSERT INTO bins (bin_type_id, label, description, node_id, status) VALUES ($1, $2, $3, $4, $5)`,
			template.BinTypeID, lbl, template.Description, nodeArg, template.Status,
		); err != nil {
			return fmt.Errorf("create bin %q: %w", lbl, err)
		}
	}
	return tx.Commit()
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

// ensurePhysicalNodeEmpty is refuseOccupied for a node known only by id.
func (s *BinService) ensurePhysicalNodeEmpty(nodeID int64) error {
	node, err := s.db.GetNode(nodeID)
	if err != nil {
		return fmt.Errorf("node %d not found", nodeID)
	}
	return s.refuseOccupied(node)
}

// refuseOccupied guards the one-bin-per-physical-node invariant at the doors
// a person uses to put a bin somewhere: create, the hand move and recovery.
// The dispatch path has its own guards (fulfillment_scanner.go
// destination-occupancy check). A synthetic node (LANE, NGRP) holds its bins
// through its children and is never refused.
//
// THE SENTENCE NAMES THE NODE AND THE BIN ON IT. It said "destination node 27
// already has 1 bin(s)", and SPR (2026-11-19) could not match that to the
// floor: the cart standing at SMN_007 was CARRIER-0012, recorded there by a
// robot 30 minutes before, and nothing on the screen said so. "already has"
// stays in the wording: httpStatusForCreate reads it as a conflict.
func (s *BinService) refuseOccupied(node *nodes.Node) error {
	if node.IsSynthetic {
		return nil
	}
	held, err := s.db.ListBinsByNode(node.ID)
	if err != nil {
		return fmt.Errorf("check what is at %s: %w", node.Name, err)
	}
	if len(held) == 0 {
		return nil
	}
	labels := make([]string, len(held))
	for i, b := range held {
		labels[i] = b.Label
	}
	pronoun := "it"
	if len(held) > 1 {
		pronoun = "them"
	}
	return fmt.Errorf("%s already has %s; move or retire %s first", node.Name, strings.Join(labels, ", "), pronoun)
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

// LoadPayload validates that the payload code exists, that the payload's
// bin-type allow-list (if any) admits this bin's type, and sets the bin's
// manifest from the payload template. uopOverride nil uses the template's
// UOP capacity; non-nil is the operator's declared count — explicit zero
// included ("labeled but empty"). Item 19: routes through
// BinManifestService.SetFromTemplate so the operator load-payload action
// audits via bin_uop_ledger.
//
// Compat semantics mirror PayloadBinTypeRuleArm used by FindSourceFIFO
// / FindEmptyCompatible: payload_bin_types is treated as an allow-list when
// populated, ignored when empty.
//
// NO EPOCH RETURN, and its absence is deliberate. It returned the new
// delta_epoch "so handlers shipping the bin row back to Edge can include it on
// the wire", and no handler ever did: one production caller and five tests,
// every one of them discarding it. The doc described a reader that was never
// written, which is worse than no doc — it invites the next person to keep a
// value for a purpose nothing has.
//
// What the station needs is not a number in a response it never reads. It is
// the announcement the epoch bump enqueues inside this load's transaction,
// carrying the epoch, the count and the node together (service.bumpEpoch).
//
// THIS IS NOT A GUARD AGAINST THE BUG IT FOLLOWS. A second, after-commit
// announcement was once built at the www door using this return, and removing
// it would not have stopped that: domain.Bin carries DeltaEpoch, and the handler
// had a freshly read bin in hand. What stops it is the declarer and the count
// pinned by TestExecuteBinAction_LoadPayload_AnnouncesOnceAsAPerson. This is
// only the dead value going.
func (s *BinService) LoadPayload(binID int64, payloadCode string, uopOverride *int, by protocol.Declarer) error {
	if payloadCode == "" {
		return fmt.Errorf("payload_code is required")
	}
	// Both lookups stay as VALIDATION, their values now unused: they are what
	// turn an unknown code or bin into this door's own plain sentence rather
	// than a template-resolution error from two layers down.
	if _, err := s.db.GetPayloadByCode(payloadCode); err != nil {
		return fmt.Errorf("payload template %q not found", payloadCode)
	}
	if _, err := s.db.GetBin(binID); err != nil {
		return fmt.Errorf("bin not found")
	}
	// THE CARRIER CHECK USED TO BE SPELLED OUT HERE and is not any more. It now
	// lives under every door that writes a payload onto a bin
	// (service.judgeBinTypeCarriesPayload, called from setForProductionTx), so
	// produce finalize is held to the same rule this door always was. Keeping a
	// copy here would be a second spelling of one question — the drift the
	// 2026-09-14 sourcing collapse ended on the read side, arriving on the
	// write side instead. The refusal message is unchanged.
	//
	// `by` is what makes the refusal survive the move: this door passes
	// DeclaredByPerson, so the shared rule refuses rather than flags. See
	// judgeBinTypeCarriesPayload for why the two answers are not the same.
	_, err := s.manifest.SetFromTemplate(binID, payloadCode, uopOverride, by)
	return err
}

// --- Movement -------------------------------------------------------------

// MoveResult describes the destination a bin was moved to so callers can
// write audit entries and emit events without re-fetching the node.
type MoveResult struct {
	DestNode *nodes.Node
}

// MoveByHand is Move for a person on the bins page, and refuses the two nodes
// that are not places: `_TRANSIT` and a robot's carrier node.
//
// A bin gets to either only by a robot lifting it, and the stranded inference
// reads a bin there as one a robot dropped. SPR bin 146 (2026-09-23) was moved
// to `_TRANSIT` by hand to free its slot, and the inference then blamed the
// robot of its last order for losing it. The engine's own carrier parking
// calls Move directly and is unaffected.
//
// THE NODE THE BIN LEFT IS TOLD IN THE MOVE'S TRANSACTION (releasedFrom), so
// the Released commits with the move or not at all, and it carries the move's
// placement stamp, which a seat the carrier has landed on again since holds a
// newer one of (the Edge refuses it there). The engine's carrier parking sends
// no Released, as before.
func (s *BinService) MoveByHand(b *bins.Bin, toNodeID int64) (*MoveResult, error) {
	if dest, err := s.db.GetNode(toNodeID); err == nil && wasUnlocated(dest.Name) {
		return nil, fmt.Errorf("%s is not a location — a bin goes there only when a robot picks it up; "+
			"to take a bin out of a slot, move it to where it physically went", dest.Name)
	}
	return s.move(b, toNodeID, s.releasedFrom(b))
}

// releasedFrom is the hand move's Released for the node b stood at when it was
// read (b is not moved in memory): an outbox row on the move's transaction,
// broadcast as it always was (the Edge whose seat still points at the carrier
// clears it; every other Edge drops it), carrying the move's placement stamp
// (protocol.UOPAdjustment.PlacedSeq). Every landing the move ends was stamped
// before it; a landing after it, the carrier brought back, is stamped after
// it, and the Edge refuses a Released for a seat bound at a newer stamp.
//
// It used to be sent from the bins page's handler after the move committed:
// a Core that stopped between the two moved the carrier and never told the
// seat, and a late copy cleared the same carrier landed there again.
//
// Cost: one outbox row, as the after-commit send wrote; the stamp comes back
// from the move's own UPDATE (helpers.ArrivalReturningSQL), +0 statements.
func (s *BinService) releasedFrom(b *bins.Bin) store.OnPlaced {
	if b.NodeName == "" {
		return nil
	}
	return func(tx *sql.Tx, p store.Placed) error {
		if s.manifest == nil || !s.manifest.announce.Wired() {
			log.Printf("bin_move: bin %d moved off %s with no announce topic wired — "+
				"the station modelling that node keeps counting it", b.ID, b.NodeName)
			return nil
		}
		if err := s.manifest.announce.SendTo(tx, protocol.SubjectUOPAdjustment, protocol.StationBroadcast, &protocol.UOPAdjustment{
			BinID:        b.ID,
			CoreNodeName: b.NodeName,
			Released:     true,
			PlacedSeq:    p.PlacedSeq,
			Actor:        protocol.AuditActorUI,
			AdjustedAt:   time.Now().UTC(),
		}); err != nil {
			return fmt.Errorf("release bin %d from %s: %w", b.ID, b.NodeName, err)
		}
		return nil
	}
}

// CarrierTypeWarning is the hand move's carrier check (owner, 2026-11-12,
// D10): a sentence when no part the node runs now (its claims under the style
// active there, U3) may travel in its type, "" when one may, when the node
// runs none or no style is active there, or when a part there names no
// carrier types. The rule is the dispatch doors' own
// (domain.BinTypeRule): the types payload_bin_types names, or any type where it
// names none. Not carrier families: all six SPR types share family 2.
//
// A WARNING, NEVER A REFUSAL. A person recording where a cart is states a
// physical fact and is believed (engine.binTypeRefusal's ruling), so this is
// asked after the move. SPR ALN_011, 2026-11-12: a 45x48 was recorded at a line
// whose part takes only 32x30x34, and nothing said so.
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
//   - destination is either synthetic or empty (refuseOccupied)
func (s *BinService) Move(b *bins.Bin, toNodeID int64) (*MoveResult, error) {
	return s.move(b, toNodeID, nil)
}

// move is Move with left, when not nil, run on the move's transaction after
// the landing: what the node the bin left is told (MoveByHand's releasedFrom).
func (s *BinService) move(b *bins.Bin, toNodeID int64, left store.OnPlaced) (*MoveResult, error) {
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
	if err := s.refuseOccupied(destNode); err != nil {
		return nil, err
	}
	// A manual Move bypasses the arrival paths (ApplyArrival / recovery) that
	// re-derive staging, so a bin staged at a lineside node would stay staged
	// after relocating to storage. Mirror the arrival behavior: clear staging
	// in the same tx when a staged bin lands on a storage slot.
	clearStaging := b.Status == domain.BinStatusStaged && IsStorageSlot(s.db, destNode)
	// A BIN COMING OFF _TRANSIT OR A DECK IS NO LONGER LOST, so the anomaly
	// goes with it. `anomaly_at` and `anomaly_note` say "nobody knows where
	// this bin is", and the note names a robot's coordinates; both are false
	// the moment an operator puts the bin at a real node. RecoverToNode clears
	// the stamp and this path never did, which is why bin 5 sat at its correct
	// home on 2026-08-24 still carrying a 2026-05-12 stamp and a park-point
	// note.
	//
	// SCOPED TO THAT SOURCE. An ordinary node-to-node move says nothing about
	// an anomaly and must not clear one — a count-refusal stamp on a bin being
	// shuffled between slots is still live.
	offTransit := wasUnlocated(b.NodeName) && !destNode.IsSynthetic
	// The landing in the move's transaction (Lane H, H.2), replacing the admin
	// move's broadcast Bound after the commit (www binMove). The engine's own
	// carrier parking also comes
	// through here, onto a robot's synthetic deck node, where nothing is sent.
	onPlaced := func(tx *sql.Tx, p store.Placed) error {
		if err := s.announceLanding(tx, p, 0); err != nil {
			return err
		}
		if left == nil {
			return nil
		}
		return left(tx, p)
	}
	if err := s.db.MoveBinByHandAnnounced(b.ID, toNodeID, clearStaging, offTransit, onPlaced); err != nil {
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
// (storage) rather than staged (lineside). It is THE rule: a robot arrival
// (engine resolveNodeStaging), a recovery reapply and a hand Move all ask it,
// so a bin ends up in the same state however it got there.
//
// Storage is a LANE or NGRP itself, a direct child of one, or a dedicated
// loader home or buffer position (bin_loader_homes). Loader positions are
// parentless, like a lineside cell, so the loader-home check must come before
// the parentless answer. Everything else stages on arrival: a lineside cell,
// and any node Core cannot positively place in storage.
//
// ONE FUNCTION, NOT TWO. Move used to carry its own copy that never learned the
// loader-home clause (added to the engine's copy 2026-06-23), and Springfield
// 2026-09-25 had two full bins hand-moved onto loader homes left staged and
// never sourced (TestMove_StagedBinOntoDedicatedLoaderHomeArrivesAvailable).
func IsStorageSlot(db *store.DB, node *nodes.Node) bool {
	if node.NodeTypeCode == protocol.NodeClassLANE || node.NodeTypeCode == protocol.NodeClassNGRP {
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
	// fences is the count's fence for each station (cursorFences), read in
	// the count's transaction; FenceFor answers from it.
	fences countFences
}

// FenceFor is the fence this count carries for station's own stream: the one
// its announcement to that station carries (announceCount; see
// protocol.UOPAdjustment.AsOfNet). The line door returns it in its reply, so
// the station that took the count rebases the reply on the same point as the
// announcement, whichever of the two it applies second (the Edge's
// RecordBinCount). No fence (nil, nil, "") for no station, a count made at
// Core's bins page with no stream to ask about, and for a station whose
// cursor carries no running net.
func (r *CountResult) FenceFor(station string) (net, seq *int64, asOfStation string) {
	if station == "" || r.fences == nil {
		return nil, nil, ""
	}
	f := r.fences(station)
	return f.net, f.seq, f.station
}

// RecordCount writes a cycle count for the bin and returns the expected vs.
// actual counts. Discrepancy notes are written by the caller so the note's
// actor matches the audit actor convention already used by handlers.
//
// Item 19 of the bin-as-truth refactor: the count + bin_uop_ledger
// insert run in one transaction with op=OpCycleCount, before/suggested
// = the pre-count uop_remaining (system's expected), after =
// actualUOP. Without this row the Item 10 audit timeline UI would be
// silent for cycle counts even though they're a primary
// operator-vs-system divergence signal SCO uses to spot drift.
func (s *BinService) RecordCount(b *bins.Bin, actualUOP int, actor string) (*CountResult, error) {
	if b.PayloadCode == "" {
		return nil, fmt.Errorf("cannot validate UOP capacity — bin %d has no payload", b.ID)
	}
	pl, err := s.db.GetPayloadByCode(b.PayloadCode)
	if err != nil {
		return nil, fmt.Errorf("lookup payload %q: %w", b.PayloadCode, err)
	}
	if pl.UOPCapacity <= 0 {
		return nil, fmt.Errorf("cannot validate UOP capacity — payload %q has no UOP capacity set", b.PayloadCode)
	}
	// Warn-and-accept over capacity: only a negative count is rejected. A count
	// above the payload's UOP capacity still records (a bin can be physically
	// overpacked, and a hard block just stops the operator from telling the truth
	// about what's in the bin) — but it is flagged in the response, on the bin
	// tab, and in the audit trail so a persistently-over count surfaces a mis-set
	// capacity config.
	if actualUOP < 0 {
		return nil, fmt.Errorf("actual UOP must be 0 or more")
	}
	overCapacity := actualUOP > pl.UOPCapacity

	expected := b.UOPRemaining

	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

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
	if err := audit.AppendBinUOP(tx, b.ID, &expectedCopy, actualUOP,
		audit.OpCycleCount, "service/bin_service.go:RecordCount",
		nil, b.PayloadCode, actor, uopCtx); err != nil {
		return nil, fmt.Errorf("audit cycle count bin %d: %w", b.ID, err)
	}
	if overCapacity {
		meta, _ := json.Marshal(map[string]int{"count": actualUOP, "capacity": pl.UOPCapacity})
		if err := audit.AppendBinUOPOverride(tx, b.ID, pl.UOPCapacity, actualUOP,
			audit.OpCycleCountOverCapacity, "service/bin_service.go:RecordCount",
			nil, b.PayloadCode, actor, "", meta); err != nil {
			return nil, fmt.Errorf("audit over-capacity count bin %d: %w", b.ID, err)
		}
	}
	if err := s.announceCount(tx, b.ID, nodeName, addr, actualUOP, epoch, actor, fences); err != nil {
		return nil, err
	}
	// A count declared at a partial home makes the carrier held from now (or
	// keeps its place, if it already was): the person's declaration at the
	// station is one of the two moments a partial enters its home.
	if err := store.StampHeldSinceDeclaredTx(tx, b.ID); err != nil {
		return nil, fmt.Errorf("held-since bin %d: %w", b.ID, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit cycle count bin %d: %w", b.ID, err)
	}
	result := &CountResult{
		Expected:    expected,
		Actual:      actualUOP,
		Discrepancy: expected != actualUOP,
		Epoch:       epoch,
		fences:      fences,
	}
	if overCapacity {
		result.Warning = fmt.Sprintf(
			"recorded count %d is above the payload's UOP capacity of %d — the count was accepted; check the payload's capacity setting",
			actualUOP, pl.UOPCapacity)
	}
	s.manifest.notifyBinChanged(b.ID)
	return result, nil
}

// countFenceValue is where in one station's stream Core was when it stated a
// count (protocol.UOPAdjustment.AsOfNet). The zero value is "no fence": the
// station takes the number as is.
type countFenceValue struct {
	net, seq *int64
	station  string
}

// countFences is the fence of each station a count is stated to, by station.
// Every count Core states carries one per addressed station (announceLifecycle,
// AnnounceLateDrawTx): cursorFences for a count written into a running
// generation, newGenerationFence for a reset.
type countFences func(station string) countFenceValue

// cursorFences reads the fences of a count written into the carrier's
// generation epoch, inside the transaction that writes it: Core's cursor for
// every station counting the carrier there (inventory.BinCursors, one
// statement; SYNTH-round2 S7, citrine-kestrel §8 S4). Each station is fenced
// at its own:
//
//   - a cursor: its applied_net and last_seq;
//   - no cursor: net 0 at seq 0. Core has applied none of the station's count
//     messages in this generation, so every window the station has counted
//     there is on the wire or still unflushed, and each lands on top of the
//     stated number at Core as the station adds it to its own;
//   - a cursor with no applied_net (an Edge built before the running net): no
//     fence, and the station takes the number as is, as it did before.
//
// It used to fence only when exactly one station had a cursor, and then named
// that station in the fence sent to every station addressed; with none or two
// it sent no fence.
//
// THE READ IS CONSISTENT WITH THE APPLIER BY LOCK ORDER. The count's UPDATE
// has already locked the bin row; the applier locks the same row (FOR UPDATE)
// before it reads or advances a cursor. So every count message committed
// before the count is in the cursors read here, and every one after it waits
// for this transaction and lands on top of the counted number. Each fence
// names exactly the windows of its station that are in Core's number.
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
// with the generation, as before (the Edge's fencedCount declines on the
// epoch).
func newGenerationFence(station string) countFenceValue {
	net, seq := int64(0), int64(0)
	return countFenceValue{net: &net, seq: &seq, station: station}
}

// announceCount enqueues the count's UOPAdjustment in the count's transaction:
// the counted number, the generation it was written into, and each addressed
// station's fence (f). Both doors that count (the bins page and the line) come
// through here, so a count is announced once, and the rows commit or roll back
// with the count.
//
// The line door used to announce nothing and the bins page announced after the
// commit; see www binRecordCount and binCount (the bin.count ask).
//
// It is addressed as bumpEpoch's announcement is (announceLifecycle): the
// landing's rule for a placement with no order, the address read by the
// count's own UPDATE (bins.RecordCount), +0 statements.
func (s *BinService) announceCount(tx *sql.Tx, binID int64, nodeName string, addr bins.LifecycleAddress, n int, epoch int64, actor string, f countFences) error {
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
		AdjustedAt:   time.Now().UTC(),
	}, f); err != nil {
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
// count of totes on the cart — and only those reach the database; node_id and
// status are never written from b, which the caller read at some earlier
// moment (see bins.Update). A re-type blanks the count of totes. b is updated
// in place to match what was written.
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

// GetBin loads a bin by ID. Absorbed from engine_db_methods.go as part
// of the www-handler service migration (PR 3a.2).
func (s *BinService) GetBin(id int64) (*bins.Bin, error) {
	return s.db.GetBin(id)
}

// CartsOfOrder is the carts an order carries (its rows), read fresh, in the
// order its rows lift them.
func (s *BinService) CartsOfOrder(orderID int64) ([]*bins.Bin, error) {
	return s.db.CartsOfOrder(orderID)
}

// ListBins returns every bin in the store. Absorbed from
// engine_db_methods.go as part of the www-handler service migration
// (PR 3a.2).
func (s *BinService) ListBins() ([]*bins.Bin, error) {
	return s.db.ListBins()
}

// Delete removes a bin row outright. Reserved for admin/DBA recovery
// paths where the caller has guaranteed no FK relationships point at
// the bin row. Operator-facing flows go through Retire instead — the
// admin UI's "Retire" button calls Retire; raw DELETE is no longer
// reachable from /bins.
func (s *BinService) Delete(id int64) error {
	return s.db.DeleteBin(id)
}

// Retire marks the bin retired and vacates its node assignment. This
// is the operator-driven replacement for the old "Delete" admin
// action, which raised FK violations on any bin with history
// (claimed_by, order rows, audit) and stranded operators trying to
// remove a physically out-of-service carrier from production.
//
// The store layer's bins.Retire is a single UPDATE — status='retired'
// AND node_id=NULL — so the bin disappears from operational queries
// (CountByAllNodes filters node_id IS NOT NULL; ListByNode and
// ListByClaim filter status != 'retired'; FindSourceFIFO,
// FindEmptyCompatible, FindEmptyCompatibleInGroup all exclude
// status='retired' or require status='available'). Audit/history
// rows pointing at bins.id remain intact for downstream reporting.
//
// Verification gating this design: see
// github.com/.../round3-item-b-verification.md — every *bin.NodeID
// deref in shingo-core/ is either nil-guarded at the site or
// reachable only through queries that already filter
// status != 'retired', so the node_id=NULL state cannot trigger a
// panic.
func (s *BinService) Retire(id int64) error {
	if err := s.guardNoOrphanedOrder(id, "retire"); err != nil {
		return err
	}
	return s.db.RetireBin(id)
}

// guardNoOrphanedOrder refuses a manual bin action that would strand a live
// order still pointing at this bin. A retire (status→retired, node→NULL) or a
// manual Move relocates/withdraws the carrier out from under any non-terminal
// order that reserved it, leaving the order referencing a bin that is gone or
// elsewhere — the SMN_029 zombie (2026-07-22): a delivered retrieve_empty kept
// its HMI delivery card AND its loader in-flight budget spent for 15+ hours
// after an operator retired + moved its carrier, blocking the replacement empty
// that would have cleared it.
//
// It refuses rather than auto-cancels: cancelling here would free the slot
// budget and let the next signal dispatch a fresh empty while stale bins rows
// still read the slot occupied — trading a stall for a collision. The refusal
// names the order, its status and its route, and does NOT tell the person to
// cancel it: a stuck order is stuck because something in the plant is, and the
// house ruling is to go and look (store/reconciliation, the never-cancel
// ruling at the active_order_stuck recommendation). Keys on the order's rows (a
// live order with a row for this cart: every cart it carries, a swap's second
// cart on the robot included), not bins.claimed_by: ApplyArrival clears the
// claim on landing, which is exactly why the manual retire slipped through.
func (s *BinService) guardNoOrphanedOrder(binID int64, action string) error {
	active, err := s.db.ActiveOrdersByBin(binID)
	if err != nil {
		return fmt.Errorf("check bin %d for active orders: %w", binID, err)
	}
	if len(active) == 0 {
		return nil
	}
	o := active[0]
	return fmt.Errorf("cannot %s: bin is committed to order %d (%s, %s); that order still counts on this cart, "+
		"so look at it first — a %s now would leave it pointing at a cart that is not there",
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
// any notes attached. Absorbed from engine_db_methods.go as part of the
// www-handler service migration (PR 3a.2).
func (s *BinService) HasNotes(binIDs []int64) (map[int64]bool, error) {
	return s.db.BinHasNotes(binIDs)
}

// --- Bin types ------------------------------------------------------------

// CreateBinType inserts a new bin type row. Absorbed from
// engine_db_methods.go as part of the www-handler service migration
// (PR 3a.2).
func (s *BinService) CreateBinType(bt *bins.BinType) error {
	return s.typesWritten(s.db.CreateBinType(bt))
}

// GetBinType loads a bin type by ID. Absorbed from engine_db_methods.go
// as part of the www-handler service migration (PR 3a.2).
func (s *BinService) GetBinType(id int64) (*bins.BinType, error) {
	return s.db.GetBinType(id)
}

// ErrBareTypeInPayloadRule refuses a bare marker in a payload rule. A marker
// holds no container, so a part cannot be declared to travel in it, and the
// rule catalog is also what the Edge's PUSH AS picker offers — a marker there
// would let stage 2 "correct" a cart back to bare.
var ErrBareTypeInPayloadRule = errors.New("a bare bin type cannot be in a payload's carrier rules: it holds no container, so no part travels in it")

// UpdateBinType persists changes to a bin type row. Absorbed from
// engine_db_methods.go as part of the www-handler service migration
// (PR 3a.2). Bare is not writable here: it is derived from bare_of, which only
// the stage-1 CLEAR writes (bins.EnsureBareMarkerTx).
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

// DeleteBinType removes a bin type row. Absorbed from
// engine_db_methods.go as part of the www-handler service migration
// (PR 3a.2).
func (s *BinService) DeleteBinType(id int64) error {
	return s.typesWritten(s.db.DeleteBinType(id))
}

// ListBinTypes returns every bin type in the store. Absorbed from
// engine_db_methods.go as part of the www-handler service migration
// (PR 3a.2).
func (s *BinService) ListBinTypes() ([]*bins.BinType, error) {
	return s.db.ListBinTypes()
}

// RealTypeCode is the bin's cart type as an operator knows it — the carrier
// when the bin is bare. A marker code never reaches a screen.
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
// node that has at least one bin. Absorbed from engine_db_methods.go
// as part of the nodesPageDataStore dissolution (PR 3a.5.1).
func (s *BinService) CountBinsByAllNodes() (map[int64]int, error) {
	return s.db.CountBinsByAllNodes()
}

// ── PR 3a.6 additions: remaining www-reachable bin lookups ───────────────

// GetByLabel resolves a bin by its human-readable label. Absorbed
// from engine_db_methods.go as part of the Phase 3a closeout
// (PR 3a.6).
func (s *BinService) GetByLabel(label string) (*bins.Bin, error) {
	return s.db.GetBinByLabel(label)
}

// ── Phase 6.1 additions ────────────────────────────────────────────

// ApplyArrival moves a claimed bin to its destination, unclaims it,
// and updates its staging state inside a single transaction. Owns the
// transaction directly; *store.DB is just the connection holder.
//
// This is the HANDOFF arrival: the order is done with the bin and gives it
// up. For a set-down the order will come back for, use ApplyIntermediateStore
// — same placement, claim retained.
//
// Phase 6.1 introduced this method as a thin delegate; Phase 6.4a
// moved the orchestration body in from the outer store's arrival method
// in store/completion.go, since deleted.
// Returns evicted=true when the destination already recorded a different
// non-retired bin and that stale ghost was evicted to _TRANSIT (see below);
// callers surface that as an operator alert. A normal arrival onto an empty
// slot returns evicted=false and does no extra node lookup.
// placedByOrder is the order whose placement this is. The burial instrument uses
// it, and only it, to tell a guarded placement from a dig leg's — see applyArrival
// for why it cannot be inferred from the bin's claim.
func (s *BinService) ApplyArrival(binID, toNodeID int64, staged bool, expiresAt *time.Time, placedByOrder int64) ([]int64, error) {
	return s.applyArrival(binID, toNodeID, staged, expiresAt, true, placedByOrder)
}

// ApplyIntermediateStore places a bin mid-plan and KEEPS the order's claim on
// it. Identical to ApplyArrival in every other respect.
//
// A store is not a handoff. When a multi-leg plan sets its carrier down at a
// staging slot and picks it up again later, the order stays responsible for
// that bin the whole time — so the claim, and the bin reservation that lives
// exactly as long as it, must survive the set-down.
//
// Splitting the two is what closes the fe252c57 regression. That commit made
// intermediate stores actually record (they had been silently no-op'ing), and
// because the only placement primitive available unclaimed unconditionally,
// every stored bin came back unclaimed — which the delivery path's teleport
// guard then refused, stranding the bin at _TRANSIT with a carrier inside it
// while the cell it belonged to read empty. On the lane-stress rig that was 13
// stranded bins against 1 before the change.
//
// The teleport guard is right to refuse an unclaimed bin: unclaimed means no
// order vouches for where it is, and delivering it anyway is how the SMN_001
// and SMN_002 teleports happened. The bug was never the guard. It was calling
// a handoff primitive for something that is not a handoff.
func (s *BinService) ApplyIntermediateStore(binID, toNodeID int64, staged bool, expiresAt *time.Time, placedByOrder int64) ([]int64, error) {
	return s.applyArrival(binID, toNodeID, staged, expiresAt, false, placedByOrder)
}

// applyArrival is the shared placement body. releaseClaim distinguishes a
// handoff (true) from a mid-plan set-down (false); everything else — ghost
// eviction, the move, the destination slot's claim and reservation release,
// staging state, the burial instrument — is identical, and deliberately so:
// two copies of this would drift the way the arrival paths drifted before
// EvictStaleGhostBinsTx pulled their ghost handling together.
func (s *BinService) applyArrival(binID, toNodeID int64, staged bool, expiresAt *time.Time, releaseClaim bool, placedByOrder int64) ([]int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	// ONE PLACEMENT, shared with store.ApplyMultiBinArrival and
	// recovery.RepairConfirmedOrderCompletion. Everything that used to be spelled
	// out here — the ghost eviction, the node_id write, the owner-scoped unclaim,
	// the coupled bin reservation, the destination slot's claim and reservation,
	// the staging state — is helpers.PlaceBinTx now, so the three writers cannot
	// drift. Reached through the *store.DB delegate because service/ cannot import
	// store/internal.
	//
	// releaseClaim is the ONE thing this file still decides, and it is the
	// handoff-versus-set-down distinction the two exported methods above exist to
	// express. See ApplyIntermediateStore for what conflating them cost.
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
	// The landing, in this transaction, for the handoff and the set-down alike
	// (Lane H, H.2). The final drop used to be told to the Edge only by
	// order.delivered after the whole order FINISHED, and the completion
	// safety net told nobody; the set-down's Bound was broadcast after the
	// commit by its caller (wiring_block_completed).
	if err := s.announceLanding(tx, placed, placedByOrder); err != nil {
		return nil, err
	}
	evictedGhosts := placed.Evicted

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit arrival bin %d: %w", binID, err)
	}

	// The burial shadow instrument, AFTER the commit and with its result
	// discarded — the placement is already durable, so there is nothing here
	// that could refuse it. It observes; see burial_shadow.go for why arrival is
	// the seam and why this returns nothing.
	s.NoteBurialShadow(binID, toNodeID, placedByOrder)
	return evictedGhosts, nil
}

// ── Phase 1 of bin-transit-state: in-transit lifecycle ─────────────

// MoveToTransit moves a bin to the synthetic `_TRANSIT` node, marking
// it as physically in flight while preserving its `claimed_by` so the
// owning order still owns it. The source slot is freed for new
// placements as soon as this commits.
//
// Idempotent: if the bin is already at `_TRANSIT`, returns nil with no
// state change. This handles vendor pickup-event retries.
//
// Does NOT touch:
//   - `claimed_by`: the order still owns this bin until ApplyArrival
//     unclaims it at the destination (or until FailOrderAtomic /
//     CancelOrderAtomic clear it on order termination, which is exactly
//     the signal that creates the transit anomaly).
//   - `status`: location and readiness are orthogonal. A bin can be
//     `staged` at source, in transit, then `available` at destination —
//     the status transition belongs to ApplyArrival.
//
// It is the lift with no pickup notice (Lift): a streamed bin's generation
// still ends here (Lane H, D11 (i)); nobody is told.
func (s *BinService) MoveToTransit(binID int64) error {
	_, err := s.Lift(binID, PickupNotice{})
	return err
}

// PickupNotice addresses the pickup message a lift writes in its own
// transaction. Station "" sends nothing (MoveToTransit). OrderID is the
// lifting order, for the ledger row.
type PickupNotice struct {
	Station   string
	OrderUUID string
	OrderID   int64
	Location  string
}

// Lift moves a bin to _TRANSIT and, for a streamed bin, ends its generation
// (Lane H, DECISIONS D11 (i)): the bump that used to ride the release moved
// here, so every tick charged before the robot lifts the carrier is the
// carrier's (R1) and the window after it is not (R4). One transaction:
//
//   - the lift's UPDATE: node_id, delta_epoch+1 and lifted_at in one statement
//     for a streamed bin (bins.LiftToTransitTx says which bins are streamed);
//   - for a bump, the ledger op `lifted`, which is a binding boundary
//     (audit.EpochBumpOps: the row, the epoch_seq read, the boundary row);
//   - the pickup message to the lifting order's station, carrying Epoch and
//     PickedUpAt = lifted_at, the T both books judge a late window by.
//
// It used to be the UPDATE on the pool and a separate outbox row after it
// (wiring_block_completed.go). Statements per seat lift: +3 (ledger row,
// epoch_seq read, boundary row) and one transaction; a storage lift +0.
//
// No A4 broadcast for the bump, the named exception to "bump and announce are
// inseparable" (TestTheLiftIsTheOneUnannouncedBump): the pickup is the
// announcement. A bin already at _TRANSIT (a pickup retry) writes nothing
// moved, and the notice still goes, with the bin's current generation (one
// read, only on a retry), as the old code sent one for every pickup.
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
	now := clock.Now().UTC()
	l, err := s.db.LiftBinToTransitTx(tx, binID, transitNode.ID, n.Station, now)
	if err != nil {
		return bins.Lift{}, fmt.Errorf("move bin %d to transit: %w", binID, err)
	}
	pickedUpAt := now
	switch {
	case l.Bumped:
		pickedUpAt = l.LiftedAt
		var orderID *int64
		if n.OrderID != 0 {
			orderID = &n.OrderID
		}
		count := l.Count
		// The notice's station is the lifting order's requester: a station's uid
		// goes in station_uid, and a Core actor's name is the who (actor), with
		// no station, as v185 moves the lifted rows that held one.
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
		var at sql.NullTime
		if err := tx.QueryRow(`SELECT delta_epoch, lifted_at FROM bins WHERE id=$1`, binID).Scan(&l.Epoch, &at); err != nil {
			return bins.Lift{}, fmt.Errorf("read bin %d for a repeated pickup: %w", binID, err)
		}
		if at.Valid {
			pickedUpAt = at.Time.UTC()
		}
	}
	if n.Station != "" && s.manifest != nil && s.manifest.announce.Wired() {
		if err := s.manifest.announce.SendTo(tx, protocol.SubjectBinPickedUp, n.Station, &protocol.BinPickedUp{
			OrderUUID:  n.OrderUUID,
			BinID:      binID,
			Location:   n.Location,
			PickedUpAt: pickedUpAt,
			Epoch:      l.Epoch,
		}); err != nil {
			return bins.Lift{}, fmt.Errorf("pickup notice bin %d: %w", binID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return bins.Lift{}, fmt.Errorf("commit lift bin %d: %w", binID, err)
	}
	return l, nil
}

// MarkAnomaly stamps `bins.anomaly_at = NOW()` for the given bin. Idempotent —
// repeated calls update the timestamp; that's fine because the anomaly state is
// "still unresolved" rather than "happened at exactly this moment."
//
// ITS COMMENT USED TO SAY the failure-completion path called it, and no such
// call existed. The BEHAVIOUR was real — TerminalizeOrderWithReason stamps
// anomaly_at inline in SQL for a still-claimed _TRANSIT bin — so the comment
// described a real effect through a call site that was not there, which reads
// as live code and is worse than a stale note. Prefer MarkAnomalyWithPosition
// below: an anomaly with no position is the "lost bin" an operator then has to
// go and find.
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
// watch's placement. It is an ARRIVAL, not an assertion. The robot put the bin
// there, which is the same fact a finished drop block is, so it runs the same
// placement every delivery runs (PlaceBinTx) and, like every delivery, evicts a
// stale record standing at that node instead of refusing it: a robot cannot set
// a bin down onto one that is really there. The evicted ids are returned for
// the caller to surface.
//
// The destination slot's own claim and reservation are left alone: they belong
// to whatever order is driving there, not to this bin. The bin's anomaly flag
// and note are cleared in the same transaction, and the recovery_actions row
// names InferredActor with evidence, what the watch saw.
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
	})
	if err != nil {
		return nil, err
	}
	evicted := placed.Evicted
	if _, err := tx.Exec(`UPDATE bins SET anomaly_at=NULL, anomaly_note='' WHERE id=$1`, binID); err != nil {
		return nil, fmt.Errorf("clear anomaly on bin %d: %w", binID, err)
	}
	// An arrival Core inferred is an arrival: the seat hears of it like any
	// other drop (Lane H, H.2). It told nobody before.
	if err := s.announceLanding(tx, placed, placedByOrder); err != nil {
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

// RecoverTransitAnomaly is the operator's "I found this bin and put it
// at node X" action: moves the bin out of _TRANSIT to the chosen real
// node and clears the anomaly flag. Validates that the destination is
// physical (not _TRANSIT, not synthetic) and currently empty: a person
// asserting where a bin is must not overwrite a record without seeing it.
//
// actor identifies the operator for the recovery_actions audit row.
//
// Sequencing matches sibling RecoveryService recovery actions: mutate
// first, then record the recovery_actions row. If the audit write fails
// the bin move is durable but the error is returned so the operator sees
// the failure.
func (s *BinService) RecoverTransitAnomaly(binID, toNodeID int64, actor string) error {
	if actor == "" {
		return fmt.Errorf("actor is required for recovery")
	}
	// THE SOURCE IS GUARDED TOO, not just the destination. A bin on a carrier
	// node is riding a robot's deck: the honest way for it to move is for the
	// robot to set it down, and the jack watch records that (PlaceObserved).
	// "I found it, it's at X" about a bin on a robot would record it at a node
	// the floor is then sent to fetch. The listing no longer offers these
	// (ListAnomalousTransitBins), so reaching here means a stale page or a
	// hand-made request.
	if src, err := s.db.GetBin(binID); err == nil && src != nil &&
		strings.HasPrefix(src.NodeName, bins.CarrierNodePrefix) {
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
	if err := s.refuseOccupied(dest); err != nil {
		return err
	}

	// The person who found the carrier placed it; the seat hears of it in the
	// move's transaction (Lane H, H.2). It told nobody before.
	onPlaced := func(tx *sql.Tx, p store.Placed) error {
		return s.announceLanding(tx, p, 0)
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

// ApplyStage2Hold holds a just-loaded cart when the window it landed on
// belongs to a loader with HoldLoaded on: the deadline is now + the loader's
// dwell, and the empty and full finders both refuse the bin until the
// operator pushes it or the dwell expires. A window with no loader, or a
// loader with the hold off, is a no-op - the toggle is the loader's choice,
// and this door is called on every load precisely so the choice is consulted
// every time.
func (s *BinService) ApplyStage2Hold(binID, nodeID int64) error {
	home, err := loaders.GetHomeByPositionNode(s.db.DB, nodeID)
	if err != nil || home == nil {
		return err
	}
	l, err := loaders.GetLoader(s.db.DB, home.LoaderID)
	if err != nil || l == nil {
		return err
	}
	if l.ArchivedAt != nil || !l.HoldLoaded {
		return nil
	}
	return bins.HoldForPush(s.db.DB, binID, l.DwellMinutes)
}

// PushBin clears the stage-2 hold: the operator sent the cart on its way.
// The demand resolver wakes on the bin-update event the caller emits, and
// its next pass finds the cart sourceable.
func (s *BinService) PushBin(binID int64) error {
	return bins.PushBin(s.db.DB, binID)
}
