//go:build docker

package www

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"shingo/protocol"
	"shingo/protocol/testutil"

	"shingocore/acts"
	"shingocore/asks"
	"shingocore/internal/testdb"
	"shingocore/material"
	"shingocore/messaging"
	"shingocore/store"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/plantclaims"
	"shingocore/store/stationlog"
)

// acts_docker_test.go: the doors run for a person's act (acts.go), each with a
// runner's part of the test's own: a row it closes the act by, in the door's
// transaction.

// actWorld is a Core of its own for the acts of line-1, and what its runner
// keeps of them: closed_acts, a row an act, once.
type actWorld struct {
	*pressWindow
	counter *store.QueryCounter
	row     int64
}

func newActWorld(t *testing.T) *actWorld {
	t.Helper()
	w, counter := faultWindow(t)
	for _, stmt := range []string{
		`INSERT INTO edge_registry (station_uid, clock_offset_ms) VALUES ('line-1', 0)`,
		`CREATE TABLE closed_acts (act text PRIMARY KEY, body jsonb NOT NULL, count int, era bigint NOT NULL, as_of bigint NOT NULL)`,
	} {
		_, err := w.db.Exec(stmt)
		testutil.MustNoErr(t, err, stmt)
	}
	return &actWorld{pressWindow: w, counter: counter}
}

// act is a press on bin at node, the next row of line-1's log, pressed now.
func (w *actWorld) act(t *testing.T, kind, node string, bin int64, ask any) acts.Act {
	t.Helper()
	w.row++
	return acts.Act{Station: "line-1", Era: 1, Row: w.row, LogAct: protocol.LogAct{Act: uuid.NewString(), Kind: kind, Node: node, Bin: bin,
		At: time.Now().UTC().Format(protocol.LogTimeLayout), Ask: mustJSON(t, ask)}}
}

// run runs a through its door, as the runner does.
func (w *actWorld) run(t *testing.T, a acts.Act) asks.Result {
	t.Helper()
	door := w.h.doors().ActDoors()[a.Kind]
	if door == nil {
		t.Fatalf("Core has no act door for %s", a.Kind)
	}
	return door(a, func(tx *sql.Tx, o acts.Outcome) error {
		body, err := json.Marshal(o.Body)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO closed_acts (act, body, count, era, as_of) VALUES ($1, $2, $3, $4, $5)`,
			a.Act, string(body), o.Count, o.AsOfEra, o.AsOf)
		return err
	})
}

// closed is what the runner has of a: "open", or the number its seat is told and
// the row that is as of, and its answer.
func (w *actWorld) closed(t *testing.T, a acts.Act) (says, body string) {
	t.Helper()
	var count *int
	var era, asOf int64
	err := w.db.QueryRow(`SELECT body, count, era, as_of FROM closed_acts WHERE act = $1`, a.Act).Scan(&body, &count, &era, &asOf)
	if errors.Is(err, sql.ErrNoRows) {
		return "open", ""
	}
	testutil.MustNoErr(t, err, "the act as closed")
	told := "no number"
	if count != nil {
		told = fmt.Sprint(*count)
	}
	return fmt.Sprintf("told %s as of %d/%+d", told, era, asOf-a.Row), body
}

// clockTime is a time of day in a sentence.
var clockTime = regexp.MustCompile(`\b\d\d:\d\d\b`)

// loadOf is a LOAD of n on the window's bin as it stands.
func (w *actWorld) loadOf(t *testing.T, n int64) acts.Act {
	t.Helper()
	at := w.sd.StorageNode.Name
	return w.act(t, protocol.AskBinLoad, at, w.bin, protocol.BinLoadRequest{NodeName: at, BinID: w.bin, Epoch: w.read(t).DeltaEpoch,
		Expect: protocol.LoadExpectBare, PayloadCode: w.sd.Payload.Code, UOPCount: &n, CoreSends: true})
}

// clearOf is a CLEAR of the window's bin as it stands.
func (w *actWorld) clearOf(t *testing.T) acts.Act {
	t.Helper()
	at := w.sd.StorageNode.Name
	return w.act(t, protocol.AskBinClear, at, w.bin, protocol.BinClearRequest{NodeName: at, BinID: w.bin, Epoch: w.read(t).DeltaEpoch, CoreSends: true})
}

// pushOf is a PUSH of a loaded bin held at a window that sends its fulls on.
func (w *actWorld) pushOf(t *testing.T) acts.Act {
	t.Helper()
	b := testdb.CreateBinAtNode(t, w.db, w.sd.Payload.Code, w.sendingWindow(t, loaders.RoleProduce), "DF-1")
	_, err := w.db.Exec(`UPDATE bins SET locked = true, locked_by = 'hold' WHERE id = $1`, b.ID)
	testutil.MustNoErr(t, err, "the window's hold")
	return w.act(t, protocol.AskBinPush, "DF-W", b.ID, protocol.BinPushRequest{NodeName: "DF-W", BinID: b.ID, Epoch: b.DeltaEpoch})
}

// countOf is a COUNT of n of the window's bin as it stands.
func (w *actWorld) countOf(t *testing.T, n int) acts.Act {
	t.Helper()
	at := w.sd.StorageNode.Name
	return w.act(t, protocol.AskBinCount, at, w.bin, protocol.BinCountRequest{NodeName: at, BinID: w.bin, Epoch: w.read(t).DeltaEpoch, ActualUOP: n, Actor: "window-counter"})
}

// clearHomeOf is a clear of the full at a home whose partial waits on a buffer.
func (w *actWorld) clearHomeOf(t *testing.T) acts.Act {
	t.Helper()
	full, _ := clearHomeRig(t, &doorFix{h: w.h, db: w.db, sd: w.sd})
	return w.act(t, protocol.AskClearHome, "CHW-H", full.ID, protocol.ClearHomeRequest{HomeNode: "CHW-H", BinID: full.ID, Epoch: full.DeltaEpoch})
}

// requestOf is a request for n empties at a loader of two bare windows.
func (w *actWorld) requestOf(t *testing.T, n int) acts.Act {
	t.Helper()
	return w.act(t, protocol.AskLoaderRetrieve, "LR-W1", w.bin, protocol.LoaderRetrieveRequest{LoaderKey: w.requestLoader(t, loaders.RoleProduce),
		Direction: protocol.LoaderRetrieveEmpty, Origin: protocol.LoaderAskOperator, PayloadCode: w.sd.Payload.Code, MemberNode: "LR-W1",
		Count: n, OriginClass: protocol.OriginClassNoDemand, Seen: &protocol.LoaderSeen{Bins: map[string]int64{"LR-W1": 0, "LR-W2": 0}}})
}

// drawn is n strokes on the window's bin, the station's next rows, each counted
// as its page counts it.
func (w *actWorld) drawn(t *testing.T, n int) {
	t.Helper()
	for range n {
		w.row++
		_, err := w.db.Exec(`WITH counted AS (UPDATE bins SET uop_remaining = uop_remaining - 1 WHERE id = $2)
			INSERT INTO station_log_verdicts (station_uid, era, id, kind, verdict, cart, parts) VALUES ('line-1', 1, $1, 'draw', 'stands', $2, -1)`, w.row, w.bin)
		testutil.MustNoErr(t, err, "a stroke")
	}
}

// landed is a robot setting bin down at the window, as its placement says.
func (w *actWorld) landed(t *testing.T, bin int64) {
	t.Helper()
	_, err := w.db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, to_node_id)
		VALUES (nextval('bin_placement_seq'), $1, 'arrival', $2)`, bin, w.sd.StorageNode.ID)
	testutil.MustNoErr(t, err, "the landing")
}

// stamp is the window's placement stamp as its tile shows it, 0 for none.
func (w *actWorld) stamp(t *testing.T) (seq int64) {
	t.Helper()
	testutil.MustNoErr(t, w.db.QueryRow(`SELECT COALESCE(max(seq), 0) FROM bin_placements WHERE to_node_id = $1`, w.sd.StorageNode.ID).Scan(&seq), "the stamp")
	return seq
}

// TestWindowActs_ALoad: a person's LOAD of 7 runs as an act. Taken, it is the
// ask's LOAD, closed in the LOAD's own transaction with the ask's answer and the
// 7 as of its row; a close that fails leaves nothing of the LOAD. It is judged
// on the load it names, or on the one the act it was pressed behind left: behind
// one that was not taken it is refused, and so it is where the bin was loaded or
// counted at Core since, or a robot has brought another bin there. The strokes
// after the press that Core has counted do not refuse it, and come off the 7, a
// REPLACE's too.
// cost: 13 leaves, a press and what came of it each, each its own database: what an act writes shows only in the rows its door leaves.
func TestWindowActs_ALoad(t *testing.T) {
	t.Parallel()
	const taken = "200, told 7 as of 1/+0, holds 7"
	refused := func(sentence string) string { return "409 " + sentence + ", open, holds " }
	for _, c := range []struct {
		name string
		act  func(t *testing.T, w *actWorld) acts.Act
		want string
	}{
		{"the bin stands as it did", func(t *testing.T, w *actWorld) acts.Act { return w.loadOf(t, 7) }, taken},
		{"two strokes after it are counted", func(t *testing.T, w *actWorld) acts.Act {
			a := w.loadOf(t, 7)
			w.drawn(t, 2)
			return a
		}, "200, told 7 as of 1/+0, holds 5"},
		{"its close fails", func(t *testing.T, w *actWorld) acts.Act {
			a := w.loadOf(t, 7)
			_, err := w.db.Exec(`ALTER TABLE closed_acts ADD CHECK (count <> 7)`)
			testutil.MustNoErr(t, err, "a runner that cannot close it")
			return a
		}, "500 Core could not load LATE-1. Press again., open, holds 100"},
		{"behind a CLEAR that was taken", func(t *testing.T, w *actWorld) acts.Act {
			w.load(t, 30)
			a := w.loadOf(t, 7)
			w.handle(t, uuid.NewString(), protocol.AskBinClear, protocol.BinClearRequest{NodeName: w.sd.StorageNode.Name, BinID: w.bin, CoreSends: true})
			a.Before = &acts.Closed{Taken: true, Bin: w.bin, Epoch: w.read(t).DeltaEpoch}
			return a
		}, taken},
		{"behind one that was refused", func(t *testing.T, w *actWorld) acts.Act {
			a := w.loadOf(t, 7)
			a.Before = &acts.Closed{Bin: w.bin, Why: "a robot is coming for the bin"}
			return a
		}, refused("the press before this one was not taken: a robot is coming for the bin") + "100"},
		{"behind one Core does not know", func(t *testing.T, w *actWorld) acts.Act {
			a := w.loadOf(t, 7)
			a.Before = &acts.Closed{}
			return a
		}, refused("the press before this one was not taken — nothing was done") + "100"},
		{"loaded by another since", func(t *testing.T, w *actWorld) acts.Act {
			a := w.loadOf(t, 7)
			w.load(t, 40)
			return a
		}, refused("the bin changed since you looked — it now holds LATE-1 (PART-A)") + "40"},
		{"counted at Core since", func(t *testing.T, w *actWorld) acts.Act {
			w.load(t, 30)
			a := w.loadOf(t, 7)
			_, err := w.h.engine.BinService().RecordCount(w.read(t), 40, "core-counter")
			testutil.MustNoErr(t, err, "a count at Core")
			return a
		}, refused("bin LATE-1 was counted at 40 at Core at HH:MM, after your LOAD — nothing was loaded") + "40"},
		{"another bin brought since", func(t *testing.T, w *actWorld) acts.Act {
			w.landed(t, w.bin)
			a := w.loadOf(t, 7)
			a.Placed = w.stamp(t)
			w.landed(t, testdb.CreateBinAtNode(t, w.db, "", w.sd.LineNode.ID, "LATE-2").ID)
			return a
		}, refused("a robot brought another bin to STORAGE-A1 since you looked — nothing was done") + "100"},
		{"another bin brought since, and its tile said no stamp", func(t *testing.T, w *actWorld) acts.Act {
			a := w.loadOf(t, 7)
			w.landed(t, testdb.CreateBinAtNode(t, w.db, "", w.sd.LineNode.ID, "LATE-2").ID)
			return a
		}, taken},
		{"the bin's own landing is told late", func(t *testing.T, w *actWorld) acts.Act {
			w.landed(t, testdb.CreateBinAtNode(t, w.db, "", w.sd.LineNode.ID, "LATE-2").ID)
			a := w.loadOf(t, 7)
			a.Placed = w.stamp(t)
			w.landed(t, w.bin)
			return a
		}, taken},
		{"onto a partial since drawn empty", func(t *testing.T, w *actWorld) acts.Act {
			w.load(t, 3)
			seven, at := int64(7), w.sd.StorageNode.Name
			a := w.act(t, protocol.AskBinLoad, at, w.bin, protocol.BinLoadRequest{NodeName: at, BinID: w.bin, Epoch: w.read(t).DeltaEpoch,
				Expect: protocol.LoadExpectReplace, PayloadCode: w.sd.Payload.Code, UOPCount: &seven, CoreSends: true})
			w.drawn(t, 4)
			return a
		}, "200, told 7 as of 1/+0, holds 3"},
		{"its ask does not read", func(t *testing.T, w *actWorld) acts.Act {
			a := w.loadOf(t, 7)
			a.Ask = json.RawMessage(`{"bin_id":"x"}`)
			return a
		}, "400 json: cannot unmarshal string into Go struct field BinLoadRequest.bin_id of type int64, open, holds 100"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newActWorld(t)
			a := c.act(t, w)
			before := did(t, w.db)
			res := w.run(t, a)
			says, body := w.closed(t, a)
			got := fmt.Sprintf("%d %s, %s, holds %d", res.Status, clockTime.ReplaceAllString(res.Sentence, "HH:MM"), says, w.read(t).UOPRemaining)
			if res.Status == http.StatusOK {
				got = fmt.Sprintf("%d, %s, holds %d", res.Status, says, w.read(t).UOPRemaining)
				var answer, stored protocol.BinLoadResponse
				testutil.MustNoErr(t, json.Unmarshal(mustJSON(t, res.Body), &answer), "the answer")
				testutil.MustNoErr(t, json.Unmarshal([]byte(body), &stored), "the closed body")
				b := w.read(t)
				if !reflect.DeepEqual(answer, stored) || stored.DeltaEpoch != b.DeltaEpoch || stored.UOPRemaining != 7 || stored.BinID != w.bin {
					t.Errorf("answered %+v and closed with %+v, want the ask's answer both times, on load %d", answer, stored, b.DeltaEpoch)
				}
			} else if after := did(t, w.db); after != before {
				t.Errorf("not taken, it wrote\n%s\nover\n%s", after, before)
			}
			if got != c.want {
				t.Errorf("answered %q, want %q", got, c.want)
			}
		})
	}
}

// TestWindowActs_AClear: a person's CLEAR of a bin of 30 runs as an act, where
// the window is a CMS boundary. What it takes is one number, in its answer, its
// ledger row and CMS's departure: the 30 it was pressed at, whatever the strokes
// after it that Core has counted, which stay on the bin; or the 40 a person
// counted at Core since, and the bin stays at 0. A close that fails leaves
// nothing of it.
func TestWindowActs_AClear(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		act  func(t *testing.T, w *actWorld) acts.Act
		want string
	}{
		{"the bin stands as it did", func(t *testing.T, w *actWorld) acts.Act { return w.clearOf(t) },
			"200, told 0 as of 1/+0, holds 0, took 30, ledger 30, CMS -30"},
		{"two strokes after it are counted", func(t *testing.T, w *actWorld) acts.Act {
			w.drawn(t, 3)
			a := w.clearOf(t)
			w.drawn(t, 2)
			return a
		}, "200, told 0 as of 1/+0, holds -2, took 27, ledger 27, CMS -27"},
		{"counted at Core since", func(t *testing.T, w *actWorld) acts.Act {
			claimSeatFor(t, w.db, "line-1", w.sd.StorageNode.Name)
			a := w.clearOf(t)
			w.drawn(t, 2)
			_, err := w.db.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ('line-1', 1, $1)
				ON CONFLICT (station_uid) DO UPDATE SET era = 1, applied_id = EXCLUDED.applied_id`, w.row)
			testutil.MustNoErr(t, err, "the rows Core has")
			_, err = w.h.engine.BinService().RecordCount(w.read(t), 40, "core-counter")
			testutil.MustNoErr(t, err, "a count at Core")
			return a
		}, "200, told 0 as of 1/+2, holds 0, took 40, ledger 40, CMS -40"},
		{"its close fails", func(t *testing.T, w *actWorld) acts.Act {
			_, err := w.db.Exec(`ALTER TABLE closed_acts ADD CHECK (count <> 0)`)
			testutil.MustNoErr(t, err, "a runner that cannot close it")
			return w.clearOf(t)
		}, "500, open, holds 30, took 0, ledger 0, CMS 0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newActWorld(t)
			room := &nodes.Node{Name: "ACT-ROOM", IsSynthetic: true, Enabled: true}
			testutil.MustNoErr(t, w.db.CreateNode(room), "the storeroom")
			testutil.MustNoErr(t, w.db.SetNodeProperty(room.ID, material.CMSStoreroomProperty, "ASTEST"), "its code")
			testutil.MustNoErr(t, w.db.CreatePayloadManifestItem(&payloads.ManifestItem{PayloadID: w.sd.Payload.ID, PartNumber: w.sd.Payload.Code, PartsPerCycle: 1}, ""), "the part's line")
			w.load(t, 30)
			_, err := w.db.Exec(`UPDATE nodes SET parent_id = $1 WHERE id = $2`, room.ID, w.sd.StorageNode.ID)
			testutil.MustNoErr(t, err, "the window in the storeroom")
			_, err = w.db.Exec(`UPDATE bins SET manifest = jsonb_build_object('items', jsonb_build_array(jsonb_build_object('part_number', $2::text))) WHERE id = $1`,
				w.bin, w.sd.Payload.Code)
			testutil.MustNoErr(t, err, "the bin's own line")
			a := c.act(t, w)
			res := w.run(t, a)
			says, body := w.closed(t, a)
			var stored protocol.BinClearResponse
			if body != "" {
				testutil.MustNoErr(t, json.Unmarshal([]byte(body), &stored), "the closed body")
			}
			var ledger, cms int
			testutil.MustNoErr(t, w.db.QueryRow(`SELECT COALESCE((SELECT before_uop FROM bin_uop_ledger WHERE bin_id = $1 AND op = 'clear_for_reuse'), 0),
				(SELECT COALESCE(sum(delta), 0) FROM cms_transactions WHERE source_type = 'clear')`, w.bin).Scan(&ledger, &cms), "what it wrote")
			got := fmt.Sprintf("%d, %s, holds %d, took %d, ledger %d, CMS %d", res.Status, says, w.read(t).UOPRemaining, stored.ClearedUOP, ledger, cms)
			if got != c.want {
				t.Errorf("answered %q (%s), want %q", got, res.Sentence, c.want)
			}
		})
	}
}

// TestWindowActs_APush: a person's PUSH of a held bin at a window that sends its
// fulls on. The hold comes off, and the act is closed with the trip Core made
// for the bin and no number: a PUSH leaves the count and the load as they were.
func TestWindowActs_APush(t *testing.T) {
	t.Parallel()
	w := newActWorld(t)
	a := w.pushOf(t)
	res := w.run(t, a)
	says, body := w.closed(t, a)
	var trip, held string
	testutil.MustNoErr(t, w.db.QueryRow(`SELECT o.edge_uuid, b.locked::text FROM orders o, bins b WHERE b.id = $1`, a.Bin).Scan(&trip, &held), "the trip and the hold")
	want := protocol.BinPushResponse{Status: "ok", SentOrder: trip}
	var stored protocol.BinPushResponse
	testutil.MustNoErr(t, json.Unmarshal([]byte(cmp.Or(body, "{}")), &stored), "the closed body")
	if says != "told no number as of 1/+0" || res.Body != any(want) || stored != want || held != "false" {
		t.Errorf("answered %s and closed %q with %+v, the bin held %s; want no number, %+v and no hold", answered(t, res), says, stored, held, want)
	}
}

// TestWindowActs_ACount: a person's COUNT of 25 of a bin of 30 runs as an act. It
// stands at its own row and is held against what Core had there, so strokes
// after it that Core counted first come off it once and are no discrepancy. One
// pressed before a person counted the bin at Core, or of a load that has ended,
// is refused and moves nothing.
func TestWindowActs_ACount(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		act  func(t *testing.T, w *actWorld) acts.Act
		want string
	}{
		{"the bin stands as it did", func(t *testing.T, w *actWorld) acts.Act { return w.countOf(t, 25) },
			"200, told 25 as of 1/+0, holds 25, expected 30, ledger 30 to 25"},
		{"two strokes after it are counted", func(t *testing.T, w *actWorld) acts.Act {
			w.drawn(t, 3)
			a := w.countOf(t, 25)
			w.drawn(t, 2)
			return a
		}, "200, told 25 as of 1/+0, holds 23, expected 27, ledger 27 to 25"},
		{"counted at Core since", func(t *testing.T, w *actWorld) acts.Act {
			a := w.countOf(t, 25)
			_, err := w.h.engine.BinService().RecordCount(w.read(t), 40, "core-counter")
			testutil.MustNoErr(t, err, "a count at Core")
			return a
		}, "409 bin LATE-1 was counted at 40 at Core at HH:MM, after your 25 — nothing was recorded, open, holds 40"},
		{"loaded again since", func(t *testing.T, w *actWorld) acts.Act {
			a := w.countOf(t, 25)
			w.load(t, 40)
			return a
		}, "409 bin LATE-1 changed since that count was taken — nothing was recorded, open, holds 40"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newActWorld(t)
			w.load(t, 30)
			a := c.act(t, w)
			before := did(t, w.db)
			res := w.run(t, a)
			says, body := w.closed(t, a)
			got := fmt.Sprintf("%d %s, %s, holds %d", res.Status, clockTime.ReplaceAllString(res.Sentence, "HH:MM"), says, w.read(t).UOPRemaining)
			if res.Status == http.StatusOK {
				var stored protocol.BinCountResponse
				testutil.MustNoErr(t, json.Unmarshal([]byte(body), &stored), "the closed body")
				var ledger string
				testutil.MustNoErr(t, w.db.QueryRow(`SELECT before_uop || ' to ' || after_uop FROM bin_uop_ledger WHERE bin_id = $1 AND op = 'cycle_count'`, w.bin).
					Scan(&ledger), "its ledger row")
				got = fmt.Sprintf("%d, %s, holds %d, expected %d, ledger %s", res.Status, says, w.read(t).UOPRemaining, stored.Expected, ledger)
			} else if after := did(t, w.db); after != before {
				t.Errorf("not taken, it wrote\n%s\nover\n%s", after, before)
			}
			if got != c.want {
				t.Errorf("answered %q, want %q", got, c.want)
			}
		})
	}
}

// TestWindowActs_AHomesClear: a person's clear of a full at a home runs as an
// act, closed as it is recorded: the home's 0 as of its own row, the load it
// left and the clear's order, and no arm, which is chosen after: where that
// fails the clear stays live, for the floor's re-run to choose. A bin the line
// has drawn empty since the press is cleared all the same, where an ask, which
// says nothing of when it was pressed, is refused.
func TestWindowActs_AHomesClear(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		ask   bool
		noArm bool // the empty's move, the third order of the clear, cannot be written
		drawn int
		want  string
	}{
		{"the bin stands as it did", false, false, 0, "200 , told 0 as of 1/+0, holds 0, arm spot"},
		{"no arm could be chosen", false, true, 0, "200 , told 0 as of 1/+0, holds 0, arm "},
		{"drawn empty since", false, false, 12, "200 , told 0 as of 1/+0, holds -12, arm spot"},
		{"an ask, drawn empty since", true, false, 12, "400 CHW-H has no bin with parts to clear, open, holds -2, arm "},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newActWorld(t)
			a := w.clearHomeOf(t)
			w.bin = a.Bin
			w.drawn(t, c.drawn)
			inserts := 0
			res, _ := failing(w.counter, func(_ int, sql string) bool {
				if strings.Contains(sql, "INSERT INTO orders") {
					inserts++
				}
				return c.noArm && inserts == 3
			}, func() asks.Result {
				if c.ask {
					return w.h.doors().AskClearHome("line-1", a.Ask)
				}
				return w.run(t, a)
			})
			says, body := w.closed(t, a)
			answer, _ := res.Body.(protocol.ClearHomeResponse)
			got := fmt.Sprintf("%d %s, %s, holds %d, arm %s", res.Status, res.Sentence, says, w.read(t).UOPRemaining, answer.Arm)
			if got != c.want {
				t.Errorf("answered %q, want %q", got, c.want)
			}
			if c.ask {
				return
			}
			var stored protocol.ClearHomeResponse
			testutil.MustNoErr(t, json.Unmarshal([]byte(cmp.Or(body, "{}")), &stored), "the closed body")
			if answer.Arm = ""; stored.ParentUUID == "" || stored.DeltaEpoch != w.read(t).DeltaEpoch || !reflect.DeepEqual(stored, answer) {
				t.Errorf("closed with %+v, want the clear's order, load %d and no arm, as answered: %+v", stored, w.read(t).DeltaEpoch, answer)
			}
			w.h.engine.Dispatcher().RerunClears()
			var statuses string
			testutil.MustNoErr(t, w.db.QueryRow(`SELECT COALESCE(string_agg(o.status, ',' ORDER BY o.id), '') FROM orders o JOIN orders p
				ON p.id IN (o.id, o.parent_order_id) WHERE p.edge_uuid = $1`, stored.ParentUUID).Scan(&statuses), "the clear's orders")
			live := 0
			for _, s := range strings.Split(statuses, ",") {
				if s != "" && !protocol.IsTerminal(protocol.Status(s)) {
					live++
				}
			}
			if live != 3 {
				t.Errorf("the clear's orders are %q, want it, the partial's move and the empty's, all live", statuses)
			}
		})
	}
}

// TestWindowActs_ARequest: a person's request for bins runs as an act. It makes
// its orders one at a time, each named after it, and closes with them: tried
// again after a fault, or after a close that failed, it takes those it made for
// its own and orders the rest, so two asked for are two however often it runs.
// One ordered by Core since the press counts toward it, and one an earlier
// press asked for does not. With nothing to order it is taken, and says why.
// cost: 9 worlds: what a request ordered is in the rows its door left.
func TestWindowActs_ARequest(t *testing.T) {
	t.Parallel()
	const (
		one = "orders act-1 to LR-W1"
		two = one + ", act-2 to LR-W2"
	)
	// cut is a try whose orders after the nth cannot be written, and nothing else.
	cut := func(n int) func(t *testing.T, w *actWorld, a acts.Act) asks.Result {
		return func(t *testing.T, w *actWorld, a acts.Act) asks.Result {
			inserts := 0
			res, _ := failing(w.counter, func(_ int, sql string) bool {
				if !strings.Contains(sql, "INSERT INTO orders") {
					return false
				}
				inserts++
				return inserts > n
			}, func() asks.Result { return w.run(t, a) })
			return res
		}
	}
	unclosed := func(t *testing.T, w *actWorld, a acts.Act) asks.Result {
		_, err := w.db.Exec(`ALTER TABLE closed_acts ADD CONSTRAINT shut CHECK (act = '')`)
		testutil.MustNoErr(t, err, "a runner that cannot close it")
		res := w.run(t, a)
		_, err = w.db.Exec(`ALTER TABLE closed_acts DROP CONSTRAINT shut`)
		testutil.MustNoErr(t, err, "one that can")
		return res
	}
	for _, c := range []struct {
		name  string
		count int
		since func(t *testing.T, w *actWorld, a *acts.Act)
		first func(t *testing.T, w *actWorld, a acts.Act) asks.Result // a try that failed
		left  string                                                  // what that try left
		want  string
	}{
		{name: "two asked for", count: 2, want: "200, 2 made, " + two},
		{name: "a fault before the first order", count: 2, first: cut(0), left: "orders ", want: "200, 2 made, " + two},
		{name: "a fault after the first order", count: 2, first: cut(1), left: one, want: "200, 2 made, " + two},
		{name: "its close fails", count: 2, first: unclosed, left: two, want: "200, 2 made, " + two},
		{name: "its close fails with a window open yet", count: 1, first: unclosed, left: one, want: "200, 1 made, " + one},
		{name: "Core ordered one since", count: 2, since: func(t *testing.T, w *actWorld, _ *acts.Act) {
			w.carrierTo(t, "core-l1-since", "line-1", w.sd.Payload.Code, protocol.OrderTypeRetrieveEmpty, false)
		}, want: "200, 1 made, orders core-l1-since to LR-W2, act-1 to LR-W1"},
		{name: "an earlier press ordered one", count: 1, since: func(t *testing.T, w *actWorld, _ *acts.Act) {
			w.carrierTo(t, "core-l1-act-earlier-1", "line-1", w.sd.Payload.Code, protocol.OrderTypeRetrieveEmpty, false)
		}, want: "200, 1 made, orders core-l1-act-earlier-1 to LR-W2, act-1 to LR-W1"},
		{name: "Core ordered what it asks for since", count: 1, since: func(t *testing.T, w *actWorld, _ *acts.Act) {
			w.carrierTo(t, "core-l1-since", "line-1", w.sd.Payload.Code, protocol.OrderTypeRetrieveEmpty, false)
		}, want: "200, 0 made: an empty was ordered to LR-W2 after this was pressed; press again for another, orders core-l1-since to LR-W2"},
		{name: "behind one not taken", count: 1, since: func(_ *testing.T, _ *actWorld, a *acts.Act) {
			a.Before = &acts.Closed{Why: "a robot is coming for the bin"}
		},
			want: "409 the press before this one was not taken: a robot is coming for the bin, 0 made, orders "},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newActWorld(t)
			a := w.requestOf(t, c.count)
			if c.since != nil {
				c.since(t, w, &a)
			}
			if c.first != nil {
				res := c.first(t, w, a)
				says, _ := w.closed(t, a)
				if left := w.ordersOf(t, a); res.Status != protocol.AnswerFailed || says != "open" || left != c.left {
					t.Fatalf("the first try answers %s, is %s and leaves %q, want it open with %q", answered(t, res), says, left, c.left)
				}
			}
			res := w.run(t, a)
			_, body := w.closed(t, a)
			var said protocol.LoaderRetrieveResponse
			testutil.MustNoErr(t, json.Unmarshal([]byte(cmp.Or(body, "{}")), &said), "the closed body")
			got := fmt.Sprintf("%d, %d made", res.Status, len(said.Created))
			if res.Sentence != "" {
				got = fmt.Sprintf("%d %s, %d made", res.Status, res.Sentence, len(said.Created))
			}
			if said.Skipped != "" {
				got += ": " + said.Skipped
			}
			if got += ", " + w.ordersOf(t, a); got != c.want {
				t.Errorf("answered %q, want %q (%s)", got, c.want, answered(t, res))
			}
		})
	}
}

// ordersOf is every order Core has, in the order it was made: its uuid, short
// where it is named after a, and where it goes.
func (w *actWorld) ordersOf(t *testing.T, a acts.Act) (s string) {
	t.Helper()
	testutil.MustNoErr(t, w.db.QueryRow(`SELECT COALESCE(string_agg(replace(edge_uuid, 'core-l1-act-' || $1 || '-', 'act-') || ' to ' || delivery_node, ', ' ORDER BY id), '') FROM orders`,
		a.Act).Scan(&s), "the orders")
	return "orders " + s
}

// delivers is an order of station's that brought bin to node as pull, delivered
// and not received.
func (w *actWorld) delivers(t *testing.T, station, node string, bin int64, pull protocol.OrderType) int64 {
	t.Helper()
	o := testdb.CreateOrder(t, w.db, func(o *orders.Order) {
		o.StationUID, o.OrderType, o.Status, o.DeliveryNode = station, pull, protocol.StatusDelivered, node
		if pull == protocol.OrderTypeRetrieveEmpty {
			o.SourceIntent = "empty"
		}
	})
	testdb.SeedCartRow(t, w.db, o.ID, bin, 0, 1)
	return o.ID
}

// received is which of the orders ids are, in order.
func (w *actWorld) received(t *testing.T, ids ...int64) string {
	t.Helper()
	var out []string
	for _, id := range ids {
		o, err := w.db.GetOrder(id)
		testutil.MustNoErr(t, err, "the order")
		out = append(out, fmt.Sprintf("%s completed=%t", o.Status, o.CompletedAt != nil))
	}
	return strings.Join(out, ", ")
}

// TestWindowActs_ThePressIsTheReceipt: the station sends no receipt for a bin a
// person presses on as an act, so the press's door confirms the order that
// brought it, in its own transaction: with the LOAD, undone with it where its
// close fails, and by itself where the LOAD is refused. A receipt that cannot be
// written leaves the act to be tried again. Another station's order, another
// bin's and a full's are not a LOAD's to receive, and an ask's is its station's.
// A CLEAR receives the full it empties where fulls are unloaded, and nothing at
// a loader.
// cost: 12 leaves, each its own cloned database: that the receipt stands or falls with the press is one
// transaction's, read off the order's row.
func TestWindowActs_ThePressIsTheReceipt(t *testing.T) {
	t.Parallel()
	const waits, came = "delivered completed=false", "confirmed completed=true"
	for _, c := range []struct {
		name    string
		station string
		pull    protocol.OrderType
		other   bool // the order brought another bin
		since   func(t *testing.T, w *actWorld, a *acts.Act)
		ask     bool
		clears  string // the press is a CLEAR at a window of a loader of this role
		status  int
		want    string
	}{
		{name: "taken", status: 200, want: came},
		{name: "refused", since: func(t *testing.T, w *actWorld, a *acts.Act) { w.load(t, 40) }, status: 409, want: came},
		{name: "refused with the press before it", since: func(t *testing.T, w *actWorld, a *acts.Act) { a.Before = &acts.Closed{} }, status: 409, want: came},
		{name: "its close fails", since: func(t *testing.T, w *actWorld, a *acts.Act) {
			_, err := w.db.Exec(`ALTER TABLE closed_acts ADD CHECK (count <> 7)`)
			testutil.MustNoErr(t, err, "a runner that cannot close it")
		}, status: protocol.AnswerFailed, want: waits},
		{name: "another station's", station: "line-2", status: 200, want: waits},
		{name: "a full's", pull: protocol.OrderTypeRetrieve, status: 200, want: waits},
		{name: "another bin's", other: true, status: 200, want: waits},
		{name: "an ask", ask: true, status: 200, want: waits},
		{name: "a CLEAR where fulls are unloaded", clears: loaders.RoleConsume, pull: protocol.OrderTypeRetrieve, status: 200, want: came},
		{name: "a CLEAR refused there", clears: loaders.RoleConsume, pull: protocol.OrderTypeRetrieve, since: func(t *testing.T, w *actWorld, a *acts.Act) {
			a.Before = &acts.Closed{}
		}, status: 409, want: came},
		{name: "a CLEAR at a loader", clears: loaders.RoleProduce, pull: protocol.OrderTypeRetrieve, status: 200, want: waits},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newActWorld(t)
			station, pull, bin := "line-1", protocol.OrderTypeRetrieveEmpty, w.bin
			if c.station != "" {
				station = c.station
			}
			if c.pull != "" {
				pull = c.pull
			}
			if c.other {
				bin = testdb.CreateBinAtNode(t, w.db, "", w.sd.LineNode.ID, "LATE-2").ID
			}
			at, press := w.sd.StorageNode.Name, w.loadOf
			if c.clears != "" {
				at = "DF-W"
				bin = testdb.CreateBinAtNode(t, w.db, w.sd.Payload.Code, w.sendingWindow(t, c.clears), "DF-1").ID
				press = func(t *testing.T, _ int64) acts.Act {
					return w.act(t, protocol.AskBinClear, at, bin, protocol.BinClearRequest{NodeName: at, BinID: bin, Unload: true, CoreSends: true})
				}
			}
			order := w.delivers(t, station, at, bin, pull)
			a := press(t, 7)
			if c.since != nil {
				c.since(t, w, &a)
			}
			var res asks.Result
			if c.ask {
				res = w.h.doors().AskBinLoad("line-1", a.Ask)
			} else {
				res = w.run(t, a)
			}
			if got := w.received(t, order); res.Status != c.status || got != c.want {
				t.Errorf("answered %d %q and the order is %s, want %d and %s", res.Status, res.Sentence, got, c.status, c.want)
			}
		})
	}
	t.Run("a refused LOAD's receipt fails, and it is tried again", func(t *testing.T) {
		t.Parallel()
		w := newActWorld(t)
		order := w.delivers(t, "line-1", w.sd.StorageNode.Name, w.bin, protocol.OrderTypeRetrieveEmpty)
		a := w.loadOf(t, 7)
		w.load(t, 40)
		res, _ := failing(w.counter, func(_ int, sql string) bool { return strings.EqualFold(sql, "commit") }, func() asks.Result { return w.run(t, a) })
		if got := w.received(t, order); res.Status != protocol.AnswerFailed || got != waits {
			t.Errorf("answered %d %q and the order is %s, want it left to be tried again", res.Status, res.Sentence, got)
		}
		res = w.run(t, a)
		if got := w.received(t, order); res.Status != http.StatusConflict || got != came {
			t.Errorf("tried again, answered %d %q and the order is %s, want it refused and the order received", res.Status, res.Sentence, got)
		}
	})
}

// moving is an order that has not ended, whichever way it is on: the scanner may
// have sent it by the time the test looks.
var moving = regexp.MustCompile(`\b(pending|queued|acknowledged|sourcing|dispatched)\b| audit=\d+`)

// settled is did, but for what goes on by itself once the door has answered.
func settled(t *testing.T, w *actWorld) string { return moving.ReplaceAllString(did(t, w.db), "") }

// actPress is a press an act door takes: the act it returns is one the door takes
// as the world stands.
type actPress struct {
	name string
	act  func(t *testing.T, w *actWorld) acts.Act
}

// actPresses is a press of each act door that writes a bin. A request, which
// writes orders alone, is TestWindowActs_ARequest's.
func actPresses() []actPress {
	ten := int64(10)
	return []actPress{
		{"LOAD at a window that sends", func(t *testing.T, w *actWorld) acts.Act {
			b := testdb.CreateBinAtNode(t, w.db, "", w.sendingWindow(t, loaders.RoleProduce), "DF-1")
			w.delivers(t, "line-1", "DF-W", b.ID, protocol.OrderTypeRetrieveEmpty)
			return w.act(t, protocol.AskBinLoad, "DF-W", b.ID, protocol.BinLoadRequest{NodeName: "DF-W", BinID: b.ID, PayloadCode: w.sd.Payload.Code,
				UOPCount: &ten, CoreSends: true})
		}},
		{"LOAD that replaces a tote at a home", func(t *testing.T, w *actWorld) acts.Act {
			full, _ := clearHomeRig(t, &doorFix{h: w.h, db: w.db, sd: w.sd})
			return w.act(t, protocol.AskBinLoad, "CHW-H", full.ID, protocol.BinLoadRequest{NodeName: "CHW-H", BinID: full.ID, Epoch: full.DeltaEpoch,
				Expect: protocol.LoadExpectReplace, PayloadCode: "CHW-PART", UOPCount: &ten, CoreSends: true})
		}},
		{"CLEAR", func(t *testing.T, w *actWorld) acts.Act {
			w.load(t, 30)
			return w.clearOf(t)
		}},
		{"UNLOAD at a window that sends", func(t *testing.T, w *actWorld) acts.Act {
			b := testdb.CreateBinAtNode(t, w.db, w.sd.Payload.Code, w.sendingWindow(t, loaders.RoleConsume), "DF-1")
			w.delivers(t, "line-1", "DF-W", b.ID, protocol.OrderTypeRetrieve)
			return w.act(t, protocol.AskBinClear, "DF-W", b.ID, protocol.BinClearRequest{NodeName: "DF-W", BinID: b.ID, Epoch: b.DeltaEpoch, Unload: true, CoreSends: true})
		}},
		{"PUSH", func(t *testing.T, w *actWorld) acts.Act { return w.pushOf(t) }},
		{"COUNT", func(t *testing.T, w *actWorld) acts.Act {
			w.load(t, 30)
			return w.countOf(t, 25)
		}},
		{"a home's clear", func(t *testing.T, w *actWorld) acts.Act { return w.clearHomeOf(t) }},
		{"a hold taken off", func(t *testing.T, w *actWorld) acts.Act {
			testutil.MustNoErr(t, w.db.SetBinQualityHold(w.bin, true, "line-1"), "held")
			held, err := w.db.ListHeldBins()
			testutil.MustNoErr(t, err, "the held bins")
			return w.act(t, protocol.AskQualityHold, "", w.bin, protocol.QualityHoldRequest{BinID: w.bin, Epoch: held[0].Epoch, HoldAt: held[0].HoldAt})
		}},
	}
}

// TestActs_BehindAnother: each act's door, for an act pressed behind another.
// Behind one that was not taken it is refused, and behind one that was it is
// judged on the load that one left its bin on. And with a runner that cannot
// close it: it answers "could not". Not taken, nothing of it is on a bin.
// cost: a world a case of each act's door: what a door left is in the rows.
func TestActs_BehindAnother(t *testing.T) {
	t.Parallel()
	for _, p := range actPresses() {
		for _, c := range []struct {
			name string
			with func(t *testing.T, w *actWorld, a *acts.Act)
			want string
		}{
			{"behind one refused", func(_ *testing.T, _ *actWorld, a *acts.Act) {
				a.Before = &acts.Closed{Bin: a.Bin, Why: "a robot is coming for the bin"}
			},
				"409 the press before this one was not taken: a robot is coming for the bin, open true, written false"},
			{"behind one not known", func(_ *testing.T, _ *actWorld, a *acts.Act) { a.Before = &acts.Closed{} },
				"409 the press before this one was not taken — nothing was done, open true, written false"},
			{"behind one taken", func(t *testing.T, w *actWorld, a *acts.Act) {
				b, err := w.db.GetBin(a.Bin)
				testutil.MustNoErr(t, err, "the bin")
				a.Before = &acts.Closed{Taken: true, Bin: a.Bin, Epoch: b.DeltaEpoch}
				var ask map[string]any
				testutil.MustNoErr(t, json.Unmarshal(a.Ask, &ask), "the ask")
				ask["epoch"] = b.DeltaEpoch + 7
				a.Ask = mustJSON(t, ask)
			}, "200 , open false, written true"},
			{"its close fails", func(t *testing.T, w *actWorld, _ *acts.Act) {
				_, err := w.db.Exec(`ALTER TABLE closed_acts ADD CHECK (act = '')`)
				testutil.MustNoErr(t, err, "a runner that cannot close it")
			}, "500 could not, open true, written false"},
		} {
			t.Run(p.name+", "+c.name, func(t *testing.T) {
				t.Parallel()
				w := newActWorld(t)
				a := p.act(t, w)
				c.with(t, w, &a)
				before := settled(t, w)
				res := w.run(t, a)
				says, _ := w.closed(t, a)
				if res.Status == http.StatusConflict && (len(res.Rows) > 0) != (a.Node != "") {
					t.Errorf("refused on node %q with the rows %+v, want its rows where it names one", a.Node, res.Rows)
				}
				sentence := res.Sentence
				if res.Status == protocol.AnswerFailed && res.Err != nil {
					sentence = "could not"
				}
				got := fmt.Sprintf("%d %s, open %t, written %t", res.Status, sentence, says == "open", binsOf(settled(t, w)) != binsOf(before))
				if got != c.want {
					t.Errorf("answered %q, want %q", got, c.want)
				}
			})
		}
	}
}

// TestActs_ThePressesOfAPageUnderTheRunner: presses that come on one page, each
// behind the one before it and drawn by a tile that knew the bin before the
// first, run by Core's runner through the registered doors. Each is judged on the
// load the answer before it names, and each seat's number stands at its row. A
// COUNT refused because a person has counted the bin at Core since stops neither
// a CLEAR nor a PUSH, which stand on the press before it: a LOAD that was taken,
// whose load the tile did not know, and one that was not, which stops them. An
// UNLOAD goes past the CLEAR that was refused because the bin holds a partial.
// cost: 6 leaves, a page of presses each, each its own database: what each leaves on the bin is what the next is judged on.
func TestActs_ThePressesOfAPageUnderTheRunner(t *testing.T) {
	t.Parallel()
	const counted = "bin.count 409 bin LATE-1 was counted at 40 at Core at HH:MM, after your 25 — nothing was recorded"
	atCore := func(t *testing.T, w *actWorld) {
		_, err := w.h.engine.BinService().RecordCount(w.read(t), 40, "core-counter")
		testutil.MustNoErr(t, err, "a count at Core")
	}
	push := func(t *testing.T, w *actWorld) acts.Act {
		at := w.sd.StorageNode.Name
		return w.act(t, protocol.AskBinPush, at, w.bin, protocol.BinPushRequest{NodeName: at, BinID: w.bin, Epoch: w.read(t).DeltaEpoch})
	}
	for _, c := range []struct {
		name string
		do   func(t *testing.T, w *actWorld, page func(...acts.Act))
		want []string
		bin  string
	}{
		{"a LOAD, a COUNT and a CLEAR", func(t *testing.T, w *actWorld, page func(...acts.Act)) {
			page(w.loadOf(t, 40), w.countOf(t, 25), w.clearOf(t))
		}, []string{"bin.load 200 told 40 as of 1/1", "bin.count 200 told 25 as of 1/2", "bin.clear 200 told 0 as of 1/3"}, `0 of "", held false`},
		{"a COUNT refused, and a CLEAR", func(t *testing.T, w *actWorld, page func(...acts.Act)) {
			w.load(t, 30)
			count, clear := w.countOf(t, 25), w.clearOf(t)
			atCore(t, w)
			page(count, clear)
		}, []string{counted, "bin.clear 200 told 0 as of 1/2"}, `0 of "", held false`},
		{"a COUNT refused, and a PUSH", func(t *testing.T, w *actWorld, page func(...acts.Act)) {
			w.load(t, 30)
			count, push := w.countOf(t, 25), push(t, w)
			atCore(t, w)
			page(count, push)
		}, []string{counted, "bin.push 200 "}, `40 of "PART-A", held false`},
		{"a LOAD, a COUNT refused, and a PUSH", func(t *testing.T, w *actWorld, page func(...acts.Act)) {
			load, count, push := w.loadOf(t, 30), w.countOf(t, 25), push(t, w)
			page(load)
			atCore(t, w)
			page(count, push)
		}, []string{"bin.load 200 told 30 as of 1/1", counted, "bin.push 200 "}, `40 of "PART-A", held false`},
		{"a LOAD refused, a COUNT and a PUSH", func(t *testing.T, w *actWorld, page func(...acts.Act)) {
			w.load(t, 30)
			page(w.loadOf(t, 0), w.countOf(t, 25), push(t, w))
		}, []string{"bin.load 400 a LOAD needs 1 or more; to mark it empty, CLEAR it", "bin.count 409 the press before this one was not taken: a LOAD needs 1 or more; to mark it empty, CLEAR it",
			"bin.push 409 the press before this one was not taken: a LOAD needs 1 or more; to mark it empty, CLEAR it"}, `30 of "PART-A", held true`},
		{"a CLEAR of a partial refused, and an UNLOAD", func(t *testing.T, w *actWorld, page func(...acts.Act)) {
			at := w.sd.StorageNode.Name
			_, err := w.db.ReplacePlantClaimsFromStation("PROC", "line-1", []plantclaims.StyleRow{{ProcessID: "PROC", StyleID: "PROC-RUN", IsActive: true}},
				[]plantclaims.ClaimRow{{ProcessID: "PROC", StyleID: "PROC-RUN", CoreNodeName: w.sd.LineNode.Name, Role: protocol.ClaimRoleProduce,
					SwapMode: protocol.SwapModeSequential, PayloadCode: w.sd.Payload.Code, UOPCapacity: 10, PartialDestination: at}}, nil, 0)
			testutil.MustNoErr(t, err, "the claim that keeps partials at the window")
			w.load(t, 3)
			page(w.clearOf(t), w.act(t, protocol.AskBinClear, at, w.bin,
				protocol.BinClearRequest{NodeName: at, BinID: w.bin, Epoch: w.read(t).DeltaEpoch, Unload: true, CoreSends: true}))
		}, []string{"bin.clear 409 bin LATE-1 holds 3 of PART-A, unfinished and held here to be called back to its line; UNLOAD to clear it anyway",
			"bin.clear 200 told 0 as of 1/2"}, `0 of "", held false`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newActWorld(t)
			_, err := w.db.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ('line-1', 1, 0)`)
			testutil.MustNoErr(t, err, "the station at era 1")
			r := acts.NewRunner(w.db, messaging.NewCoreHandler(w.db, nil, "core", "shingo.dispatch", nil).ReplyAct, nil)
			r.Register(w.h.doors().ActDoors())
			t.Cleanup(r.Stop)
			var pressed []acts.Act
			c.do(t, w, func(presses ...acts.Act) {
				t.Helper()
				var (
					rows  []json.RawMessage
					waits []protocol.LogActWait
				)
				for _, a := range presses {
					if len(pressed) > 0 {
						a.Behind = pressed[len(pressed)-1].Act
					}
					pressed = append(pressed, a)
					rows = append(rows, mustJSON(t, protocol.LogRow{ID: a.Row, Kind: protocol.LogKindAct, Body: mustJSON(t, a.LogAct)}))
					waits = append(waits, protocol.LogActWait{Act: a.Act, Kind: a.Kind, Era: a.Era, Row: a.Row, Bin: a.Bin})
				}
				page := stationlog.DecodePage("line-1", protocol.LogPage{Era: 1, First: presses[0].Row, Rows: rows})
				if res, err := w.db.ApplyLogPage(page, nil); err != nil || res.Outcome != stationlog.Stored || len(res.Aside) != 0 {
					t.Fatalf("the page: %+v, %v", res, err)
				}
				last := presses[len(presses)-1]
				r.Take("line-1", &protocol.LogActs{Era: 1, Row: last.Row, Acts: waits}, false)
				testutil.Eventually(t, 10*time.Second, func() bool {
					row, known, err := w.db.ReadAct("line-1", last.Act)
					return err == nil && known && row.Closed
				})
			})
			var got []string
			for _, a := range pressed {
				row, _, err := w.db.ReadAct("line-1", a.Act)
				testutil.MustNoErr(t, err, "the "+a.Kind)
				said := fmt.Sprintf("%s %d %s", a.Kind, row.Answer.Status, clockTime.ReplaceAllString(row.Answer.Sentence, "HH:MM"))
				if told := row.Answer.Act; told != nil && told.Count != nil {
					said += fmt.Sprintf("told %d as of %d/%d", *told.Count, told.AsOfEra, told.AsOf)
				}
				got = append(got, said)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("Core answered\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(c.want, "\n"))
			}
			b := w.read(t)
			if got := fmt.Sprintf("%d of %q, held %t", b.UOPRemaining, b.PayloadCode, b.OnHold()); got != c.bin {
				t.Errorf("the bin holds %s, want %s", got, c.bin)
			}
		})
	}
}

// TestActs_TriedAgainIsDoneOnce: Core fails at a commit of an act's door, or at
// everything after one, and the act is tried again while it is open. However it
// went the rows end as one undisturbed run leaves them, the act is closed once,
// and it is closed as soon as anything of it is written. A home's clear cut
// short after its commit is finished by the floor's re-run, asked here.
// cost: a world for each commit of each act's door, twice: what a second run finds of the first is in the rows.
func TestActs_TriedAgainIsDoneOnce(t *testing.T) {
	t.Parallel()
	for _, p := range append(actPresses(), actPress{"a request", func(t *testing.T, w *actWorld) acts.Act { return w.requestOf(t, 2) }}) {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			commits, want, wantSays := 0, "", ""
			t.Run("undisturbed", func(t *testing.T) {
				w := newActWorld(t)
				a := p.act(t, w)
				res, _ := failing(w.counter, func(_ int, sql string) bool {
					if strings.EqualFold(sql, "commit") {
						commits++
					}
					return false
				}, func() asks.Result { return w.run(t, a) })
				w.h.engine.Dispatcher().RerunClears()
				want = settled(t, w)
				if wantSays, _ = w.closed(t, a); res.Status != protocol.AnswerOK || wantSays == "open" {
					t.Fatalf("answered %s and it is %s", answered(t, res), wantSays)
				}
			})
			for n := 1; n <= commits; n++ {
				for _, after := range []bool{false, true} {
					t.Run(fmt.Sprintf("commit %d of %d, after it %t", n, commits, after), func(t *testing.T) {
						if p.name == "a home's clear" {
							testdb.DisableWedgeSweep(t, "the empty's robot is asked for in the door: cut there, the ask waits for Core's next start (engine/reconciliation_boot_asks.go)")
						}
						w := newActWorld(t)
						a := p.act(t, w)
						before, seen := settled(t, w), 0
						res, _ := failing(w.counter, func(_ int, sql string) bool {
							if strings.EqualFold(sql, "commit") {
								if seen++; seen == n && !after {
									return true
								}
								return seen > n
							}
							return seen > n || seen == n && after
						}, func() asks.Result { return w.run(t, a) })
						says, _ := w.closed(t, a)
						if after := settled(t, w); says == "open" && binsOf(after) != binsOf(before) {
							t.Errorf("open after %s, it has written\n%s\nover\n%s", answered(t, res), after, before)
						}
						if says == "open" {
							if res := w.run(t, a); res.Status != protocol.AnswerOK {
								t.Errorf("tried again it answers %s", answered(t, res))
							}
							says, _ = w.closed(t, a)
						}
						w.h.engine.Dispatcher().RerunClears()
						if got := settled(t, w); says != wantSays || got != want {
							t.Errorf("it is closed %q over\n%s\nwant %q over\n%s", says, got, wantSays, want)
						}
					})
				}
			}
		})
	}
}
