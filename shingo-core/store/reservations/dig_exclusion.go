package reservations

import (
	"fmt"

	"shingocore/domain"
)

// The dig-lock question, "does the dig holding this lane exclude the order
// asking?", has one Go answer (domain.DigAsker.ExcludedBy) and one SQL spelling,
// DigExclusionSQL, rendered rather than written so no query spells it apart.
// PIN: TestDigExclusionHasExactlyOneSQLSpelling
// PIN: TestDigExclusion_GoAndSQLAgree
// Who asks it, and why the bin claim asks it again, is docs/lanes.md, "Who asks
// the dig-lock question".

// DigAsker is the order a dig-lock question is asked on behalf of. It lives in
// shingocore/domain because the pure planner carries it and must not import this
// package (the planner-purity depguard rule); this alias keeps reservations.DigAsker,
// Anyone and AskerFor for every caller, beside the SQL renderer.
type DigAsker = domain.DigAsker

// StagedOutside is the set of orders whose robots are parked at one of a node
// group's wait points (gate-staged), outside every corridor of the group: the
// wait points are a staging area in front of all its lanes, whatever lane their
// names carry (PIN: TestDigMarkExemption_AMarkStagesForTheWholeGroup). A dig is
// admitted past a non-dig row whose owner is in the set (admitMouth,
// DigAdmissible); the row stays, still "coming" to the release pass. Only an
// excavation asks (dispatch's digLaneTake); an order's own hold is the shared
// outbound row, which asks nothing of the set and shares a holder's at the mark.
// PIN: TestDigMarkExemption_StagedDwellerDoesNotRefuseAForeignDig
// PIN: TestDigMarkExemption_AnInLaneMoveSharesAMarkHoldersRow
// Not a DigAsker field: DigAsker.Owns also answers "does this dig keep me out"
// (ExcludedBy), so widening it would let the dweller into a running dig. A nil
// set exempts nobody.
type StagedOutside map[int64]bool

// Has reports whether orderID is parked at the mark rather than in the
// corridor. Order id 0 is never a member: it is what a failed read leaves, and a
// row whose owner could not be read refuses a dig.
func (s StagedOutside) Has(orderID int64) bool {
	return orderID != 0 && s[orderID]
}

// StagedOutsideByLane carries the exemption for an acquire that spans several
// lanes, keyed by the lane each set was resolved for: AcquireLanesFor takes a
// plan's lanes in one transaction and they may belong to different groups, so a
// flat set would exempt an order staged in one group on another group's lane.
// admitMouth and DigAdmissible take the flat set, asked of one lane whose group
// the caller resolved. A nil map exempts nobody.
type StagedOutsideByLane map[int64]StagedOutside

// On returns the set for one lane, or nil when the map has nothing for it.
func (m StagedOutsideByLane) On(laneID int64) StagedOutside { return m[laneID] }

// Anyone is the asker for a question with no particular order behind it. See
// domain.Anyone.
var Anyone = domain.Anyone

// AskerFor builds the asker for an order and the order that owns lane locks on
// its behalf. See domain.AskerFor.
func AskerFor(orderID, laneOwner int64) DigAsker { return domain.AskerFor(orderID, laneOwner) }

// DigExclusionSQL renders DigAsker.ExcludedBy as a SQL predicate over ownerCol,
// the qualified owner column of the dig reservation row (e.g.
// "dig_hold.order_id"); askerParam and laneOwnerParam are the 1-based parameter
// numbers that carry DigAsker.Args(). It transcribes ExcludedBy's two
// comparisons, so there is no second place they are spelled.
func DigExclusionSQL(ownerCol string, askerParam, laneOwnerParam int) string {
	return fmt.Sprintf("%s <> $%d AND %s <> $%d",
		ownerCol, askerParam, ownerCol, laneOwnerParam)
}
