package service

import (
	"database/sql"
	"errors"

	"shingo/protocol"
	"shingocore/store/bins"
)

// CarriedCount is a count a CLEAR or a PUSH brings to Core because Core had not
// answered it when that was pressed (protocol.CarriedCount): written in the
// press's transaction before the bin is cleared, or sent on (WriteTx).
type CarriedCount struct {
	s        *BinService
	bin      *bins.Bin
	capacity int
	count    int
	actor    string
	at       *LogAnchor // where the count stands (CountAnchor)
	// Held is what the bin holds as the CLEAR or PUSH is pressed: the count and
	// what the station's rows after it moved the bin by.
	Held int
	// Wrote is what WriteTx wrote, nil until it has.
	Wrote *CountResult
}

// Carried is the count c that station's CLEAR or PUSH of b brings, as Core
// takes it; nil with why where Core would refuse it by itself (another
// bin's or load's, a part with no capacity, one that is not the last:
// standsLast), and the press goes on at Core's own number.
// PIN: TestWindowPressDoors_ACountOfAnotherLoadIsNotTaken (www)
// PIN: TestWindowPressDoors_ACountIsOfALoadAloneOrBrought (www)
func (s *BinService) Carried(b *bins.Bin, station string, c *protocol.CarriedCount) (count *CarriedCount, why string, err error) {
	if c.BinID != b.ID || b.LoadEnded(c.Epoch) {
		return nil, "it is of another load", nil
	}
	count = &CarriedCount{s: s, bin: b, count: c.ActualUOP, actor: c.Actor, Held: c.ActualUOP + c.Since,
		at: CountAnchor(station, c.BinCountRequest)}
	if count.capacity, err = s.countable(b, c.ActualUOP); err != nil {
		return nil, err.Error(), nil
	}
	var since *CountedSinceError
	if _, err := standsLast(s.db, b, c.ActualUOP, count.at); errors.As(err, &since) {
		return nil, since.Error(), nil
	} else if err != nil {
		return nil, "", err
	}
	return count, "", nil
}

// WriteTx writes the count, as the count's own door would (countTx), in the
// press's transaction; nothing for none. A person who counted the bin at Core
// since Carried looked refuses it (*CountedSinceError), and the press looks
// again.
func (c *CarriedCount) WriteTx(tx *sql.Tx) error {
	if c == nil {
		return nil
	}
	var err error
	c.Wrote, err = c.s.countTx(tx, c.bin, c.capacity, c.count, c.actor, c.at, c.at != nil)
	return err
}

// HeldNow is Held for a reader of a bin that may have none: nil for no count.
func (c *CarriedCount) HeldNow() *int {
	if c == nil {
		return nil
	}
	return &c.Held
}
