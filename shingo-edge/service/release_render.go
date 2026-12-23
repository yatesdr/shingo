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
// it; a leg at a lane wait, still driving, or not yet moving makes the purpose
// present but not ready (drawn disabled). A row with no stored release
// facts (created before Edge v8) says nothing here, and the tile keeps its
// other arms.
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
		if pt.AtWait && !pt.CoreHeld {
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
	// Claim is the claim the node's offers are decided against (OfferClaim);
	// Runtime is the seat's row, nil when it has none (SeatOfferFacts).
	Claim   *processes.NodeClaim
	Runtime *processes.RuntimeState
	Legs    []orders.Order // the node's live orders; another node's are skipped
	// Changeover holds the orders an active changeover's task names, under
	// either pointer, in any situation but unchanged (changeoverLegs).
	Changeover map[int64]bool
	// TaskChanges: the node's own task in that changeover changes it, so its
	// tile draws a changeover RELEASE for each ready purpose but swap.
	TaskChanges bool
	// WaitsOnCore: the node's own task waits and a changeover act naming the
	// node is out (StationService.waitsOnCore): until Core answers, nothing at
	// the node is offered RELEASE (engine refuseWhileCoreActs).
	WaitsOnCore bool
	// Cancelling: the changeover is being cancelled and changes the node
	// (domain.Changeover.CancellingAt): nothing at it is offered RELEASE, as
	// its doors refuse (release G10).
	Cancelling bool
	// Steps holds, by order ID, the steps of each leg stored before
	// per-release facts (storedBeforeSteps).
	Steps map[int64]string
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
// against (OfferClaim), each nil where the node has none.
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
// decide through it from OfferClaimAt's reads, the board's tile from its
// prefetch (buildNodeTile).
// PIN: TestReleaseOffers_TheViewOffersWhatTheDoorDecides
func OfferClaim(f OfferClaimFacts) *processes.NodeClaim {
	return cmp.Or(f.To, f.Loader, f.Active, f.Position, f.Pointer)
}

// pointerClaim reads OfferClaim's last fallback into f when nothing before
// it answers: the claim runtime points at, none when it cannot be read.
func (s *StationService) pointerClaim(f *OfferClaimFacts, runtime *processes.RuntimeState) {
	if OfferClaim(*f) == nil && runtime != nil && runtime.ActiveClaimID != nil {
		f.Pointer, _ = s.db.GetStyleNodeClaim(*runtime.ActiveClaimID)
	}
}

// OfferClaimAt reads OfferClaim's facts for one node and its runtime, for a
// reader with no board, and decides. A changeover, task or process row it cannot read is an
// error; a claim it cannot read is none, as on the board. A row that is not
// there is none: no changeover, no task, and a node whose process row is gone
// (the Edge does not enforce foreign keys) has no active style, as the door's
// own load reads it (requestedClaimAtNode), so its release still decides.
// PIN: TestPinSimOperator_CoreHeldWaitIsNotReleased (its node has no process row)
func (s *StationService) OfferClaimAt(node *processes.Node, runtime *processes.RuntimeState) (*processes.NodeClaim, error) {
	var f OfferClaimFacts
	co, err := s.db.GetActiveProcessChangeover(node.ProcessID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("node %d: read its process's changeover: %w", node.ID, err)
	}
	if co != nil {
		f.To, _ = s.db.GetStyleNodeClaimByNode(co.ToStyleID, node.CoreNodeName)
		if task, terr := s.db.GetChangeoverNodeTaskByNode(co.ID, node.ID); terr == nil {
			f.Position = pressPositionClaim(*task, node.CoreNodeName, func(id int64) *processes.NodeClaim {
				parent, _ := s.db.GetStyleNodeClaim(id)
				return parent
			})
		} else if !errors.Is(terr, sql.ErrNoRows) {
			return nil, fmt.Errorf("node %d: read its changeover task: %w", node.ID, terr)
		}
	}
	f.Loader = s.loaderClaim(node.CoreNodeName)
	process, err := s.db.GetProcess(node.ProcessID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("node %d: read its process: %w", node.ID, err)
	}
	if process != nil && process.ActiveStyleID != nil {
		f.Active, _ = s.db.GetStyleNodeClaimByNode(*process.ActiveStyleID, node.CoreNodeName)
	}
	s.pointerClaim(&f, runtime)
	return OfferClaim(f), nil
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
// the count, and the claim's role, payloads and release_short. The door's
// offerFacts reads them through this too.
func SeatOfferFacts(claim *processes.NodeClaim, runtime *processes.RuntimeState) release.OfferFacts {
	var f release.OfferFacts
	if runtime != nil {
		n := runtime.RemainingUOPCached
		f.Count = &n
	}
	if claim != nil {
		f.Role, f.Payloads = claim.Role, claim.AllowedPayloads()
		f.Short = f.Count != nil && claim.ReleaseShort(*f.Count)
	}
	return f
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
	if rows.WaitsOnCore || rows.Cancelling {
		out := slices.Clone(purposes)
		for i := range out {
			out[i].Ready, out[i].Offer = false, nil
		}
		return out, nil
	}
	seat := SeatOfferFacts(rows.Claim, rows.Runtime)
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
	if len(offers) > 0 {
		offers["pair"] = release.OfferFor(pair)
	}
	out := slices.Clone(purposes)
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
// holds for a tile, and the claim through OfferClaimAt, as the door does. A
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
	rows := ReleaseOfferRows{NodeID: nodeID, CoreNode: node.CoreNodeName, Runtime: runtime, Legs: legs,
		Steps: storedBeforeSteps(s.db.DB, legs)}
	co, err := s.db.GetActiveProcessChangeover(node.ProcessID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ReleaseOfferRows{}, fmt.Errorf("node %d: read its process's changeover: %w", nodeID, err)
	}
	if co != nil {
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
		rows.WaitsOnCore = ok && s.waitsOnCore(&t, node.CoreNodeName)
		rows.Cancelling = ok && co.CancellingAt(&t)
	}
	if rows.Claim, err = s.OfferClaimAt(node, runtime); err != nil {
		return ReleaseOfferRows{}, err
	}
	return rows, nil
}

// OrderReleaseOffers is what each staged order's own RELEASE offers, for the
// Orders page's Release button, and why its door refuses one now (its position's
// changeover is being cancelled, release.ErrChangeoverCancelling), both by order
// and read once per node. An order whose node cannot be read has neither, and
// the page asks for a count; the door decides the press either way.
// PIN: TestReleaseOffers_TheViewOffersWhatTheDoorDecides, TestChangeoverCancel_NoReleaseAtAPositionItChanges
func (s *StationService) OrderReleaseOffers(list []orders.Order) (map[int64]*release.Offer, map[int64]string) {
	offers, refused := map[int64]*release.Offer{}, map[int64]string{}
	byNode := map[int64]map[string]release.Offer{}
	cancelling := map[int64]bool{}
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
			cancelling[at] = rows.Cancelling
		}
		if cancelling[at] {
			refused[o.ID] = release.ErrChangeoverCancelling.Error()
		}
		if offer, ok := byNode[at][strconv.FormatInt(o.ID, 10)]; ok {
			offers[o.ID] = &offer
		}
	}
	return offers, refused
}

// releaseHeld is the panel's Release line: the hold or rejection sentence of every live leg at
// the node (L9), not only the runtime's active order's.
func releaseHeld(legs []orders.Order) string {
	var out []string
	seen := map[string]bool{}
	for i := range legs {
		s := legs[i].ReleaseHeld
		if s == "" || protocol.IsTerminal(legs[i].Status) || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return strings.Join(out, "; ")
}
