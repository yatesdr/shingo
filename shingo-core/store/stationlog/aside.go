package stationlog

import (
	"cmp"
	"database/sql"
	"fmt"
	"log"
	"math"
	"slices"
	"strings"

	"shingocore/internal/fault"
)

// aside.go: the rows of a page the apply sets aside, and the one road to it.
// A row at fault (fault.Row) while it is stored, judged or counted is left out
// and the page applied again without it (ApplyPage), so the transaction that
// commits is one in which no row faulted. A step no row owns, and a fault that
// is not the row's (the connection, the schema), fails the page: it writes
// nothing, and the station's log waits.
// PIN: TestApplyPage_APageWithoutARowCountsWhatThePageWould
// PIN: TestApplyPage_ALostConnectionSetsNothingAside

// Aside is a row the apply sets aside: its era, its place in the log, the kind
// it named ("" when the row could not be read), the bytes received (nil for a
// row of an earlier page: the exception row takes the body Core holds), and
// why. One that stands for a run of rows that never came (Page.lostBelow) names
// kindLost and how many from ID on they are; for any other Rows is 0.
type Aside struct {
	Era    int64
	ID     int64
	Kind   string
	Raw    []byte
	Reason string
	Rows   int64
}

// kindLost is the kind of a run of rows that never came, which no row a station
// writes is of.
const kindLost = "never_came"

// What Core could not do with a row, as its reason opens. A row at fault as it
// was stored is in no table but the exceptions'; any other stays in the log,
// and only what it would have counted is left out.
const (
	atStore = "Postgres refused the body: "
	atRead  = "Core could not read the row: "
	atJudge = "Core could not judge the row: "
	atCount = "Core could not count the row: "
	atAct   = "Core could not take the press: "
)

// rowSteps runs the steps of a page's apply that are one row's own, and holds
// the rows left out so far. The first pass runs them bare and ends at its
// first row at fault. A pass after it (byRow) runs each under a savepoint, so
// one pass meets every row at fault, and is rolled back whole if it met one
// (again). A row is left out once, so the passes end.
// PIN: TestApplyPage_AFaultOnEveryDrawSetsEachAside
type rowSteps struct {
	tx      *sql.Tx
	station string
	byRow   bool
	again   bool
	out     map[verdictKey]leftOut
}

// leftOut is a row left out: its kind, what Core could not do with it (at),
// and the fault.
type leftOut struct {
	kind, at, fault string
}

// run runs step, what the apply does for row k alone, and reports whether it
// ran whole. A fault of the row leaves the row out of the pass after this one;
// it ends this one (err) unless the row's writes are undone here, on its
// savepoint. Any other error is the page's, a second fault of a row left out
// too. A step should leave no mark in the caller's own maps where it did not
// run whole.
func (s *rowSteps) run(k verdictKey, kind, at string, step func() error) (done bool, err error) {
	if s.byRow {
		if _, err := s.tx.Exec(`SAVEPOINT station_log_row`); err != nil {
			return false, fmt.Errorf("station %s's row %d/%d: %w", s.station, k.era, k.id, err)
		}
	}
	if err = recovered(s.station, step); err == nil && s.byRow {
		_, err = s.tx.Exec(`RELEASE SAVEPOINT station_log_row`)
	}
	if err == nil {
		return true, nil
	}
	if _, left := s.out[k]; left || fault.Of(err) != fault.Row {
		return false, err
	}
	s.out[k], s.again = leftOut{kind: kind, at: at, fault: err.Error()}, true
	if !s.byRow {
		return false, err
	}
	if _, rerr := s.tx.Exec(`ROLLBACK TO SAVEPOINT station_log_row`); rerr != nil {
		return false, err
	}
	return false, nil
}

// unread leaves out row r of era, stored, whose body the judging or the
// counting could not read (err). It counted nothing, so no pass runs again.
// PIN: TestApplyPage_ABodyCoreCannotReadIsSetAside
func (s *rowSteps) unread(era int64, r Row, err error) {
	s.out[verdictKey{era, r.ID}] = leftOut{kind: r.Kind, at: atRead, fault: err.Error()}
}

// recovered runs f for station and returns its panic as an error
// (fault.Recovered), the stack logged.
func recovered(station string, f func() error) (err error) {
	defer func() {
		if p := fault.Recovered(recover()); p != nil {
			log.Printf("station log %s: %v\n%s", station, p, p.(*fault.Panic).Stack)
			err = p
		}
	}()
	return f()
}

// store inserts the page's rows but the ones Postgres refused in an earlier
// pass, in one statement, or by row a statement each, and returns the ids it
// stored. A refusal is the row's, but a row the log cannot go on without
// (holds) fails the page. The first pass's one statement names no row, so its
// refusal asks for a pass by row.
// PIN: TestApplyPage_ACutoverRowCoreCannotTakeHoldsTheLog
func (s *rowSteps) store(p Page) ([]int64, error) {
	rows := slices.DeleteFunc(slices.Clone(p.Rows), func(r Row) bool {
		return s.out[verdictKey{p.Era, r.ID}].at == atStore
	})
	if !s.byRow {
		stored, err := insertRows(s.tx, p.Station, p.Era, rows)
		s.again = err != nil && fault.Of(err) == fault.Row
		return stored, err
	}
	var stored []int64
	for _, r := range rows {
		insert := func() error {
			ids, err := insertRows(s.tx, p.Station, p.Era, []Row{r})
			stored = append(stored, ids...)
			return err
		}
		var err error
		if holds(r.Kind) {
			err = insert()
		} else {
			_, err = s.run(verdictKey{p.Era, r.ID}, r.Kind, atStore, insert)
		}
		if err != nil {
			return nil, err
		}
	}
	return stored, nil
}

// holds reports whether the station's log cannot go on without a row of kind: a
// cutover row, from which its count starts (cutoverAt). Set aside, every later
// count of the station would be wrong, so a page that cannot store it fails.
// PIN: TestApplyPage_ACutoverRowCoreCannotTakeHoldsTheLog
func holds(kind string) bool { return kind == KindCutover }

// counting is a page's stored rows less the ones left out, for the judging and
// the counting. The page's other steps read every stored row.
func (s *rowSteps) counting(era int64, rows []Row) []Row {
	return slices.DeleteFunc(slices.Clone(rows), func(r Row) bool {
		_, left := s.out[verdictKey{era, r.ID}]
		return left
	})
}

// setAside stores an exception row for each row the page could not read or left
// out, and for the run of rows lost below it, in one statement, and returns them
// in log order; a repeat is skipped by key.
// PIN: TestApplyPage_ABadRowIsSetAsideAndTheRestApplies
// PIN: TestApplyPage_ARowWhoseKindOrPartsCoreCannotHold
func (s *rowSteps) setAside(p Page, lost []Aside) ([]Aside, error) {
	aside := slices.Concat(lost, p.Aside)
	for k, o := range s.out {
		a := Aside{Era: k.era, ID: k.id, Kind: o.kind, Reason: o.at + o.fault}
		if i := slices.IndexFunc(p.Rows, func(r Row) bool { return r.ID == k.id }); i >= 0 && k.era == p.Era {
			a.Raw = p.Rows[i].Raw
		}
		aside = append(aside, a)
	}
	if len(aside) == 0 {
		return nil, nil
	}
	slices.SortFunc(aside, func(a, b Aside) int { return cmp.Or(cmp.Compare(a.Era, b.Era), cmp.Compare(a.ID, b.ID)) })
	n := len(aside)
	eras, ids, kinds, raws, reasons := make([]int64, n), make([]int64, n), make([]string, n), make([][]byte, n), make([]string, n)
	stands := make([]int64, n)
	for i, a := range aside {
		eras[i], ids[i], kinds[i], raws[i], reasons[i] = a.Era, a.ID, textColumn(a.Kind), a.Raw, textColumn(a.Reason)
		stands[i] = min(max(a.Rows, 1), math.MaxInt32)
	}
	if _, err := s.tx.Exec(`INSERT INTO station_log_exceptions (station_uid, era, id, kind, raw, reason, rows)
		SELECT $1, r.era, r.id, r.kind, COALESCE(r.raw, (SELECT convert_to(l.body::text, 'UTF8') FROM station_log l
		       WHERE l.station_uid = $1 AND l.era = r.era AND l.id = r.id), ''), r.reason, r.stands
		  FROM unnest($2::bigint[], $3::bigint[], $4::text[], $5::bytea[], $6::text[], $7::bigint[])
		       AS r(era, id, kind, raw, reason, stands)
		 ORDER BY r.era, r.id
		ON CONFLICT (station_uid, era, id) DO NOTHING`, s.station, eras, ids, kinds, raws, reasons, stands); err != nil {
		return nil, fmt.Errorf("set aside station %s's rows: %w", s.station, err)
	}
	return aside, nil
}

// textColumn is v as Postgres text holds it: a NUL, which it refuses, as \0.
func textColumn(v string) string { return strings.ReplaceAll(v, "\x00", `\0`) }
