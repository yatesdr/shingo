package service

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"shingo/protocol"
	"shingocore/store"
	"shingocore/store/nodes"
)

// GroupLayoutWrite and LayoutLane are the store's layout write as the www door
// builds it: www does not import the store.
type (
	GroupLayoutWrite = store.GroupLayoutWrite
	LayoutLane       = store.LayoutLane
)

// LayoutSaved is what a layout save wrote. Version is the layout as written
// (GroupLayoutVersionTx, before commit), the next save's was; LanesMade is the
// lanes made, in the order of the body's new lanes; Changed is each node the
// save moved, made, removed or renamed, for its event; Structural says the
// Edges' node lists changed. Issued is each order bound to what the save
// moved when the check is read again after the commit: one its check did not
// see (WriteGroupLayout); Unchecked is why that read failed, nil when it ran.
type LayoutSaved struct {
	Group      string
	Version    string
	LanesMade  []int64
	Changed    []NodeChange
	Structural bool
	Issued     []BoundOrder
	Unchecked  error

	// moved and was are what the check read the bound orders of, for the
	// read again after the commit.
	moved []int64
	was   []spelling
}

// IssuedWhileSaving is the save's line for an order its check did not see,
// or "" when there is none and the read ran. The save is written, so the
// order is named, not refused.
// PIN: TestBinMove_IssuedWhileALayoutSaveChecksIsNotSeenByItsBoundCheck
func (s *LayoutSaved) IssuedWhileSaving() string {
	if s.Unchecked != nil {
		return "Saved. Whether an order was issued to a changed slot while this saved could not be read."
	}
	if len(s.Issued) == 0 {
		return ""
	}
	ids := make([]string, len(s.Issued))
	slots := map[string]bool{}
	for i, b := range s.Issued {
		ids[i] = strconv.FormatInt(b.ID, 10)
		slots[b.Slot] = true
	}
	where := "a changed slot"
	if len(slots) > 1 {
		where = "changed slots"
	}
	if len(ids) == 1 {
		return "Saved. Order " + ids[0] + " was issued to " + where + " while this saved."
	}
	return "Saved. Orders " + strings.Join(ids, ", ") + " were issued to " + where + " while this saved."
}

// NodeChange is one node a layout save changed, and how.
type NodeChange struct {
	ID     int64
	Name   string
	Action string
}

// LayoutRefusal is a layout save refused with nothing written, in the rules'
// words: Invalid for a body that cannot be written as sent (400), else the
// plant's state refuses it (409); Changed for a layout that changed since the
// page read it; OrderIDs, the orders bound to what it moves; Held, a lane it
// removes that a kanban names as a source, which a save with force writes.
type LayoutRefusal struct {
	Says     string
	Invalid  bool
	Changed  bool
	OrderIDs []int64
	Held     *KanbanGuard
}

func (e *LayoutRefusal) Error() string { return e.Says }

// laneWas is one of the group's lanes as it stood before the save.
type laneWas struct {
	name  string
	slots []string
}

// layoutWas is what a save's refusals compare the new layout with (standing):
// the group's lanes; by group, the group's own and each a listed node leaves,
// its kanban with the refusals that stand already; and what the kanban guard
// says of the lanes the save removes.
type layoutWas struct {
	lanes   map[int64]*laneWas
	kanbans map[int64]kanbanWas
	held    KanbanGuard
}

// kanbanWas is a group's kanban as stored, and the rules it breaks already.
type kanbanWas struct {
	cfg      KanbanConfig
	refusals []string
}

// WriteGroupLayout is the group pop-up's layout save: store.DB.WriteGroupLayout
// with the door's refusals. Before the write, a waiting spot the map refuses
// for the lanes as sent (400). Inside its transaction (layoutCheck), an order
// bound to what moves or to a lane renamed or removed under it, and a kanban
// rule of the group, or of a group a node left, that the layout breaks (409);
// then, unless force, a lane it removes that a kanban names as a source
// (CheckLanesRemovedChange, 409 Held). A refusal is a *LayoutRefusal. The caller
// holds the scanner's lock and the group's lane gate lock
// (engine.WriteGroupLayout).
// PIN: TestApiWriteGroupLayout_TheSaveAndItsRefusals
func (s *NodeService) WriteGroupLayout(w GroupLayoutWrite, force bool) (*LayoutSaved, error) {
	g, err := s.db.GetNode(w.GroupID)
	if err != nil || g == nil || g.NodeTypeCode != protocol.NodeClassNGRP {
		return nil, &LayoutRefusal{Says: fmt.Sprintf("node %d is not a node group", w.GroupID), Invalid: true}
	}
	refused, err := s.layoutSpotsRefused(w)
	if err != nil {
		return nil, err
	}
	if refused != nil {
		return nil, refused
	}
	was, err := s.standing(g, w, force)
	if err != nil {
		return nil, err
	}
	saved := &LayoutSaved{Group: g.Name}
	c, err := s.db.WriteGroupLayout(w, s.layoutCheck(w, was, saved))
	if err = s.nodesWritten(err); err != nil {
		return nil, layoutRefused(err)
	}
	saved.LanesMade = c.LanesMade
	// THE BOUND ORDERS ARE READ AGAIN AFTER THE COMMIT. The check reads them
	// once, inside the transaction, and a door that issues outside the
	// scanner's lock can bind an order between that read and the commit; the
	// save is written, so such an order is named (IssuedWhileSaving), not
	// refused. Nothing here locks those doors.
	// PIN: TestBinMove_IssuedWhileALayoutSaveChecksIsNotSeenByItsBoundCheck
	saved.Issued, saved.Unchecked = boundOrders(s.db, saved.moved, saved.was)
	return saved, nil
}

// standing reads what w's refusals compare its layout with, as the layout
// stands before w is written. It goes before the write's transaction opens and
// not onto it: there the lanes w removes are gone and a rule w breaks reads as
// one broken already, so neither refusal would fire; and through the pool beside
// it the read would wait for a second connection with the write's rows locked.
// PIN: TestApiWriteGroupLayout_TheSaveAndItsRefusals
func (s *NodeService) standing(g *nodes.Node, w GroupLayoutWrite, force bool) (*layoutWas, error) {
	tree, err := s.groupTree(g)
	if err != nil {
		return nil, err
	}
	was := &layoutWas{lanes: map[int64]*laneWas{}, kanbans: map[int64]kanbanWas{}}
	for _, n := range tree {
		if n.NodeTypeCode == protocol.NodeClassLANE && n.ParentID != nil && *n.ParentID == g.ID {
			was.lanes[n.ID] = &laneWas{name: n.Name}
		}
	}
	for _, n := range tree {
		if l := was.lanes[parentOf(n.ParentID)]; l != nil {
			l.slots = append(l.slots, n.Name)
		}
	}
	left, err := s.db.LayoutDonors(w)
	if err != nil {
		return nil, err
	}
	for _, id := range append([]int64{w.GroupID}, left...) {
		cfg, err := s.GetKanban(id)
		if err != nil {
			return nil, err
		}
		chk, err := s.ValidateKanban(*cfg)
		if err != nil {
			return nil, err
		}
		was.kanbans[id] = kanbanWas{cfg: *cfg, refusals: chk.Refusals}
	}
	removed := maps.Clone(was.lanes)
	for _, l := range w.Lanes {
		delete(removed, l.ID)
	}
	was.held, err = s.CheckLanesRemovedChange(slices.Sorted(maps.Keys(removed)), force)
	return was, err
}

func parentOf(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// layoutSpotsRefused is the waiting-spot rules' refusal of the save's spots
// for its lanes (CheckWaitPoints over them), or nil.
func (s *NodeService) layoutSpotsRefused(w GroupLayoutWrite) (*LayoutRefusal, error) {
	proposed := make([]WaitSpotLane, 0, len(w.Lanes))
	for _, l := range w.Lanes {
		proposed = append(proposed, WaitSpotLane{ID: l.ID, Name: l.Name, Slots: l.Slots})
	}
	refused, err := s.CheckWaitPoints(w.GroupID, nodes.ParseWaitPoints(strings.Join(w.WaitPoints, ",")), proposed)
	if err != nil || len(refused) == 0 {
		return nil, err
	}
	why := make([]string, len(refused))
	for i, r := range refused {
		why[i] = r.Reason
	}
	return &LayoutRefusal{Says: strings.Join(why, " "), Invalid: true}, nil
}

// layoutCheck is the save's refusals inside the store's transaction, against the
// layout as it stood (was), then what the save reports: the changed nodes by name
// and the version written. Every read here is on tx. The kanban guard's answer
// comes after the rules': a rule refusal is final, the guard's has an answer
// (force). A lane removed or a group left that was does not hold is a layout that
// changed under the save.
func (s *NodeService) layoutCheck(w GroupLayoutWrite, was *layoutWas, saved *LayoutSaved) store.LayoutCheck {
	return func(tx *sql.Tx, c *store.LayoutChange) error {
		var spell []spelling
		renamed := map[int64]bool{}
		for _, l := range w.Lanes {
			if old := was.lanes[l.ID]; old != nil && old.name != l.Name {
				renamed[l.ID] = true
				spell = append(spell, spelling{ID: l.ID, Name: old.name})
				for _, slot := range old.slots {
					spell = append(spell, spelling{Name: old.name + "." + slot})
				}
			}
		}
		for _, id := range c.LanesRemoved {
			old := was.lanes[id]
			if old == nil {
				return store.ErrLayoutChanged
			}
			spell = append(spell, spelling{ID: id, Name: old.name})
		}
		bound, err := boundOrders(tx, c.Moved, spell)
		if err != nil {
			return err
		}
		saved.moved, saved.was = c.Moved, spell
		if len(bound) > 0 {
			ids := make([]int64, len(bound))
			for i, b := range bound {
				ids[i] = b.ID
			}
			return &LayoutRefusal{Says: BoundRefusal(bound), OrderIDs: ids}
		}
		for _, g := range append([]int64{c.GroupID}, c.FromGroups...) {
			stood, ok := was.kanbans[g]
			if !ok {
				return store.ErrLayoutChanged
			}
			if err := s.layoutKeepsKanban(tx, stood); err != nil {
				return err
			}
		}
		if was.held.Blocked != "" {
			return &LayoutRefusal{Says: was.held.Blocked, Held: &was.held}
		}
		if saved.Version, err = store.GroupLayoutVersionTx(tx, c.GroupID); err != nil {
			return err
		}
		saved.Changed, err = layoutChanges(tx, c, was.lanes, renamed)
		saved.Structural = len(saved.Changed) > 0
		return err
	}
}

// layoutKeepsKanban refuses a layout that breaks a kanban rule the stored
// layout kept (ValidateKanbanTx, against what stood of the same configuration):
// a refusal already standing is not the save's to answer, or no layout of a
// group with one could be saved to mend it. A kanban saved between the read of
// what stood and the write's lock on the group is judged as it was before.
func (s *NodeService) layoutKeepsKanban(tx *sql.Tx, stood kanbanWas) error {
	after, err := s.ValidateKanbanTx(tx, stood.cfg)
	if err != nil {
		return err
	}
	var broken []string
	for _, r := range after.Refusals {
		if !slices.Contains(stood.refusals, r) {
			broken = append(broken, r)
		}
	}
	if len(broken) == 0 {
		return nil
	}
	return &LayoutRefusal{Says: strings.Join(broken, "; ")}
}

// layoutChanges is each node the save changed, by name, with the action its
// event carries.
func layoutChanges(tx *sql.Tx, c *store.LayoutChange, was map[int64]*laneWas, renamed map[int64]bool) ([]NodeChange, error) {
	action := map[int64]string{}
	for _, id := range c.Moved {
		action[id] = "reordered"
	}
	for _, ids := range [][]int64{c.Adopted, c.Unparented} {
		for _, id := range ids {
			action[id] = "reparented"
		}
	}
	for id := range renamed {
		action[id] = "renamed"
	}
	for _, id := range c.LanesMade {
		action[id] = "created"
	}
	ids := make([]int64, 0, len(action))
	for id := range action {
		ids = append(ids, id)
	}
	rows, err := tx.Query(`SELECT id, name FROM nodes WHERE id = ANY($1::bigint[]) ORDER BY id`, ids)
	if err != nil {
		return nil, fmt.Errorf("read the changed nodes' names: %w", err)
	}
	defer rows.Close()
	var out []NodeChange
	for rows.Next() {
		var n NodeChange
		if err := rows.Scan(&n.ID, &n.Name); err != nil {
			return nil, err
		}
		n.Action = action[n.ID]
		out = append(out, n)
	}
	for _, id := range c.LanesRemoved {
		n := NodeChange{ID: id, Action: "deleted"}
		if old := was[id]; old != nil {
			n.Name = old.name
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// layoutRefused gives the store's refusals of a layout write their words, as
// a *LayoutRefusal; any other error is returned as it is.
func layoutRefused(err error) error {
	var (
		refused *LayoutRefusal
		invalid *store.LayoutInvalidError
		taken   *store.WaitPointTakenError
		types   *store.OneLaneTypesError
		carts   *store.OneLaneCartsError
		depth   *nodes.LaneDepthTakenError
		kept    *nodes.NodeKeptError
	)
	switch {
	case errors.As(err, &refused):
		return refused
	case errors.Is(err, store.ErrLayoutChanged):
		return &LayoutRefusal{Says: "Changed since you opened it", Changed: true}
	case errors.As(err, &invalid):
		return &LayoutRefusal{Says: invalid.Reason, Invalid: true}
	case errors.As(err, &taken):
		return &LayoutRefusal{Says: taken.Error(), Invalid: true}
	case errors.Is(err, nodes.ErrNameBlank):
		return &LayoutRefusal{Says: "A lane needs a name", Invalid: true}
	case errors.Is(err, nodes.ErrLaneUnmarked):
		return &LayoutRefusal{Says: "A group with lanes needs a waiting spot: pick one", Invalid: true}
	case errors.As(err, &types):
		// A layout save that leaves a group of more than one bin type one lane:
		// the fix is the group's bin types, set on its settings, then the save.
		return &LayoutRefusal{Says: types.Error() + "; set the group to one bin type first"}
	case errors.As(err, &carts):
		return &LayoutRefusal{Says: carts.Error()}
	case errors.As(err, &depth):
		if depth.Detail == "" {
			return &LayoutRefusal{Says: "Two slots of a lane would stand at one depth"}
		}
		return &LayoutRefusal{Says: depth.Detail}
	case errors.As(err, &kept):
		return &LayoutRefusal{Says: kept.Error()}
	}
	return err
}
