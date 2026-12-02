package messaging

import (
	"shingo/protocol"

	"shingocore/dispatch"
)

// Dispatcher is the narrow dispatch surface CoreHandler depends on, declared
// here so *dispatch.Dispatcher satisfies it structurally. Its seven methods
// are the seven order message types CoreHandler receives on the orders topic;
// a new one needs a method here. The narrow interface lets a test hand
// CoreHandler a fake (dispatcher_test.go's fakeDispatcher) instead of the full
// *dispatch.Dispatcher, which owns the database, the fleet and the tracker.
type Dispatcher interface {
	HandleOrderRequest(env *protocol.Envelope, p *protocol.OrderRequest)
	HandleOrderCancel(env *protocol.Envelope, p *protocol.OrderCancel)
	HandleOrderReceipt(env *protocol.Envelope, p *protocol.OrderReceipt)
	HandleOrderRedirect(env *protocol.Envelope, p *protocol.OrderRedirect)
	HandleOrderIngest(env *protocol.Envelope, p *protocol.OrderIngestRequest)
	HandleComplexOrderRequest(env *protocol.Envelope, p *protocol.ComplexOrderRequest)
	HandleOrderRelease(env *protocol.Envelope, p *protocol.OrderRelease)
}

// Compile-time check that *dispatch.Dispatcher satisfies Dispatcher: a
// renamed or dropped order handler fails here, by name, rather than at the
// composition root's NewCoreHandler call.
var _ Dispatcher = (*dispatch.Dispatcher)(nil)
