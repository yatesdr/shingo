//go:build docker

package dispatch

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
)

// release_echo_docker_test.go — the echo (S3). An Edge that sends
// OrderRelease.StationWait names the station wait the release is for; Core
// applies it only when the order's wait_index points at that station wait,
// parked there or driving to it. Anything else does nothing, with no error;
// a staged order is re-announced (OrderStaged) at the wait Core holds.

// stagedReplies lists the OrderStaged re-announcements enqueued for one order,
// as "station:N" or "lane".
func stagedReplies(t *testing.T, db *store.DB, uuid string) []string {
	t.Helper()
	msgs, err := db.ListPendingOutbox(500)
	testutil.MustNoErr(t, err, "list outbox")
	var out []string
	for _, m := range msgs {
		if m.MsgType != protocol.TypeOrderStaged {
			continue
		}
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "unmarshal envelope")
		var p protocol.OrderStaged
		testutil.MustNoErr(t, json.Unmarshal(env.Payload, &p), "unmarshal order.staged")
		if p.OrderUUID != uuid {
			continue
		}
		if p.StationWait != nil {
			out = append(out, fmt.Sprintf("%s:%d", p.WaitKind, *p.StationWait))
		} else {
			out = append(out, p.WaitKind)
		}
	}
	return out
}

// echoOutcome presses RELEASE once with the given echo and reads back what it
// did, including any OrderStaged re-announcement.
func (r releaseRig) echoOutcome(t *testing.T, uuid string, echo int) string {
	t.Helper()
	appendsBefore := len(r.backend.ReleaseCalls())
	errsBefore := len(orderErrorCodes(t, r.db, uuid))
	stagedBefore := len(stagedReplies(t, r.db, uuid))
	r.d.HandleOrderRelease(r.d.syntheticEnvelope("line-1"), &protocol.OrderRelease{OrderUUID: uuid, StationWait: &echo})
	o, err := r.db.GetOrderByUUID(uuid)
	testutil.MustNoErr(t, err, "reload")
	return fmt.Sprintf("appends=%d wait_index=%d status=%s errors=[%s] restaged=[%s]",
		len(r.backend.ReleaseCalls())-appendsBefore, o.WaitIndex, o.Status,
		strings.Join(orderErrorCodes(t, r.db, uuid)[errsBefore:], ","),
		strings.Join(stagedReplies(t, r.db, uuid)[stagedBefore:], ","))
}

func TestReleaseEcho(t *testing.T) {
	t.Parallel()
	laneThenStation := []resolvedStep{
		{Action: protocol.ActionWait, Node: "SYN-LANE-PT", WaitKind: WaitKindLane},
		vsPick("SYN-LANE-SLOT"), vsDrop("SYN-STAGE"),
		rlWait("SYN-PRESS", WaitKindStation), vsPick("SYN-STAGE"), vsDrop("SYN-PRESS"),
	}
	for _, c := range []struct {
		name      string
		status    protocol.Status
		waitIndex int
		steps     []resolvedStep
		echo      int
		want      string
	}{
		{"staged at its first station wait, echo 0: released", StatusStaged, 0, rlChangeoverLeg(), 0,
			"appends=1 wait_index=1 status=in_transit errors=[] restaged=[]"},
		{"staged at tooling done, echo 1: released", StatusStaged, 1, rlChangeoverLeg(), 1,
			"appends=1 wait_index=2 status=in_transit errors=[] restaged=[]"},
		{"driving to its first wait, echo 0: released early", StatusInTransit, 0, rlChangeoverLeg(), 0,
			"appends=1 wait_index=1 status=in_transit errors=[] restaged=[]"},
		// N-a: released at "ready", driving to "tooling done", and pressed again
		// for the wait it already left.
		{"driving to tooling done, echo 0 (a repeat): no-op", StatusInTransit, 1, rlChangeoverLeg(), 0,
			"appends=0 wait_index=1 status=in_transit errors=[] restaged=[]"},
		// The Edge names a wait Core has left: nothing goes, and the Edge is told
		// where the robot is.
		{"staged at tooling done, echo 0: no-op, re-staged at 1", StatusStaged, 1, rlChangeoverLeg(), 0,
			"appends=0 wait_index=1 status=staged errors=[] restaged=[station:1]"},
		// Core released its own lane wait first; the station's first wait is
		// wait_index 1 and station wait 0.
		{"past a lane wait, driving to station wait 0: released early", StatusInTransit, 1, laneThenStation, 0,
			"appends=1 wait_index=2 status=in_transit errors=[] restaged=[]"},
		{"staged at a lane wait, echo 0: no-op, re-staged at the lane wait", StatusStaged, 0, laneThenStation, 0,
			"appends=0 wait_index=0 status=staged errors=[] restaged=[lane]"},
	} {
		c := c
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newReleaseRig(t)
			rlLeg(t, r.db, "echo-leg", c.status, c.waitIndex, string(mustJSON(t, c.steps)))
			if got := r.echoOutcome(t, "echo-leg", c.echo); got != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}

// TestReleaseEcho_ACopyForAWaitTheRobotLeftReleasesNothing: the station's
// RELEASE twice for one station wait, the copy under another envelope id and
// with another count, as an Edge that heard no answer sends it. Core releases
// the wait once. The copy, whether the robot is still driving to its next wait
// or parked there, appends nothing, writes no count and is not refused; parked,
// the station is told the wait the robot stands at.
func TestReleaseEcho_ACopyForAWaitTheRobotLeftReleasesNothing(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		parked bool // the robot has reached its next station wait
		want   string
	}{
		{"driving to its next wait", false, "appends=0 wait_index=1 status=in_transit errors=[] restaged=[] bin=0"},
		{"parked at its next wait", true, "appends=0 wait_index=1 status=staged errors=[] restaged=[station:1] bin=0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newReleaseRig(t)
			const uuid = "copy-leg"
			line := prNode(t, r.db, "SYN-PRESS")
			leg := rlLeg(t, r.db, uuid, StatusStaged, 0, string(mustJSON(t, rlChangeoverLeg())))
			bin := testdb.CreateBinAtNode(t, r.db, "PART-A", line.ID, "SYN-COPY-BIN")
			testdb.ClaimBinForTest(t, r.db, bin.ID, leg.ID)
			_, err := r.db.Exec(`UPDATE orders SET source_node=$1 WHERE id=$2`, line.Name, leg.ID)
			testutil.MustNoErr(t, err, "the line the count is about")

			release := func(envID string, count int, kind protocol.UOPDispositionKind) {
				env, wait := r.d.syntheticEnvelope("line-1"), 0
				env.ID = envID
				r.d.HandleOrderRelease(env, &protocol.OrderRelease{OrderUUID: uuid, StationWait: &wait, RemainingUOP: &count,
					Disposition: &protocol.UOPDisposition{Kind: kind, Count: count}, CalledBy: "SYN-OPERATOR"})
			}
			release("env-first", 0, protocol.DispositionReleaseEmpty)
			moved := prReload(t, r.db, leg.ID)
			if n := len(r.backend.ReleaseCalls()); n != 1 || moved.WaitIndex != 1 || moved.Status != StatusInTransit {
				t.Fatalf("fixture: the first release appended %d segments and left the leg %s at wait index %d, want 1, in_transit at 1",
					n, moved.Status, moved.WaitIndex)
			}
			if c.parked {
				testutil.MustNoErr(t, r.d.lifecycle.MarkStaged(moved, "fleet", protocol.OrderUpdate{}), "the robot parks at its next wait")
			}
			staged := len(stagedReplies(t, r.db, uuid))

			release("env-copy", 20, protocol.DispositionReleasePartial)

			o := prReload(t, r.db, leg.ID)
			b, err := r.db.GetBin(bin.ID)
			testutil.MustNoErr(t, err, "the bin")
			got := fmt.Sprintf("appends=%d wait_index=%d status=%s errors=[%s] restaged=[%s] bin=%d",
				len(r.backend.ReleaseCalls())-1, o.WaitIndex, o.Status, strings.Join(orderErrorCodes(t, r.db, uuid), ","),
				strings.Join(stagedReplies(t, r.db, uuid)[staged:], ","), b.UOPRemaining)
			if got != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}
