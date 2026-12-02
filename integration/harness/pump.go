package harness

import (
	"fmt"

	"shingo/protocol/outbox"
)

// pump drains an outbox once: every pending message is published through
// the supplied Publisher and acked. It returns the count of messages taken,
// a failed publish included.
//
// It is protocol/outbox's Drainer.drain run once, synchronously, so a test's
// assertions are deterministic; it has no dead-letter branch and no timer. A
// failed publish (memPublisher.FailNext) spends a retry and stays pending for
// the next pump. debugTag names the direction in a panic's message.
func pump(store outbox.Store, publisher outbox.Publisher, debugTag string) int {
	msgs, err := store.ListPendingOutbox(100)
	if err != nil {
		panic(fmt.Errorf("%s pump: ListPendingOutbox: %w", debugTag, err))
	}
	for _, msg := range msgs {
		if err := publisher.Publish(msg.Topic, msg.Payload); err != nil {
			// In-memory publish only fails when FailNext is set. Increment
			// retries to mirror what the production drainer would do; the
			// caller can pump again once it's cleared the failure.
			if rerr := store.IncrementOutboxRetries(msg.ID); rerr != nil {
				panic(fmt.Errorf("%s pump: IncrementOutboxRetries: %w", debugTag, rerr))
			}
			continue
		}
		if err := store.AckOutbox(msg.ID); err != nil {
			panic(fmt.Errorf("%s pump: AckOutbox: %w", debugTag, err))
		}
	}
	return len(msgs)
}

// pumpAll drains both outboxes alternately until both are empty in the
// same iteration, or maxIter iterations have run (deadlock guard).
// Returns the total messages delivered across all iterations.
//
// Why alternate: a Core handler can enqueue a reply (Core → Edge) while
// processing an inbound (Edge → Core) message, and Edge can do the
// same. A single one-direction drain doesn't catch these reply chains,
// so we keep pumping until both sides are quiet.
func pumpAll(edgeStore outbox.Store, edgePub outbox.Publisher,
	coreStore outbox.Store, corePub outbox.Publisher, maxIter int) int {
	if maxIter <= 0 {
		maxIter = 100
	}
	total := 0
	for i := 0; i < maxIter; i++ {
		edgeN := pump(edgeStore, edgePub, "edge→core")
		coreN := pump(coreStore, corePub, "core→edge")
		total += edgeN + coreN
		if edgeN == 0 && coreN == 0 {
			return total
		}
	}
	panic(fmt.Errorf("pumpAll: did not settle after %d iterations (likely a reply loop bug; total delivered=%d)",
		maxIter, total))
}
