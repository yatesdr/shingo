package service

import (
	"database/sql"
	"fmt"

	"shingocore/store/stationlog"
)

// Written is what a press wrote of its bin, for what its caller commits with it
// (Beside.Then).
type Written struct {
	Epoch int64 // the load the bin is on now
	// Told is the count the stations are told, as of row AsOf of the pressing
	// station's log, nil for none (settleTx).
	Told int
	AsOf *LogAnchor
	// Gone is the count a CLEAR or a REPLACE took from the bin: the count it
	// brings, else what the bin held at the press (heldAtTx).
	Gone int
}

// toldCount is a count as the stations are told it: n, as of row of a station's
// log, nil for none.
type toldCount struct {
	n   int
	row *LogAnchor
}

// settleTx is what follows a door's last declaration of binID's count n, pressed
// at at (nil: at Core) and declared at declared (audit.AppendBinUOPDeclared). A
// press that stands at its own row (LogAnchor.AtRow), where Core counts its
// station from its log there (countsAtLogRowTx), has the bin written folded from
// it (foldAtLogRowTx, with emptied as there), and the stations are told n as of
// the row. Rows of the station's that came first, with a count of the bin as of
// one after it, leave the seat no use for n there: it is told what the bin holds
// as of the last row Core has (stationlog.CountToldPast). Where Core does not
// count the station there, n is as written, at no row. Any other count stands
// where it was declared.
// PIN: TestRecordCount_BehindACorrectionItIsToldAsOfTheRowCoreHas
func settleTx(tx *sql.Tx, binID int64, n int, at, declared *LogAnchor, emptied bool) (toldCount, error) {
	told := toldCount{n: n, row: declared}
	if !at.AtRow() {
		return told, nil
	}
	if ok, err := countsAtLogRowTx(tx, binID, at, ""); err != nil || !ok {
		return toldCount{n: n}, err
	}
	held, err := foldAtLogRowTx(tx, binID, n, emptied)
	if err != nil {
		return toldCount{}, err
	}
	era, id, past, err := stationlog.CountToldPast(tx, at.Station, binID, at.Era, at.ID)
	if err != nil {
		return toldCount{}, err
	}
	if past {
		told = toldCount{n: held, row: &LogAnchor{Station: at.Station, Era: era, ID: id}}
	}
	return told, nil
}

// heldAtTx is what Core held on binID at a press at at (nil: made at Core): what
// it holds, but the strokes a station that pressed at its own row made after it,
// where Core counts it there, which settleTx leaves on the bin. A CLEAR takes
// this number, in its ledger row, its answer and its CMS departure, and a count
// made at a row is held against it.
// PIN: TestDeclaration_AnActsCountStandsAtItsRow
func heldAtTx(tx *sql.Tx, binID int64, at *LogAnchor) (int, error) {
	held, err := readBinUOPInTx(tx, binID)
	if err != nil {
		return 0, err
	}
	if held == nil {
		return 0, fmt.Errorf("bin %d is not known to Core", binID)
	}
	if !at.AtRow() {
		return *held, nil
	}
	if ok, err := countsAtLogRowTx(tx, binID, at, ""); err != nil || !ok {
		return *held, err
	}
	after, err := stationlog.PartsAfter(tx, binID, at.Station, at.Era, at.ID)
	return *held - after, err
}
