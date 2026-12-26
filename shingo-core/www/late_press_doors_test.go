//go:build docker

package www

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"shingo/protocol"
	"shingo/protocol/testutil"

	"shingocore/internal/testdb"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// heldRow is the window's bin as the held list shows it: what an UNHOLD is
// pressed on.
func (w *pressWindow) heldRow(t *testing.T) protocol.HeldBinRow {
	t.Helper()
	rows, err := w.db.ListHeldBins()
	testutil.MustNoErr(t, err, "the held bins")
	for _, r := range rows {
		if r.BinID == w.bin {
			return r
		}
	}
	t.Fatalf("bin %d is not on the held list %+v", w.bin, rows)
	return protocol.HeldBinRow{}
}

// mark is the bin's hold as it stands.
func (w *pressWindow) mark(t *testing.T) string {
	t.Helper()
	var at, by string
	testutil.MustNoErr(t, w.db.QueryRow(`SELECT COALESCE(hold_at::text, 'not held'), hold_by FROM bins WHERE id=$1`, w.bin).Scan(&at, &by), "the hold")
	return at + " " + by
}

// TestQualityHoldDoor_ACopyThatLandsAnHourLate: an UNHOLD can reach Core long
// after it was pressed. A second copy is answered with the first answer and
// writes nothing; one Core never had is taken only while the bin is held by the
// hold the person saw, on the load they saw it on. An older station names
// neither, and its hold and unhold act on what stands there.
// cost: 16 leaves, a press, a copy and a moment each, each its own database: what a late copy writes shows only in the row its door leaves.
func TestQualityHoldDoor_ACopyThatLandsAnHourLate(t *testing.T) {
	t.Parallel()
	const nothing, again, another, off = "nothing changed since", "held again since", "another load since", "the hold taken off since"
	type late map[string]string
	unhold := func(w *pressWindow) map[string]any {
		return map[string]any{"bin_id": w.bin, "hold": false, "by": "containment-screen"}
	}
	for _, p := range []struct {
		name  string
		body  func(t *testing.T, w *pressWindow) any
		copy  bool // a second copy of one Core answered
		wants late
	}{
		{name: "UNHOLD, a second copy", copy: true, body: named(unhold),
			wants: late{nothing: "first answer", again: "first answer", another: "first answer", off: "first answer"}},
		{name: "UNHOLD, one Core never had", body: named(unhold),
			wants: late{nothing: "200, wrote", again: "409", another: "409", off: "200"}},
		{name: "an older station's UNHOLD", body: func(_ *testing.T, w *pressWindow) any { return unhold(w) },
			wants: late{nothing: "200, wrote", again: "200, wrote", another: "200, wrote", off: "200"}},
		{name: "an older station's HOLD", body: func(_ *testing.T, w *pressWindow) any {
			return map[string]any{"bin_id": w.bin, "hold": true, "by": "line-1"}
		}, wants: late{nothing: "200, wrote", again: "200, wrote", another: "200, wrote", off: "200, wrote"}},
	} {
		for _, since := range []string{nothing, again, another, off} {
			t.Run(p.name+", "+since, func(t *testing.T) {
				t.Parallel()
				w, id := newPressWindow(t), uuid.NewString()
				w.load(t, 30)
				testutil.MustNoErr(t, w.db.SetBinQualityHold(w.bin, true, "line-1"), "held")
				body := p.body(t, w)
				if p.copy {
					if w.handle(t, id, protocol.AskQualityHold, body); w.answers[len(w.answers)-1] != http.StatusOK {
						t.Fatalf("the first copy answered %v", w.answers)
					}
				}
				switch since {
				case again:
					testutil.MustNoErr(t, w.db.SetBinQualityHold(w.bin, false, ""), "taken off")
					testutil.MustNoErr(t, w.db.SetBinQualityHold(w.bin, true, "line-2"), "held again")
				case another:
					w.load(t, 40)
				case off:
					testutil.MustNoErr(t, w.db.SetBinQualityHold(w.bin, false, ""), "taken off")
				}
				before, answered := w.mark(t), len(w.answers)
				w.handle(t, id, protocol.AskQualityHold, body)
				got := "first answer"
				if len(w.answers) > answered {
					got = fmt.Sprint(w.answers[answered])
				}
				after := w.mark(t)
				if after != before {
					got += ", wrote"
				}
				if want := p.wants[since]; got != want {
					t.Errorf("answered %q, want %q\n before %s\n after  %s", got, want, before, after)
				}
			})
		}
	}
}

// named is an UNHOLD as the containment page presses it: with the load and the
// hold it saw.
func named(unhold func(*pressWindow) map[string]any) func(*testing.T, *pressWindow) any {
	return func(t *testing.T, w *pressWindow) any {
		body, row := unhold(w), w.heldRow(t)
		body["epoch"], body["hold_at"] = w.read(t).DeltaEpoch, row.HoldAt
		return body
	}
}

// requestLoader is a two-window shared loader of role, LR-W1 and LR-W2, fed
// from a market.
func (w *pressWindow) requestLoader(t *testing.T, role string) (key string) {
	t.Helper()
	market := &nodes.Node{Name: "LR-MARKET", Enabled: true}
	testutil.MustNoErr(t, w.db.CreateNode(market), "market")
	id, err := w.db.CreateLoader(loaders.Loader{Name: "LR", Role: role, Layout: loaders.LayoutSharedWindow,
		Replenishment: loaders.ReplenishmentOperator, InboundSource: market.Name})
	testutil.MustNoErr(t, err, "loader")
	for _, name := range []string{"LR-W1", "LR-W2"} {
		n := &nodes.Node{Name: name, Enabled: true}
		testutil.MustNoErr(t, w.db.CreateNode(n), name)
		testutil.MustNoErr(t, w.db.UpsertLoaderHome(loaders.Home{LoaderID: id, PositionNodeID: n.ID}), "window "+name)
	}
	testutil.MustNoErr(t, w.db.UpsertLoaderPayload(loaders.Payload{LoaderID: id, PayloadCode: w.sd.Payload.Code}), "payload")
	return loaders.Key(id)
}

// carrierTo is an order of station's bringing a carrier of part to LR-W2; when
// came is set it has ended, and its bin stands there.
func (w *pressWindow) carrierTo(t *testing.T, uuid, station, part string, pull protocol.OrderType, came bool) {
	t.Helper()
	o := &orders.Order{EdgeUUID: uuid, StationUID: station, OrderType: pull, Status: protocol.StatusPending, Quantity: 1,
		DeliveryNode: "LR-W2", PayloadCode: part}
	if pull == protocol.OrderTypeRetrieveEmpty {
		o.SourceIntent = "empty"
	}
	testutil.MustNoErr(t, w.db.CreateOrder(o), "the order "+uuid)
	if came {
		w.brought(t, uuid)
	}
}

// brought ends the order uuid with its bin standing at LR-W2.
func (w *pressWindow) brought(t *testing.T, uuid string) {
	t.Helper()
	at, err := w.db.GetNodeByDotName("LR-W2")
	testutil.MustNoErr(t, err, "the window")
	b := testdb.CreateBinAtNode(t, w.db, "", at.ID, "LR-"+uuid)
	_, err = w.db.Exec(`INSERT INTO order_bins (order_id, bin_id, pick_step, drop_step) SELECT id, $2, 0, 1 FROM orders WHERE edge_uuid=$1`, uuid, b.ID)
	testutil.MustNoErr(t, err, "its bin")
	_, err = w.db.Exec(`UPDATE orders SET status='confirmed', completed_at=now() WHERE edge_uuid=$1`, uuid)
	testutil.MustNoErr(t, err, "it ended")
}

// TestLoaderRetrieveDoor_ACopyThatLandsAnHourLate: a person's request at a
// loader can reach Core long after it was pressed. A second copy is answered
// with the first answer and orders nothing. One Core never had orders its bin
// unless one was ordered or brought there for the station since, which it is
// told from what the station saw: the orders it knew of, the bin at each window
// and what its own earlier requests still ask for. Another station's bins and
// another part's are not the answer to it. An older station says nothing of what
// it saw, and its request is judged on what stands there now.
// cost: 14 leaves, a request and a moment each, each its own database: what a late request orders shows only in the orders its door leaves.
func TestLoaderRetrieveDoor_ACopyThatLandsAnHourLate(t *testing.T) {
	t.Parallel()
	const (
		nothing, ordered, brought = "nothing changed since", "one ordered since", "one brought since"
		known, theirs, otherPart  = "the one it knew of brought since", "another station's ordered since", "another part's ordered since"
		empty, full               = protocol.OrderTypeRetrieveEmpty, protocol.OrderTypeRetrieve
		one, none, first          = "200, ordered 1", "200, ordered 0 and said why", "first answer, ordered 0"
	)
	saw := func(more map[string]any) map[string]any {
		seen := map[string]any{"bins": map[string]int64{"LR-W1": 0, "LR-W2": 0}}
		for k, v := range more {
			seen[k] = v
		}
		return seen
	}
	for _, c := range []struct {
		name  string
		pull  protocol.OrderType
		seen  map[string]any
		copy  bool // a second copy of one Core answered
		since string
		want  string
	}{
		{name: "a second copy", pull: empty, seen: saw(nil), copy: true, since: nothing, want: first},
		{name: "a second copy", pull: empty, seen: saw(nil), copy: true, since: brought, want: first},
		{name: "an empty", pull: empty, seen: saw(nil), since: nothing, want: one},
		{name: "an empty", pull: empty, seen: saw(nil), since: ordered, want: none},
		{name: "an empty", pull: empty, seen: saw(nil), since: brought, want: none},
		{name: "an empty", pull: empty, seen: saw(map[string]any{"orders": []string{"known"}}), since: known, want: one},
		{name: "an empty", pull: empty, seen: saw(nil), since: theirs, want: one},
		{name: "an empty behind another request of the station", pull: empty, seen: saw(map[string]any{"ahead": 1}), since: ordered, want: one},
		{name: "an empty behind another request of the station", pull: empty, seen: saw(map[string]any{"ahead": 1}), since: brought, want: one},
		{name: "a full", pull: full, seen: saw(nil), since: ordered, want: none},
		{name: "a full", pull: full, seen: saw(nil), since: otherPart, want: one},
		{name: "an older station's empty", pull: empty, since: nothing, want: one},
		{name: "an older station's empty", pull: empty, since: ordered, want: one},
		{name: "an older station's empty", pull: empty, since: brought, want: one},
	} {
		t.Run(c.name+", "+c.since, func(t *testing.T) {
			t.Parallel()
			w, id := newPressWindow(t), uuid.NewString()
			role, direction := loaders.RoleProduce, protocol.LoaderRetrieveEmpty
			if c.pull == full {
				role, direction = loaders.RoleConsume, protocol.LoaderRetrieveFull
			}
			body := map[string]any{"loader_key": w.requestLoader(t, role), "direction": direction, "origin": protocol.LoaderAskOperator,
				"payload_code": w.sd.Payload.Code, "member_node": "LR-W1", "count": 1, "origin_class": protocol.OriginClassNoDemand}
			if c.seen != nil {
				body["seen"] = c.seen
			}
			if c.since == known {
				w.carrierTo(t, "known", "line-1", "", c.pull, false)
			}
			if c.copy {
				if w.handle(t, id, protocol.AskLoaderRetrieve, body); w.answers[len(w.answers)-1] != http.StatusOK {
					t.Fatalf("the first copy answered %v", w.answers)
				}
			}
			switch c.since {
			case ordered:
				w.carrierTo(t, "since", "line-1", w.sd.Payload.Code, c.pull, false)
			case brought:
				w.carrierTo(t, "since", "line-1", w.sd.Payload.Code, c.pull, true)
			case known:
				w.brought(t, "known")
			case theirs:
				w.carrierTo(t, "since", "line-2", w.sd.Payload.Code, c.pull, false)
			case otherPart:
				w.carrierTo(t, "since", "line-1", "SYN-OTHER", c.pull, false)
			}
			before, answered := w.orders(t), len(w.answers)
			w.handle(t, id, protocol.AskLoaderRetrieve, body)
			got := "first answer"
			if len(w.answers) > answered {
				got = fmt.Sprint(w.answers[answered])
			}
			got += fmt.Sprintf(", ordered %d", w.orders(t)-before)
			var said protocol.LoaderRetrieveResponse
			testutil.MustNoErr(t, json.Unmarshal(w.last.Body, &said), "the answer")
			if said.Skipped != "" {
				got += " and said why"
			}
			if got != c.want {
				t.Errorf("answered %q, want %q (it said %q)", got, c.want, said.Skipped)
			}
		})
	}
}

// orders is how many orders Core holds.
func (w *pressWindow) orders(t *testing.T) (n int) {
	t.Helper()
	testutil.MustNoErr(t, w.db.QueryRow(`SELECT COUNT(*) FROM orders`).Scan(&n), "the orders")
	return n
}

// home is what a home's clear writes: the bin on it, and how many orders Core
// has made.
func (w *pressWindow) home(t *testing.T, name string) string {
	t.Helper()
	var bin string
	var made int
	testutil.MustNoErr(t, w.db.QueryRow(`SELECT COALESCE((SELECT string_agg(b.label || ' ' || b.payload_code || ' ' || b.uop_remaining || ' load ' || b.delta_epoch, ',')
		FROM bins b JOIN nodes n ON n.id = b.node_id WHERE n.name = $1), 'no bin'), (SELECT COUNT(*) FROM orders)`, name).Scan(&bin, &made), "the home")
	return fmt.Sprintf("%s, %d orders", bin, made)
}

// TestClearHomeDoor_ACopyThatLandsAnHourLate: a home's clear can reach Core long
// after it was pressed. A second copy is answered with the first answer and
// writes nothing; one Core never had is taken only while the bin on the home is
// the one the person took their full off, under the load they saw. An older
// station names neither, and clears what stands there.
// cost: 11 leaves, a press, a copy and a moment each, each its own database: what a late copy writes shows only in the rows its door leaves.
func TestClearHomeDoor_ACopyThatLandsAnHourLate(t *testing.T) {
	t.Parallel()
	const nothing, loaded, another, gone = "nothing changed since", "loaded again since", "another bin since", "the bin has left"
	type late map[string]string
	for _, p := range []struct {
		name  string
		old   bool // an older station's, naming no bin
		copy  bool // a second copy of one Core answered
		wants late
	}{
		{name: "a second copy", copy: true, wants: late{nothing: "first answer", loaded: "first answer", another: "first answer"}},
		{name: "one Core never had", wants: late{nothing: "200, wrote", loaded: "409: the bin changed since you looked — it now holds CHW-E (CHW-PART)",
			another: "409: the bin changed since you looked — it now holds CHW-F (CHW-PART)", gone: "400: CHW-H has no bin with parts to clear"}},
		{name: "an older station's", old: true, wants: late{nothing: "200, wrote", loaded: "200, wrote", another: "200, wrote",
			gone: "400: CHW-H has no bin with parts to clear"}},
	} {
		for since, want := range p.wants {
			t.Run(p.name+", "+since, func(t *testing.T) {
				t.Parallel()
				w, id := newPressWindow(t), uuid.NewString()
				full, _ := clearHomeRig(t, &doorFix{h: w.h, db: w.db, sd: w.sd})
				body := map[string]any{"home_node": "CHW-H", "bin_id": full.ID, "epoch": full.DeltaEpoch}
				if p.old {
					body = map[string]any{"home_node": "CHW-H"}
				}
				if p.copy {
					if w.handle(t, id, protocol.AskClearHome, body); w.answers[len(w.answers)-1] != http.StatusOK {
						t.Fatalf("the first copy answered %v: %s", w.answers, w.last.Sentence)
					}
				}
				move := func(bin int64, to any) {
					_, err := w.db.Exec(`UPDATE bins SET node_id=(SELECT id FROM nodes WHERE name=$2), claimed_by=NULL WHERE id=$1`, bin, to)
					testutil.MustNoErr(t, err, "the bin moves")
				}
				switch since {
				case loaded:
					_, err := w.db.Exec(`UPDATE bins SET payload_code='CHW-PART', uop_remaining=10, manifest='{"items":[]}', manifest_confirmed=true,
						claimed_by=NULL, delta_epoch=delta_epoch+2 WHERE id=$1`, full.ID)
					testutil.MustNoErr(t, err, "cleared and loaded again")
				case another:
					move(full.ID, w.sd.LineNode.Name)
					next := testdb.CreateBinAtNode(t, w.db, "CHW-PART", w.sd.LineNode.ID, "CHW-F")
					testutil.MustNoErr(t, w.db.SetBinManifest(next.ID, `{"items":[]}`, "CHW-PART", 10), "another full")
					testutil.MustNoErr(t, w.db.ConfirmBinManifest(next.ID, ""), "confirmed")
					move(next.ID, "CHW-H")
				case gone:
					move(full.ID, w.sd.LineNode.Name)
				}
				before, answered := w.home(t, "CHW-H"), len(w.answers)
				w.handle(t, id, protocol.AskClearHome, body)
				got := "first answer"
				if len(w.answers) > answered {
					if got = fmt.Sprint(w.answers[answered]); w.last.Sentence != "" {
						got += ": " + w.last.Sentence
					}
				}
				after := w.home(t, "CHW-H")
				if after != before {
					got += ", wrote"
				}
				if got != want {
					t.Errorf("answered %q, want %q\n before %s\n after  %s", got, want, before, after)
				}
			})
		}
	}
}
