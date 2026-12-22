package messaging

import (
	"log"
	"time"

	"github.com/segmentio/kafka-go"
)

// backlog.go: what waited on a topic while Core was away. A CANCEL sent then is
// behind its REQUEST, so Core should read all that waited before it sends a
// robot for any of it (CatchingUp; dispatch's acquireBorn and the scanner's
// passes ask it).

// catchUpLimit is the longest robots wait for the backlog, on the wall clock: a
// broker that goes away partway through would otherwise hold them for good.
const catchUpLimit = 30 * time.Second

// backlog is one reader's, by partition: the offset after the last message that
// waited when the reader took its first one, 0 once that message is handled.
// The broker names that offset on each message, so no clock is compared.
type backlog map[int]int64

// takeBacklog counts msg, about to be handled, against b, and reports whether
// it is the last of what waited. A reader's first message with others behind it
// starts the wait; one that waited alone starts none, and ends one that an
// earlier reader lost its broker in.
func (c *Client) takeBacklog(b backlog, msg kafka.Message) (last bool) {
	end, seen := b[msg.Partition]
	if !seen {
		if c.CatchingUp() {
			end = msg.HighWaterMark
		}
		if waited := msg.HighWaterMark - msg.Offset; waited > 1 {
			end = msg.HighWaterMark
			log.Printf("messaging: %d messages waited on %s; no robot is sent for a request until they are read", waited, msg.Topic)
			c.catchingUpUntil.Store(time.Now().Add(c.catchUpWait).UnixNano())
		}
		b[msg.Partition] = end
	}
	if end == 0 || msg.Offset+1 < end {
		return false
	}
	b[msg.Partition] = 0
	for _, left := range b {
		if left != 0 {
			return false
		}
	}
	return true
}

// caughtUp ends the wait and asks for the pass that sends what waited on it.
func (c *Client) caughtUp() {
	c.catchingUpUntil.Store(0)
	if c.CaughtUp != nil {
		c.CaughtUp()
	}
}

// CatchingUp reports whether Core is still reading what waited for it, for at
// most catchUpLimit.
// PIN: TestReadLoop_CatchingUpUntilWhatWaitedIsRead
func (c *Client) CatchingUp() bool {
	until := c.catchingUpUntil.Load()
	return until != 0 && time.Now().UnixNano() < until
}
