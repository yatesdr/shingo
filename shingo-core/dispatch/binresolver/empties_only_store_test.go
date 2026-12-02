package binresolver

import (
	"strings"
	"testing"

	"shingocore/store/nodes"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
)

// empties_only_store_test.go: a group that declares a level is a kanban, whose
// every level counts empty carriers, so a store carrying a payload is refused:
// it would be a carrier the keeper's count cannot see, standing in a slot the
// keeper then tries to refill. These tests are its certification; a sim run
// that never fires the arm proves nothing about it.

func emptiesOnlyStore() (*fakeStore, *nodes.Node) {
	f := newFakeStore()
	grp := &nodes.Node{ID: 900, Name: "SYN_PRESS_EMPTIES", Enabled: true, IsSynthetic: true}
	slot := &nodes.Node{ID: 901, Name: "PEB_001", Enabled: true, ParentID: &grp.ID}
	f.nodes[grp.ID] = grp
	f.nodes[slot.ID] = slot
	f.children[grp.ID] = []*nodes.Node{slot}
	f.kanbanLevels = map[int64][]nodes.KanbanLevel{
		900: {{GroupNodeID: 900, BinTypeID: 7, BinTypeCode: "PEB-45x58", Want: 4}},
	}
	// Deliberately BELOW level and with a free slot, so nothing else in
	// ResolveStore can be the reason a store is refused.
	f.emptyCounts = map[groupKey]int{{900, "PEB-45x58"}: 0}
	return f, grp
}

// TestEmptiesOnly_LabelledStoreRefused: a labelled store aimed at a kanban is
// refused, with a free slot and the group below its level, so the refusal can
// only be the payload.
//
// Scar: labelled carriers once reached a lineside kanban through an ordering
// race at the operator's CLEAR (shingo-edge engine/operator_bin_ops.go); the
// race is closed, and this refusal is the fail-safe behind it.
func TestEmptiesOnly_LabelledStoreRefused(t *testing.T) {
	t.Parallel()
	f, grp := emptiesOnlyStore()
	r := &GroupResolver{DB: f}

	if _, err := r.ResolveStore(grp, "PANEL-A", UnknownBinType("test: caller names no carrier"), reservations.Anyone); err == nil {
		t.Fatal("a PANEL-A store landed in SYN_PRESS_EMPTIES. A kanban's level " +
			"counts EMPTY carriers, so a payload-bearing bin parked there is invisible to " +
			"the keeper, which then fetches another carrier to stand beside it")
	} else if !strings.Contains(err.Error(), "empties-only node group SYN_PRESS_EMPTIES") {
		// The exact phrase is load-bearing: classifyResolutionError matches it to
		// return ResolutionCapacity, which is what makes admission try the
		// group's overflow destination instead of terminal-failing the order.
		// It must also END with the group name — groupFromResolutionError takes
		// everything after the last "node group ".
		t.Errorf("err = %q, want the empties-only phrasing ending in the group name", err)
	}
}

// THE KEEPER CANNOT BE REFUSED BY ITS OWN RULE. Its stores pass an empty payload
// code, which is the whole point of the kanban.
func TestEmptiesOnly_EmptyCarrierStillLands(t *testing.T) {
	t.Parallel()
	f, grp := emptiesOnlyStore()
	r := &GroupResolver{DB: f}

	res, err := r.ResolveStore(grp, "", UnknownBinType("test: caller names no carrier"), reservations.Anyone)
	if err != nil {
		t.Fatalf("an EMPTY carrier was refused by the empties-only rule: %v. The refusal "+
			"would close the kanban against the keeper that fills it", err)
	}
	if res.Node.Name != "PEB_001" {
		t.Errorf("resolved to %s, want PEB_001", res.Node.Name)
	}
}

// A GROUP WITH NO DECLARED LEVEL IS NOT A KANBAN, and takes payloads.
func TestEmptiesOnly_UndeclaredGroupUnaffected(t *testing.T) {
	t.Parallel()
	f, grp := emptiesOnlyStore()
	f.kanbanLevels = nil
	r := &GroupResolver{DB: f}

	if _, err := r.ResolveStore(grp, "PANEL-A", UnknownBinType("test: caller names no carrier"), reservations.Anyone); err != nil {
		t.Fatalf("a payload store was refused by a group with NO declared level: %v. The "+
			"rule keys on the level, not on the group's name or its contents", err)
	}
}

// ── The flat-slot payload declaration ──────────────────────────────────────

func flatPayloadStore(algo string) (*fakeStore, *nodes.Node) {
	f := newFakeStore()
	grp := &nodes.Node{ID: 910, Name: "FLAT-GRP", Enabled: true, IsSynthetic: true}
	slot := &nodes.Node{ID: 911, Name: "FLAT-SLOT", Enabled: true, ParentID: &grp.ID}
	f.nodes[grp.ID] = grp
	f.nodes[slot.ID] = slot
	f.children[grp.ID] = []*nodes.Node{slot}
	// The slot declares it holds CLIP and nothing else.
	f.effPayloads[slot.ID] = []*payloads.Payload{{Code: "CLIP"}}
	if algo != "" {
		f.setProp(grp.ID, "store_algorithm", algo)
	}
	return f, grp
}

// TestFlatPayloadDeclaration_LKNDRefusesMismatch: a flat slot's payload
// declaration is honoured under LKND, as a lane's is.
//
// Scar: both lane branches once read node_payloads for stores and neither flat
// branch did, so a group of flat slots that declared what each holds had the
// declarations ignored and consolidated the wrong payloads together.
func TestFlatPayloadDeclaration_LKNDRefusesMismatch(t *testing.T) {
	t.Parallel()
	f, grp := flatPayloadStore("")
	r := &GroupResolver{DB: f}

	if _, err := r.ResolveStore(grp, "STUD", UnknownBinType("test: caller names no carrier"), reservations.Anyone); err == nil {
		t.Fatal("a STUD store landed in a flat slot declared for CLIP. An identically " +
			"configured LANE would have refused it; the flat branch never grew the clause")
	}
	if _, err := r.ResolveStore(grp, "CLIP", UnknownBinType("test: caller names no carrier"), reservations.Anyone); err != nil {
		t.Fatalf("the DECLARED payload was refused at its own slot: %v", err)
	}
}

// Same rule, DPTH. "Packs back-to-front regardless of payload" is about ordering
// preference, not about ignoring a slot that declared what it holds.
func TestFlatPayloadDeclaration_DPTHRefusesMismatch(t *testing.T) {
	t.Parallel()
	f, grp := flatPayloadStore(StoreDPTH)
	r := &GroupResolver{DB: f}

	if _, err := r.ResolveStore(grp, "STUD", UnknownBinType("test: caller names no carrier"), reservations.Anyone); err == nil {
		t.Fatal("DPTH stored STUD into a flat slot declared for CLIP")
	}
	if _, err := r.ResolveStore(grp, "CLIP", UnknownBinType("test: caller names no carrier"), reservations.Anyone); err != nil {
		t.Fatalf("DPTH refused the DECLARED payload at its own slot: %v", err)
	}
}

// AN UNDECLARED SLOT ACCEPTS EVERYTHING. node_payloads is a restriction, not a
// whitelist that defaults closed — reversing that would close every default slot
// in the system.
func TestFlatPayloadDeclaration_UndeclaredSlotAcceptsAnything(t *testing.T) {
	t.Parallel()
	f, grp := flatPayloadStore("")
	f.effPayloads = nil
	r := &GroupResolver{DB: f}

	if _, err := r.ResolveStore(grp, "STUD", UnknownBinType("test: caller names no carrier"), reservations.Anyone); err != nil {
		t.Fatalf("an undeclared flat slot refused a store: %v", err)
	}
}
