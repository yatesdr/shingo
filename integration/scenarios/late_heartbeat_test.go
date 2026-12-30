//go:build docker

package scenarios

import (
	"fmt"
	"testing"
	"time"

	"shingo/protocol"

	"shingoedge/store/stationlog"
)

// TestScenario_LastCount_AHeartbeatTriedAcrossTheReconnect: the link comes back
// while the station still tries a heartbeat it made late ago, and its pages wait
// behind it (messaging.Heartbeater.withBody). Core's count is placed where it was
// made, and a count the line made 15 s before it is refused, whatever the
// heartbeat waited: its time is no reading of the station's clock.
// cost: about 9 s: 4 leaves, each its own Core, Edge and databases: the wait is on the wire between the two.
func TestScenario_LastCount_AHeartbeatTriedAcrossTheReconnect(t *testing.T) {
	t.Parallel()
	for _, lineFirst := range []bool{false, true} {
		for _, late := range []time.Duration{0, 31 * time.Second} {
			t.Run(fmt.Sprintf("a count at the line first %v, the heartbeat made %v before", lineFirst, late), func(t *testing.T) {
				t.Parallel()
				c := newLastCountCell(t)
				c.stampedStrokes(1, c.base.Add(time.Minute-cutBefore))
				c.cutRow(stationlog.KindCoreNotHeard, c.base.Add(150*time.Second-cutBefore))
				c.stampedStrokes(1, c.base.Add(-12*time.Second))
				c.stampedStrokes(1, c.base.Add(-6*time.Second))
				if lineFirst {
					c.countAtTheLine(35)
				}
				c.countAtCore(30, time.Now().Add(15*time.Second))
				c.stampedStrokes(4, c.base.Add(time.Minute))

				env, err := protocol.NewDataEnvelope(protocol.SubjectEdgeHeartbeat,
					protocol.Address{Role: protocol.RoleEdge, Station: "edge.test"}, protocol.Address{Role: protocol.RoleCore},
					c.edge.Engine.HeartbeatBody())
				mustNil(t, err, "the heartbeat")
				env.Timestamp = env.Timestamp.Add(-late)
				c.edge.Engine.SentToCore(protocol.SubjectEdgeHeartbeat, env.ID)
				mustNil(t, c.edge.Engine.SendEnvelope(env), "the heartbeat")
				// A plant's goes past the outbox: ahead of all that waits there.
				_, err = c.edge.DB.Exec(`UPDATE outbox SET id = (SELECT min(id) - 1 FROM outbox)
					WHERE id = (SELECT max(id) FROM outbox)`)
				mustNil(t, err, "the heartbeat goes first")
				c.cutRow(stationlog.KindCoreHeard, c.base.Add(10*time.Minute))
				c.settle()
				c.wantCount("the link back", 26, "Core's 30 is the last count, and the line used 4 after it")
			})
		}
	}
}
