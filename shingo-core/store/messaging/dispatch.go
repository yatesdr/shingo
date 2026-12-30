package messaging

import (
	"database/sql"
	"fmt"

	"shingo/protocol"
)

// Execer is the minimal write surface an outbox insert needs, satisfied by
// both *sql.DB and *sql.Tx. Same idiom as audit.BinUOPExecer, and here for
// the same reason: a message that must commit with the work that caused it
// has to be written on that work's transaction.
type Execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// EpochAnnounce is the addressing that tells the plant a carrier's generation
// changed. It lives in this package, below service and messaging, so both can
// take it: the manifest service announces a reset, and messaging's
// LogCorrectionSender its corrections. It is passed at construction, so no
// call site can change a generation and tell nobody. A sender addresses the stations that
// could hold the carrier where it knows them (service.announceLifecycle has the
// rule), as a broadcast makes every Edge that does not model the node log
// "process node not found"; a hand move's release (BinService.releasedFrom)
// broadcasts.
type EpochAnnounce struct {
	// Topic is the dispatch topic the outbox row is written to. Empty means
	// unwired; senders log rather than swallow.
	Topic string
	// CoreStation is this Core's station id — the envelope's sender.
	CoreStation string
}

// Wired reports whether this announcer can send.
func (a EpochAnnounce) Wired() bool { return a.Topic != "" }

// SendTo enqueues a Core→Edge message addressed to station on ex (a *sql.Tx,
// to commit with the work that caused it); protocol.StationBroadcast addresses
// every Edge (EpochAnnounce says which sender still broadcasts).
func (a EpochAnnounce) SendTo(ex Execer, subject, station string, payload any) error {
	return EnqueueDataToEdge(ex, a.Topic, subject, a.CoreStation, station, payload)
}

// BuildDataReply builds a Core→Edge data-channel reply whose correlation id is
// correlationID, and returns its encoded bytes plus the outbox msg_type: an
// ask's answer, by the ask's envelope, and an act's, by the act.
func BuildDataReply(subject, coreStation, edgeStation, correlationID string, payload any) ([]byte, string, error) {
	env, err := protocol.NewDataReply(subject, protocol.Address{Role: protocol.RoleCore, Station: coreStation},
		protocol.Address{Role: protocol.RoleEdge, Station: edgeStation}, correlationID, payload)
	if err != nil {
		return nil, "", fmt.Errorf("build the reply %s: %w", subject, err)
	}
	data, err := env.Encode()
	if err != nil {
		return nil, "", fmt.Errorf("encode the reply %s: %w", subject, err)
	}
	return data, "data.reply." + subject, nil
}

// BuildDataEnvelope builds a Core→Edge data-channel envelope and returns its
// encoded bytes plus the outbox msg_type. Split out so the two enqueue paths
// — the engine's plain send and the in-transaction send below — cannot drift
// in how they address a message.
func BuildDataEnvelope(subject, coreStation, edgeStation string, payload any) ([]byte, string, error) {
	coreAddr := protocol.Address{Role: protocol.RoleCore, Station: coreStation}
	edgeAddr := protocol.Address{Role: protocol.RoleEdge, Station: edgeStation}
	env, err := protocol.NewDataEnvelope(subject, coreAddr, edgeAddr, payload)
	if err != nil {
		return nil, "", fmt.Errorf("build data %s: %w", subject, err)
	}
	data, err := env.Encode()
	if err != nil {
		return nil, "", fmt.Errorf("encode data %s: %w", subject, err)
	}
	return data, "data." + subject, nil
}

// EnqueueToEdge is EnqueueDataToEdge for an order-channel message (a typed
// envelope, msgType such as order.update): the envelope the engine's plain
// send builds, written on ex so it commits with the write that caused it. The
// outbox row's msg_type is msgType.
func EnqueueToEdge(ex Execer, topic, msgType, coreStation, edgeStation string, payload any) error {
	coreAddr := protocol.Address{Role: protocol.RoleCore, Station: coreStation}
	edgeAddr := protocol.Address{Role: protocol.RoleEdge, Station: edgeStation}
	env, err := protocol.NewEnvelope(msgType, coreAddr, edgeAddr, payload)
	if err != nil {
		return fmt.Errorf("build %s: %w", msgType, err)
	}
	data, err := env.Encode()
	if err != nil {
		return fmt.Errorf("encode %s: %w", msgType, err)
	}
	if err := EnqueueOutbox(ex, topic, data, msgType, edgeStation); err != nil {
		return fmt.Errorf("enqueue %s: %w", msgType, err)
	}
	return nil
}

// EnqueueDataToEdge builds the envelope and writes the outbox row on ex.
//
// Pass a *sql.Tx and the message becomes part of that transaction: it is
// delivered if and only if the work that caused it commits. That is the whole
// point of writing a row rather than sending a notification — an outbox row is
// not a message, it is a record that a message is owed, and the drainer turns
// it into one after the commit by construction. Announcing after commit
// instead leaves a window where the commit lands and the process dies before
// the send, which in this system means a station that is quietly wrong with
// nothing anywhere recording that it is.
func EnqueueDataToEdge(ex Execer, topic, subject, coreStation, edgeStation string, payload any) error {
	data, msgType, err := BuildDataEnvelope(subject, coreStation, edgeStation, payload)
	if err != nil {
		return err
	}
	if err := EnqueueOutbox(ex, topic, data, msgType, edgeStation); err != nil {
		return fmt.Errorf("enqueue data %s: %w", subject, err)
	}
	return nil
}
