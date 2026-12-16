package engine

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/logship"
	"shingoedge/uop"
)

// TestStationLog_ACartWordAtAnIdleLineShipsAtOnce: a landing at a line no poll
// is counting (no PLC, no pass) writes its told and bind rows, and the shipper
// the engine holds sends them at once, rung by their write; the engine hands
// the ack's log answer to it (OnCoreAck) and names the log on the heartbeat
// (StationLogBeat).
func TestStationLog_ACartWordAtAnIdleLineShipsAtOnce(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := New(Config{AppConfig: &config.Config{StationUID: "edge.a"}, DB: db, LogFunc: t.Logf})
	eng.Start()
	t.Cleanup(eng.Stop)
	// The UOP mutator, as main.go wires it: a landing binds through it.
	eng.SetInventoryDeltaSink(uop.New(db, "edge.a", db, db))
	_, nodeID, _, claimID := seedProduceNode(t, db, protocol.SwapModeSimple)
	testutil.MustNoErr(t, seatBind(db, nodeID, &claimID, nil, 0), "an empty seat")

	var mu sync.Mutex
	var kinds []string
	sh := logship.New(db.DB, func(data []byte) error {
		var env protocol.Envelope
		var d protocol.Data
		var p protocol.LogPage
		if err := json.Unmarshal(data, &env); err != nil {
			return err
		}
		if err := env.DecodePayload(&d); err != nil {
			return err
		}
		if err := json.Unmarshal(d.Body, &p); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		for _, raw := range p.Rows {
			var r protocol.LogRow
			if err := json.Unmarshal(raw, &r); err != nil {
				return err
			}
			kinds = append(kinds, r.Kind)
		}
		return nil
	}, "edge.a")
	sh.Start()
	t.Cleanup(sh.Stop)
	eng.SetStationLogShipper(sh)

	var head *protocol.LogHead
	for deadline := time.Now().Add(5 * time.Second); head == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the heartbeat named no log 5 s after the shipper started")
		}
		testutil.MustNoErr(t, eng.StationLogBeat(func(h *protocol.LogHead) error { head = h; return nil }), "a beat")
	}
	// Core holds every row written so far.
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Log: &protocol.LogAnswer{
		Capability: protocol.LogCapability, Era: head.Era, Applied: head.Head}})
	waitKinds := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			mu.Lock()
			got := strings.Join(kinds, " ")
			mu.Unlock()
			if strings.Contains(got, want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("sent %q in 5 s, want it to hold %q", got, want)
			}
		}
	}
	waitKinds("core_heard") // the ack's own link row
	eng.HandleBinLanded(protocol.BinLanded{BinID: 7001, CoreNodeName: "PRODUCE-NODE", Count: 30, Epoch: 1,
		PayloadCode: "WIDGET-A", PayloadKnown: true, PlacedSeq: 600})
	waitKinds("told bind")
}
