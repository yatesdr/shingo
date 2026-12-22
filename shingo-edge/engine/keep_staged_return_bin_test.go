package engine

import (
	"encoding/json"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store"
)

// sentMoves is every move request in the outbox, by its source node.
func sentMoves(t *testing.T, db *store.DB) map[string][]protocol.OrderRequest {
	t.Helper()
	return sentRequests(t, db, protocol.OrderTypeMove)
}

// sentRequests is every order request of type typ in the outbox, by its
// source node.
func sentRequests(t *testing.T, db *store.DB, typ protocol.OrderType) map[string][]protocol.OrderRequest {
	t.Helper()
	out := map[string][]protocol.OrderRequest{}
	for _, m := range findOutboxByType(t, db, protocol.TypeOrderRequest) {
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "envelope")
		var req protocol.OrderRequest
		testutil.MustNoErr(t, env.DecodePayload(&req), "order request")
		if req.OrderType == typ {
			out[req.SourceNode] = append(out[req.SourceNode], req)
		}
	}
	return out
}
