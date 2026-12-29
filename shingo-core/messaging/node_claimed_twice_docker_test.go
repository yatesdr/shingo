//go:build docker

package messaging

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store/nodes"
	"shingocore/store/plantclaims"
)

// What Core says of a node two stations name: to a person on the Edges page
// (the flags), and to each Edge (the node list). One node, one station: a
// second station's claim, position or paired node on a node another station
// holds is refused, and a double claim made before that rule is kept and
// flagged.

const (
	ctA, ctB         = "edge.ct-a", "edge.ct-b"
	ctAName, ctBName = "Line A", "Line B"
)

// claimedTwiceCore is Core with two named stations, two physical nodes, a
// group and the one member of the group.
func claimedTwiceCore(t *testing.T) (*CoreDataService, *feedsPinResponder) {
	t.Helper()
	db := testdb.Open(t)
	for uid, name := range map[string]string{ctA: ctAName, ctB: ctBName} {
		_, err := db.EnrollEdge(uid, name)
		testutil.MustNoErr(t, err, "enroll "+uid)
	}
	ngrp, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "the group type")
	node := func(n *nodes.Node) *nodes.Node {
		n.Enabled = true
		testutil.MustNoErr(t, db.CreateNode(n), "create "+n.Name)
		return n
	}
	node(&nodes.Node{Name: "CT-N1"})
	node(&nodes.Node{Name: "CT-N2"})
	grp := node(&nodes.Node{Name: "CT-GRP", IsSynthetic: true, NodeTypeID: &ngrp.ID})
	node(&nodes.Node{Name: "CT-M1", ParentID: &grp.ID})
	resp := &feedsPinResponder{}
	return NewCoreDataService(db, resp, service.EpochAnnounce{}), resp
}

// reportNames sends the report of one process from station: claims are the
// nodes its one style claims, paired the node its first claim is paired with,
// positions the seats no claim names.
func reportNames(svc *CoreDataService, station, process string, claims []string, paired string, positions ...string) {
	st := styleSpec{name: "A", active: true}
	for i, n := range claims {
		c := claimSpec{node: n, payload: "PC-A", allowed: []string{"PC-A"}}
		if i == 0 {
			c.paired = paired
		}
		st.claims = append(st.claims, c)
	}
	r := digestedReport(process, station+process+paired, []styleSpec{st})
	r.Positions = positions
	svc.HandlePlantClaims(feedsPinEnv(station), r)
}

// TestEdgeFeedFlags_ANodeTwoStationsName pins what the Edges page flags for a
// node two stations name. A physical node another station holds, by a claim
// (its own position or a paired one) or a position, is refused to the second
// station, whose row names the node and its holder; the first's row says
// nothing. A double claim made before the rule, two positions included, is
// flagged on both rows, one line, the same. A group, and two processes of one
// Edge (claims or positions), are flagged nowhere.
func TestEdgeFeedFlags_ANodeTwoStationsName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		make         func(t *testing.T, svc *CoreDataService)
		wantA, wantB []string
	}{
		{name: "two claims", wantA: []string{}, wantB: []string{ctRefused("CT-N1")}, make: func(_ *testing.T, svc *CoreDataService) {
			reportNames(svc, ctA, "PA", []string{"CT-N1"}, "")
			reportNames(svc, ctB, "PB", []string{"CT-N1"}, "")
		}},
		{name: "a claim and a position", wantA: []string{}, wantB: []string{ctRefused("CT-N1")}, make: func(_ *testing.T, svc *CoreDataService) {
			reportNames(svc, ctA, "PA", []string{"CT-N1"}, "")
			reportNames(svc, ctB, "PB", nil, "", "CT-N1")
		}},
		{name: "a position and a claim", wantA: []string{}, wantB: []string{ctRefused("CT-N1")}, make: func(_ *testing.T, svc *CoreDataService) {
			reportNames(svc, ctA, "PA", nil, "", "CT-N1")
			reportNames(svc, ctB, "PB", []string{"CT-N1"}, "")
		}},
		{name: "a paired position and a claim", wantA: []string{}, wantB: []string{ctRefused("CT-N1")}, make: func(_ *testing.T, svc *CoreDataService) {
			reportNames(svc, ctA, "PA", []string{"CT-N2"}, "CT-N1")
			reportNames(svc, ctB, "PB", []string{"CT-N1"}, "")
		}},
		{name: "a claim and a paired position", wantA: []string{}, wantB: []string{ctRefused("CT-N1")}, make: func(_ *testing.T, svc *CoreDataService) {
			reportNames(svc, ctA, "PA", []string{"CT-N1"}, "")
			reportNames(svc, ctB, "PB", []string{"CT-N2"}, "CT-N1")
		}},
		{name: "a group member, which is physical", wantA: []string{}, wantB: []string{ctRefused("CT-M1")}, make: func(_ *testing.T, svc *CoreDataService) {
			reportNames(svc, ctA, "PA", []string{"CT-M1"}, "")
			reportNames(svc, ctB, "PB", []string{"CT-M1"}, "")
		}},
		{name: "a double claim made before the rule", wantA: []string{ctFlag("CT-N1")}, wantB: []string{ctFlag("CT-N1")},
			make: func(t *testing.T, svc *CoreDataService) {
				reportNames(svc, ctA, "PA", []string{"CT-N1"}, "")
				testdb.MirrorBeforeOneStation(t, svc.db, ctA, func() { reportNames(svc, ctB, "PB", []string{"CT-N1"}, "") })
				// Each sends its report again, as it does when asked: both stand.
				reportNames(svc, ctB, "PB", []string{"CT-N1"}, "")
				reportNames(svc, ctA, "PA", []string{"CT-N1"}, "")
			}},
		{name: "two positions", wantA: []string{}, wantB: []string{ctRefused("CT-N1")}, make: func(_ *testing.T, svc *CoreDataService) {
			reportNames(svc, ctA, "PA", nil, "", "CT-N1")
			reportNames(svc, ctB, "PB", nil, "", "CT-N1")
		}},
		{name: "two positions made before the rule", wantA: []string{ctFlag("CT-N1")}, wantB: []string{ctFlag("CT-N1")},
			make: func(t *testing.T, svc *CoreDataService) {
				reportNames(svc, ctA, "PA", nil, "", "CT-N1")
				testdb.MirrorBeforeOneStation(t, svc.db, ctA, func() { reportNames(svc, ctB, "PB", nil, "", "CT-N1") })
				reportNames(svc, ctB, "PB", nil, "", "CT-N1")
			}},
		{name: "two positions of one Edge", wantA: []string{}, wantB: []string{}, make: func(_ *testing.T, svc *CoreDataService) {
			reportNames(svc, ctA, "PA", nil, "", "CT-N1")
			reportNames(svc, ctA, "PA2", nil, "", "CT-N1")
		}},
		{name: "a group", wantA: []string{}, wantB: []string{}, make: func(_ *testing.T, svc *CoreDataService) {
			reportNames(svc, ctA, "PA", []string{"CT-GRP"}, "")
			reportNames(svc, ctB, "PB", []string{"CT-GRP"}, "")
		}},
		{name: "two processes of one Edge", wantA: []string{}, wantB: []string{}, make: func(_ *testing.T, svc *CoreDataService) {
			reportNames(svc, ctA, "PA", []string{"CT-N1"}, "")
			reportNames(svc, ctA, "PA2", []string{"CT-N1"}, "")
		}},
		{name: "one stopped naming it", wantA: []string{}, wantB: []string{}, make: func(_ *testing.T, svc *CoreDataService) {
			reportNames(svc, ctA, "PA", []string{"CT-N1"}, "")
			reportNames(svc, ctB, "PB", []string{"CT-N1"}, "")
			reportNames(svc, ctB, "PB", []string{"CT-N2"}, "")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc, _ := claimedTwiceCore(t)
			tc.make(t, svc)
			for st, want := range map[string][]string{ctA: tc.wantA, ctB: tc.wantB} {
				if got := svc.EdgeFeedFlags(st); !reflect.DeepEqual(got, want) {
					t.Errorf("%s flags = %q, want %q", st, got, want)
				}
			}
		})
	}
}

// ctRefused is the Edges-page line on B's row for a node Core refused it, A
// holding it.
func ctRefused(node string) string {
	return "node " + node + " refused: held by " + ctAName + "; a node is one station's"
}

// ctFlag is the Edges-page line for a node both stations name.
func ctFlag(node string) string {
	return "node " + node + " claimed by " + ctAName + " and " + ctBName
}

// claimedBy is the claimed_by key of each node of the list Core builds for
// station, as the wire carries it: absent is "".
func claimedBy(t *testing.T, svc *CoreDataService, station string) map[string]string {
	t.Helper()
	list, err := svc.buildNodeList(station, true)
	testutil.MustNoErr(t, err, "build the node list of "+station)
	raw, err := json.Marshal(list.Nodes)
	testutil.MustNoErr(t, err, "encode")
	var rows []struct {
		Name      string `json:"name"`
		ClaimedBy string `json:"claimed_by"`
	}
	testutil.MustNoErr(t, json.Unmarshal(raw, &rows), "decode")
	out := map[string]string{}
	for _, r := range rows {
		if r.ClaimedBy != "" {
			out[r.Name] = r.ClaimedBy
		}
	}
	return out
}

// nodesDigestOf is the digest of the list Core builds for station.
func nodesDigestOf(t *testing.T, svc *CoreDataService, station string) string {
	t.Helper()
	list, err := svc.buildNodeList(station, true)
	testutil.MustNoErr(t, err, "build the node list of "+station)
	return list.Digest
}

// TestNodeList_AClaimOfAnotherStation: what the node list of one station says
// of a node another station claims, and whose list a claim change moves: the
// other station is told the claimant's name for each physical node claimed
// (own, paired, a group's member), never of the group, and the claimant's own
// list says nothing and does not move.
func TestNodeList_AClaimOfAnotherStation(t *testing.T) {
	t.Parallel()
	svc, _ := claimedTwiceCore(t)
	a0, b0 := nodesDigestOf(t, svc, ctA), nodesDigestOf(t, svc, ctB)

	reportNames(svc, ctA, "PA", []string{"CT-N1", "CT-GRP", "CT-M1"}, "CT-N2")
	if got := claimedBy(t, svc, ctA); len(got) != 0 {
		t.Errorf("the list of A marks %v for its own claims, want nothing", got)
	}
	if got := nodesDigestOf(t, svc, ctA); got != a0 {
		t.Errorf("its own claim moved the list of A (%s to %s), want no re-send", a0, got)
	}
	want := map[string]string{"CT-N1": ctAName, "CT-N2": ctAName, "CT-GRP.CT-M1": ctAName}
	if got := claimedBy(t, svc, ctB); !reflect.DeepEqual(got, want) {
		t.Errorf("the list of B marks %v for the claims of A, want %v", got, want)
	}
	if got := nodesDigestOf(t, svc, ctB); got == b0 {
		t.Errorf("a claim of A left the list of B at %s, want a re-send", b0)
	}

	// A position alone is not a claim.
	reportNames(svc, ctA, "PA", nil, "", "CT-N1")
	if got := claimedBy(t, svc, ctB); len(got) != 0 {
		t.Errorf("the list of B marks %v for a position of A, want nothing", got)
	}
}

// TestNodeFeed_AnotherStationsClaimChange: how often a claim change re-sends
// the node list. Each station converges, A reports a claim, and both heartbeat
// again inside the life of the memo: one list to B, none to A.
func TestNodeFeed_AnotherStationsClaimChange(t *testing.T) {
	t.Parallel()
	svc, resp := claimedTwiceCore(t)
	held := map[string]map[string]string{}
	for _, st := range []string{ctA, ctB} {
		held[st] = map[string]string{protocol.FeedNodes: nodesDigestOf(t, svc, st)}
		if _, sends := heartbeatFrom(svc, resp, st, held[st]); len(sends) != 0 {
			t.Fatalf("setup: a converged heartbeat of %s sent %d messages", st, len(sends))
		}
	}
	reportNames(svc, ctA, "PA", []string{"CT-N1"}, "")
	for _, st := range []string{ctA, ctB} {
		_, sends := heartbeatFrom(svc, resp, st, held[st])
		var subjects []string
		for _, e := range sends {
			subjects = append(subjects, e.subject)
		}
		if got, want := slices.Contains(subjects, protocol.SubjectNodeListResponse), st == ctB; got != want {
			t.Errorf("a claim of A re-sent the node list to %s: %v, want %v", st, got, want)
		}
	}
}

// holdersOf is who Core's mirror says holds each node, by uid: a claim (own or
// paired) or a position.
func holdersOf(t *testing.T, svc *CoreDataService, nodes ...string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, n := range nodes {
		sts, err := svc.db.StationsClaimingNode(n)
		testutil.MustNoErr(t, err, "the holders of "+n)
		out[n] = append([]string{}, sts...)
	}
	return out
}

// TestPlantClaims_ASecondStationIsRefusedAtANodeAnotherHolds pins what Core
// mirrors of a second station's report naming a node another station holds:
// its claims naming the node (own or paired) and its position there are left
// out, the rest of the report is mirrored, and the node is recorded refused on
// the station's report row. A position at another station's position is
// refused as a claim is. A group, two processes of one Edge (claims or
// positions) and a double claim made before the rule are mirrored whole.
func TestPlantClaims_ASecondStationIsRefusedAtANodeAnotherHolds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		make    func(t *testing.T, svc *CoreDataService)
		holders map[string][]string
		refused []string
	}{
		{name: "a claim", refused: []string{"CT-N1"},
			holders: map[string][]string{"CT-N1": {ctA}, "CT-N2": {ctB}},
			make: func(_ *testing.T, svc *CoreDataService) {
				reportNames(svc, ctA, "PA", []string{"CT-N1"}, "")
				reportNames(svc, ctB, "PB", []string{"CT-N1", "CT-N2"}, "")
			}},
		{name: "a paired node: the whole claim is left out", refused: []string{"CT-N1"},
			holders: map[string][]string{"CT-N1": {ctA}, "CT-N2": {}},
			make: func(_ *testing.T, svc *CoreDataService) {
				reportNames(svc, ctA, "PA", []string{"CT-N1"}, "")
				reportNames(svc, ctB, "PB", []string{"CT-N2"}, "CT-N1")
			}},
		{name: "a position at a claim", refused: []string{"CT-N1"},
			holders: map[string][]string{"CT-N1": {ctA}, "CT-N2": {ctB}},
			make: func(_ *testing.T, svc *CoreDataService) {
				reportNames(svc, ctA, "PA", []string{"CT-N1"}, "")
				reportNames(svc, ctB, "PB", []string{"CT-N2"}, "", "CT-N1")
			}},
		{name: "a claim at a position", refused: []string{"CT-N1"},
			holders: map[string][]string{"CT-N1": {ctA}, "CT-N2": {ctB}},
			make: func(_ *testing.T, svc *CoreDataService) {
				reportNames(svc, ctA, "PA", nil, "", "CT-N1")
				reportNames(svc, ctB, "PB", []string{"CT-N1", "CT-N2"}, "")
			}},
		{name: "a position at a position", refused: []string{"CT-N1"},
			holders: map[string][]string{"CT-N1": {ctA}, "CT-N2": {ctB}},
			make: func(_ *testing.T, svc *CoreDataService) {
				reportNames(svc, ctA, "PA", nil, "", "CT-N1")
				reportNames(svc, ctB, "PB", []string{"CT-N2"}, "", "CT-N1")
			}},
		{name: "two positions of one Edge", holders: map[string][]string{"CT-N1": {ctA}},
			make: func(_ *testing.T, svc *CoreDataService) {
				reportNames(svc, ctA, "PA", nil, "", "CT-N1")
				reportNames(svc, ctA, "PA2", nil, "", "CT-N1")
			}},
		{name: "a group", holders: map[string][]string{"CT-GRP": {ctA, ctB}},
			make: func(_ *testing.T, svc *CoreDataService) {
				reportNames(svc, ctA, "PA", []string{"CT-GRP"}, "")
				reportNames(svc, ctB, "PB", []string{"CT-GRP"}, "")
			}},
		{name: "two processes of one Edge", holders: map[string][]string{"CT-N1": {ctA}},
			make: func(_ *testing.T, svc *CoreDataService) {
				reportNames(svc, ctA, "PA", []string{"CT-N1"}, "")
				reportNames(svc, ctA, "PA2", []string{"CT-N1"}, "")
			}},
		{name: "a double claim made before the rule, sent again", holders: map[string][]string{"CT-N1": {ctA, ctB}},
			make: func(t *testing.T, svc *CoreDataService) {
				reportNames(svc, ctA, "PA", []string{"CT-N1"}, "")
				testdb.MirrorBeforeOneStation(t, svc.db, ctA, func() { reportNames(svc, ctB, "PB", []string{"CT-N1"}, "") })
				reportNames(svc, ctB, "PB", []string{"CT-N1", "CT-N2"}, "")
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc, _ := claimedTwiceCore(t)
			tc.make(t, svc)
			var nodes []string
			for n := range tc.holders {
				nodes = append(nodes, n)
			}
			if got := holdersOf(t, svc, nodes...); !reflect.DeepEqual(got, tc.holders) {
				t.Errorf("Core's mirror holds %v, want %v", got, tc.holders)
			}
			refused, err := svc.db.RefusedPlantClaimNodes(ctB)
			testutil.MustNoErr(t, err, "the nodes refused to B")
			var got []string
			for n := range refused {
				got = append(got, n)
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.refused) {
				t.Errorf("the nodes refused to B = %v, want %v", got, tc.refused)
			}
		})
	}
}

// refusedHolder is the refused_holder key of each node of the list Core builds
// for station, as the wire carries it: absent is "".
func refusedHolder(t *testing.T, svc *CoreDataService, station string) map[string]string {
	t.Helper()
	list, err := svc.buildNodeList(station, true)
	testutil.MustNoErr(t, err, "build the node list of "+station)
	raw, err := json.Marshal(list.Nodes)
	testutil.MustNoErr(t, err, "encode")
	var rows []struct {
		Name          string `json:"name"`
		RefusedHolder string `json:"refused_holder"`
	}
	testutil.MustNoErr(t, json.Unmarshal(raw, &rows), "decode")
	out := map[string]string{}
	for _, r := range rows {
		if r.RefusedHolder != "" {
			out[r.Name] = r.RefusedHolder
		}
	}
	return out
}

// TestNodeList_ARefusedNodeNamesItsHolder: the refused station's node list
// names the holder of each node Core refused it at, by display name, and is
// sent on its next heartbeat; the holder's list says nothing of it. When the
// holder lets go, the mark goes. A position refused at another station's
// position is named the same way.
func TestNodeList_ARefusedNodeNamesItsHolder(t *testing.T) {
	t.Parallel()
	svc, resp := claimedTwiceCore(t)
	reportNames(svc, ctA, "PA", []string{"CT-N1"}, "")
	held := map[string]string{protocol.FeedNodes: nodesDigestOf(t, svc, ctB)}
	if _, sends := heartbeatFrom(svc, resp, ctB, held); len(sends) != 0 {
		t.Fatalf("setup: a converged heartbeat of B sent %d messages", len(sends))
	}

	reportNames(svc, ctB, "PB", []string{"CT-N1", "CT-N2"}, "")
	if got, want := refusedHolder(t, svc, ctB), map[string]string{"CT-N1": ctAName}; !reflect.DeepEqual(got, want) {
		t.Errorf("the list of B marks %v refused, want %v", got, want)
	}
	if got := refusedHolder(t, svc, ctA); len(got) != 0 {
		t.Errorf("the list of A marks %v refused, want nothing", got)
	}
	_, sends := heartbeatFrom(svc, resp, ctB, held)
	if !slices.ContainsFunc(sends, func(e feedsPinEvent) bool { return e.subject == protocol.SubjectNodeListResponse }) {
		t.Errorf("B's heartbeat after its refusal sent %v, want its node list", sends)
	}

	reportNames(svc, ctA, "PA", []string{"CT-GRP"}, "")
	if got := refusedHolder(t, svc, ctB); len(got) != 0 {
		t.Errorf("once A let go, the list of B marks %v refused, want nothing", got)
	}

	reportNames(svc, ctA, "PA", []string{"CT-GRP"}, "", "CT-N1")
	reportNames(svc, ctB, "PB", nil, "", "CT-N1")
	if got, want := refusedHolder(t, svc, ctB), map[string]string{"CT-N1": ctAName}; !reflect.DeepEqual(got, want) {
		t.Errorf("a position at A's position: the list of B marks %v refused, want %v", got, want)
	}
}

// TestPlantClaims_ARefusedStationReportsAgainWhenTheNodeIsFreed: Core quotes a
// refused station the digest it sent, so it does not send again while the node
// is held; once the holder lets go (its report, its position, its removal, or
// before the refused report's row was written), Core quotes it an empty digest,
// and the report it sends again is mirrored whole. A holder whose claim becomes
// a position there still holds the node.
func TestPlantClaims_ARefusedStationReportsAgainWhenTheNodeIsFreed(t *testing.T) {
	t.Parallel()
	const dB = ctB + "PB" // reportNames' digest of B's report
	quoted := func(t *testing.T, svc *CoreDataService) string {
		t.Helper()
		d, err := svc.db.PlantClaimsReportDigests(ctB)
		testutil.MustNoErr(t, err, "the digests Core quotes B")
		return d["PB"]
	}
	for _, tc := range []struct {
		name string
		hold func(svc *CoreDataService)
		free func(t *testing.T, svc *CoreDataService)
	}{
		{name: "the holder's claim removed",
			hold: func(svc *CoreDataService) { reportNames(svc, ctA, "PA", []string{"CT-N1"}, "") },
			free: func(_ *testing.T, svc *CoreDataService) { reportNames(svc, ctA, "PA", []string{"CT-GRP"}, "") }},
		{name: "the holder's position removed",
			hold: func(svc *CoreDataService) { reportNames(svc, ctA, "PA", nil, "", "CT-N1") },
			free: func(_ *testing.T, svc *CoreDataService) { reportNames(svc, ctA, "PA", []string{"CT-GRP"}, "") }},
		{name: "the holder removed",
			hold: func(svc *CoreDataService) { reportNames(svc, ctA, "PA", []string{"CT-N1"}, "") },
			free: func(t *testing.T, svc *CoreDataService) {
				_, err := svc.db.Exec(`UPDATE edge_registry SET status = 'stale' WHERE station_uid = $1`, ctA)
				testutil.MustNoErr(t, err, "A goes stale")
				_, err = svc.db.RemoveStaleStation(ctA, "test")
				testutil.MustNoErr(t, err, "remove A")
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc, _ := claimedTwiceCore(t)
			tc.hold(svc)
			b := func() { reportNames(svc, ctB, "PB", []string{"CT-N1"}, "") }
			b()
			if got := quoted(t, svc); got != dB {
				t.Fatalf("while A holds the node Core quotes B %q, want what it sent, %q: an empty quote is a re-send every heartbeat", got, dB)
			}
			tc.free(t, svc)
			if got := quoted(t, svc); got != "" {
				t.Fatalf("once A let go Core quotes B %q, want \"\": B is to send its report again unasked", got)
			}
			b()
			if got := holdersOf(t, svc, "CT-N1")["CT-N1"]; !slices.Contains(got, ctB) {
				t.Errorf("B's report sent again leaves Core holding %v at CT-N1, want B among them", got)
			}
			if got := quoted(t, svc); got != dB {
				t.Errorf("after B sent again Core quotes it %q, want %q", got, dB)
			}
		})
	}

	// A claim become a position at the node still holds it: B is not asked.
	t.Run("the holder's claim become a position", func(t *testing.T) {
		t.Parallel()
		svc, _ := claimedTwiceCore(t)
		reportNames(svc, ctA, "PA", []string{"CT-N1"}, "")
		reportNames(svc, ctB, "PB", nil, "", "CT-N1")
		reportNames(svc, ctA, "PA", nil, "", "CT-N1")
		if got := quoted(t, svc); got != dB {
			t.Errorf("A's claim become a position: Core quotes B %q, want what it sent, %q: A still holds CT-N1", got, dB)
		}
		if got := holdersOf(t, svc, "CT-N1")["CT-N1"]; !slices.Equal(got, []string{ctA}) {
			t.Errorf("Core holds %v at CT-N1, want A alone", got)
		}
	})

	// Freed before the refused report's row was written: the replace that
	// freed it found no row to ask, so the row is written asking.
	t.Run("freed before the row was written", func(t *testing.T) {
		t.Parallel()
		svc, _ := claimedTwiceCore(t)
		_, err := svc.db.RecordPlantClaimsReport("PB", ctB, dB, []string{"CT-N1"}, time.Now().UTC())
		testutil.MustNoErr(t, err, "record B's row refused at a node nobody holds")
		if got := quoted(t, svc); got != "" {
			t.Errorf("a row refused at a node nobody holds is quoted %q, want \"\"", got)
		}
		reportNames(svc, ctA, "PA", []string{"CT-N1"}, "")
		_, err = svc.db.RecordPlantClaimsReport("PB", ctB, dB, []string{"CT-N1"}, time.Now().UTC())
		testutil.MustNoErr(t, err, "record B's row refused at A's node")
		if got := quoted(t, svc); got != dB {
			t.Errorf("a row refused at a node A holds is quoted %q, want %q", got, dB)
		}
	})
}

// TestPlantClaims_TwoStationsRacingToOneNodeOneHoldsIt: stations sending a
// claim on one node at once, each in its own transaction on its own
// connection, released together: exactly one holds it, and every other is
// refused there, naming that one. Ten rounds, a new node each.
func TestPlantClaims_TwoStationsRacingToOneNodeOneHoldsIt(t *testing.T) {
	t.Parallel()
	svc, _ := claimedTwiceCore(t)
	const racers, rounds = 6, 10
	for round := range rounds {
		node := fmt.Sprintf("RACE-N%d", round)
		testutil.MustNoErr(t, svc.db.CreateNode(&nodes.Node{Name: node, Enabled: true}), "create "+node)
		start := make(chan struct{})
		var wg sync.WaitGroup
		results := make([]plantclaims.Replaced, racers)
		errs := make([]error, racers)
		for i := range racers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				process, station := fmt.Sprintf("RACE-P%d", i), fmt.Sprintf("edge.race-%d", i)
				<-start
				results[i], errs[i] = svc.db.ReplacePlantClaimsFromStation(process, station,
					[]plantclaims.StyleRow{{ProcessID: process, StyleID: "S", IsActive: true}},
					[]plantclaims.ClaimRow{{ProcessID: process, StyleID: "S", CoreNodeName: node,
						Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeSequential}}, nil, 0)
			}()
		}
		close(start)
		wg.Wait()
		holders := holdersOf(t, svc, node)[node]
		if len(holders) != 1 {
			t.Fatalf("round %d: %d racers to %s leave Core holding it for %v, want exactly one", round, racers, node, holders)
		}
		for i := range racers {
			testutil.MustNoErr(t, errs[i], fmt.Sprintf("round %d: racer %d", round, i))
			won := fmt.Sprintf("edge.race-%d", i) == holders[0]
			want := []plantclaims.Refusal{{Node: node, Holders: holders}}
			if won {
				want = nil
			}
			if got := results[i].Refused; !reflect.DeepEqual(got, want) {
				t.Errorf("round %d: racer %d (holds %v) was refused %+v, want %+v", round, i, won, got, want)
			}
		}
	}
}
