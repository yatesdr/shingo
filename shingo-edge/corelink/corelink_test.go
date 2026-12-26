package corelink

import (
	"errors"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store"
)

// TestCoreSays_AWriteThatFailedIsTriedAgain: the row is what a restart reads,
// so a word it does not hold is written by the next ack that says it.
func TestCoreSays_AWriteThatFailedIsTriedAgain(t *testing.T) {
	t.Parallel()
	full := errors.New("the disk is full")
	wrote, disk := 0, full
	l := New(time.Now, func(store.FeedCopy) error {
		if disk == nil {
			wrote++
		}
		return disk
	}, func() bool { return false })
	says := &protocol.EdgeHeartbeatAck{Asks: []string{protocol.AskBinLoad}}
	l.Ack(says, time.Now(), time.Time{})
	if err := l.Keep(); !errors.Is(err, full) {
		t.Fatalf("a write that failed = %v, want it said", err)
	}
	disk = nil
	for range 2 {
		l.Ack(says, time.Now(), time.Time{})
		testutil.MustNoErr(t, l.Keep(), "the next acks")
	}
	if wrote != 1 {
		t.Errorf("the two acks after a failed write wrote %d rows, want 1", wrote)
	}
}
