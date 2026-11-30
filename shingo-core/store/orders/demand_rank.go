package orders

import (
	"fmt"
	"time"

	"shingocore/store/internal/helpers"
)

// DemandRank is the plant's ranking of one demand: priority first, strictly (a
// high-priority demand starves a low one by design), then oldest. created_at is
// stamped once by the INSERT and no writer restamps it, so a demand that keeps
// losing ages toward the front of its class.
//
// The ranking lives in this file alone, so that a change to it lands in one
// place: the scan's ORDER BY (DemandRankOrderBySQL), Precedes, and Outranks,
// which the takes ask (the bin steal, the slot take, the dig walk's and the drop
// chooser's offer of a stranger's pending slot).
// PIN: TestNoThirdSpellingOfTheDemandRanking
type DemandRank struct {
	Priority  int
	CreatedAt time.Time
	// ID breaks an exact (priority, created_at) tie so the ranking is total:
	// Precedes reads it and Outranks does not.
	ID int64
}

// Outranks reports whether a ranks strictly ahead of b on the demand itself.
//
// A TIE RETURNS FALSE BOTH WAYS, and that is what the steal gate wants: it
// treats "does not outrank" as a refusal, so two demands the plant cannot
// separate leave the bin with the incumbent rather than taking it from each
// other. Adding the id tiebreak here would make an arbitrary row id decide who
// gets dug out from under whom.
func (a DemandRank) Outranks(b DemandRank) bool {
	if a.Priority != b.Priority {
		return a.Priority > b.Priority
	}
	return a.CreatedAt.Before(b.CreatedAt)
}

// Precedes is the TOTAL order: Outranks, then the older row id.
//
// The line needs one and the contest does not. An ORDER BY that stops at
// (priority, created_at) leaves tied rows in whatever order Postgres returns
// them, so the scan can hand back a different sequence per call for the same
// board — and the pairwise twin check has no answer for a pair neither side
// outranks. Ids ascend with creation, so the tiebreak agrees with the ageing
// guarantee rather than cutting across it.
func (a DemandRank) Precedes(b DemandRank) bool {
	if a.Priority != b.Priority || !a.CreatedAt.Equal(b.CreatedAt) {
		return a.Outranks(b)
	}
	return a.ID < b.ID
}

// DemandRankOrderBySQL is Precedes' SQL twin: the same total order, over the
// orders columns unqualified. PIN: TestDemandRankOrderBySQL_IsTotal
func DemandRankOrderBySQL() string {
	return "priority DESC, created_at ASC, id ASC"
}

// LoadDemandRank resolves the demand an order presents at a rank comparison. A
// compound leg presents its parent's, one level up (as laneOwnerFor resolves
// the family): a leg carries no priority (0) and its created_at is the moment
// the plan was written, so ranked on its own row it would lose every contest
// and any demand with a priority would veto every excavation. It is resolved
// at the read rather than copied onto the leg, where it would go stale when the
// parent's priority changes (UpdatePriority).
// PIN: TestDemandRank_ALegPresentsItsParentsDemand
//
// It takes a QueryRower so it runs inside the take's transaction: a rank read
// outside it can be stale by the time of the take.
func LoadDemandRank(db helpers.QueryRower, orderID int64) (DemandRank, error) {
	var r DemandRank
	// The ID travels with the demand it belongs to — the PARENT's for a leg, like
	// the other two columns — so Precedes breaks a tie between the two demands
	// rather than between two pieces of paperwork.
	err := db.QueryRow(`
		SELECT `+helpers.DemandRankColumnsSQL("o", "p")+`
		  FROM orders o
		  LEFT JOIN orders p ON p.id = o.parent_order_id
		 WHERE o.id = $1`, orderID).Scan(&r.Priority, &r.CreatedAt, &r.ID)
	if err != nil {
		return DemandRank{}, fmt.Errorf("load demand rank for order %d: %w", orderID, err)
	}
	return r, nil
}

// LoadDemandRankLocked is LoadDemandRank holding the order's row (FOR UPDATE OF
// o), for a writer about to change that order's holds: a dig's steal reads the
// holder's rank and then deletes its reservation. The hand takes the same order
// row first (its ask CAS, TakeAskTx), so a steal and a hand on one holder
// serialise on it: the holder's order row, then its reservation.
func LoadDemandRankLocked(db helpers.QueryRower, orderID int64) (DemandRank, error) {
	var r DemandRank
	err := db.QueryRow(`
		SELECT `+helpers.DemandRankColumnsSQL("o", "p")+`
		  FROM orders o
		  LEFT JOIN orders p ON p.id = o.parent_order_id
		 WHERE o.id = $1
		 FOR UPDATE OF o`, orderID).Scan(&r.Priority, &r.CreatedAt, &r.ID)
	if err != nil {
		return DemandRank{}, fmt.Errorf("load demand rank for order %d: %w", orderID, err)
	}
	return r, nil
}
