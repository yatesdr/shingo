//go:build docker

package stationlog_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/audit"
	"shingocore/store/stationlog"
)

// gapReason is the reason a gap stroke's verdict keeps.
const gapReason = "made after the bin's pickup, before the next bin was set down"

// gapWorld is a judgedWorld at a consume seat whose bin x stood from stamp
// s+1 (told at row 1) at count and is lifted at stamp s+2: a gap's start.
type gapWorld struct {
	*judgedWorld
	x    int64
	s    int64 // the stamps' base
	next int64 // the next log row
	pack int
}

// newGap is bin x of PART-A, loaded at count, landed and told at row 1.
func newGap(t *testing.T, db *store.DB, name string, s int64, count, pack int) *gapWorld {
	t.Helper()
	g := &gapWorld{judgedWorld: newJudgedWorld(t, db, "edge-gap-"+name+".line", "GAP-"+name), s: s, next: 1, pack: pack}
	g.x = g.cart("PART-A")
	g.declare(g.x, count, audit.OpSetForProduction, 0)
	g.setCount(g.x, count)
	g.arrive(s+1, g.x, 0)
	g.send("told", g.told("landing", s+1, g.x))
	return g
}

// send applies rows as one page at the station's next row.
func (g *gapWorld) send(rows ...any) {
	g.t.Helper()
	apply(g.t, g.db, g.station, g.page(g.next, rows...))
	g.next += int64(len(rows) / 2)
}

// releaseAt is Core's half of a RELEASE of x declared at log row id: its count
// n by op, and its part gone where the release emptied it.
func (g *gapWorld) releaseAt(id int64, op string, n int) {
	g.t.Helper()
	var after int
	g.declare(g.x, n, op, id)
	testutil.MustNoErr(g.t, g.db.QueryRow(`SELECT COALESCE(sum(v.parts), 0) FROM station_log_verdicts v
		WHERE v.station_uid = $1 AND v.cart = $2 AND v.id > $3`, g.station, g.x, id).Scan(&after), "the strokes after it")
	g.setCount(g.x, n+after)
	if n == 0 {
		_, err := g.db.Exec(`UPDATE bins SET payload_code = '' WHERE id = $1`, g.x)
		testutil.MustNoErr(g.t, err, "empty the bin of its part")
	}
}

// pickup lifts x at Core, with Core applied to the row before the next.
func (g *gapWorld) pickup() { g.t.Helper(); g.lift(g.s+2, g.x, g.next-1) }

// leave is the Edge's word of that pickup.
func (g *gapWorld) leave() json.RawMessage { return g.told("pickup", g.s+2, 0) }

// stroke is a stroke of parts at the empty seat after the pickup.
func (g *gapWorld) stroke(parts int) json.RawMessage { return g.strokeOf("PART-A", parts) }

func (g *gapWorld) strokeOf(part string, parts int) json.RawMessage {
	g.t.Helper()
	return g.drawOf(protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume,
		Pack: g.pack}, Part: part, Parts: parts}, 0, g.s+2)
}

// wantCount fails the test where bin's two counts, stored and folded, are not
// both n.
func (g *gapWorld) wantCount(when string, bin int64, n int) {
	g.t.Helper()
	if stored, folded := g.count(bin), g.fold(bin).Count; stored != n || folded != n {
		g.t.Errorf("%s: the bin counts %d stored and %d folded, want %d", when, stored, folded, n)
	}
}

// wantNoBin fails the test where the parts on no bin at the seat are not n.
func (g *gapWorld) wantNoBin(when string, n int) {
	g.t.Helper()
	if got := noCart(g.t, g.db, g.judgedWorld)[g.node]; got != n {
		g.t.Errorf("%s: %d parts on no bin, want %d", when, got, n)
	}
}

// TestGap_StrokesAfterThePickupChargeTheBinThatLeft: bin X leaves a consume
// seat, and the line makes three strokes of 2 before the next bin Y lands. X is
// charged all 6, below zero if need be, whatever it left as: released empty
// with 30 on it, released at 0, emptied by a pull to lineside, a partial, or with no release at all and
// already below zero. The same whether one page carries the RELEASE, the
// pickup and the strokes or each row has its own, and whether Core takes the
// release before the pickup, after it, or after the strokes. Nothing is on no bin. Y lands at its full
// count, and the next stroke is Y's. Before, X kept its count and the 6 were
// on no bin.
func TestGap_StrokesAfterThePickupChargeTheBinThatLeft(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	i := int64(0)
	for _, c := range []struct {
		name     string
		at       int    // X's count before it leaves
		op       string // its release's op, "" for none
		released int    // the count the release declares
		want     int
	}{
		{"empty", 30, audit.OpReleasedUnderpack, 0, -6},
		{"zero", 0, audit.OpReleasedEmpty, 0, -6},
		{"captured", 30, audit.OpReleasedCaptureEmpty, 0, -6},
		{"partial", 200, audit.OpReleasedPartial, 200, 194},
		{"smallpartial", 4, audit.OpReleasedPartial, 4, -2},
		{"below", -2, "", 0, -8},
	} {
		for _, onePage := range []bool{true, false} {
			for _, taken := range []string{"before the pickup", "after the pickup", "after the strokes"} {
				if c.op == "" && taken != "before the pickup" {
					continue
				}
				i++
				when := fmt.Sprintf("%s, one page %t, its release taken %s", c.name, onePage, taken)
				g := newGap(t, db, fmt.Sprintf("charge-%d", i), 20000+100*i, c.at, 500)
				y := g.cart("PART-A")
				g.declare(y, 100, audit.OpSetForProduction, 0)
				g.setCount(y, 100)
				var rows []any
				releaseRow := g.next
				if c.op != "" {
					rows = append(rows, "release", g.releaseRow(g.x, c.released))
					if taken == "before the pickup" {
						g.releaseAt(releaseRow, c.op, c.released)
					}
				}
				g.pickup()
				if c.op != "" && taken == "after the pickup" {
					g.releaseAt(releaseRow, c.op, c.released)
				}
				rows = append(rows, "told", g.leave(), "draw", g.stroke(2), "draw", g.stroke(2), "draw", g.stroke(2))
				if onePage {
					g.send(rows...)
				} else {
					for r := 0; r < len(rows); r += 2 {
						g.send(rows[r], rows[r+1])
					}
				}
				if c.op != "" && taken == "after the strokes" {
					g.releaseAt(releaseRow, c.op, c.released)
				}
				g.wantCount(when, g.x, c.want)
				g.wantNoBin(when, 0)
				want := []string{}
				for id := g.next - 3; id < g.next; id++ {
					want = append(want, fmt.Sprintf("%d|draw|3|charged_to|%d|-2|true|%s", id, g.x, gapReason))
				}
				if got := g.verdicts(); !reflect.DeepEqual(got, want) {
					t.Errorf("%s: the verdicts are %q, want %q", when, got, want)
				}
				g.arrive(g.s+3, y, g.next-1)
				g.send("told", g.told("landing", g.s+3, y), "draw", g.consumeDraw(y, g.s+3))
				g.wantCount(when+", X after Y landed", g.x, c.want)
				g.wantCount(when+", Y", y, 99)
				_, err := stationlog.PurgeOldVerdicts(db.DB, 0, time.Now().AddDate(0, 0, 400))
				testutil.MustNoErr(t, err, "the purge")
				g.wantCount(when+", after the purge", g.x, c.want)
			}
		}
	}
}

// elsewhere is a node of its own, claimed by station ("" for none).
func (g *gapWorld) elsewhere(name, station string) int64 {
	g.t.Helper()
	var id int64
	testutil.MustNoErr(g.t, g.db.QueryRow(`INSERT INTO nodes (name) VALUES ($1) RETURNING id`, g.node+"-"+name).Scan(&id),
		"another node")
	if station != "" {
		_, err := g.db.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 1, 0)
			ON CONFLICT (station_uid) DO NOTHING`, station)
		testutil.MustNoErr(g.t, err, "the other station")
	}
	return id
}

// setDown writes x's set-down at node, claimed by station, through q.
func (g *gapWorld) setDown(q interface {
	Exec(string, ...any) (sql.Result, error)
}, seq, node int64, station string) {
	g.t.Helper()
	_, err := q.Exec(`INSERT INTO bin_placements (seq, bin_id, source, to_node_id, to_station_uid, to_era, to_applied)
		VALUES ($1, $2, 'arrival', $3, $4, 1, 0)`, seq, g.x, node, station)
	testutil.MustNoErr(g.t, err, "set the bin down")
}

// TestGap_ChargingStops: bin X, released empty, is charged one stroke of 2
// after its pickup; then something ends its charging, and the strokes after it
// are on no bin, X unchanged by them:
//   - X is set down at another claimed position, of this station, of another or
//     of several;
//   - a person loads X, counts it or clears it, at Core or at this station's
//     own screen (the count at a row of its log, as X's release was);
//   - X was moved by hand straight to a claimed position: none is charged.
//
// What loads X after its set-down is its count from then on.
func TestGap_ChargingStops(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for i, c := range []struct {
		name  string
		stop  func(g *gapWorld)
		after int // X's count after the stop and the strokes past it
	}{
		{"set-down-here", func(g *gapWorld) { g.setDown(g.db, g.s+3, g.elsewhere("home", g.station), g.station) }, -2},
		{"set-down-other", func(g *gapWorld) {
			g.setDown(g.db, g.s+3, g.elsewhere("home", "edge-gap-other.line"), "edge-gap-other.line")
		}, -2},
		{"set-down-several", func(g *gapWorld) {
			_, err := g.db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, to_node_id, to_claimed_by_several)
				VALUES ($1, $2, 'arrival', $3, true)`, g.s+3, g.x, g.elsewhere("home", ""))
			testutil.MustNoErr(g.t, err, "set the bin down where several stations claim the node")
		}, -2},
		{"loaded", func(g *gapWorld) { g.declare(g.x, 500, audit.OpSetForProduction, 0); g.setCount(g.x, 500) }, 500},
		{"counted", func(g *gapWorld) { g.declare(g.x, 7, audit.OpCycleCount, 0); g.setCount(g.x, 7) }, 7},
		{"cleared", func(g *gapWorld) { g.declare(g.x, 0, audit.OpClearForReuse, 0); g.setCount(g.x, 0) }, 0},
		{"loaded-at-the-edge", func(g *gapWorld) {
			g.send("count", json.RawMessage(`{}`))
			g.declare(g.x, 500, audit.OpManifestConfirmed, g.next-1)
			g.setCount(g.x, 500)
		}, 500},
		{"counted-at-the-edge", func(g *gapWorld) {
			g.send("count", json.RawMessage(`{}`))
			g.declare(g.x, 7, audit.OpCycleCount, g.next-1)
			g.setCount(g.x, 7)
		}, 7},
	} {
		g := newGap(t, db, "stop-"+c.name, 30000+100*int64(i), 30, 500)
		g.releaseAt(g.next, audit.OpReleasedUnderpack, 0)
		g.send("release", g.releaseRow(g.x, 0))
		g.pickup()
		g.send("told", g.leave(), "draw", g.stroke(2))
		g.wantCount(c.name+", before the stop", g.x, -2)
		c.stop(g)
		g.send("draw", g.stroke(2), "draw", g.stroke(2))
		g.wantCount(c.name+", after it", g.x, c.after)
		g.wantNoBin(c.name, 4)
	}

	g := newGap(t, db, "stop-hand", 31000, 30, 500)
	home := g.elsewhere("home", g.station)
	_, err := db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, from_node_id, from_station_uid, from_era,
			from_applied, to_node_id, to_station_uid, to_era, to_applied)
		VALUES ($1, $2, 'hand_move', $3, $4, 1, $5, $6, $4, 1, $5)`, g.s+2, g.x, g.nodeID, g.station, g.next-1, home)
	testutil.MustNoErr(t, err, "move the bin by hand")
	g.send("told", g.leave(), "draw", g.stroke(2))
	g.wantCount("moved by hand to a claimed position", g.x, 30)
	g.wantNoBin("moved by hand to a claimed position", 2)
}

// TestGap_TheReleasePrefixNamesTheReleaseOpsOnly: of the ops that declare a
// bin's count, the ones that begin with the prefix are a release's own and a
// capture's that emptied the bin: a load, a clear or a count is none of them.
func TestGap_TheReleasePrefixNamesTheReleaseOpsOnly(t *testing.T) {
	t.Parallel()
	own := append([]string{audit.OpReleasedCaptureEmpty}, audit.ReleaseDeclarationOps...)
	for _, op := range audit.DeclarationOps {
		if got, want := strings.HasPrefix(op, stationlog.OwnReleasePrefix), slices.Contains(own, op); got != want {
			t.Errorf("%s: named a bin's own release %t, want %t", op, got, want)
		}
	}
	if n := len(own); n < 7 {
		t.Errorf("%d release ops, want at least the 7 that were here", n)
	}
}

// TestGap_TheNextBinsSetDownEndsIt: bin Y is set down at the seat. A stroke the
// station made with the seat still empty, sent after Core recorded Y there, is
// Y's (the table's row 5), and so is every stroke after the station binds Y. X
// keeps what the gap charged it.
func TestGap_TheNextBinsSetDownEndsIt(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	g := newGap(t, db, "next", 32000, 30, 500)
	y := g.cart("PART-A")
	g.declare(y, 100, audit.OpSetForProduction, 0)
	g.setCount(y, 100)
	g.releaseAt(g.next, audit.OpReleasedUnderpack, 0)
	g.send("release", g.releaseRow(g.x, 0))
	g.pickup()
	g.send("told", g.leave(), "draw", g.stroke(2))
	g.arrive(g.s+3, y, g.next-1)
	g.send("draw", g.stroke(2))
	g.send("told", g.told("landing", g.s+3, y), "draw", g.consumeDraw(y, g.s+3))
	g.wantCount("X", g.x, -2)
	g.wantCount("Y", y, 97)
	g.wantNoBin("Y at the seat", 0)
}

// TestGap_OnePackIsTheMost: a gap charges the bin that left one pack of its
// part and no more, however the strokes fall: the one that reaches the pack is
// split, the pack's last parts on the bin and the rest on no bin, and the ones
// after it are on no bin. Over packs of 5, 10, 25 and 500 and strokes of 1 to 7
// parts, one page or many. The next gap of the same bin starts from nothing.
func TestGap_OnePackIsTheMost(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	i := int64(0)
	for _, pack := range []int{5, 10, 25, 500} {
		for _, each := range []int{1, 2, 3, 7} {
			i++
			strokes := min(pack/each+4, 60)
			when := fmt.Sprintf("a pack of %d, %d strokes of %d", pack, strokes, each)
			g := newGap(t, db, fmt.Sprintf("pack-%d", i), 33000+100*i, 30, pack)
			g.releaseAt(g.next, audit.OpReleasedUnderpack, 0)
			g.send("release", g.releaseRow(g.x, 0))
			g.pickup()
			g.send("told", g.leave())
			rows := []any{}
			for n := range strokes {
				if i%2 == 0 {
					g.send("draw", g.stroke(each))
					continue
				}
				rows = append(rows, "draw", g.stroke(each))
				if n == strokes-1 {
					g.send(rows...)
				}
			}
			made := strokes * each
			g.wantCount(when, g.x, -min(made, pack))
			g.wantNoBin(when, made-min(made, pack))
		}
	}

	g := newGap(t, db, "pack-again", 39000, 30, 5)
	g.releaseAt(g.next, audit.OpReleasedPartial, 30)
	g.send("release", g.releaseRow(g.x, 30))
	g.pickup()
	g.send("told", g.leave(), "draw", g.stroke(7))
	g.wantCount("the first gap", g.x, 25)
	g.arrive(g.s+3, g.x, g.next-1)
	g.lift(g.s+4, g.x, g.next-1)
	g.send("told", g.told("landing", g.s+3, g.x), "told", g.told("pickup", g.s+4, 0), "draw",
		g.drawOf(protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume, Pack: 5},
			Part: "PART-A", Parts: 3}, 0, g.s+4))
	g.wantCount("the next gap of the same bin", g.x, 22)
}

// TestGap_WhatStaysOnNoBin: a stroke in a gap is on no bin, as before, where
// it is of a part the bin that left did not hold (known from its release where
// the release emptied it), where its part has no pack to stop at, at a produce
// position, where the bin was retired off the seat, and where no bin ever left
// the seat.
func TestGap_WhatStaysOnNoBin(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for i, emptied := range []bool{true, false} {
		g := newGap(t, db, fmt.Sprintf("part-%d", i), 40000+100*int64(i), 30, 500)
		op, n := audit.OpReleasedPartial, 30
		if emptied {
			op, n = audit.OpReleasedUnderpack, 0
		}
		g.releaseAt(g.next, op, n)
		g.send("release", g.releaseRow(g.x, n))
		g.pickup()
		g.send("told", g.leave(), "draw", g.strokeOf("PART-B", 2))
		g.wantCount("another part's stroke", g.x, n)
		g.wantNoBin("another part's stroke", 2)
	}

	g := newGap(t, db, "nopack", 40300, 30, 0)
	g.pickup()
	g.send("told", g.leave(), "draw", g.stroke(2))
	g.wantCount("a part with no pack", g.x, 30)
	g.wantNoBin("a part with no pack", 2)

	g = newGap(t, db, "produce", 40500, 30, 500)
	g.pickup()
	g.send("told", g.leave(), "draw", g.drawOf(protocol.StrokeInput{
		CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleProduce, Pack: 500}, Part: "PART-A", Parts: 2}, 0, g.s+2))
	g.wantCount("a produce position", g.x, 30)
	g.wantNoBin("a produce position", 2)

	g = newGap(t, db, "retired", 40400, 30, 500)
	_, err := db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, from_node_id, from_station_uid, from_era, from_applied)
		VALUES ($1, $2, 'retire', $3, $4, 1, $5)`, g.s+2, g.x, g.nodeID, g.station, g.next-1)
	testutil.MustNoErr(t, err, "take the retired bin off the seat")
	_, err = db.Exec(`UPDATE bins SET status = 'retired' WHERE id = $1`, g.x)
	testutil.MustNoErr(t, err, "retire the bin")
	g.send("told", g.leave(), "draw", g.stroke(2))
	g.wantCount("a retired bin", g.x, 30)
	g.wantNoBin("a retired bin", 2)

	w := newJudgedWorld(t, db, "edge-gap-never.line", "GAP-never")
	told := int64(90)
	apply(t, db, w.station, w.page(1, "draw", w.noCartDraw(2, &told)))
	if got := noCart(t, db, w)[w.node]; got != 2 {
		t.Errorf("a seat no bin left: %d parts on no bin, want 2", got)
	}
}

// TestGap_ALumpReadLateInsideTheGapChargesTheBinThatLeft: the counter stops
// being read after X's pickup and is read again before the next bin lands, so
// the whole lump was made in the gap: it is X's, up to one pack, the rest on no
// bin. A lump whose stop began with X at the seat is the split's, as before:
// its rest is on no bin.
func TestGap_ALumpReadLateInsideTheGapChargesTheBinThatLeft(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for i, c := range []struct {
		name         string
		parts        int
		before       int64 // the seat's told stamp before the stop, from the base
		atStop       bool  // X was at the seat at the stop
		count, noBin int
	}{
		{"in the gap", 40, 2, false, -40, 0},
		{"past a pack", 700, 2, false, -500, 200},
		{"from before the pickup", 40, 1, true, 0, 40},
	} {
		g := newGap(t, db, fmt.Sprintf("late-%d", i), 41000+100*int64(i), 0, 500)
		g.releaseAt(g.next, audit.OpReleasedEmpty, 0)
		g.send("release", g.releaseRow(g.x, 0))
		g.pickup()
		in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume, Pack: 500},
			Part: "PART-A", Parts: c.parts}
		body := map[string]any{"seat": 11, "node": g.node, "rule": protocol.CountRuleVersion, "in": in,
			"out": protocol.Stroke(in), "cart": 0, "told": g.s + 2, "catch_up": "read_failed", "told_before": g.s + c.before}
		if c.atStop {
			body["cart_before"], body["count_before"] = g.x, 0
		}
		draw, err := json.Marshal(body)
		testutil.MustNoErr(t, err, "a catch-up draw")
		g.send("told", g.leave(), "draw", json.RawMessage(draw))
		g.wantCount(c.name, g.x, c.count)
		g.wantNoBin(c.name, c.noBin)
	}
}

// TestGap_AStrokeClosesASeatsDisagreement: a gap stroke is still the table's
// row 3, the seat empty on both sides, so it closes an open disagreement at the
// seat as a stroke on no bin did.
func TestGap_AStrokeClosesASeatsDisagreement(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	g := newGap(t, db, "close", 42000, 30, 500)
	g.pickup()
	z := g.cart("PART-A")
	g.send("draw", g.consumeDraw(z, g.s+2))
	if got := disagreements(t, db, g.judgedWorld); len(got) != 1 {
		t.Fatalf("the seat on another bin: %q, want one disagreement", got)
	}
	g.send("told", g.leave(), "draw", g.stroke(2))
	g.wantCount("the stroke", g.x, 28)
	if got := disagreements(t, db, g.judgedWorld); len(got) != 0 {
		t.Errorf("after a gap stroke: %q, want none open", got)
	}
}

// TestGap_ASetDownCommittingBesideThePageStopsIt: the bin that left is being
// set down at another station's position, in a transaction that holds the bin
// and has not committed, when a page of this station carries a gap stroke. The
// set-down tells that station the bin's count, so the page waits for it and
// charges nothing: a charge after it would leave the two counts apart.
func TestGap_ASetDownCommittingBesideThePageStopsIt(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	g := newGap(t, db, "race", 43000, 30, 500)
	const other = "edge-gap-race-other.line"
	home := g.elsewhere("home", other)
	g.pickup()
	g.send("told", g.leave())
	move, err := db.Begin()
	testutil.MustNoErr(t, err, "begin the set-down")
	defer move.Rollback()
	_, err = move.Exec(`UPDATE bins SET node_id = $2 WHERE id = $1`, g.x, home)
	testutil.MustNoErr(t, err, "move the bin")
	g.setDown(move, g.s+3, home, other)
	done := make(chan error, 1)
	go func() {
		_, err := g.db.ApplyLogPage(stationlog.DecodePage(g.station, g.page(g.next, "draw", g.stroke(2))), nil)
		done <- err
	}()
	testutil.Eventually(t, 10*time.Second, func() bool {
		var waiting int
		err := db.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock'`).Scan(&waiting)
		return err == nil && waiting == 1
	})
	testutil.MustNoErr(t, move.Commit(), "commit the set-down")
	testutil.MustNoErr(t, <-done, "apply the page")
	g.next++
	g.wantCount("the bin set down beside the page", g.x, 30)
	g.wantNoBin("the bin set down beside the page", 2)
}
