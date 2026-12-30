package stationlog

import (
	"database/sql"
	"encoding/json"
	"slices"

	"shingo/protocol"
)

// persons.go: a person's count a station's log carries. A count typed with the
// Material page's RELEASE is a row of the log before Core hears of it any other
// way; on a page the apply stores, it is declared for its cart at its row
// (declarePersons), as a count door at Core declares a count that names its row,
// whatever becomes of the move it rode on. Any other count typed at the Edge is
// an ask, and its row is written from Core's answer (coresWord).

// KindCount is the Edge's count row (shingo-edge stationlog.KindCount): a
// count a person or Core gave a seat's cart.
const KindCount = "count"

// KindRelease is the Edge's RELEASE row (shingo-edge stationlog.KindRelease):
// a RELEASE's count of the departing cart, naming the cart the press read.
const KindRelease = "release"

// coresWord are the reasons an Edge's count row names for a number Core made,
// which Core declared before the Edge wrote it (processes.SetCountFromCore): the
// count door's reply ("core_count") and Core's adjustment ("core"), and a fenced
// count an Edge wrote before the count fence went ("fenced"). Declared again at the Edge's later
// row, the strokes between the two rows would be taken back.
var coresWord = []string{"core", "core_count", "fenced"}

// PersonsCount is a person's count a page stored (personsCount): its row
// (Station, Era, ID), the cart it names, the count, who gave it (By), and
// the cart's payload and count as the page's apply holds them before it.
type PersonsCount struct {
	Station string
	Era, ID int64
	Cart    int64
	Count   int
	By      string
	Payload string
	Before  int
}

// PersonsCountDeclarer declares a person's count at its row in the page's
// transaction, its cart locked, where the station counts from its log at that
// row, and answers the cart's count after and whether it declared. It writes
// the ledger's row, which this package cannot (store/audit imports it).
type PersonsCountDeclarer func(tx *sql.Tx, c PersonsCount) (count int, declared bool, err error)

// personsBody is the part of a count row's body personsCount reads.
type personsBody struct {
	Cart   int64  `json:"cart"`
	Count  *int   `json:"count"`
	Reason string `json:"reason"`
	By     string `json:"by"`
}

// personsCount reads r as a person's count: a count row naming a cart, a
// count of 0 or more, and a person (By not a lifecycle actor), for a number
// the Edge did not take from Core (coresWord). The Edge's one writer of such
// a row is the Material page's RELEASE (engine personsMaterialCount, reason
// "material_page"); its seat's own count there names no one. err: a count row
// whose body does not read.
// PIN: TestPersonsCount_IsACountRowByAPersonNamingACartAndACount
func personsCount(station string, era int64, r Row) (c PersonsCount, ok bool, err error) {
	if r.Kind != KindCount {
		return PersonsCount{}, false, nil
	}
	var b personsBody
	if err := json.Unmarshal(r.Body, &b); err != nil || b.Cart <= 0 || b.Count == nil || *b.Count < 0 ||
		protocol.IsLifecycleActor(b.By) || slices.Contains(coresWord, b.Reason) {
		return PersonsCount{}, false, err
	}
	return PersonsCount{Station: station, Era: era, ID: r.ID, Cart: b.Cart, Count: *b.Count, By: b.By}, true, nil
}

// declarePersons declares, in log order, each person's count among a counted
// page's stored rows (personsCount) through declare, after the page's draws
// are counted (countDraws), as a count door's arriving after them would: its
// carts locked in id order, a cart that holds a count declared at the row
// already (a claim that named it) skipped. It returns each change it made to
// a cart's count. Two statements where a row is a person's count, and
// declare's; none for a nil declare.
// PIN: TestPersonsCount_ARowOfTheLogIsDeclaredAtItsRowOnce
// PIN: TestPersonsCount_AClaimAndThePageDeclareTheCountOnce
func declarePersons(tx *sql.Tx, station string, era int64, rows []Row, declare PersonsCountDeclarer,
	s *rowSteps) ([]Counted, error) {
	if declare == nil {
		return nil, nil
	}
	var counts []PersonsCount
	var carts []int64
	for _, r := range rows {
		c, ok, err := personsCount(station, era, r)
		if err != nil {
			s.unread(era, r, err)
		}
		if ok {
			counts, carts = append(counts, c), append(carts, c.Cart)
		}
	}
	if len(counts) == 0 {
		return nil, nil
	}
	slices.Sort(carts)
	carts = slices.Compact(carts)
	held, err := lockCarts(tx, carts)
	if err != nil {
		return nil, err
	}
	decls, err := declarationsOf(tx, carts)
	if err != nil {
		return nil, err
	}
	var out []Counted
	for _, c := range counts {
		h, ok := held[c.Cart]
		if !ok || declaredAt(decls[c.Cart], station, c.Era, c.ID) {
			continue
		}
		c.Payload, c.Before = h.Payload, int(h.Count)
		var (
			n        int
			declared bool
		)
		done, err := s.run(verdictKey{era, c.ID}, KindCount, atCount, func() (err error) {
			n, declared, err = declare(tx, c)
			return err
		})
		if err != nil {
			return nil, err
		}
		if !done || !declared {
			continue
		}
		h.Count = int64(n)
		held[c.Cart] = h
		out = append(out, Counted{Cart: c.Cart, Payload: c.Payload, Parts: int64(n - c.Before), Count: h.Count,
			Era: c.Era, ID: c.ID})
	}
	return out, nil
}

// declaredAt reports whether any of a cart's declarations stands at row (era,
// id) of station's log.
func declaredAt(ds []Declaration, station string, era, id int64) bool {
	return slices.ContainsFunc(ds, func(d Declaration) bool {
		return d.Station == station && d.Era == era && d.Anchor == id
	})
}

// DeclaredAtRow reports whether cart holds a count declared at row (era, id)
// of station's log: a person's count the page apply declared there
// (declarePersons), or a door's that named the row. One statement.
// PIN: TestPersonsCount_AClaimAndThePageDeclareTheCountOnce
func DeclaredAtRow(q querier, cart int64, station string, era, id int64) (bool, error) {
	decls, err := declarationsOf(q, []int64{cart})
	if err != nil {
		return false, err
	}
	return declaredAt(decls[cart], station, era, id), nil
}
