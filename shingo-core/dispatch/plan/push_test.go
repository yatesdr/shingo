package plan

import (
	"errors"
	"strings"
	"testing"

	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/domain"
	"shingocore/store/nodes"
)

// push_test.go — ChoosePush's answers with no slot, over a fake door: what the park
// and the cancel-return's refusal are told (RoomOnly, Err).

// unreadSlotsReader is a door with a free slot in K whose children cannot be read,
// or read as slots whose bins cannot be counted.
// Every other Reader method is the nil embedded interface, so a read the chooser
// makes beyond these panics the test.
type unreadSlotsReader struct {
	Reader
	door  *nodes.KanbanDoor
	slots []*nodes.Node
	reads int
}

func (r *unreadSlotsReader) ReadKanbanDoor(int64, int64, string, int64) (*nodes.KanbanDoor, error) {
	return r.door, nil
}
func (r *unreadSlotsReader) ListKanbanLevels(int64) ([]nodes.KanbanLevel, error) { return nil, nil }
func (r *unreadSlotsReader) GetNodeProperty(int64, string) string                { return "" }
func (r *unreadSlotsReader) ListChildNodesUnlocked(int64, domain.DigAsker) ([]*nodes.Node, error) {
	r.reads++
	if r.slots != nil {
		return r.slots, nil
	}
	return nil, errors.New("connection reset")
}
func (r *unreadSlotsReader) CountBinsByNode(int64) (int, error) {
	return 0, errors.New("connection reset")
}

// TestChoosePush_ASlotReadThatFailsIsNotRoom: the door counts a free slot of K, and the
// resolve of K's slots fails on a read. Nothing took the cart, and nothing about K's
// room was learned, so the answer is not RoomOnly and its Err carries the failure:
// the park and the cancel-return then say K cannot be resolved, not that it is full.
// The pass's memo keeps which, so the next push of the type in the pass is told the
// same without a read.
func TestChoosePush_ASlotReadThatFailsIsNotRoom(t *testing.T) {
	t.Parallel()
	k := &nodes.Node{ID: 1, Name: "K", Enabled: true, NodeTypeCode: protocol.NodeClassNGRP}
	for what, slots := range map[string][]*nodes.Node{"K's children": nil, "the bins on K's one slot": {{ID: 2, Name: "K-1", Enabled: true}}} {
		db := &unreadSlotsReader{slots: slots, door: &nodes.KanbanDoor{Loop: true, Family: "KC-45",
			Kanban: nodes.DoorLine{Group: k, FreeSlots: 1}}}
		p := NewPlanner(db, nil, nil, nil)
		refused := PushRefusals{}
		ask := PushAsk{Group: k, Source: "W2", Stated: binresolver.KnownTypeInState(7, protocol.CarrierEmpty),
			Asker: domain.Anyone, Refused: refused}
		for _, pass := range []string{"the first push", "the next push of the pass"} {
			c := p.ChoosePush(ask)
			if !c.Applies || c.Slot != nil || c.RoomOnly || c.Err == nil || !strings.Contains(c.Err.Error(), "connection reset") {
				t.Errorf("%s unread, %s: %+v; want no slot, no RoomOnly, and the read's failure in Err", what, pass, c)
			}
		}
		if db.reads != 1 {
			t.Errorf("%s unread: K's children were read %d times in the pass, want 1: the memo answers the second", what, db.reads)
		}
	}
}
