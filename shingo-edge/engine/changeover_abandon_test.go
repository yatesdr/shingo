package engine

import (
	"encoding/json"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store"
)

// changeover_abandon_test.go — the outbox helpers other tests share.

func drainAbandonOutbox(t *testing.T, db *store.DB) {
	t.Helper()
	pending, _ := db.ListPendingOutbox(100)
	for _, m := range pending {
		_ = db.AckOutbox(m.ID)
	}
}

// decodeCancel unwraps an outbox OrderCancel envelope.
func decodeCancel(t *testing.T, db *store.DB) []protocol.OrderCancel {
	t.Helper()
	var out []protocol.OrderCancel
	for _, msg := range findOutboxByType(t, db, protocol.TypeOrderCancel) {
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(msg.Payload, &env), "unmarshal envelope")
		var oc protocol.OrderCancel
		testutil.MustNoErr(t, env.DecodePayload(&oc), "decode OrderCancel")
		out = append(out, oc)
	}
	return out
}
