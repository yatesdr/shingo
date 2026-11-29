// loader_group.go — the node group Core makes and keeps for every loader
// (brief M eighth answers, step 6; owner rulings R287 to R290 and Q4).
//
// Every position of every loader stands in a group, so no line can name one as
// a node in no group. The group Core keeps for a loader is the one its row
// names (bin_loaders.group_node_id, v193), never one found by its name. It is
// named after the loader (with groupSuffix when a node already has the
// loader's name; a two-stage pair's stages after the pair and the stage,
// stageGroupName) and renamed with it. Its positions that stand in no group
// stand in it.
//
// WHEN CORE MAKES IT:
//   - at a loader's create (CreateLoader, CreateTwoStage), empty;
//   - at the first save of a loader made before v193 (Update, R289), from the
//     positions that are free. The plants upgrade before anyone saves a
//     loader, so until a plant saves one it has no group and plans as before;
//   - when a new position that stands in no group is added (SetHome, R287:
//     "make sure the positions selected go in a group").
//
// Never at Core's start (SyncPairs keeps the groups there are), never by the
// migration, and never for a multi-window loader whose every window already
// stands in a group the plant made (owner: "multi window is fine as groups";
// Core makes no second group).
//
// A POSITION STANDING IN ANOTHER GROUP is left where it is. Where Core needs it
// in the loader's own group (needsItsGroup: a dedicated loader's homes and
// buffers, and a two-stage pair's windows Core sends carts into), a save goes
// through, the group is made with the positions that are free, and LeftOut
// names each one left out with what to do next, for the loader's page (R290);
// adding such a node as a new position is refused at the add in the same
// words. A multi-window loader's window in a group the plant made stays there
// and raises nothing.

package service

import (
	"database/sql"
	"errors"
	"fmt"

	"shingocore/store/loaders"
	"shingocore/store/nodes"
)

// ErrGroupNameTaken refuses a loader name its group cannot take: the group
// Core keeps for a loader takes the loader's name, or with a node already
// named so the loader's name and groupSuffix (a pair's stage, the pair's name
// and the stage), and node names are unique. Wrapped with the name.
var ErrGroupNameTaken = errors.New("nodes already have the names this loader's group would take: name the loader something else")

// groupSuffix names a loader's group when a node already has the loader's own
// name: a loader named after its one window (the release before's anchor
// shape, which seeddev's plants and two of HOP's archived loaders have).
const groupSuffix = " · group"

// LeftOut is one of a loader's positions Core keeps out of the loader's group
// because it stands in another group (LoaderService.LeftOut): the node and the
// group it stands in.
type LeftOut struct {
	Node  string `json:"node"`
	Group string `json:"group"`
}

// Message is what the loader's page says of a position left out: where it
// stands and what to do next (owner, R290: "let them know in the message they
// have to come back in to resave or readd the node once its removed").
func (o LeftOut) Message() string {
	return fmt.Sprintf("%s stands in %s, so it is not in this loader's group: take it out of %s, then save this loader again or add %s again",
		o.Node, o.Group, o.Group, o.Node)
}

// groupOf returns the group Core keeps for l, the one l's row names, or nil.
func (s *LoaderService) groupOf(l *loaders.Loader) *nodes.Node {
	if l.GroupNodeID == nil {
		return nil
	}
	g, err := s.db.GetNode(*l.GroupNodeID)
	if err != nil || g == nil {
		return nil
	}
	return g
}

// loaderPair is the two-stage pair a loader is half of, its stage 1 and stage
// 2; the zero value for a loader that is no half of one.
type loaderPair struct{ one, two *loaders.Loader }

// pairFor is the pair l is half of (one statement: its stage 2 for a stage 1,
// else the loaders, to find a stage 1 naming it).
func (s *LoaderService) pairFor(l *loaders.Loader) (loaderPair, error) {
	if l.SecondStageLoaderID != nil {
		two, err := s.db.GetLoader(*l.SecondStageLoaderID)
		if err != nil || two == nil {
			return loaderPair{}, err
		}
		return loaderPair{l, two}, nil
	}
	one, err := s.firstStageOf(l.ID)
	if err != nil || one == nil {
		return loaderPair{}, err
	}
	return loaderPair{one, l}, nil
}

// groupNameFor is the name Core gives l's group (p the pair l is half of): a
// pair's stage's after the pair and the stage (stageGroupName), any other
// loader's from its own name (plainGroupName).
func (s *LoaderService) groupNameFor(l *loaders.Loader, p loaderPair) (string, error) {
	if p.one != nil {
		return stageGroupName(p.one, l), s.checkGroupName(l, stageGroupName(p.one, l))
	}
	return s.plainGroupName(l, l.Name)
}

// plainGroupName is the name a loader other than a pair's stage gives its
// group under the loader name base: base, or base and groupSuffix when another
// node has base (ErrGroupNameTaken when one has that too). l is nil for a
// loader not yet made.
func (s *LoaderService) plainGroupName(l *loaders.Loader, base string) (string, error) {
	if s.groupNameFree(l, base) {
		return base, nil
	}
	return base + groupSuffix, s.checkGroupName(l, base+groupSuffix)
}

// groupNameFree reports whether l's group may take name: no node has it, or
// l's own group does. By the exact name nodes.name is unique on.
func (s *LoaderService) groupNameFree(l *loaders.Loader, name string) bool {
	n, err := s.db.GetNodeByName(name)
	if err != nil || n == nil {
		return true
	}
	return l != nil && l.GroupNodeID != nil && *l.GroupNodeID == n.ID
}

// checkGroupName refuses name for l's group when some node other than l's own
// group already has it (ErrGroupNameTaken). Asked before anything is written.
func (s *LoaderService) checkGroupName(l *loaders.Loader, name string) error {
	if s.groupNameFree(l, name) {
		return nil
	}
	return fmt.Errorf("%w (%q)", ErrGroupNameTaken, name)
}

// needsItsGroup reports whether Core keeps l's positions in l's own group, so
// one standing in another group is left out and named, and refused as a new
// position: a dedicated loader's homes and buffers, a pair's stage-1 windows,
// and a pair's stage-2 windows when stage 1 sends its carts into them (direct
// mode, or pulled directly). Any other loader's window in another group stays
// there and raises nothing.
func needsItsGroup(l *loaders.Loader, p loaderPair) bool {
	if l.Layout == loaders.LayoutDedicatedPositions {
		return true
	}
	if p.one == nil {
		return false
	}
	return l.ID == p.one.ID || p.two.InboundSource == "" || p.two.PulledDirectly
}

// groupWalk is l's positions against g, the group Core keeps for l (nil for
// none): how many stand in it, those that stand in no group, and those left
// out (standing in another group, where Core needs them in g).
type groupWalk struct {
	positions int
	in        int
	free      []*nodes.Node
	leftOut   []LeftOut
}

func (s *LoaderService) walkGroup(l *loaders.Loader, g *nodes.Node, needs bool) (groupWalk, error) {
	var w groupWalk
	homes, err := s.db.ListLoaderHomes(l.ID)
	if err != nil {
		return w, err
	}
	w.positions = len(homes)
	for _, h := range homes {
		n, err := s.db.GetNode(h.PositionNodeID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && n == nil) {
			continue // a position whose node is gone stands nowhere; the derive reports it
		}
		if err != nil {
			return w, fmt.Errorf("position %d: %w", h.PositionNodeID, err)
		}
		switch {
		case n.ParentID == nil:
			w.free = append(w.free, n)
		case g != nil && *n.ParentID == g.ID:
			w.in++
		case needs:
			parent, err := s.db.GetNode(*n.ParentID)
			if err != nil {
				return w, fmt.Errorf("the group %s stands in: %w", n.Name, err)
			}
			w.leftOut = append(w.leftOut, LeftOut{Node: n.Name, Group: parent.Name})
		}
	}
	return w, nil
}

// groupMake says when keepGroup makes a group l has none of: never (keep the
// group there is), always (a create), or when a save needs one (makeIfNeeded:
// l has no position, or one that stands in no group, or positions Core needs
// in its own group; not a multi-window loader whose every window stands in a
// group the plant made).
type groupMake int

const (
	keepOnly groupMake = iota
	makeAlways
	makeIfNeeded
)

// keepGroup keeps l's group in step with its positions (p the pair l is half
// of): it makes the group when l has none and mk says to (named groupNameFor,
// recorded on l's row), then stands every position that stands in no group in
// it. A position standing in another group is left there. It returns the
// group (nil when l keeps none) and how many positions stand in it.
func (s *LoaderService) keepGroup(l *loaders.Loader, p loaderPair, mk groupMake) (*nodes.Node, int, error) {
	g := s.groupOf(l)
	if g == nil && mk == keepOnly {
		return nil, 0, nil
	}
	w, err := s.walkGroup(l, g, needsItsGroup(l, p))
	if err != nil {
		return nil, 0, err
	}
	if g == nil {
		switch mk {
		case makeIfNeeded:
			if w.positions > 0 && len(w.free) == 0 && len(w.leftOut) == 0 {
				// A multi-window loader whose every window stands in a group
				// the plant made: Core makes no second group.
				return nil, 0, nil
			}
		}
		if g, err = s.makeGroup(l, p); err != nil {
			return nil, 0, err
		}
	}
	for _, n := range w.free {
		if err := s.db.ReparentNode(n.ID, &g.ID, 0); err != nil {
			return nil, 0, fmt.Errorf("put %s in %s: %w", n.Name, g.Name, err)
		}
	}
	return g, w.in + len(w.free), nil
}

// makeGroup makes l's group, named groupNameFor, and records it on l's row.
func (s *LoaderService) makeGroup(l *loaders.Loader, p loaderPair) (*nodes.Node, error) {
	name, err := s.groupNameFor(l, p)
	if err != nil {
		return nil, err
	}
	id, err := s.db.CreateNodeGroup(name)
	if err != nil {
		return nil, fmt.Errorf("create the group for %s: %w", l.Name, err)
	}
	if err := s.db.SetLoaderGroup(l.ID, &id); err != nil {
		return nil, err
	}
	l.GroupNodeID = &id
	return s.db.GetNode(id)
}

// renameGroup names l's group after l again, once l is saved under a new
// name: a pair's two through renamePairGroups, any other loader's its own.
// The group is the one l's row names, so a rename carries the same group.
func (s *LoaderService) renameGroup(l *loaders.Loader, p loaderPair) error {
	if p.one != nil {
		return s.renamePairGroups(l, p)
	}
	g := s.groupOf(l)
	if g == nil {
		return nil
	}
	name, err := s.plainGroupName(l, l.Name)
	if err != nil || g.Name == name {
		return err
	}
	g.Name = name
	if err := s.db.UpdateNode(g); err != nil {
		return fmt.Errorf("rename the group %s made for %s: %w", g.Name, l.Name, err)
	}
	return nil
}

// leaveGroup takes positionNodeID out of l's group when it stands in it, as
// the position leaves the loader (RemoveHome).
func (s *LoaderService) leaveGroup(l *loaders.Loader, positionNodeID int64) error {
	g := s.groupOf(l)
	if g == nil {
		return nil
	}
	n, err := s.db.GetNode(positionNodeID)
	if err != nil || n.ParentID == nil || *n.ParentID != g.ID {
		return nil
	}
	if err := s.db.ReparentNode(positionNodeID, nil, 0); err != nil {
		return fmt.Errorf("take %s out of %s: %w", n.Name, g.Name, err)
	}
	return nil
}

// LeftOut is loaderID's positions Core keeps out of the loader's group, each
// standing in another group, for the loader's page to name with what to do
// next (LeftOut.Message). None for a loader Core keeps no group for, and for a
// multi-window loader's windows in a group the plant made. A read: it writes
// nothing.
func (s *LoaderService) LeftOut(l loaders.Loader) ([]LeftOut, error) {
	g := s.groupOf(&l)
	if g == nil {
		return nil, nil
	}
	p, err := s.pairFor(&l)
	if err != nil {
		return nil, fmt.Errorf("what loader %d's group leaves out: %w", l.ID, err)
	}
	w, err := s.walkGroup(&l, g, needsItsGroup(&l, p))
	if err != nil {
		return nil, fmt.Errorf("what loader %d's group leaves out: %w", l.ID, err)
	}
	return w.leftOut, nil
}

// keepGroups keeps l's groups in step (keepGroup, mk saying when one is made):
// a pair's two, with stage 1's destination, else l's own.
func (s *LoaderService) keepGroups(l *loaders.Loader, p loaderPair, mk groupMake) error {
	if p.one != nil {
		return s.syncPair(p, mk)
	}
	_, _, err := s.keepGroup(l, p, mk)
	return err
}

// keepLoaderGroups is keepGroups for the loader loaderID.
func (s *LoaderService) keepLoaderGroups(loaderID int64, mk groupMake) error {
	l, err := s.db.GetLoader(loaderID)
	if err != nil || l == nil {
		return err
	}
	p, err := s.pairFor(l)
	if err != nil {
		return err
	}
	return s.keepGroups(l, p, mk)
}
