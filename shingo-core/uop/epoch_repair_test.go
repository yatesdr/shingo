//go:build docker

package uop_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
	"shingocore/uop"
)

const repairTopic = "shingo.dispatch.test"

func repairingService(db *store.DB) *uop.InventoryDeltaService {
	ann := service.EpochAnnounce{Topic: repairTopic, CoreStation: "core.test"}
	return uop.NewInventoryDeltaService(db, service.NewBinManifestService(db, ann), ann)
}

// outboxRefreshes returns every epoch-refresh message queued for the bin.
func outboxRefreshes(t *testing.T, db *store.DB, binID int64) []protocol.BinEpochRefresh {
	t.Helper()
	rows, err := db.Query(`SELECT payload FROM outbox WHERE msg_type=$1 ORDER BY id`,
		"data."+protocol.SubjectBinEpochRefresh)
	testutil.MustNoErr(t, err, "read outbox")
	defer rows.Close()
	var out []protocol.BinEpochRefresh
	for rows.Next() {
		var raw []byte
		testutil.MustNoErr(t, rows.Scan(&raw), "scan outbox row")
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(raw, &env), "decode envelope")
		var data protocol.Data
		testutil.MustNoErr(t, env.DecodePayload(&data), "decode data payload")
		var r protocol.BinEpochRefresh
		testutil.MustNoErr(t, json.Unmarshal(data.Body, &r), "decode refresh")
		if r.BinID == binID {
			out = append(out, r)
		}
	}
	return out
}

// TestQuietPlant_TheDropAnswers pins the repair: a dropped count is answered
// with the bin's current generation, the station adopts it, and the next count
// lands. The drop holds every fact the repair needs (which carrier, which
// generation is current, which station is behind, and proof that it is), and
// it is the one re-seed not keyed to order flow. The fixture is a plant with no
// orders: a carrier at a line seat (a storage slot is no seat) is reset with its
// announcement thrown away, then two ticks: the first is discarded and
// answered, the second lands.
//
// Scar: a plant with no order traffic counted into a wall, every re-seed keyed
// to orders, its stations behind until a human cleared a carrier by hand.
func TestQuietPlant_TheDropAnswers(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := repairingService(db)

	bin := createTestBin(t, db, sd.LineNode.ID, "BIN-QUIET-1", "PART-A", 100)
	// The reset happened and the station never heard: Core is at generation 2,
	// the station is still stamping its counts with 1.
	_, err := db.Exec(`UPDATE bins SET delta_epoch=2 WHERE id=$1`, bin.ID)
	testutil.MustNoErr(t, err, "advance the carrier a generation")

	// First tick, stamped with the generation that ended.
	first := makeBinDelta(bin.ID, "PART-A", -7, 1, protocol.ReasonConsumeTick)
	first.Epoch = 1
	if err := svc.ApplyBinUOPDelta(testStation, first); !errors.Is(err, uop.ErrInventoryDeltaSkipped) {
		t.Fatalf("first tick = %v, want ErrInventoryDeltaSkipped", err)
	}

	refreshes := outboxRefreshes(t, db, bin.ID)
	if len(refreshes) != 1 {
		t.Fatalf("outbox holds %d repairs after the first discarded count, want exactly 1 — "+
			"without one, this plant discards every count it makes until a human "+
			"intervenes; that is 1,600 in a row over three hours at Hopkinsville",
			len(refreshes))
	}
	if refreshes[0].Epoch != 2 {
		t.Errorf("repair carries generation %d, want 2 — the reply is the current stamp or it "+
			"is nothing", refreshes[0].Epoch)
	}
	if refreshes[0].CoreNodeName != sd.LineNode.Name {
		t.Errorf("repair addressed to %q, want %q", refreshes[0].CoreNodeName, sd.LineNode.Name)
	}

	// The station adopts and reports again under the right generation.
	second := makeBinDelta(bin.ID, "PART-A", -7, 2, protocol.ReasonConsumeTick)
	second.Epoch = 2
	testutil.MustNoErr(t, svc.ApplyBinUOPDelta(testStation, second), "second tick must land")

	var got int
	testutil.MustNoErr(t, db.QueryRow(`SELECT uop_remaining FROM bins WHERE id=$1`, bin.ID).Scan(&got), "read bin")
	if got != 93 {
		t.Errorf("uop_remaining = %d, want 93 — the first count was correctly discarded and the "+
			"second had to land; a repair that does not end the stall is not a repair", got)
	}
}

// TestQuietPlant_TheRepairDoesNotStorm: the reply is fire-and-forget and can be
// lost, and the station may be an older build that does not know the message at
// all. Either way the counts keep arriving and keep being discarded, and a
// reply per discarded count would be a flood aimed at a station that is not
// listening.
//
// One reply per generation per 60 s (TestQuietPlant_TheRepairIsResentAfterTheWindow
// covers the window). If the station never adopts, the next reset makes a new
// generation and the reply goes out again at once.
func TestQuietPlant_TheRepairDoesNotStorm(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := repairingService(db)

	bin := createTestBin(t, db, sd.LineNode.ID, "BIN-QUIET-2", "PART-A", 100)
	_, err := db.Exec(`UPDATE bins SET delta_epoch=2 WHERE id=$1`, bin.ID)
	testutil.MustNoErr(t, err, "advance a generation")

	for seq := int64(1); seq <= 5; seq++ {
		d := makeBinDelta(bin.ID, "PART-A", -1, seq, protocol.ReasonConsumeTick)
		d.Epoch = 1
		if err := svc.ApplyBinUOPDelta(testStation, d); !errors.Is(err, uop.ErrInventoryDeltaSkipped) {
			t.Fatalf("tick %d = %v, want ErrInventoryDeltaSkipped", seq, err)
		}
	}
	if n := len(outboxRefreshes(t, db, bin.ID)); n != 1 {
		t.Errorf("outbox holds %d repairs after five discarded counts, want 1 — a reply per "+
			"discarded count is a flood aimed at a station that is not listening", n)
	}

	// Another reset: a new generation, so the station is behind again in a way it
	// has not been told about.
	_, err = db.Exec(`UPDATE bins SET delta_epoch=3 WHERE id=$1`, bin.ID)
	testutil.MustNoErr(t, err, "advance another generation")

	d := makeBinDelta(bin.ID, "PART-A", -1, 6, protocol.ReasonConsumeTick)
	d.Epoch = 1
	if err := svc.ApplyBinUOPDelta(testStation, d); !errors.Is(err, uop.ErrInventoryDeltaSkipped) {
		t.Fatalf("tick after second reset = %v, want ErrInventoryDeltaSkipped", err)
	}
	refreshes := outboxRefreshes(t, db, bin.ID)
	if len(refreshes) != 2 {
		t.Fatalf("outbox holds %d repairs after a second reset, want 2 — a station that never "+
			"adopted must be told about the new generation too", len(refreshes))
	}
	if refreshes[1].Epoch != 3 {
		t.Errorf("second repair carries generation %d, want 3", refreshes[1].Epoch)
	}
}

// TestRepairNotSentForACarrierAtNoNode: a carrier sitting nowhere has no
// station modelling it. There is nobody the reply could be for.
func TestRepairNotSentForACarrierAtNoNode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := repairingService(db)

	bin := createTestBin(t, db, sd.LineNode.ID, "BIN-QUIET-3", "PART-A", 100)
	_, err := db.Exec(`UPDATE bins SET delta_epoch=2, node_id=NULL WHERE id=$1`, bin.ID)
	testutil.MustNoErr(t, err, "advance a generation and unplace the carrier")

	d := makeBinDelta(bin.ID, "PART-A", -1, 1, protocol.ReasonConsumeTick)
	d.Epoch = 1
	if err := svc.ApplyBinUOPDelta(testStation, d); !errors.Is(err, uop.ErrInventoryDeltaSkipped) {
		t.Fatalf("tick = %v, want ErrInventoryDeltaSkipped", err)
	}
	if n := len(outboxRefreshes(t, db, bin.ID)); n != 0 {
		t.Errorf("outbox holds %d repairs for a carrier at no node, want 0", n)
	}
}

// TestQuietPlant_TheRepairIsResentAfterTheWindow: the first reply can be lost
// (it expired in transit, the station was down, or it was dead-lettered in
// Core's outbox), so the debounce holds for 60 s: a discard inside the window
// is not answered, the first one after it is.
//
// Scar: the debounce once held a (bin, epoch) until Core restarted, so a lost
// reply left the station discarding every count for good.
//
// NOT PARALLEL: it steps the process clock (clock.Now), which the debounce
// reads. Go runs sequential tests before it releases parallel ones, and the
// clock is restored before they run.
func TestQuietPlant_TheRepairIsResentAfterTheWindow(t *testing.T) {
	prev := clock.Default()
	m := clock.NewManual(time.Now())
	clock.SetDefault(m)
	t.Cleanup(func() { clock.SetDefault(prev) })

	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := repairingService(db)

	bin := createTestBin(t, db, sd.LineNode.ID, "BIN-QUIET-4", "PART-A", 100)
	_, err := db.Exec(`UPDATE bins SET delta_epoch=2 WHERE id=$1`, bin.ID)
	testutil.MustNoErr(t, err, "advance a generation")

	discard := func(seq int64) {
		t.Helper()
		d := makeBinDelta(bin.ID, "PART-A", -1, seq, protocol.ReasonConsumeTick)
		d.Epoch = 1
		if err := svc.ApplyBinUOPDelta(testStation, d); !errors.Is(err, uop.ErrInventoryDeltaSkipped) {
			t.Fatalf("tick %d = %v, want ErrInventoryDeltaSkipped", seq, err)
		}
	}

	discard(1)
	m.Advance(30 * time.Second)
	discard(2)
	if n := len(outboxRefreshes(t, db, bin.ID)); n != 1 {
		t.Fatalf("outbox holds %d repairs 30 s after the first, want 1 — inside the window the "+
			"reply is held back", n)
	}

	m.Advance(31 * time.Second)
	discard(3)
	refreshes := outboxRefreshes(t, db, bin.ID)
	if len(refreshes) != 2 {
		t.Fatalf("outbox holds %d repairs 61 s after the first, want 2 — a lost reply must be "+
			"sent again, or the station discards every count until Core restarts", len(refreshes))
	}
	if refreshes[1].Epoch != 2 {
		t.Errorf("resent repair carries generation %d, want 2", refreshes[1].Epoch)
	}
}
