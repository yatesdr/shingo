package engine

import (
	"shingo/protocol"
	"shingocore/service"
)

// WriteGroupLayout is the group pop-up's layout save (service
// NodeService.WriteGroupLayout) under the scanner's lock, then the group's lane
// gate lock, so neither a scan nor the group's release pass reads the group
// while its layout changes. A node it takes from another group is not under that
// group's lane gate (lockorder: one lane gate a goroutine); the store's lane
// locks and the release hand's re-read (store.ConfirmReleaseDrop) keep that
// group's pass off it. A save that wrote tells the audit and the pages each node
// it changed (EventNodeUpdated), and the Edges that their node lists changed.
// force is the confirm of a removal the kanban guard held.
// PIN: TestApiWriteGroupLayout_TheSaveAndItsRefusals
func (e *Engine) WriteGroupLayout(w service.GroupLayoutWrite, force bool) (*service.LayoutSaved, error) {
	var saved *service.LayoutSaved
	var err error
	e.door(func() {
		write := func() { saved, err = e.nodeService.WriteGroupLayout(w, force) }
		if e.dispatcher == nil {
			write()
			return
		}
		e.dispatcher.WithLaneGate(w.GroupID, write)
	})
	if err != nil {
		return nil, err
	}
	if saved.Unchecked != nil {
		e.logFn("engine: group %s layout saved, the orders bound to what it moved not read again: %v", saved.Group, saved.Unchecked)
	}
	e.emitNodeChange(w.GroupID, saved.Group, "layout saved")
	for _, n := range saved.Changed {
		e.emitNodeChange(n.ID, n.Name, n.Action)
	}
	if saved.Structural {
		// The Edge refreshes its node cache on any structure change and only
		// logs the action. A send that fails is logged: the feeds' push
		// (NodeService.nodesWritten, service.FeedDoors) carries the lists too.
		if err := e.SendDataToEdge(protocol.SubjectNodeStructureChanged, protocol.StationBroadcast,
			&protocol.NodeStructureChanged{NodeName: saved.Group, Action: "reparented"}); err != nil {
			e.logFn("engine: group %s layout saved, structure change not sent: %v", saved.Group, err)
		}
	}
	return saved, nil
}
