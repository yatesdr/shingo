package router

import "shingo/protocol"

// ReadEphemeral is the delivery for a reader of the ephemeral topic
// (protocol/ephemeral.go): a message accept takes, of a type r has a handler
// for, is dispatched through r by its type. protocol.DecodeEphemeral drops
// every other message without a log line: a bad signature, one past its exp,
// one addressed elsewhere, and a type this side does not read (Core reads its
// own robot.positions back off the topic, every Edge every other Edge's
// watch); no ingestor counts an expired drop. r's own decode still logs a body
// that does not decode: on this topic that is a peer's bug. r is a router of
// its own, not the durable topics' protocol router: register on it the
// ephemeral types this side reads (protocol.EphemeralTypes).
// PIN: TestReadEphemeral_DispatchesWhatThisSideReadsAndNothingElse
func ReadEphemeral(signingKey []byte, accept protocol.FilterFunc, r *Router[string]) func(data []byte) {
	filter := func(h *protocol.RawHeader) bool {
		return r.Has(h.Type) && (accept == nil || accept(h))
	}
	return func(data []byte) {
		if env, ok := protocol.DecodeEphemeral(data, signingKey, filter); ok {
			r.Dispatch(env, env.Type)
		}
	}
}
