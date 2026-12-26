//go:build docker

package engine

import (
	"fmt"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
)

// TestLateButtons_CoreRefusesWhatChangedSinceThePress: SEND TO QUALITY HOLD,
// plain or behind a light curtain, VERIFY GOOD, a recall and SEND BACK are orders
// that can reach Core long after they were pressed. Each names the load the
// person saw, and a VERIFY GOOD the hold. Core makes the order while the bin is
// what they saw; once it has been loaded or cleared, or held again, it refuses,
// in the words the station shows and with the spot's row, and writes nothing. An
// older station names neither, and its order acts on what stands there.
// cost: 20 leaves on one database, a bin and an order or a refusal each.
func TestLateButtons_CoreRefusesWhatChangedSinceThePress(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, simulator.New())
	d := eng.Dispatcher()

	type spot struct {
		at, to string
		bin    *domain.Bin
		holdAt *time.Time
	}
	move := func(s spot, p protocol.OrderRequest) func(env *protocol.Envelope, uuid string) {
		p.OrderType, p.Quantity, p.SourceNode, p.DeliveryNode, p.BinID = protocol.OrderTypeMove, 1, s.at, s.to, s.bin.ID
		return func(env *protocol.Envelope, uuid string) {
			p.OrderUUID = uuid
			d.HandleOrderRequest(env, &p)
		}
	}
	button := map[string]func(s spot, old bool) func(env *protocol.Envelope, uuid string){}
	epoch := func(s spot, old bool) int64 {
		if old {
			return 0
		}
		return s.bin.DeltaEpoch
	}
	button["SEND TO QUALITY HOLD"] = func(s spot, old bool) func(*protocol.Envelope, string) {
		return move(s, protocol.OrderRequest{QualityHoldBy: "line-1", Epoch: epoch(s, old)})
	}
	button["SEND TO QUALITY HOLD behind a curtain"] = func(s spot, old bool) func(*protocol.Envelope, string) {
		return func(env *protocol.Envelope, uuid string) {
			d.HandleComplexOrderRequest(env, &protocol.ComplexOrderRequest{
				OrderUUID: uuid, Quantity: 1, ProcessNode: s.at, QualityHoldBy: "line-1", Epoch: epoch(s, old),
				Steps: []protocol.ComplexOrderStep{
					{Action: protocol.ActionWait, Node: s.at, WaitKind: protocol.WaitKindStation},
					{Action: protocol.ActionPickup, Node: s.at, BinID: s.bin.ID, Takes: protocol.TakesOld},
					{Action: protocol.ActionDropoff, Node: s.to},
				},
			})
		}
	}
	button["VERIFY GOOD"] = func(s spot, old bool) func(*protocol.Envelope, string) {
		p := protocol.OrderRequest{QualityRelease: true, Epoch: epoch(s, old)}
		if !old {
			p.HoldAt = s.holdAt
		}
		return move(s, p)
	}
	button["SEND BACK"] = func(s spot, old bool) func(*protocol.Envelope, string) {
		return move(s, protocol.OrderRequest{Epoch: epoch(s, old)})
	}

	const same, another, emptied, again, off, away = "as it was", "another load", "cleared", "held again", "taken off hold", "moved away"
	const bare, heldAgain = "the bin changed since you looked — it now holds %[1]s (bare)", "%[1]s was put on hold again since you looked — it stays held"
	const gone = "bin %[1]s is not at that source (%[2]s)"
	loaded := "the bin changed since you looked — it now holds %[1]s (" + sd.Payload.Code + ")"
	for i, c := range []struct {
		button, since string
		old           bool
		refused       string // "" for an order made
	}{
		{"SEND TO QUALITY HOLD", same, false, ""},
		{"SEND TO QUALITY HOLD", another, false, loaded},
		{"SEND TO QUALITY HOLD", emptied, false, bare},
		{"SEND TO QUALITY HOLD", away, false, gone},
		{"SEND TO QUALITY HOLD", another, true, ""},
		{"SEND TO QUALITY HOLD behind a curtain", same, false, ""},
		{"SEND TO QUALITY HOLD behind a curtain", another, false, loaded},
		{"SEND TO QUALITY HOLD behind a curtain", emptied, false, bare},
		{"SEND TO QUALITY HOLD behind a curtain", away, false, gone},
		{"SEND TO QUALITY HOLD behind a curtain", another, true, ""},
		{"VERIFY GOOD", same, false, ""},
		{"VERIFY GOOD", another, false, loaded},
		{"VERIFY GOOD", again, false, heldAgain},
		{"VERIFY GOOD", off, false, ""},
		{"VERIFY GOOD", away, false, gone},
		{"VERIFY GOOD", again, true, ""},
		{"SEND BACK", same, false, ""},
		{"SEND BACK", another, false, loaded},
		{"SEND BACK", away, false, gone},
		{"SEND BACK", another, true, ""},
	} {
		name := c.button + ", " + c.since
		if c.old {
			name += ", from an older station"
		}
		t.Run(name, func(t *testing.T) {
			s := spot{at: fmt.Sprintf("LB-%d", i), to: fmt.Sprintf("LB-TO-%d", i)}
			ids := map[string]int64{}
			for _, n := range []string{s.at, s.to, s.at + "-AWAY"} {
				node := &nodes.Node{Name: n, Enabled: true}
				testutil.MustNoErr(t, db.CreateNode(node), "node "+n)
				ids[n] = node.ID
			}
			label := fmt.Sprintf("LB-BIN-%d", i)
			bin := createTestBinAtNode(t, db, sd.Payload.Code, ids[s.at], label)
			if c.button == "VERIFY GOOD" {
				testutil.MustNoErr(t, db.SetBinQualityHold(bin.ID, true, "line-1"), "held")
			}
			read := func() *domain.Bin {
				b, err := db.GetBin(bin.ID)
				testutil.MustNoErr(t, err, "the bin")
				return b
			}
			s.bin = read()
			testutil.MustNoErr(t, db.QueryRow(`SELECT hold_at FROM bins WHERE id = $1`, bin.ID).Scan(&s.holdAt), "the hold")
			press := button[c.button](s, c.old)

			switch c.since {
			case another:
				_, err := db.Exec(`UPDATE bins SET delta_epoch = delta_epoch + 1, uop_remaining = 40 WHERE id = $1`, bin.ID)
				testutil.MustNoErr(t, err, "loaded again")
			case emptied:
				_, err := db.Exec(`UPDATE bins SET delta_epoch = delta_epoch + 1, payload_code = '', uop_remaining = 0, manifest = NULL WHERE id = $1`, bin.ID)
				testutil.MustNoErr(t, err, "cleared")
			case again:
				testutil.MustNoErr(t, db.SetBinQualityHold(bin.ID, false, ""), "taken off")
				testutil.MustNoErr(t, db.SetBinQualityHold(bin.ID, true, "line-2"), "held again")
			case off:
				testutil.MustNoErr(t, db.SetBinQualityHold(bin.ID, false, ""), "taken off")
			case away:
				_, err := db.Exec(`UPDATE bins SET node_id = $2 WHERE id = $1`, bin.ID, ids[s.at+"-AWAY"])
				testutil.MustNoErr(t, err, "moved")
			}
			_, before := holdOfBin(t, db, bin.ID)

			uuid := fmt.Sprintf("lb-%d", i)
			env := testEnvelope()
			env.ID = "env-" + uuid
			refused := d.RefusalsFor(env, func() { press(env, uuid) })
			held, by := holdOfBin(t, db, bin.ID)
			if c.refused == "" {
				if len(refused) != 0 {
					t.Fatalf("refused: %+v", refused)
				}
				testdb.RequireOrder(t, db, uuid)
				if want := c.button != "VERIFY GOOD" && c.button != "SEND BACK"; held != want {
					t.Errorf("the bin's hold is %t, want %t", held, want)
				}
				return
			}
			want := fmt.Sprintf(c.refused, label, s.at)
			if len(refused) != 1 || refused[0].Detail != want {
				t.Fatalf("refusals = %+v, want one saying %q", refused, want)
			}
			if o, err := db.GetOrderByUUID(uuid); err == nil && o != nil {
				t.Errorf("a refused %s was born: order %d", c.button, o.ID)
			}
			if by != before || held != (before != "") {
				t.Errorf("a refused %s left the bin's hold {%t %q}, want it held by %q", c.button, held, by, before)
			}
		})
	}
}
