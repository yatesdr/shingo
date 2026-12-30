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
// table; the composition root scopes it to the order-channel types
// (buildProtocolRouter). The row is written after the handler returns, so a run
// cut by a crash or a stop leaves none and the redelivery runs again: each gated
// handler should be safe to run twice (dispatch/run_twice_docker_test.go). A row
// drops the message (dbg logs the replay when set); a nil envelope or an empty
// ID forwards. A row that cannot be read says neither, so hold keeps the message
// until the read answers (messaging.Client.Hold); one that cannot be written is
// only logged. It assumes one envelope at a time, as Core reads the orders topic;
// a handler a re-configure's Close gave up on runs beside the new reader.
// PIN: TestCoreHandler_AMessageOutlastsAFailedDedupRead (messaging)
// PIN: TestCoreHandler_AnOrderCutInHalfIsCreatedOnceAfterRedelivery
// PIN: TestCoreReadsTheOrdersTopicOnOneReader
func NewInboxDedup(db *store.DB, hold func(what string, err error, try func() error),
	dbg func(string, ...any)) router.Middleware {
	return func(env *protocol.Envelope, _ any, next func()) {
		if env == nil || env.ID == "" {
			next()
			return
		}
		seen, err := db.InboundSeen(env.ID)
		if err != nil {
			hold("inbox_dedup: read "+env.ID+" ("+env.Type+")", err, func() error {
				seen, err = db.InboundSeen(env.ID)
				return err
			})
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
