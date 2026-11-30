package store

import (
	"database/sql"

	"shingo/protocol"
	"shingocore/store/messaging"
	"shingocore/store/orders"
)

// order_tell.go queues the station's tell with the write it reports. Every
// write Core tells an order's station about (a status, a changed robot, a
// changed wait while the order waits) queues one order.update on that write's
// own transaction, built from the row the statement read back (orders.Told)
// with the version it bumped, so the outbox row commits iff the write does.
// The dedicated messages (order.staged, order.delivered, order.error,
// order.cancelled, order.skipped, the waybill, the ack) carry the facts a
// status does not; this tell is the status.

// stationTells is where a tell is queued: the dispatch topic and this Core's
// station, the envelope's sender.
type stationTells struct {
	topic       string
	coreStation string
}

// SetStationTells names the topic and Core station every order's station tell
// is queued under. Set once by the engine when it starts. A store with none set
// (a tool, a store test) queues no tell.
func (db *DB) SetStationTells(topic, coreStation string) {
	db.tells.Store(&stationTells{topic: topic, coreStation: coreStation})
}

// queueTellTx queues the order's station tell on tx, from the row the write
// read back and the facts the row does not hold (tmpl: the sentence, the ETA,
// the fault clock). detail is the write's own history sentence, used when tmpl
// names none.
//
// Nothing is queued for an order no station holds: one with no requester (no
// station and no Core actor) or no edge uuid, or one its station has no row
// for (station_unaware). A Core actor's order is told at the actor's name, a
// row nobody reads. The queue fields ride only while the order waits: an empty
// one on the wire reads as absent.
func (db *DB) queueTellTx(tx *sql.Tx, told orders.Told, tmpl protocol.OrderUpdate, detail string) error {
	t := db.tells.Load()
	if t == nil || t.topic == "" || told.EdgeUUID == "" || told.Requester() == "" || told.StationUnaware {
		return nil
	}
	u := tmpl
	u.OrderUUID = told.EdgeUUID
	u.Status = string(told.Status)
	u.RobotID = told.RobotID
	u.QueueReason, u.QueueCode = "", ""
	if protocol.IsWaiting(told.Status) {
		u.QueueReason, u.QueueCode = told.QueueReason, told.QueueCode
	}
	u.Version = told.Version
	if u.Detail == "" {
		u.Detail = detail
	}
	return messaging.EnqueueToEdge(tx, t.topic, protocol.TypeOrderUpdate, t.coreStation, told.Requester(), &u)
}
