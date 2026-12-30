// One node, one station: two Edges' claims on one node, both sides real.
// Core's tables take each Edge's claims (plant.claims, shingocore messaging
// HandlePlantClaims), refusing a node another station holds, and answer its
// heartbeat with its node list, each node another station claims marked with
// that station's name (protocol.NodeInfo.ClaimedBy), and with its own claims
// digests (the owned map). Each Edge applies the list (Engine.ApplyNodeList),
// writes a claim through its style door with the kinds the list gives it
// (Engine.CoreNodeKinds), publishes its claims and sends a process again when
// Core's quote differs, as cmd/shingoedge does. Stood in for: the broker.
//
//go:build docker

package scenarios

import (
	"reflect"
	"slices"
	"sync"
	"testing"

	"shingo/integration/harness"
	"shingo/protocol"
	"shingo/protocol/router"

	coreservice "shingocore/service"
	corestore "shingocore/store"
	corebins "shingocore/store/bins"
	corenodes "shingocore/store/nodes"
	coreharness "shingocore/testharness"

	"shingoedge/config"
	"shingoedge/domain"
	edgeengine "shingoedge/engine"
	edgemessaging "shingoedge/messaging"
	"shingoedge/store"
	"shingoedge/store/processes"
	edgeharness "shingoedge/testharness"
)

const (
	ocNode, ocPair, ocGroup, ocMember = "OC-N1", "OC-N2", "OC-GRP", "OC-M1"
	ocSource, ocDest                  = "OC-SRC", "OC-DST"
)

// ocEdge is one station: its engine, its store, its claims publisher and its
// one style.
type ocEdge struct {
	uid, name string
	eng       *edgeengine.Engine
	db        *store.DB
	pub       *edgemessaging.PlantClaimsPublisher
	bus       *harness.Bus
	process   int64
	style     int64
}

// ocRig is Core's tables over its database and the two stations, Line A and
// Line B.
type ocRig struct {
	t       *testing.T
	core    *coreharness.Tables
	coreDB  *corestore.DB
	a, b    *ocEdge
	mu      sync.Mutex
	reports map[string]int // station → plant.claims reports Core received from it
}

// newOneClaimant is Core with two physical nodes, a group and its one member,
// where a claim's bins come from and go to, and two enrolled stations, each with a process and a style that claims
// nothing yet.
func newOneClaimant(t *testing.T) *ocRig {
	t.Helper()
	coreDB := coreharness.OpenDB(t)
	ngrp, err := coreDB.GetNodeTypeByCode("NGRP")
	mustNil(t, err, "the group type")
	node := func(n *corenodes.Node) *corenodes.Node {
		n.Enabled = true
		mustNil(t, coreDB.CreateNode(n), "node "+n.Name)
		return n
	}
	node(&corenodes.Node{Name: ocNode})
	node(&corenodes.Node{Name: ocPair})
	node(&corenodes.Node{Name: ocSource})
	node(&corenodes.Node{Name: ocDest})
	grp := node(&corenodes.Node{Name: ocGroup, IsSynthetic: true, NodeTypeID: &ngrp.ID})
	node(&corenodes.Node{Name: ocMember, ParentID: &grp.ID})

	r := &ocRig{t: t, coreDB: coreDB, reports: map[string]int{}}
	r.core = coreharness.NewTables(t, coreDB, nil,
		coreharness.RoutesOnly(protocol.SubjectEdgeHeartbeat, protocol.SubjectPlantClaims),
		coreharness.Tap(func(env *protocol.Envelope, _ string) {
			r.mu.Lock()
			r.reports[env.Src.Station]++
			r.mu.Unlock()
		}, protocol.SubjectPlantClaims))
	stations := map[string]*ocEdge{}
	// One Edge-side door for both: each message goes to the station it names.
	edgeSubjects := router.NewSubject()
	router.RegisterSubject(edgeSubjects, protocol.SubjectEdgeHeartbeatAck, func(env *protocol.Envelope, ack *protocol.EdgeHeartbeatAck) {
		stations[env.Dst.Station].eng.OnCoreAck(ack)
	})
	router.RegisterSubject(edgeSubjects, protocol.SubjectNodeListResponse, func(env *protocol.Envelope, resp *protocol.NodeListResponse) {
		stations[env.Dst.Station].eng.ApplyNodeList(resp)
	})
	edgeRouter := router.New[string]()
	router.Register(edgeRouter, protocol.TypeData, func(env *protocol.Envelope, p *protocol.Data) { edgeSubjects.Dispatch(env, p) })
	edgeIngestor := protocol.NewIngestor(nil)
	edgeIngestor.Dispatch = func(env *protocol.Envelope) { edgeRouter.Dispatch(env, env.Type) }

	for _, x := range []*ocEdge{{uid: "edge.oc-a", name: "Line A"}, {uid: "edge.oc-b", name: "Line B"}} {
		_, err := coreDB.EnrollEdge(x.uid, x.name)
		mustNil(t, err, "enroll "+x.uid)
		x.db = edgeharness.OpenDB(t)
		x.process, err = x.db.CreateProcess("OC-PROC-"+x.uid, "", "", "", false)
		mustNil(t, err, "process of "+x.uid)
		x.style, err = x.db.CreateStyle("OC-S1", "", x.process)
		mustNil(t, err, "style of "+x.uid)
		x.eng = edgeengine.New(edgeengine.Config{AppConfig: &config.Config{StationUID: x.uid}, DB: x.db,
			LogFunc: func(string, ...any) {}})
		// The claims family reads and sends through the publisher, and the
		// publisher's own reads report back, as cmd/shingoedge main.go wires them.
		x.pub = edgemessaging.NewPlantClaimsPublisher(x.db, x.uid, 0)
		x.pub.Reported, x.pub.ReportedAll = x.eng.ClaimsReported, x.eng.ClaimsReportedAll
		x.eng.SetClaimsSource(x.pub)
		x.bus = harness.NewBus(t, harness.EdgeSide{EdgeStore: x.db, EdgeIngestor: edgeIngestor},
			harness.CoreSide{CoreStore: coreDB, CoreIngestor: r.core.Ingestor})
		stations[x.uid] = x
	}
	r.a, r.b = stations["edge.oc-a"], stations["edge.oc-b"]
	return r
}

// claimInput is a claim of x's style on node, paired with pair ("" for none).
func (x *ocEdge) claimInput(node, pair string) processes.NodeClaimInput {
	return processes.NodeClaimInput{StyleID: x.style, CoreNodeName: node, Role: protocol.ClaimRoleProduce,
		SwapMode: protocol.SwapModeSequential, PayloadCode: "SYN-OC-1", UOPCapacity: 10, PairedCoreNode: pair,
		InboundSource: ocSource, OutboundDestination: ocDest}
}

// claim writes in through x's style door with the kinds x's node list gives,
// then publishes x's process to Core. The door's refusal is returned, and
// nothing is published after one.
func (r *ocRig) claim(x *ocEdge, in processes.NodeClaimInput) error {
	r.t.Helper()
	if _, err := x.eng.StyleService().UpsertClaim(x.eng.CoreNodeKinds(), in); err != nil {
		return err
	}
	r.publish(x)
	return nil
}

// claimUnchecked writes in as an Edge that refuses nothing on Core's list
// writes it (a v0.21.1 Edge, or a direct edit), then publishes.
func (r *ocRig) claimUnchecked(x *ocEdge, in processes.NodeClaimInput) {
	r.t.Helper()
	_, err := x.db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
	mustNil(r.t, err, "an unchecked claim of "+x.uid+" on "+in.CoreNodeName)
	r.publish(x)
}

// unclaim removes x's claim on node through its style door, then publishes.
func (r *ocRig) unclaim(x *ocEdge, node string) {
	r.t.Helper()
	c, err := x.db.GetStyleNodeClaimByNode(x.style, node)
	mustNil(r.t, err, "the claim of "+x.uid+" on "+node)
	mustNil(r.t, x.eng.StyleService().DeleteClaim(c.ID), "remove the claim of "+x.uid+" on "+node)
	r.publish(x)
}

// publish sends x's process to Core and carries it, with what it sets off
// (carry).
func (r *ocRig) publish(x *ocEdge) {
	r.t.Helper()
	mustNil(r.t, x.pub.PublishChanged(x.process), "publish the claims of "+x.uid)
	r.carry(x)
}

// carry pumps x's bus, then runs Core's armed pushes and pumps what they send,
// until neither has anything left. A report that moves a claimed node arms,
// for each other station Core has sent a node list, a push of its list a
// moment later on a timer's goroutine (claimedNodesMoved, FeedsChanged), and a
// heartbeat that meets that push running leaves the list to it (sendDue):
// pumped alone, the bus can go quiet before the list lands. FlushPushes runs
// what is armed now and waits for what runs, as the bins feed's rig does
// (harness BinsFeed.settle).
func (r *ocRig) carry(x *ocEdge) {
	r.t.Helper()
	x.bus.PumpAll()
	for range 100 {
		ran := r.core.Data.FlushPushes()
		if x.bus.PumpAll() == 0 && ran == 0 {
			return
		}
	}
	r.t.Fatal("Core's pushes and the bus did not settle after 100 flushes: a push that arms another?")
}

// beat is one heartbeat of x, quoting its feeds and its claims, and what
// Core sends back and x sends after: the ack, its node list where x's
// differs (now, or by the push it is left to), and each process x sends again
// where Core's quote differs (carry).
func (r *ocRig) beat(x *ocEdge) {
	r.t.Helper()
	owned := map[string]string{protocol.OwnedClaims: x.eng.OwnedDigests()[protocol.OwnedClaims]}
	env, err := protocol.NewDataEnvelope(protocol.SubjectEdgeHeartbeat,
		protocol.Address{Role: protocol.RoleEdge, Station: x.uid}, protocol.Address{Role: protocol.RoleCore},
		&protocol.EdgeHeartbeat{Feeds: x.eng.FeedDigests(), Owned: owned})
	mustNil(r.t, err, "build the heartbeat of "+x.uid)
	data, err := env.Encode()
	mustNil(r.t, err, "encode the heartbeat of "+x.uid)
	_, err = x.db.EnqueueOutbox(data, "data."+protocol.SubjectEdgeHeartbeat)
	mustNil(r.t, err, "enqueue the heartbeat of "+x.uid)
	r.carry(x)
}

// claimants is the stations Core's mirror says claim node.
func (r *ocRig) claimants(node string) []string {
	r.t.Helper()
	sts, err := r.coreDB.StationsClaimingNode(node)
	mustNil(r.t, err, "the claimants of "+node)
	return sts
}

// wantCore fails unless Core's mirror names claimants for node and the Edges
// page shows flags on each station's row.
func (r *ocRig) wantCore(step, node string, claimants, flags []string) {
	r.t.Helper()
	if got := r.claimants(node); !slices.Equal(got, claimants) {
		r.t.Errorf("%s: Core says %v claim %s, want %v", step, got, node, claimants)
	}
	for _, x := range []*ocEdge{r.a, r.b} {
		if got := r.core.Data.EdgeFeedFlags(x.uid); !reflect.DeepEqual(got, flags) {
			r.t.Errorf("%s: the Edges page flags %q on %s, want %q", step, got, x.name, flags)
		}
	}
}

// wantCoreFlags fails unless Core's mirror names claimants for node and the
// Edges page shows each station's flags on its row.
func (r *ocRig) wantCoreFlags(step, node string, claimants []string, flags map[string][]string) {
	r.t.Helper()
	if got := r.claimants(node); !slices.Equal(got, claimants) {
		r.t.Errorf("%s: Core says %v claim %s, want %v", step, got, node, claimants)
	}
	for _, x := range []*ocEdge{r.a, r.b} {
		if got := r.core.Data.EdgeFeedFlags(x.uid); !reflect.DeepEqual(got, flags[x.uid]) {
			r.t.Errorf("%s: the Edges page flags %q on %s, want %q", step, got, x.name, flags[x.uid])
		}
	}
}

// claimedBy is what x's node list says of node: the stations Core names as
// claiming it, "" for none.
func (x *ocEdge) claimedBy(node string) string { return x.eng.CoreNodes()[node].ClaimedBy }

// reportsFrom is how many plant.claims reports Core has received from x.
func (r *ocRig) reportsFrom(x *ocEdge) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reports[x.uid]
}

// refusedFlag is the Edges-page line on x's row for node, refused to it,
// holder holding it.
func refusedFlag(node, holder string) string {
	return "node " + node + " refused: held by " + holder + "; a node is one station's"
}

// TestScenario_OneClaimant: what two stations' claims on one node come to.
//   - A double claim made before Core refused one (an upgrade, an admin, a
//     direct edit): Core mirrors both, flags the node on both rows of its
//     Edges page and marks it on each list for the other; a re-save of either
//     claim through its door is accepted and changes none of it. Seat repair
//     at the node answers each "not yours".
//   - A second claim from an Edge that refuses nothing on Core's list (a
//     v0.21.1 or v0.22.0 Edge, or a direct edit): Core refuses it, holds the
//     first alone, and flags the node on the second's row of its Edges page.
//     The second Edge is quoted what it sent, so it does not send again; once
//     the first lets go, Core quotes it an empty digest, its next heartbeat
//     sends its claims again, and Core takes them.
//   - A second station's claim naming the node, as its own or its paired
//     position, is refused at its door with the sentence naming the node and
//     the station, and Core goes on holding the first alone.
//   - A line moved between Edges: once the first station's claim is removed,
//     or its style retired, the second claims with no other step.
//   - A group stays shareable: both stations claim it, and its member is
//     claimed by the station that names the member alone.
func TestScenario_OneClaimant(t *testing.T) {
	t.Parallel()
	t.Run("a double claim made before the rule", func(t *testing.T) {
		t.Parallel()
		r := newOneClaimant(t)
		r.claimUnchecked(r.a, r.a.claimInput(ocNode, ""))
		coreharness.MirrorBeforeOneStation(t, r.coreDB, r.a.uid, func() { r.claimUnchecked(r.b, r.b.claimInput(ocNode, "")) })
		flag := []string{"node " + ocNode + " claimed by Line A and Line B"}
		r.wantCore("both claims made", ocNode, []string{r.a.uid, r.b.uid}, flag)
		r.beat(r.a)
		r.beat(r.b)
		if a, b := r.a.claimedBy(ocNode), r.b.claimedBy(ocNode); a != "Line B" || b != "Line A" {
			t.Fatalf("the node lists mark %s claimed by %q on A and %q on B, want Line B and Line A", ocNode, a, b)
		}

		// Each re-saves its claim through its door, as every save of its flow
		// does: both stand.
		for _, x := range []*ocEdge{r.a, r.b} {
			in := x.claimInput(ocNode, "")
			in.UOPCapacity = 12
			mustNil(t, r.claim(x, in), "a re-save of the claim of "+x.name)
		}
		r.wantCore("both claims re-saved", ocNode, []string{r.a.uid, r.b.uid}, flag)

		// Seat repair at the node with a cart on it: neither station is told.
		coreDB := r.coreDB
		n, err := coreDB.GetNodeByName(ocNode)
		mustNil(t, err, "the node")
		bt := &corebins.BinType{Code: "OC-TOTE"}
		mustNil(t, coreDB.CreateBinType(bt), "bin type")
		mustNil(t, coreDB.CreateBin(&corebins.Bin{BinTypeID: bt.ID, Label: "OC-BIN-1", NodeID: &n.ID, Status: "available"}), "the cart")
		binSvc := coreservice.NewBinService(coreDB, nil)
		for _, x := range []*ocEdge{r.a, r.b} {
			got, err := binSvc.Reseat(x.uid, ocNode, &protocol.SeatSaw{})
			mustNil(t, err, "the seat repair of "+x.name)
			if !got.NotYours || got.Landed {
				t.Errorf("the seat repair of %s at %s answers %+v, want not yours", x.name, ocNode, got)
			}
		}
	})

	t.Run("an older Edge's second claim", func(t *testing.T) {
		t.Parallel()
		r := newOneClaimant(t)
		mustNil(t, r.claim(r.a, r.a.claimInput(ocNode, "")), "the claim of A")
		r.claimUnchecked(r.b, r.b.claimInput(ocNode, ""))
		r.wantCoreFlags("B refused", ocNode, []string{r.a.uid}, map[string][]string{
			r.a.uid: {}, r.b.uid: {refusedFlag(ocNode, "Line A")}})

		// B is quoted what it sent: its heartbeats send nothing again.
		sent := r.reportsFrom(r.b)
		for range 3 {
			r.beat(r.b)
		}
		if got := r.reportsFrom(r.b); got != sent {
			t.Errorf("B's three heartbeats while A holds %s sent %d reports, want none: Core quotes B what it sent",
				ocNode, got-sent)
		}

		// A removes its claim; B's next heartbeat sends its claims, and Core
		// takes them.
		r.unclaim(r.a, ocNode)
		r.beat(r.b)
		if got := r.reportsFrom(r.b); got != sent+1 {
			t.Errorf("B's heartbeat once A let go sent %d reports, want one", got-sent)
		}
		r.wantCoreFlags("moved to B", ocNode, []string{r.b.uid}, map[string][]string{r.a.uid: {}, r.b.uid: {}})
	})

	t.Run("a second station's claim", func(t *testing.T) {
		t.Parallel()
		r := newOneClaimant(t)
		mustNil(t, r.claim(r.a, r.a.claimInput(ocNode, "")), "the claim of A")
		r.beat(r.b)
		for _, in := range []processes.NodeClaimInput{r.b.claimInput(ocNode, ""), r.b.claimInput(ocPair, ocNode)} {
			want := ocNode + " is claimed by Line A. A node may be claimed by one station only: " +
				"pick another node, or remove the claim on Line A first."
			if err := r.claim(r.b, in); err == nil || err.Error() != want {
				t.Errorf("the claim of B on %s paired with %q = %v, want refused: %q",
					in.CoreNodeName, in.PairedCoreNode, err, want)
			}
		}
		r.wantCore("B refused", ocNode, []string{r.a.uid}, []string{})
	})

	t.Run("a line moved between Edges", func(t *testing.T) {
		t.Parallel()
		r := newOneClaimant(t)
		mustNil(t, r.claim(r.a, r.a.claimInput(ocNode, "")), "the claim of A")
		r.beat(r.b)
		if got := r.b.claimedBy(ocNode); got != "Line A" {
			t.Fatalf("the list of B marks %s claimed by %q, want Line A", ocNode, got)
		}

		// A removes its claim; B claims.
		r.unclaim(r.a, ocNode)
		r.beat(r.b)
		mustNil(t, r.claim(r.b, r.b.claimInput(ocNode, "")), "the claim of B once A removed its own")
		r.wantCore("moved to B", ocNode, []string{r.b.uid}, []string{})

		// B retires its style; A claims.
		mustNil(t, r.b.eng.StyleService().Delete(r.b.style), "retire the style of B")
		r.publish(r.b)
		r.beat(r.a)
		mustNil(t, r.claim(r.a, r.a.claimInput(ocNode, "")), "the claim of A once B retired its style")
		r.wantCore("moved back to A", ocNode, []string{r.a.uid}, []string{})
	})

	t.Run("a group two stations claim", func(t *testing.T) {
		t.Parallel()
		r := newOneClaimant(t)
		mustNil(t, r.claim(r.a, r.a.claimInput(ocGroup, "")), "the claim of A on the group")
		r.beat(r.b)
		if got := r.b.claimedBy(ocGroup); got != "" {
			t.Errorf("the list of B marks the group claimed by %q, want nobody: a group is shared", got)
		}
		mustNil(t, r.claim(r.b, r.b.claimInput(ocGroup, "")), "the claim of B on the group")
		mustNil(t, r.claim(r.b, r.b.claimInput(ocMember, "")), "the claim of B on a member of the group")
		r.wantCore("both claim the group", ocGroup, []string{r.a.uid, r.b.uid}, []string{})
		if got := r.claimants(ocMember); !slices.Equal(got, []string{r.b.uid}) {
			t.Errorf("Core says %v claim the member, want B alone", got)
		}
	})
}
