package service

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/release"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
)

// The functions in this file are the board's half of the release layer,
// built from columns on the order rows the view build already holds, with no
// read, steps decode, Core call or tag read of their own (a row stored before
// per-release facts has its steps read with the rows: storedBeforeSteps);
// NodeReleaseOffers reads those rows for one node, for a reader with no
// board. The act at the click decides; these show which decisions the node
// owes and what each release offers.

// releasePurposes is one entry per purpose present at the node, in the order a
// cell owes them (ready, tooling done, swap): a live leg standing at, or
// heading to, a station wait of that purpose. Ready when some leg is parked at
// it; a leg at a lane wait, still driving, not yet moving, or released already
// (Order.ReleaseWaits) makes the purpose present but not ready (drawn
// disabled). A row with no stored release facts (created before Edge v8) says
// nothing here, and the tile keeps its other arms.
func releasePurposes(legs []orders.Order) []domain.ReleasePurpose {
	type state struct{ present, ready bool }
	byPurpose := map[release.Purpose]*state{}
	for i := range legs {
		o := &legs[i]
		if protocol.IsTerminal(o.Status) || o.ReleaseFacts == "" {
			continue
		}
		facts, err := release.DecodeFacts(o.ReleaseFacts)
		if err != nil || len(facts.Purposes) == 0 {
			continue
		}
		intent, _ := release.DecodeIntent(o.ReleaseIntent)
		pt := release.PointOfLeg(o.Status, o.StationWait, o.WaitKind, intent, facts)
		if !pt.HasWait {
			continue
		}
		st := byPurpose[pt.Purpose]
		if st == nil {
			st = &state{}
			byPurpose[pt.Purpose] = st
		}
		st.present = true
		if pt.AtWait && !pt.CoreHeld && !o.ReleaseWaits {
			st.ready = true
		}
	}
	var out []domain.ReleasePurpose
	for _, p := range release.PurposeOrder() {
		if st := byPurpose[p]; st != nil {
			out = append(out, domain.ReleasePurpose{Purpose: string(p), Ready: st.ready})
		}
	}
	return out
}

// ReleaseOfferRows are the rows a node's release offers are decided from
// (ReleaseOffers): those the view build already holds for a tile, or those
// NodeReleaseOffers reads for one node.
type ReleaseOfferRows struct {
	NodeID   int64
	CoreNode string
	// Seat is what the node's seat says of every release at it
	// (StationService.SeatOfferFacts).
	Seat release.OfferFacts
	Legs []orders.Order // the node's live orders; another node's are skipped
	// Changeover holds the orders an active changeover's task names, under
	// either pointer, in any situation but unchanged (changeoverLegs).
	Changeover map[int64]bool
	// TaskChanges: the node's own task in that changeover changes it, so its
	// tile draws a changeover RELEASE for each ready purpose but swap.
	TaskChanges bool
	// Old is the orders a changeover is still clearing, by id, with their
	// positions (StationService.oldOrders).
	Old map[int64]string
	// Cancelling: the changeover is being cancelled and changes the node
	// (domain.Changeover.CancellingAt): nothing at it is offered RELEASE, as
	// its doors refuse (release G10).
	Cancelling bool
	// Steps holds, by order ID, the steps of each leg stored before
	// per-release facts (storedBeforeSteps).
	Steps map[int64]string
}

// ends reports whether o is being ended, so that neither it nor a press that
// takes it with others is offered: its changeover still clears it (Old), or its
// own cancel is sent and not answered, as its doors refuse both (release G10).
func (rows *ReleaseOfferRows) ends(o *orders.Order) bool { return rows.Old[o.ID] != "" || o.CancelSent }

// presses reports whether the node's legs can be released together: none at it
// is being ended (ends).
func (rows *ReleaseOfferRows) presses() bool {
	return !rows.Cancelling && !slices.ContainsFunc(rows.Legs, func(o orders.Order) bool {
		return o.ProcessNodeID != nil && *o.ProcessNodeID == rows.NodeID && !protocol.IsTerminal(o.Status) && rows.ends(&o)
	})
}

// storedBeforeSteps reads the steps of each live leg whose facts were stored
// before release.Facts.Releases, so its offer is read whole
// (release.Facts.WithReleasesFromSteps), as the door reads it. Only an order
// in flight across that upgrade has such a row; none costs no read. Steps
// that cannot be read leave the row as stored, as at the door.
func storedBeforeSteps(db *sql.DB, legs []orders.Order) map[int64]string {
	var out map[int64]string
	for i := range legs {
		o := &legs[i]
		if protocol.IsTerminal(o.Status) || o.ReleaseFacts == "" {
			continue
		}
		if f, err := release.DecodeFacts(o.ReleaseFacts); err != nil || !f.StoredBeforeReleases() {
			continue
		}
		raw, err := orders.GetStepsJSON(db, o.ID)
		if err != nil {
			continue
		}
		if out == nil {
			out = map[int64]string{}
		}
		out[o.ID] = raw
	}
	return out
}

// OfferClaimFacts are the claims a node's release offer can be decided
// against (OfferClaim, CountClaim), each nil where the node has none.
type OfferClaimFacts struct {
	// To is the to-style's claim on the node while its process changes over.
	To *processes.NodeClaim
	// Loader is the claim synthesized from the Core loader that names the
	// node (domain.Loader.SynthClaim).
	Loader *processes.NodeClaim
	// Active is the active style's claim on the node.
	Active *processes.NodeClaim
	// Position is a fanned-out press position's, derived from its changeover
	// task's parent (pressPositionClaim).
	Position *processes.NodeClaim
	// Pointer is the claim the node's runtime points at: the cart standing
	// there, kept when the style switches to one that does not claim the node
	// (pointNodesAtStyle). Read only when nothing before it answers
	// (pointerClaim).
	Pointer *processes.NodeClaim
}

// OfferClaim is the claim a node's release is decided against, its offer and
// what it resets: the to-style's during a changeover, else a Core loader's,
// else the active style's, else a fanned-out press position's, else the one
// the runtime points at. The door (Engine.loadLeg) and NodeReleaseOffers
// decide through it from OfferClaimsAt's reads, the board's tile from its
// prefetch (buildNodeTile).
// PIN: TestReleaseOffers_TheViewOffersWhatTheDoorDecides
func OfferClaim(f OfferClaimFacts) *processes.NodeClaim {
	return cmp.Or(f.To, f.Loader, f.Active, f.Position, f.Pointer)
}

// CountClaim is the claim the bin at a node is counted under: the active
// style's, else the to-style's at a node only the new style claims. A tick caps
// the bin by it and a RELEASE declares by it (store.ActiveStyleFirst), so
// RELEASE SHORT and RELEASE FULL are its pack rule's, not OfferClaim's: a
// changeover's two styles may pack a position it leaves alone by different
// rules.
// PIN: TestReleaseFull_TheButtonAndTheCountReadOneClaim
func CountClaim(f OfferClaimFacts) *processes.NodeClaim {
	return cmp.Or(f.Active, f.To)
}

// pointerClaim reads OfferClaim's last fallback into f when nothing before
// it answers: the claim runtime points at, none when it cannot be read.
func (s *StationService) pointerClaim(f *OfferClaimFacts, runtime *processes.RuntimeState) {
	if OfferClaim(*f) == nil && runtime != nil && runtime.ActiveClaimID != nil {
		f.Pointer, _ = s.db.GetStyleNodeClaim(*runtime.ActiveClaimID)
	}
}

// OfferClaimsAt reads the claims a release at one node is decided against, for
// a reader with no board. A changeover, task or process row it cannot read is
// an error; a claim it cannot read is none, as on the board. A row that is not
// there is none: no changeover, no task, and a node whose process row is gone
// (the Edge does not enforce foreign keys) has no active style, as the door's
// own load reads it (requestedClaimAtNode), so its release still decides.
// PIN: TestPinSimOperator_CoreHeldWaitIsNotReleased (its node has no process row)
func (s *StationService) OfferClaimsAt(node *processes.Node, runtime *processes.RuntimeState) (OfferClaimFacts, error) {
	var f OfferClaimFacts
	co, err := s.db.GetActiveProcessChangeover(node.ProcessID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return f, fmt.Errorf("node %d: read its process's changeover: %w", node.ID, err)
	}
	if co != nil {
		f.To, _ = s.db.GetStyleNodeClaimByNode(co.ToStyleID, node.CoreNodeName)
		if task, terr := s.db.GetChangeoverNodeTaskByNode(co.ID, node.ID); terr == nil {
			f.Position = pressPositionClaim(*task, node.CoreNodeName, func(id int64) *processes.NodeClaim {
				parent, _ := s.db.GetStyleNodeClaim(id)
				return parent
			})
		} else if !errors.Is(terr, sql.ErrNoRows) {
			return f, fmt.Errorf("node %d: read its changeover task: %w", node.ID, terr)
		}
	}
	f.Loader = s.loaderClaim(node.CoreNodeName)
	process, err := s.db.GetProcess(node.ProcessID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return f, fmt.Errorf("node %d: read its process: %w", node.ID, err)
	}
	if process != nil && process.ActiveStyleID != nil {
		f.Active, _ = s.db.GetStyleNodeClaimByNode(*process.ActiveStyleID, node.CoreNodeName)
	}
	s.pointerClaim(&f, runtime)
	return f, nil
}

// loaderClaim is the claim synthesized from the Core loader that names the
// node, nil when none does or no resolver is wired.
func (s *StationService) loaderClaim(coreNode string) *processes.NodeClaim {
	if s.loaders == nil || coreNode == "" {
		return nil
	}
	l, err := s.loaders.LoaderForNode(domain.NodeID(coreNode))
	if err != nil || l == nil {
		return nil
	}
	return l.SynthClaim(domain.NodeID(coreNode))
}

// SeatOfferFacts are the facts of a node's release that come from its seat:
// the count, the parts PULL PARTS can name and a full cart's count, the role of
// OfferClaim's claim, and whether the bin is short by CountClaim's. The parts
// are the part on the cart (cartPart)
// or, not known, what the claim allows. The capacity is this Edge's catalog's
// for that one part; a cart that may hold one of several has none, and a seat
// with no cart bound counts no cart. The door's offerFacts reads them through
// this too. No statement but the catalog's, on the first call after it is
// written (heldLoadTemplates).
// PIN: TestReleaseOffers_TheViewOffersWhatTheDoorDecides
func (s *StationService) SeatOfferFacts(coreNode string, claims OfferClaimFacts, runtime *processes.RuntimeState) release.OfferFacts {
	var f release.OfferFacts
	if claim := OfferClaim(claims); claim != nil {
		f.Role, f.Parts = claim.Role, claim.AllowedPayloads()
	}
	if part := s.cartPart(coreNode, runtime); part != "" {
		f.Parts = []string{part}
	}
	if runtime == nil {
		return f
	}
	n := runtime.RemainingUOPCached
	f.Count = &n
	f.Short = CountClaim(claims).ReleaseShort(n)
	if runtime.ActiveBinID != nil && len(f.Parts) == 1 {
		f.Capacity = s.heldLoadTemplates()[f.Parts[0]].UOPCapacity
	}
	return f
}

// cartPart is the part of the cart at a seat: the one the seat records
// (RuntimeState.SeatPart), else the one the bins copy shows there, "" when
// neither says. A row for another cart than the seat's says nothing of it.
func (s *StationService) cartPart(coreNode string, runtime *processes.RuntimeState) string {
	if runtime == nil {
		return ""
	}
	if part := runtime.SeatPart(""); part != "" {
		return part
	}
	if s.binsRow == nil {
		return ""
	}
	row, ok := s.binsRow(coreNode)
	if bound := runtime.ActiveBinID; !ok || !row.Occupied || (bound != nil && *bound != row.BinID) {
		return ""
	}
	return row.PayloadCode
}

// ReleaseOffers decides, through release.OfferFor, what each release the
// node's tile can open offers: the changeover RELEASE of each purpose it
// draws (set on purposes' Offer), the pair released as one ("pair"), and each
// live leg's own RELEASE (its order ID). A press's facts merge those of the
// legs it releases: a purpose's, the legs parked at it; the pair's, every
// live leg. The door decides again from the rows it reads (offerFacts) and
// refuses what was not offered. The two read the same facts, the claim
// through OfferClaim on every leg.
// PIN: TestReleaseOffers_EachButtonGetsItsReleasesOffer
// PIN: TestReleaseOffers_TheViewOffersWhatTheDoorDecides
func ReleaseOffers(rows ReleaseOfferRows, purposes []domain.ReleasePurpose) ([]domain.ReleasePurpose, map[string]release.Offer) {
	out, presses := slices.Clone(purposes), rows.presses()
	if !presses {
		for i := range out {
			out[i].Ready, out[i].Offer = false, nil
		}
	}
	if rows.Cancelling {
		return out, nil
	}
	seat := rows.Seat
	pair := seat
	byPurpose := map[release.Purpose]release.OfferFacts{}
	offers := map[string]release.Offer{}
	for i := range rows.Legs {
		o := &rows.Legs[i]
		if o.ProcessNodeID == nil || *o.ProcessNodeID != rows.NodeID || protocol.IsTerminal(o.Status) {
			continue
		}
		if facts, _ := release.DecodeFacts(o.ReleaseFacts); facts.SentHome {
			continue // Core is sending it home: nothing of it is offered
		}
		if rows.ends(o) || o.ReleaseWaits {
			continue // a press on it is not taken
		}
		f, pt := legOfferFacts(rows, seat, o)
		offers[strconv.FormatInt(o.ID, 10)] = release.OfferFor(f)
		pair = pair.Merge(f)
		if pt.HasWait && pt.AtWait && !pt.CoreHeld {
			acc, ok := byPurpose[pt.Purpose]
			if !ok {
				acc = seat
			}
			byPurpose[pt.Purpose] = acc.Merge(f)
		}
	}
	if len(offers) > 0 && presses {
		offers["pair"] = release.OfferFor(pair)
	}
	for i := range out {
		f, ok := byPurpose[release.Purpose(out[i].Purpose)]
		if ok && rows.TaskChanges && out[i].Ready && out[i].Purpose != string(release.PurposeSwap) {
			offer := release.OfferFor(f)
			out[i].Offer = &offer
		}
	}
	if len(offers) == 0 {
		offers = nil
	}
	return out, offers
}

// legOfferFacts are one leg's offer facts: the seat's, and for a leg a
// changeover names, what the release it is at or heading to does at the node
// (release.PointOf's ordinal), as the door's lineRelease reads them, from the
// facts read whole (rows.Steps). Facts that cannot be decoded say it lifts and
// sets down nothing.
func legOfferFacts(rows ReleaseOfferRows, seat release.OfferFacts, o *orders.Order) (release.OfferFacts, release.StaticPoint) {
	facts, _ := release.DecodeFacts(o.ReleaseFacts)
	facts = facts.WithReleasesFromSteps(rows.Steps[o.ID])
	intent, _ := release.DecodeIntent(o.ReleaseIntent)
	pt := release.PointOfLeg(o.Status, o.StationWait, o.WaitKind, intent, facts)
	f := seat
	if rows.Changeover[o.ID] {
		f.Changeover = true
		f.Lifts, f.SetsDown = facts.LiftsAt(pt.Ordinal, rows.CoreNode), facts.SetsDownAt(pt.Ordinal, rows.CoreNode)
	}
	return f, pt
}

// changeoverLegs indexes the orders the changeover's tasks name, under either
// pointer, in any situation but unchanged: the offer's changeover fact, as
// the door's changeoverLeg reads it from the one task row.
func changeoverLegs(tasks map[int64]processes.NodeTask) map[int64]bool {
	out := map[int64]bool{}
	for _, t := range tasks {
		if t.Situation == string(domain.SituationUnchanged) {
			continue
		}
		for _, id := range []*int64{t.NextMaterialOrderID, t.OldMaterialReleaseOrderID} {
			if id != nil {
				out[*id] = true
			}
		}
	}
	return out
}

// NodeReleaseOffers is ReleaseOffers for one node, for a reader that has no
// board (the sim operator, the Orders page). It reads the rows the view build
// holds for a tile, and the claims through OfferClaimsAt, as the door does. A
// row it cannot read is an error.
func (s *StationService) NodeReleaseOffers(nodeID int64) ([]domain.ReleasePurpose, map[string]release.Offer, error) {
	rows, err := s.nodeOfferRows(nodeID)
	if err != nil {
		return nil, nil, err
	}
	purposes, offers := ReleaseOffers(rows, releasePurposes(rows.Legs))
	return purposes, offers, nil
}

// nodeOfferRows is one node's rows for ReleaseOffers (NodeReleaseOffers).
func (s *StationService) nodeOfferRows(nodeID int64) (ReleaseOfferRows, error) {
	node, err := s.db.GetProcessNode(nodeID)
	if err != nil {
		return ReleaseOfferRows{}, fmt.Errorf("node %d: %w", nodeID, err)
	}
	runtime, err := s.db.GetProcessNodeRuntime(nodeID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ReleaseOfferRows{}, fmt.Errorf("node %d: read its runtime: %w", nodeID, err)
	}
	legs, err := s.db.ListActiveOrdersByProcessNode(nodeID)
	if err != nil {
		return ReleaseOfferRows{}, fmt.Errorf("node %d: read its orders: %w", nodeID, err)
	}
	rows := ReleaseOfferRows{NodeID: nodeID, CoreNode: node.CoreNodeName, Legs: legs,
		Steps: storedBeforeSteps(s.db.DB, legs)}
	co, err := s.db.LatestProcessChangeover(node.ProcessID)
	if err != nil {
		return ReleaseOfferRows{}, fmt.Errorf("node %d: read its process's changeover: %w", nodeID, err)
	}
	if rows.Old, err = s.oldOrders(co, legs); err != nil {
		return ReleaseOfferRows{}, fmt.Errorf("node %d: read what its changeover still clears: %w", nodeID, err)
	}
	if co != nil && !co.State.IsTerminal() {
		tasks, terr := s.db.ListChangeoverNodeTasks(co.ID)
		if terr != nil {
			return ReleaseOfferRows{}, fmt.Errorf("node %d: read changeover %d's tasks: %w", nodeID, co.ID, terr)
		}
		byNode := make(map[int64]processes.NodeTask, len(tasks))
		for _, t := range tasks {
			byNode[t.ProcessNodeID] = t
		}
		rows.Changeover = changeoverLegs(byNode)
		t, ok := byNode[nodeID]
		rows.TaskChanges = ok && t.Situation != string(domain.SituationUnchanged)
		rows.Cancelling = ok && co.CancellingAt(&t)
	}
	claims, err := s.OfferClaimsAt(node, runtime)
	if err != nil {
		return ReleaseOfferRows{}, err
	}
	rows.Seat = s.SeatOfferFacts(node.CoreNodeName, claims, s.asPressed(runtime))
	return rows, nil
}

// OrderReleaseOffers is what each staged order's own RELEASE offers, for the
// Orders page's Release button, and why its door refuses one now (release G10
// and G11, refusedNow), both by order and read once per node. An order whose node cannot
// be read has neither, and the page asks for a count; the door decides the
// press either way.
// PIN: TestReleaseOffers_TheViewOffersWhatTheDoorDecides, TestChangeoverCancel_NoReleaseAtAPositionItChanges
// PIN: TestChangeoverStart_NoReleaseWhileCoreActs
func (s *StationService) OrderReleaseOffers(list []orders.Order) (map[int64]*release.Offer, map[int64]string) {
	offers, refused := map[int64]*release.Offer{}, map[int64]string{}
	byNode := map[int64]map[string]release.Offer{}
	rowsAt := map[int64]ReleaseOfferRows{}
	for _, o := range list {
		if o.Status != protocol.StatusStaged || o.ProcessNodeID == nil {
			continue
		}
		at := *o.ProcessNodeID
		if _, read := byNode[at]; !read {
			rows, err := s.nodeOfferRows(at)
			if err != nil {
				log.Printf("orders board: release offers at node %d: %v", at, err)
			}
			_, byNode[at] = ReleaseOffers(rows, releasePurposes(rows.Legs))
			rowsAt[at] = rows
		}
		rows := rowsAt[at]
		if why := rows.refusedNow(&o); why != nil {
			refused[o.ID] = why.Error()
		}
		if offer, ok := byNode[at][strconv.FormatInt(o.ID, 10)]; ok {
			offers[o.ID] = &offer
		}
	}
	return offers, refused
}

// positionRefusal is why nothing at the node is offered RELEASE, "" when the
// refusal is one leg's own: a cancel sent, which its row says itself.
func (rows *ReleaseOfferRows) positionRefusal() string {
	if rows.Cancelling {
		return release.ErrChangeoverCancelling.Error()
	}
	for i := range rows.Legs {
		if o := &rows.Legs[i]; rows.Old[o.ID] != "" && o.ProcessNodeID != nil && *o.ProcessNodeID == rows.NodeID {
			return release.OldOrderAt(rows.Old[o.ID]).Error()
		}
	}
	return ""
}

// refusedNow is release G10's refusal of a press on o, or G11's answer to one
// while an earlier press waits to go; nil for neither.
func (rows *ReleaseOfferRows) refusedNow(o *orders.Order) error {
	switch {
	case rows.Cancelling:
		return release.ErrChangeoverCancelling
	case rows.Old[o.ID] != "":
		return release.OldOrderAt(rows.Old[o.ID])
	case o.CancelSent:
		return release.ErrCancelSent
	case o.ReleaseWaits:
		return errors.New(releaseHeld(o))
	}
	return nil
}

// releaseHeld is what the board says of o's release that is remembered: when a
// person pressed for it, and what holds it.
func releaseHeld(o *orders.Order) string {
	var at time.Time
	if in, _ := release.DecodeIntent(o.ReleaseIntent); in != nil {
		at = in.PressedAt
	}
	return domain.PressHeld("RELEASE", at, o.ReleaseHeld)
}

// releasePress is what the tile says of a RELEASE, from every live leg at the node (L9), not
// only the runtime's active order: when one that is remembered and goes by itself was pressed
// and what holds it (its intent stands), or Core's refusal of one, which a person makes again.
// nil for neither.
func releasePress(legs []orders.Order) *domain.TilePress {
	var out []string
	refused := false
	for i := range legs {
		s := legs[i].ReleaseHeld
		if (s == "" && !legs[i].ReleaseWaits) || protocol.IsTerminal(legs[i].Status) {
			continue
		}
		if legs[i].ReleaseIntent == "" {
			refused = true
		} else {
			s = releaseHeld(&legs[i])
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return &domain.TilePress{Text: strings.Join(out, "; "), Refused: refused}
}
