// Package middleware holds Core's router middlewares that gate inbound
// dispatch: the inbox dedup of the order-channel envelopes.
package middleware

import (
	"log"

	"shingo/protocol"
	"shingo/protocol/router"
	"shingocore/store"
)

// NewInboxDedup returns a router.Middleware that gates dispatch on the inbox
// table; the composition root scopes it to the seven order-channel types
// (buildProtocolRouter). The row is written after the handler returns, so a
// run cut by a crash or a stop leaves none and the redelivery runs again: each
// gated handler should be safe to run twice (dispatch/run_twice_docker_test.go).
// A row drops the message (dbg logs the replay when set), and so does a row
// that cannot be read, which forwarded would rerun a handled one; a nil
// envelope or an empty ID forwards. It holds while one reader runs one envelope
// at a time, as Core reads the orders topic; a handler a re-configure's Close
// gave up on runs beside the new reader (messaging.Client.Close).
// PIN: TestCoreHandler_AnOrderCutInHalfIsCreatedOnceAfterRedelivery
// PIN: TestCoreReadsTheOrdersTopicOnOneReader
func NewInboxDedup(db *store.DB, dbg func(string, ...any)) router.Middleware {
	return func(env *protocol.Envelope, _ any, next func()) {
		if env == nil || env.ID == "" {
			next()
			return
		}
		seen, err := db.InboundSeen(env.ID)
		if err != nil {
			log.Printf("inbox_dedup: read %s: %v", env.ID, err)
			return
		}
		if seen {
			if dbg != nil {
				dbg("duplicate inbound ignored: id=%s type=%s from=%s", env.ID, env.Type, env.Src.Station)
			}
			return
		}
		next()
		if _, err := db.RecordInboundMessage(env.ID, env.Type); err != nil {
			log.Printf("inbox_dedup: record %s after its handler: %v (a repeat of it is handled again)", env.ID, err)
		}
	}
}
