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

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/audit"
	"shingocore/store/stationlog"
)

// The rows a page's apply sets aside for a fault of their own (aside.go).

// brokenRows makes a verdict, or a count declared, at a row broken names
// (station, id) break a constraint.
func brokenRows(t *testing.T, db *store.DB) (broken func(station string, ids ...int64)) {
	t.Helper()
	for _, q := range []string{
		`CREATE TABLE test_broken (station_uid text, id bigint)`,
		`CREATE FUNCTION test_break() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			IF EXISTS (SELECT 1 FROM test_broken b WHERE b.station_uid = NEW.station_uid
			           AND b.id = (to_jsonb(NEW)->>TG_ARGV[0])::bigint) THEN
				RAISE EXCEPTION 'the row breaks a constraint' USING ERRCODE = 'check_violation';
			END IF;
			RETURN NEW; END $$`,
		`CREATE TRIGGER test_break BEFORE INSERT ON station_log_verdicts FOR EACH ROW EXECUTE FUNCTION test_break('id')`,
		`CREATE TRIGGER test_break BEFORE INSERT ON bin_declarations FOR EACH ROW EXECUTE FUNCTION test_break('anchor')`,
	} {
		_, err := db.Exec(q)
		testutil.MustNoErr(t, err, q)
	}
	return func(station string, ids ...int64) {
		t.Helper()
		_, err := db.Exec(`INSERT INTO test_broken SELECT $1, unnest($2::bigint[])`, station, ids)
		testutil.MustNoErr(t, err, "break the rows")
	}
}

// effectsHook is a page's Effects that runs hook for each change counted, and
// has no effect of its own.
type effectsHook func(tx *sql.Tx, c stationlog.Change) error

func (h effectsHook) CountedTx(tx *sql.Tx, c stationlog.Change) (stationlog.Effected, error) {
	return stationlog.Effected{Payload: c.Payload}, h(tx, c)
}

// panicAt is a hook that panics at row id (0: at none).
func panicAt(id int64) effectsHook {
	return func(_ *sql.Tx, c stationlog.Change) error {
		if c.ID == id {
			panic(fmt.Sprintf("the count of row %d", id))
		}
		return nil
	}
}

// applyWith applies a wire page of the station as Core's handler does, with
// effects beside each change and each person's count declared.
func (w *judgedWorld) applyWith(p protocol.LogPage, effects stationlog.Effects) (stationlog.Result, error) {
	page := stationlog.DecodePage(w.station, p)
	page.Effects, page.Persons = effects, service.DeclarePersonsCountTx
	return w.db.ApplyLogPage(page, nil)
}

// nothingWritten fails the test where the station holds a row, an exception
// row or an applied row above 0.
func (w *judgedWorld) nothingWritten(what string) {
	w.t.Helper()
	if held, aside, at := logged(w.t, w.db, w.station), setAside(w.t, w.db, w.station), appliedRow(w.t, w.db, w.station); len(held) != 0 ||
		len(aside) != 0 || at != "1|0" {
		w.t.Errorf("%s: Core holds rows %q, set aside %q, applied row %s; want none, none and 1|0: the log waits", what, held,
			aside, at)
	}
}

// mixedWorld is a judged world and a page of every kind of row that moves a
// bin: bin A stands at the seat (stamp s+1) and is lifted (s+2) with Core
// applied to row 5, and bin B is set down (s+3) with Core applied to row 7.
// The station's era follows a close, so its counter's first reading is
// marked. Judged whole: row 3 is that count (flagged), row 4 stands on A, row
// 5 takes 2 off A, row 6 waits on A's lift until row 7 settles it standing,
// row 8 is charged to B, row 10 puts 4 on B, row 11 stands on B, row 12
// declares B at 30 and row 13 stands on B after it.
type mixedWorld struct {
	*judgedWorld
	a, b int64
	rows []any
}

func newMixedWorld(t *testing.T, db *store.DB, name string, s int64) *mixedWorld {
	t.Helper()
	w := &mixedWorld{judgedWorld: newJudgedWorld(t, db, "edge-mixed-"+name+".line", "MIXED-"+name)}
	w.a, w.b = w.cart("PART-A"), w.cart("PART-A")
	for i, bin := range []int64{w.a, w.b} {
		w.setCount(bin, 40+10*i)
		w.declare(bin, 40+10*i, audit.OpSetForProduction, 0)
	}
	w.arrive(s+1, w.a, 0)
	w.lift(s+2, w.a, 5)
	w.arrive(s+3, w.b, 7)
	_, err := db.Exec(`INSERT INTO station_log_eras (station_uid, era, closed_before, applied_id, next_era)
		VALUES ($1, 0, 1, 0, 1)`, w.station)
	testutil.MustNoErr(t, err, "the era the station's follows")
	first := strings.TrimSuffix(string(w.consumeDraw(w.a, s+1)), "}") + `,"reading":2,"catch_up":"start"}`
	person := fmt.Sprintf(`{"seat":11,"cart":%d,"count":30,"reason":"material_page","by":"SYN-PERSON"}`, w.b)
	w.rows = []any{
		"told", w.told("landing", s+1, w.a),
		"reading", json.RawMessage(`{"point":7,"delta":1,"catch_up":"start"}`),
		"draw", json.RawMessage(first),
		"draw", w.consumeDraw(w.a, s+1),
		"capture", json.RawMessage(fmt.Sprintf(`{"seat":11,"node":%q,"cart":%d,"parts":2,"after":{"cart":%[2]d,"told":%[3]d}}`,
			w.node, w.a, s+1)),
		"draw", w.consumeDraw(w.a, s+1),
		"told", w.told("pickup", s+2, w.a),
		"draw", w.consumeDraw(0, s+2),
		"told", w.told("landing", s+3, w.b),
		"hold_carried", json.RawMessage(fmt.Sprintf(`{"seat":11,"node":%q,"part":"PART-A","parts":4,"count":4,`+
			`"after":{"cart":%d,"count":4,"told":%d}}`, w.node, w.b, s+3)),
		"draw", w.consumeDraw(w.b, s+3),
		"count", json.RawMessage(person),
		"draw", w.consumeDraw(w.b, s+3),
	}
	return w
}

// judged is what the page left at Core but for row r (0: all of it), its bins
// by name: each verdict with Core's count after it where counts, the marks,
// the corrections, the counts declared, each bin's count, and the applied row.
func (w *mixedWorld) judged(r int64, counts bool) []string {
	w.t.Helper()
	name := func(col string) string {
		return fmt.Sprintf(`CASE %s WHEN %d THEN 'A' WHEN %d THEN 'B' ELSE '-' END`, col, w.a, w.b)
	}
	out := rows(w.t, w.db, `SELECT 'verdict ' || id || ' ' || kind || ' ' || COALESCE(m6_row::text, '-') || ' ' || verdict ||
		' ' || `+name("cart")+` || ' ' || parts || ' ' || reason || CASE WHEN $3 THEN ' ' || COALESCE(core_count::text, '-') ELSE '' END
		FROM station_log_verdicts WHERE station_uid = $1 AND id <> $2 ORDER BY id`, w.station, r, counts)
	out = append(out, rows(w.t, w.db, `SELECT 'first since a close ' || id FROM station_log_first_since_close
		WHERE station_uid = $1 AND id <> $2 ORDER BY id`, w.station, r)...)
	if !counts {
		return out
	}
	out = append(out, rows(w.t, w.db, `SELECT 'correction ' || kind || ' ' || `+name("cart")+` || ' ' ||
		COALESCE(count::text, '-') || ' ' || as_of FROM station_log_corrections WHERE station_uid = $1 ORDER BY id`, w.station)...)
	out = append(out, rows(w.t, w.db, `SELECT 'declared ' || `+name("bin_id")+` || ' ' || count || ' ' || op || ' ' ||
		COALESCE(anchor, 0) FROM bin_declarations WHERE bin_id IN ($1, $2) ORDER BY id`, w.a, w.b)...)
	return append(out, fmt.Sprintf("A %d, B %d", w.count(w.a), w.count(w.b)), "applied "+appliedRow(w.t, w.db, w.station))
}

// TestApplyPage_APageWithoutARowCountsWhatThePageWould: a page of every kind
// of row that moves a bin (mixedWorld), each of those rows in turn at fault,
// by a constraint its verdict or its declaration breaks and by a panic as it
// is counted. The row is set aside, still in the log, and the rest is what
// the page leaves where that place in the log holds a row Core judges nothing
// for: every verdict, mark, correction, declaration and count. No other row's
// verdict differs from the whole page's, the first count since a close and
// the wait a later row settles among them, and each bin's count is its fold.
func TestApplyPage_APageWithoutARowCountsWhatThePageWould(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	broken := brokenRows(t, db)
	stamp := int64(100)
	world := func(name string) *mixedWorld {
		stamp += 10
		return newMixedWorld(t, db, name, stamp)
	}
	whole := world("whole")
	if _, err := whole.applyWith(whole.page(1, whole.rows...), panicAt(0)); err != nil {
		t.Fatalf("the whole page: %v", err)
	}
	all := whole.judged(0, true)
	if got, want := all[len(all)-2], "A 36, B 29"; got != want {
		t.Fatalf("the whole page leaves %s, want %s:\n%s", got, want, strings.Join(all, "\n"))
	}
	moves := []int64{3, 4, 5, 6, 8, 10, 11, 12, 13}
	for _, fault := range []string{"broken", "panic"} {
		for _, r := range moves {
			if fault == "panic" && r == 3 {
				continue // a flagged draw is never counted, so nothing runs for it to panic in
			}
			without := world(fmt.Sprintf("without-%s-%d", fault, r))
			inert := slices.Clone(without.rows)
			inert[2*(r-1)], inert[2*(r-1)+1] = "note", json.RawMessage(`{}`)
			if _, err := without.applyWith(without.page(1, inert...), panicAt(0)); err != nil {
				t.Fatalf("the page with a row Core judges nothing for at %d: %v", r, err)
			}

			w := world(fmt.Sprintf("%s-%d", fault, r))
			page, effects, persons := stationlog.DecodePage(w.station, w.page(1, w.rows...)), panicAt(0), stationlog.PersonsCountDeclarer(service.DeclarePersonsCountTx)
			if fault == "broken" {
				broken(w.station, r)
			} else if effects = panicAt(r); r == 12 {
				persons = func(*sql.Tx, stationlog.PersonsCount) (int, bool, error) { panic("a person's count") }
			}
			page.Effects, page.Persons = effects, persons
			res, err := db.ApplyLogPage(page, nil)
			if err != nil || res.Outcome != stationlog.Stored {
				t.Errorf("row %d at fault (%s): the page is %+v (%v), want it stored without the row", r, fault, res.Outcome, err)
				continue
			}
			if got, want := w.judged(r, true), without.judged(r, true); !reflect.DeepEqual(got, want) {
				t.Errorf("row %d at fault (%s) leaves\n%s\nwant what the page leaves with no such row:\n%s", r, fault,
					strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			if got, want := w.judged(r, false), whole.judged(r, false); !reflect.DeepEqual(got, want) {
				t.Errorf("row %d at fault (%s) changed another row's verdict:\n%s\nthe whole page's are\n%s", r, fault,
					strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			if n := len(logged(t, db, w.station)); n != len(w.rows)/2 {
				t.Errorf("row %d at fault (%s): Core holds %d rows of the page, want all %d", r, fault, n, len(w.rows)/2)
			}
			if got := setAside(t, db, w.station); len(got) != 1 || !strings.HasPrefix(got[0], fmt.Sprintf("1|%d|%s|", r, w.rows[2*(r-1)])) ||
				!strings.HasSuffix(got[0], "|"+string(page.Rows[r-1].Raw)) || len(res.Aside) != 1 || res.Aside[0].ID != r {
				t.Errorf("row %d at fault (%s): set aside %q (%+v), want that row alone, with its bytes", r, fault, got, res.Aside)
			}
			for _, bin := range []int64{w.a, w.b} {
				if f := w.fold(bin); f.Count != w.count(bin) {
					t.Errorf("row %d at fault (%s): bin %d counts %d and folds to %d", r, fault, bin, w.count(bin), f.Count)
				}
			}
		}
	}
}

// TestApplyPage_AFaultOnEveryDrawSetsEachAside: a page of 40 readings and
// their draws on one bin, every draw at fault as it is counted, or as it is
// judged. Each is set aside, the readings apply, the bin keeps its count, and
// the page is not applied again once a draw: its second pass meets them all.
func TestApplyPage_AFaultOnEveryDrawSetsEachAside(t *testing.T) {
	t.Parallel()
	const draws = 40
	db := testdb.Open(t)
	broken := brokenRows(t, db)
	for i, fault := range []string{"broken", "panic"} {
		w := newJudgedWorld(t, db, "edge-every-"+fault+".line", "EVERY-"+fault)
		a := w.cart("PART-A")
		w.setCount(a, 100)
		told := int64(200 + i)
		w.arrive(told, a, 0)
		var page []any
		var want []string
		for n := int64(1); n <= draws; n++ {
			page = append(page, "reading", json.RawMessage(`{"point":7,"delta":1}`), "draw", w.consumeDraw(a, told))
			want = append(want, fmt.Sprintf("1|%d|draw", 2*n))
			if fault == "broken" {
				broken(w.station, 2*n)
			}
		}
		passes := map[*sql.Tx]bool{}
		res, err := w.applyWith(w.page(1, page...), effectsHook(func(tx *sql.Tx, _ stationlog.Change) error {
			passes[tx] = true
			panic("every count")
		}))
		if err != nil || res.Outcome != stationlog.Stored || res.Applied != 2*draws {
			t.Errorf("%s: the page is %+v (%v), want it stored to row %d", fault, res, err, 2*draws)
			continue
		}
		var aside []string
		for _, r := range setAside(t, db, w.station) {
			aside = append(aside, strings.Join(strings.SplitN(r, "|", 4)[:3], "|"))
		}
		if !reflect.DeepEqual(aside, want) {
			t.Errorf("%s: the rows set aside are %q, want every draw", fault, aside)
		}
		if got := w.verdicts(); len(got) != 0 || w.count(a) != 100 {
			t.Errorf("%s: verdicts %q and the bin at %d, want none and 100", fault, got, w.count(a))
		}
		if len(passes) > 2 {
			t.Errorf("%s: %d draws' faults took %d passes to meet, want 2 at most: the page is applied again a draw at a time",
				fault, draws, len(passes))
		}
	}
}

// TestApplyPage_ACutoverRowCoreCannotTakeHoldsTheLog: a cutover row whose carry
// panics, one that Postgres refuses, and one unreadable as it came. None is set
// aside: every later count of the station would stand on what it does not say, so
// the page fails, nothing of it is written, and it applies once the cause is gone.
func TestApplyPage_ACutoverRowCoreCannotTakeHoldsTheLog(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	reading := json.RawMessage(`{"point":7,"delta":1}`)
	nul := json.RawMessage(`{"note":"\u0000"}`)
	for i, c := range []struct {
		name  string
		rows  func(a int64) []any
		panic int64
	}{
		{"a carry's panic", func(a int64) []any {
			return []any{"reading", reading, "cutover", cutoverRow(t, stationlog.Carry{Bin: a, Epoch: 1, Seq: 3, Net: 5})}
		}, 2},
		{"a refused cutover row", func(int64) []any { return []any{"reading", reading, "cutover", nul} }, 0},
		{"an unreadable cutover row", func(int64) []any { return []any{"reading", reading, "cutover", json.RawMessage(`[]`)} }, 0},
	} {
		w := newJudgedWorld(t, db, fmt.Sprintf("edge-holds-%d.line", i), fmt.Sprintf("HOLDS-%d", i))
		page := w.page(1, c.rows(w.cart("PART-A"))...)
		if _, err := w.applyWith(page, panicAt(c.panic)); err == nil {
			t.Errorf("%s: the page applied, want it refused", c.name)
		}
		w.nothingWritten(c.name)
		if c.panic != 0 {
			if res, err := w.applyWith(page, panicAt(0)); err != nil || res.Outcome != stationlog.Stored || res.Cutover == nil {
				t.Errorf("%s: sent again with the cause gone the page is %+v (%v), want it stored with its cutover", c.name, res, err)
			}
		}
	}
}

// TestApplyPage_ABadFirstRowIsSetAsideAsAnyOther: the row that opens a live era,
// which Postgres refuses or which is unreadable as it came, does not hold the log
// for good: it is set aside, the page's other row counts, and the next page applies.
func TestApplyPage_ABadFirstRowIsSetAsideAsAnyOther(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for i, body := range []string{`{"mark":"m\u0000"}`, `[]`} {
		w := newJudgedWorld(t, db, fmt.Sprintf("edge-first-%d.line", i), fmt.Sprintf("FIRST-%d", i))
		a := w.cart("PART-A")
		w.setCount(a, 10)
		w.arrive(int64(500+i), a, 0)
		stroke := w.consumeDraw(a, int64(500+i))
		for first, rows := range [][]any{{"start", json.RawMessage(body), "draw", stroke}, {"draw", stroke}} {
			if res, err := w.applyWith(w.page(int64(1+2*first), rows...), nil); err != nil || res.Outcome != stationlog.Stored {
				t.Errorf("a first row %s: page %d is %+v (%v), want it stored", body, first+1, res, err)
			}
		}
		if got := setAside(t, db, w.station); len(got) != 1 || !strings.HasPrefix(got[0], "1|1|start|") || w.count(a) != 8 {
			t.Errorf("a first row %s: set aside %q and the bin at %d, want that row alone and 8", body, got, w.count(a))
		}
	}
}

// TestApplyPage_ALostConnectionSetsNothingAside: Core's session ends as a
// page's second draw is counted, and at another station the bins refuse the
// page's counts, a write that is no one row's. Each page fails and writes
// nothing, and none of its rows is set aside; sent again, it applies whole.
func TestApplyPage_ALostConnectionSetsNothingAside(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for _, q := range []string{
		`CREATE FUNCTION test_hold_counts() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			RAISE EXCEPTION 'the counts are refused' USING ERRCODE = 'check_violation'; END $$`,
		`CREATE TRIGGER test_hold_counts BEFORE UPDATE OF uop_remaining ON bins FOR EACH ROW
			WHEN (NEW.uop_remaining = 47) EXECUTE FUNCTION test_hold_counts()`,
	} {
		_, err := db.Exec(q)
		testutil.MustNoErr(t, err, q)
	}
	for i, c := range []struct {
		name  string
		count int
		hook  effectsHook
		mend  string
	}{
		{"the connection lost", 40, func(tx *sql.Tx, c stationlog.Change) error {
			if c.ID != 2 {
				return nil
			}
			_, err := tx.Exec(`SELECT pg_terminate_backend(pg_backend_pid())`)
			return err
		}, `SELECT 1`},
		{"a write of the whole page's", 50, panicAt(0), `DROP TRIGGER test_hold_counts ON bins`},
	} {
		w := newJudgedWorld(t, db, fmt.Sprintf("edge-lost-%d.line", i), fmt.Sprintf("LOST-%d", i))
		a := w.cart("PART-A")
		w.setCount(a, c.count)
		w.arrive(int64(300+i), a, 0)
		page := w.page(1, w.draws(3, a, int64(300+i))...)
		if _, err := w.applyWith(page, c.hook); err == nil {
			t.Errorf("%s: the page applied, want its error", c.name)
		}
		w.nothingWritten(c.name)
		_, err := db.Exec(c.mend)
		testutil.MustNoErr(t, err, c.mend)
		if _, err := w.applyWith(page, panicAt(0)); err != nil || w.count(a) != c.count-3 {
			t.Errorf("%s: sent again the page is %v with the bin at %d, want it whole at %d", c.name, err, w.count(a), c.count-3)
		}
	}
}

// TestApplyPage_AnEarlierPagesWaitWhoseCountFaultsIsFlagged: a draw waits on
// its bin's lift, and the pickup word on the next page settles it standing,
// where its count panics. That page applies: the wait is flagged, so no fold
// counts it, and is set aside with the row Core holds; the page's own draw
// counts.
func TestApplyPage_AnEarlierPagesWaitWhoseCountFaultsIsFlagged(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-late-wait.line", "LATE-WAIT")
	a, b := w.cart("PART-A"), w.cart("PART-A")
	for _, bin := range []int64{a, b} {
		w.setCount(bin, 40)
		w.declare(bin, 40, audit.OpSetForProduction, 0)
	}
	w.arrive(401, a, 0)
	w.lift(402, a, 0)
	w.arrive(403, b, 2)
	apply(t, db, w.station, w.page(1, "draw", w.consumeDraw(a, 401)))
	res, err := w.applyWith(w.page(2, "told", w.told("pickup", 402, a), "told", w.told("landing", 403, b),
		"draw", w.consumeDraw(b, 403)), panicAt(1))
	if err != nil || res.Applied != 4 {
		t.Fatalf("the page that settles the wait is %+v (%v), want it applied to row 4", res, err)
	}
	if w.count(a) != 40 || w.fold(a).Count != 40 || w.count(b) != 39 {
		t.Errorf("A counts %d and folds to %d, B counts %d; want 40, 40 and 39", w.count(a), w.fold(a).Count, w.count(b))
	}
	if got := w.verdicts(); len(got) != 2 || !strings.HasPrefix(got[0], fmt.Sprintf("1|draw|7|flagged|%d|", a)) {
		t.Errorf("the verdicts are %q, want the wait flagged on A", got)
	}
	if got := setAside(t, db, w.station); len(got) != 1 || !strings.HasPrefix(got[0], "1|1|draw|") || !strings.Contains(got[0], w.node) {
		t.Errorf("set aside %q, want the wait's row with its body", got)
	}
}

// TestApplyPage_ARowWhoseKindOrPartsCoreCannotHold: a row whose kind holds a
// NUL, which Postgres takes neither in the log nor in the exception row's
// kind, and two draws whose parts take their bin past the integer it counts
// in. The kind's row and the second draw are set aside, and the rest applies.
func TestApplyPage_ARowWhoseKindOrPartsCoreCannotHold(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-unholdable.line", "UNHOLDABLE")
	a := w.cart("PART-A")
	w.arrive(501, a, 0)
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleProduce}, Part: "PART-A",
		Parts: 2_000_000_000, CartPresent: true, CartPart: "PART-A", CartPartRecorded: true}
	res, err := w.applyWith(w.page(1, "reading", json.RawMessage(`{"delta":1}`), "read\x00ing", json.RawMessage(`{}`),
		"draw", w.drawOf(in, a, 501), "draw", w.drawOf(in, a, 501)), panicAt(0))
	if err != nil || res.Applied != 4 {
		t.Fatalf("the page is %+v (%v), want it applied to row 4", res, err)
	}
	var aside []string
	for _, r := range setAside(t, db, w.station) {
		aside = append(aside, strings.Join(strings.SplitN(r, "|", 4)[:3], "|"))
	}
	if want := []string{`1|2|read\0ing`, "1|4|draw"}; !reflect.DeepEqual(aside, want) || w.count(a) != 2_000_000_000 {
		t.Errorf("set aside %q with the bin at %d, want %q and the first draw's 2000000000", aside, w.count(a), want)
	}
}

// TestApplyPage_ABodyCoreCannotReadIsSetAside: a draw, a hold carried, a
// capture, a person's count and a cutover row, each a JSON object with a field
// of a type Core does not read. Each is stored and set aside, and counts
// nothing: the two draws beside them count what they would have, and the
// station still counts from its cutover row. A hold of 0, a capture of 0 and a
// seat's own count read well, and move no bin: none is set aside.
func TestApplyPage_ABodyCoreCannotReadIsSetAside(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-unread.line", "UNREAD")
	a := w.cart("PART-A")
	w.setCount(a, 40)
	w.arrive(601, a, 0)
	good := w.consumeDraw(a, 601)
	res, err := w.applyWith(w.page(1,
		"cutover", json.RawMessage(`{"carried":{}}`),
		"draw", good,
		"draw", json.RawMessage(`{"seat":11,"cart":"A"}`),
		"hold_carried", json.RawMessage(`{"seat":11,"count":"4"}`),
		"capture", json.RawMessage(`{"seat":11,"parts":"2"}`),
		"count", json.RawMessage(`{"seat":11,"cart":7,"count":"30","by":"SYN-PERSON"}`),
		"hold_carried", json.RawMessage(`{"seat":11,"count":0}`),
		"capture", json.RawMessage(`{"seat":11,"parts":0}`),
		"count", json.RawMessage(`{"seat":11,"cart":7,"count":30}`),
		"draw", good), panicAt(0))
	if err != nil || res.Applied != 10 || len(res.Stored) != 10 || res.Cutover == nil {
		t.Fatalf("the page is %+v (%v), want its 10 rows stored and the cutover row taken", res, err)
	}
	var aside []string
	for _, r := range setAside(t, db, w.station) {
		f := strings.SplitN(r, "|", 4)
		if !strings.Contains(f[3], "Core could not read the row") {
			t.Errorf("row %s is set aside for %q, want its body named", f[1], f[3])
		}
		aside = append(aside, f[1]+"|"+f[2])
	}
	want := []string{"1|cutover", "3|draw", "4|hold_carried", "5|capture", "6|count"}
	if !reflect.DeepEqual(aside, want) || w.count(a) != 38 {
		t.Errorf("set aside %q with the bin at %d, want %q and the two draws' 38", aside, w.count(a), want)
	}
}
