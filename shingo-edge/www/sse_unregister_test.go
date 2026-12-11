package www

import "testing"

// TestUnregister_Idempotent_NoDoubleClosePanic: unregister can run twice for
// one client (fanOut evicts it, then HandleSSE's deferred unregister fires on
// the closed channel), and the second call is a no-op, not a panic.
func TestUnregister_Idempotent_NoDoubleClosePanic(t *testing.T) {
	t.Parallel()
	h := NewEventHub()
	// Both queues, as HandleSSE builds them: unregister closes each, and a
	// nil channel would panic there rather than exercising the double-close
	// guard this test is about.
	c := &sseClient{events: make(chan SSEEvent, 1), lossy: make(chan SSEEvent, 1)}
	h.register(c)

	h.unregister(c)
	h.unregister(c) // second unregister must not panic on the already-closed channel
}
