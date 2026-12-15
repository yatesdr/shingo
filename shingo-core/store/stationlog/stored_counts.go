package stationlog

import "fmt"

// CountApart is a bin whose stored count (bins.uop_remaining) is not its fold:
// where it stands and both numbers. Every writer of the stored count writes the
// bin's fold, so one listed here was left apart by a writer that did not, or by
// a hand on the database.
// PIN: TestBinCountWriters_EveryStoredCountIsTheFoldsOwn (service)
type CountApart struct {
	ID                       int64
	Label, Node, PayloadCode string
	Stored, Folded           int
}

// FoldBins folds every bin Core holds but a retired one (FoldCarts) and
// compares each with its stored count: the folds by bin, and the bins whose
// two counts differ, by id. It writes neither number. A bin with no count
// declared is folded and not compared: its fold starts from no count Core
// knows (recountCarts says the same of it). q should be one snapshot
// (store.ReadSnapshot): a page writes a bin's verdicts and its stored count in
// one transaction, so a snapshot never shows the one without the other. Three
// statements.
// PIN: TestFoldBins_NamesABinWhoseTwoCountsDiffer
// PIN: TestLoopFolds_ABinPartWayThroughAPageIsNotNamed (service)
func FoldBins(q querier) (map[int64]Folded, []CountApart, error) {
	rows, err := q.Query(`SELECT b.id, b.label, COALESCE(n.name, ''), COALESCE(b.payload_code, ''), b.uop_remaining
		FROM bins b LEFT JOIN nodes n ON n.id = b.node_id WHERE b.status <> 'retired' ORDER BY b.id`)
	if err != nil {
		return nil, nil, fmt.Errorf("read the bins' stored counts: %w", err)
	}
	defer rows.Close()
	var (
		bins []CountApart
		ids  []int64
	)
	for rows.Next() {
		var b CountApart
		if err := rows.Scan(&b.ID, &b.Label, &b.Node, &b.PayloadCode, &b.Stored); err != nil {
			return nil, nil, fmt.Errorf("read the bins' stored counts: %w", err)
		}
		bins, ids = append(bins, b), append(ids, b.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("read the bins' stored counts: %w", err)
	}
	folds, err := FoldCarts(q, ids)
	if err != nil {
		return nil, nil, err
	}
	var apart []CountApart
	for _, b := range bins {
		if f := folds[b.ID]; f.Declared && f.Count != b.Stored {
			b.Folded = f.Count
			apart = append(apart, b)
		}
	}
	return folds, apart, nil
}
