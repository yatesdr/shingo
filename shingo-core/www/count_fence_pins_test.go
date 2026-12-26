//go:build docker

package www

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/plantclaims"
)

// The two doors that write a counted number: the
// bins-page cycle count and the Edge's count-from-the-line (apiBinCount).
// Both land in BinService.RecordCount, which enqueues the one UOPAdjustment
// inside its transaction, fenced with the counting station's cursor.

// seedCursor gives Core a dedup row for (station, bin, epoch), as if the
// station had sent count messages up to seq with running net net.
func seedCursor(t *testing.T, db *store.DB, station string, binID, epoch, seq, net int64) {
	t.Helper()
	_, err := db.DB.Exec(`INSERT INTO inventory_delta_dedup
		(station_uid, scope_kind, scope_key, epoch, last_seq, applied_net) VALUES ($1, 'bin', $2, $3, $4, $5)`,
		station, strconv.FormatInt(binID, 10), epoch, seq, net)
	testutil.MustNoErr(t, err, "seed cursor")
}

// claimSeatFor records station as claiming node in the plant-claims mirror, as
// its plant.claims report would. A count's or a reset's announcement is
// addressed like the landing: to the station that claims the
// seat, and not at all at a storage node.
func claimSeatFor(t *testing.T, db *store.DB, station, node string) {
	t.Helper()
	process := "PROC-" + station
	_, err := db.ReplacePlantClaimsFromStation(process, station,
		[]plantclaims.StyleRow{{ProcessID: process, StyleID: process + "-RUN", IsActive: true}},
		[]plantclaims.ClaimRow{{ProcessID: process, StyleID: process + "-RUN", CoreNodeName: node,
			Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSequential, UOPCapacity: 100}}, nil, 0)
	testutil.MustNoErr(t, err, "mirror: "+station+" claims "+node)
}

// TestAdminCount_BroadcastsCoresNumberFenced is the inverted
// TestPin_AdminCount_BroadcastsCoresNumberUnfenced. The bins-page count used to
// enqueue its broadcast after the transaction, with nothing to say which of the
// station's count messages Core had applied; the station overwrote its own
// number with it. It now carries the station's cursor, and there is still
// exactly one message (the door's own after-commit send is gone).
func TestAdminCount_BroadcastsCoresNumberFenced(t *testing.T) {
	t.Parallel()
	h, db, sd, _ := setupBinForAction(t)
	// A count is addressed like the landing (not sent at storage), so the bin
	// stands at the line seat the counting station claims.
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.LineNode.ID, "BIN-ADMIN-COUNT")
	claimSeatFor(t, db, "stn-www", sd.LineNode.Name)
	seedCursor(t, db, "stn-www", bin.ID, bin.DeltaEpoch, 4, -12)

	testutil.MustNoErr(t, h.executeBinAction(bin, "record_count",
		mustJSON(t, map[string]any{"actual_uop": 95, "actor": "counter-1"})), "record_count")

	adjs := adjustmentsForBin(t, db, bin.ID)
	if len(adjs) != 1 {
		t.Fatalf("admin count enqueued %d UOPAdjustments, want 1", len(adjs))
	}
	got, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "read bin")
	a := adjs[0]
	if a.NewRemaining != 95 || a.Epoch != got.DeltaEpoch {
		t.Errorf("adjustment = {remaining %d, epoch %d}, want {95, %d}", a.NewRemaining, a.Epoch, got.DeltaEpoch)
	}
	if a.AsOfNet == nil || *a.AsOfNet != -12 || a.AsOfSeq == nil || *a.AsOfSeq != 4 || a.AsOfStation != "stn-www" {
		t.Errorf("fence = {%v, %v, %q}, want {-12, 4, stn-www}", a.AsOfNet, a.AsOfSeq, a.AsOfStation)
	}
	if a.Actor != "counter-1" {
		t.Errorf("actor = %q, want the counter", a.Actor)
	}
}

// TestLineCount_OnePressedBeforeACountAtCoreIsRefusedWithIt: the refusal of a
// line's count that a count at Core has overtaken names both numbers and when
// Core's was made, at the plant's time, and nothing is recorded. The rule is
// service's (TestRecordCount_OnePressedBeforeACountAtCoreIsRefused).
func TestLineCount_OnePressedBeforeACountAtCoreIsRefusedWithIt(t *testing.T) {
	t.Parallel()
	f := newDoorFix(t)
	bin := testdb.CreateBinAtNode(t, f.db, f.sd.Payload.Code, f.sd.LineNode.ID, "BIN-LINE-SINCE")
	claimSeatFor(t, f.db, "stn-since", f.sd.LineNode.Name)
	_, err := f.db.Exec(`INSERT INTO edge_registry (station_uid, clock_offset_ms) VALUES ('stn-since', 0)`)
	testutil.MustNoErr(t, err, "the station and its clock")
	pressed := time.Now().Add(-time.Minute)
	_, err = f.h.engine.BinService().RecordCount(bin, 30, "core-counter")
	testutil.MustNoErr(t, err, "the count at Core")
	var at time.Time
	testutil.MustNoErr(t, f.db.QueryRow(`SELECT declared_at FROM bin_declarations WHERE bin_id = $1`, bin.ID).Scan(&at),
		"when it was made")

	body, err := json.Marshal(protocol.BinCountRequest{NodeName: f.sd.LineNode.Name, ActualUOP: 35, Actor: "line-operator",
		LogEra: 1, LogID: 1, PressedAt: &pressed})
	testutil.MustNoErr(t, err, "the count's body")
	ans := askThrough(t, f, doorAsks["/api/telemetry/bin-count"], "stn-since", body)
	want := "bin BIN-LINE-SINCE was counted at 30 at Core at " + at.In(plantLocation).Format("15:04") +
		", after your 35 — nothing was recorded"
	if ans.Status != http.StatusConflict || ans.Sentence != want {
		t.Errorf("answer %d %q, want 409 %q", ans.Status, ans.Sentence, want)
	}
	got, err := f.db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "read the bin")
	if got.UOPRemaining != 30 {
		t.Errorf("the bin is at %d, want Core's 30", got.UOPRemaining)
	}
}

// TestLineCount_BroadcastsFencedAndRepliesWithTheFence pins that the count
// from the line broadcasts like the bins-page count, so a second station
// modelling the node hears it, and that the reply carries the asking station's
// own fence (the one the announcement to it carries), so that station rebases
// on it. The fixture counts through the ask, whose sender is the asking station
// (the HTTP adapter names none, and its reply carries no fence); a station with
// no cursor in the generation is fenced at net 0, seq 0, in both.
//
// Scar: the count went out unfenced in the reply and the announcement, and a
// station that took the reply after the announcement wrote Core's number over
// the windows it had on the wire.
func TestLineCount_BroadcastsFencedAndRepliesWithTheFence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		cursor   bool
		net, seq int64
	}{
		{"a station with a cursor is fenced at it", true, -30, 9},
		{"a station with none is fenced at the start", false, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newDoorFix(t)
			// A count is addressed like the landing (not sent at storage), so
			// the bin stands at the line seat the counting station claims.
			bin := testdb.CreateBinAtNode(t, f.db, f.sd.Payload.Code, f.sd.LineNode.ID, "BIN-LINE-COUNT")
			claimSeatFor(t, f.db, "stn-line", f.sd.LineNode.Name)
			if tc.cursor {
				seedCursor(t, f.db, "stn-line", bin.ID, bin.DeltaEpoch, 9, -30)
			}

			body, err := json.Marshal(protocol.BinCountRequest{NodeName: f.sd.LineNode.Name, ActualUOP: 7, Actor: "line-operator"})
			testutil.MustNoErr(t, err, "the count's body")
			ans := askThrough(t, f, doorAsks["/api/telemetry/bin-count"], "stn-line", body)
			if ans.Status != http.StatusOK {
				t.Fatalf("status %d, sentence %q", ans.Status, ans.Sentence)
			}
			var resp protocol.BinCountResponse
			testutil.MustNoErr(t, json.Unmarshal(ans.Body, &resp), "decode reply")
			if resp.AsOfNet == nil || *resp.AsOfNet != tc.net || resp.AsOfSeq == nil || *resp.AsOfSeq != tc.seq ||
				resp.AsOfStation != "stn-line" || resp.DeltaEpoch != bin.DeltaEpoch {
				t.Errorf("reply fence = {%v, %v, %q, epoch %d}, want {%d, %d, stn-line, %d}",
					resp.AsOfNet, resp.AsOfSeq, resp.AsOfStation, resp.DeltaEpoch, tc.net, tc.seq, bin.DeltaEpoch)
			}

			adjs := adjustmentsForBin(t, f.db, bin.ID)
			if len(adjs) != 1 {
				t.Fatalf("line count enqueued %d UOPAdjustments, want 1", len(adjs))
			}
			if a := adjs[0]; a.NewRemaining != 7 || a.AsOfNet == nil || *a.AsOfNet != tc.net ||
				a.AsOfSeq == nil || *a.AsOfSeq != tc.seq || a.AsOfStation != "stn-line" {
				t.Errorf("adjustment = %+v, want remaining 7 fenced at {%d, %d} for stn-line", a, tc.net, tc.seq)
			}
		})
	}
}
