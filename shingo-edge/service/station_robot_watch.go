package service

import (
	"shingo/protocol"
	"shingoedge/store/orders"
)

// RobotWatchOrders is what the live robot feed watches for one operator
// station while its robot panel is open (www robot_stream.go): the orders its
// board draws that have a Core uuid and a status Core sends a position for
// (protocol.IsVendorTracked), keyed uuid to this Edge's order id. It reads the
// board's orders as the board does (adoptChangeoverParticipants' tiles, one
// orders.ListActiveByNodeKeys), so the panel watches exactly the cards' orders;
// a SEND BACK order at a fed press's outside is on no card and not watched.
// Four statements with no changeover. Empty, never nil, when the board draws
// none.
// PIN: TestRobotWatchOrders_TheBoardsTrackedOrdersWithAUUID
func (s *StationService) RobotWatchOrders(stationID int64) (map[string]int64, error) {
	station, err := s.db.GetLiveOperatorStation(stationID)
	if err != nil {
		return nil, err
	}
	co, err := s.db.GetActiveProcessChangeover(station.ProcessID)
	if err != nil {
		co = nil // as newStationView: no active changeover is the error case
	}
	nodes, _, _, err := s.adoptChangeoverParticipants(stationID, co)
	if err != nil {
		return nil, err
	}
	keys := make([]orders.NodeKey, 0, len(nodes))
	for _, n := range nodes {
		keys = append(keys, orders.NodeKey{ProcessNodeID: n.ID, CoreNodeName: n.CoreNodeName})
	}
	byTile, err := orders.ListActiveByNodeKeys(s.db.DB, keys)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, list := range byTile {
		for _, o := range list {
			if o.UUID != "" && protocol.IsVendorTracked(o.Status) {
				out[o.UUID] = o.ID
			}
		}
	}
	return out, nil
}
