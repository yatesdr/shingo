package corecopy

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"

	"shingo/protocol"
)

// bins.go: the held copy of Core's node-bins feed (protocol.FeedBins), the bins
// at the nodes this Edge watches.

// Bins is the held snapshot, indexed for the readers and for what a new one
// changes.
type Bins struct {
	Snap   protocol.NodeBinsSnapshot
	Rows   map[string]protocol.NodeBinsRow
	assign map[string]protocol.NodeBinsAssignment
	wants  map[string][]protocol.NodeBinsWant
}

// IndexBins is snap as it is held.
func IndexBins(snap protocol.NodeBinsSnapshot) *Bins {
	b := &Bins{
		Snap:   snap,
		Rows:   make(map[string]protocol.NodeBinsRow, len(snap.Rows)),
		assign: map[string]protocol.NodeBinsAssignment{},
		wants:  make(map[string][]protocol.NodeBinsWant, len(snap.Groups)),
	}
	for _, r := range snap.Rows {
		b.Rows[r.Node] = r
	}
	for _, g := range snap.Groups {
		b.wants[g.Group] = g.Wants
		for _, a := range g.Assignments {
			b.assign[a.Node] = a
		}
	}
	return b
}

// changedSince names the nodes whose row or assignment differs from old, and
// the groups whose wants differ, each sorted. Everything is new against nil.
func (b *Bins) changedSince(old *Bins) (nodes, groups []string) {
	if old == nil {
		old = IndexBins(protocol.NodeBinsSnapshot{})
	}
	seen := map[string]bool{}
	for _, m := range []map[string]bool{nameSet(b.Rows), nameSet(old.Rows), nameSet(b.assign), nameSet(old.assign)} {
		for n := range m {
			if seen[n] {
				continue
			}
			seen[n] = true
			r, hadRow := old.Rows[n]
			nr, hasRow := b.Rows[n]
			a, hadA := old.assign[n]
			na, hasA := b.assign[n]
			if hadRow != hasRow || hadA != hasA || !reflect.DeepEqual(r, nr) || !reflect.DeepEqual(a, na) {
				nodes = append(nodes, n)
			}
		}
	}
	for g := range nameSet(b.wants) {
		if w, ok := old.wants[g]; !ok || !reflect.DeepEqual(w, b.wants[g]) {
			groups = append(groups, g)
		}
	}
	for g := range nameSet(old.wants) {
		if _, ok := b.wants[g]; !ok {
			groups = append(groups, g)
		}
	}
	sort.Strings(nodes)
	sort.Strings(groups)
	return nodes, groups
}

func nameSet[V any](m map[string]V) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

// BinsTaken is what a bins snapshot changed: the nodes and the groups, and
// whether it took the place of a copy a restart read back.
type BinsTaken struct {
	Nodes, Groups []string
	Restored      bool
}

// TakeBins takes a snapshot Core sent: the readers' copy, then the digest, so a
// snapshot that could not be applied leaves the old digest quoted and Core sends
// again. One write for a new digest (the whole copy), none for one held.
// PIN: TestNodeBinsCopy_SurvivesARestart
func (c *Copies) TakeBins(snap protocol.NodeBinsSnapshot) (got BinsTaken, err error) {
	if snap.Digest == "" {
		return got, fmt.Errorf("node-bins snapshot carries no digest")
	}
	body, err := json.Marshal(snap)
	if err != nil {
		return got, fmt.Errorf("encode node-bins snapshot: %w", err)
	}
	next := IndexBins(snap)
	got.Nodes, got.Groups = next.changedSince(c.bins.Load())
	c.bins.Store(next)
	got.Restored = c.Hold(protocol.FeedBins, snap.Digest, string(body))
	return got, nil
}

func (c *Copies) restoreBins(body string) error {
	snap, err := KeptBody(body, func(s *protocol.NodeBinsSnapshot) string { return s.Digest })
	if err != nil {
		return err
	}
	c.bins.Store(IndexBins(*snap))
	return nil
}

// PatchBins puts rows Core answered with into the held copy and returns the
// nodes whose row changed. Each row replaces the row of the same name; a name the
// copy does not hold is not added (the copy answers the watch list), and with no
// copy held there is nothing to patch. The copy keeps its digest, which still
// names the snapshot Core sent, so the next heartbeat compare fetches Core's
// current one, and a restart reads back that snapshot: nothing is written here. A
// snapshot applied meanwhile is the newer and wins.
// PIN: TestNodeBinsCopy_ARefusalsRowsAreNotKept
func (c *Copies) PatchBins(rows []protocol.NodeBinsRow) (changed []string) {
	old := c.bins.Load()
	if len(rows) == 0 || old == nil {
		return nil
	}
	byName := make(map[string]protocol.NodeBinsRow, len(rows))
	for _, r := range rows {
		byName[r.Node] = r
	}
	snap := old.Snap
	snap.Rows = make([]protocol.NodeBinsRow, len(old.Snap.Rows))
	for i, r := range old.Snap.Rows {
		if nr, ok := byName[r.Node]; ok {
			r = nr
		}
		snap.Rows[i] = r
	}
	next := IndexBins(snap)
	changed, _ = next.changedSince(old)
	if len(changed) == 0 || !c.bins.CompareAndSwap(old, next) {
		return nil
	}
	return changed
}

// Bins is the bins copy as held, whatever its age; nil for none.
func (c *Copies) Bins() *Bins { return c.bins.Load() }

// BinsRow is the bins copy's row for node as held, whatever its age, for words a
// screen shows; a decision reads ActableBins.
func (c *Copies) BinsRow(node string) (protocol.NodeBinsRow, bool) {
	b := c.bins.Load()
	if b == nil {
		return protocol.NodeBinsRow{}, false
	}
	r, ok := b.Rows[node]
	return r, ok
}

// ActableBins is the bins copy when it may be decided from, else nil and
// Actable's reason: the copy the rule judged, so a reader cannot judge one
// snapshot and read the next. ownList is the digest of the list this Edge watches.
func (c *Copies) ActableBins(ownList string) (*Bins, string) {
	b := c.bins.Load()
	copyList := ""
	if b != nil {
		copyList = b.Snap.ListDigest
	}
	if ok, why := c.actable(protocol.FeedBins, b != nil, copyList, ownList); !ok {
		return nil, why
	}
	return b, ""
}
