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

// TestChecksLate_IsWhetherCoreTakesAnyAct: a Core that takes a press as a row of
// the station's log, of whatever kind, checks one that comes late, and one that
// takes none does not. So does the word the run before kept. With no word at all
// it is what the held list shows.
func TestChecksLate_IsWhetherCoreTakesAnyAct(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name      string
		ack       *protocol.EdgeHeartbeatAck
		namesLoad bool
		want      bool
	}{
		{"it takes one kind", &protocol.EdgeHeartbeatAck{Asks: protocol.AskKinds(), Acts: []string{protocol.AskBinLoad}}, false, true},
		{"it takes none, and an older held list names a load", &protocol.EdgeHeartbeatAck{Asks: protocol.AskKinds()}, true, false},
		{"no word, and the held list names a load", nil, true, true},
		{"no word, and it names none", nil, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var row store.FeedCopy
			keeps := func(f store.FeedCopy) error { row = f; return nil }
			l := New(time.Now, keeps, func() bool { return c.namesLoad })
			if c.ack != nil {
				l.Ack(c.ack, time.Now(), time.Time{})
				testutil.MustNoErr(t, l.Keep(), "the word's row")
			}
			next := New(time.Now, keeps, func() bool { return c.namesLoad })
			if c.ack != nil {
				testutil.MustNoErr(t, next.Restore(row.Body), "the next run reads it")
			}
			if now, later := l.ChecksLate(), next.ChecksLate(); now != c.want || later != c.want {
				t.Errorf("checks a late press: %v, and after a restart %v, want %v", now, later, c.want)
			}
		})
	}
}
