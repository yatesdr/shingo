package helpers

import "shingocore/store/reservations"

// The sourcing predicate, spelled once: "may this bin be sourced?" is attested,
// holding stock, not on quality hold, nobody else's, at a node automation may
// drive to, in a carrier its part may travel in; each caller adds the part and
// its own scope. Status is an allow-list (the column has no CHECK, so a
// reject-list admits off-spec values). The bin-type rule binds every reader. A
// disabled node is dead to automation. The dig readers compose every arm but
// the reservation, since a reservation on a buried bin is the reason to dig it.
// The text lives here, where every store aggregate may reach, and store/bins
// re-exports it for callers outside store/. Every fragment assumes bins aliased
// `b` and nodes `n`, as BinJoinQuery establishes. PIN: TestGolden_EligibilitySQL

// SourceableStatusSQL is the allow-list half of the status rule. Its Go twin is
// domain.BinStatus.Sourceable. PIN: TestSourceableStatus_GoSQLAgree
const SourceableStatusSQL = `b.status IN ('available','staged')`

// NodeEnabledSQL — a disabled node is dead to automation. Nothing automated
// sources from one, digs one, or counts stock on one; only the by-hand door
// (an engineer moving a bin deliberately) may touch a bin standing there.
// Split out because one reader needs it without the synthetic half: the
// changeover preflight's presence count deliberately sees bins riding a robot.
const NodeEnabledSQL = `n.enabled = true`

// BinPresentSQL — the bin exists as stock at all: free, reserved, claimed,
// locked or staged, wherever it stands, a robot included. Only bins out of
// service and bins on disabled nodes are left out. A payload with none is
// ABSENT, the one "dry" with nothing to wait for. Two readers must agree on it,
// so it is spelled once: the changeover preflight's Absent and the sourcing
// verdict's (the feed the Edge's dry-source guard reads).
const BinPresentSQL = SourceableStatusSQL + ` AND ` + NodeEnabledSQL

// BinAtLiveNodeSQL — the node is one automation may drive to. A synthetic node
// is a robot deck or _TRANSIT, not a place.
const BinAtLiveNodeSQL = NodeEnabledSQL + ` AND COALESCE(n.is_synthetic, false) = false`

// BinUnheldSQL — nobody else has this bin: no hard claim, no operator lock, no
// pending reservation. It is split in two halves, and the predicate's other arms
// are named apart, so a reader that wants all but one arm composes the ones it
// wants rather than re-spelling the rule: the dig readers (FindBuriedBin,
// FindOldestBuriedBin) leave the reservation, PoolBreakdownByPayload reads
// membership without the holds, and EmptyCarrierWhere has no stock to attest.
const BinUnheldSQL = BinUnclaimedSQL + ` AND ` + BinNotReservedSQL

// BinUnclaimedSQL — no hard claim and no operator lock. The half a DIG takes.
const BinUnclaimedSQL = `b.claimed_by IS NULL AND b.locked = false`

// BinNotReservedSQL — nobody holds a pending reservation on this bin. The half
// a dig deliberately LEAVES, because a reservation on a buried bin is the
// reason to dig it rather than a reason to leave it where it is.
const BinNotReservedSQL = `NOT ` + reservations.BinSpokenForSQL

// BinCarriesSourceableStockSQL — the carrier holds attested stock in a state
// that may leave ('staged' is excluded on top of the allow-list: an operator is
// working at it). A carrier counted to nothing holds no stock whatever its part
// says: consume ticks draw it to 0 and leave the part on it, and it can land in
// a market still marked. A carrier on quality hold is no stock either: it waits
// for its containment move. Every sourcing reader and the dig readers compose
// this fragment; the Go twins ask Bin.Stocked and Bin.QualityHold.
// PIN: TestGolden_EligibilitySQL
// PIN: TestRule6_OneAvailabilityTable
var BinCarriesSourceableStockSQL = `b.manifest_confirmed = true AND ` + StockSQL("b") + ` AND ` +
	BinNotOnQualityHoldSQL + ` AND ` + SourceableStatusSQL + ` AND b.status <> 'staged'`

// StockSQL is domain.Bin.Stocked for the bins row aliased alias: the carrier
// holds stock, its count above 0. It is the one SQL spelling of "counted to
// nothing": `NOT StockSQL(b)` is a carrier at 0 or overpacked below it.
// PIN: TestRule7_CountedToNothingHasOneSpelling
func StockSQL(alias string) string { return alias + `.uop_remaining > 0` }

// BinNotOnQualityHoldSQL — the bin carries no quality hold (bins.quality_hold,
// v118: an operator's "Send to Quality Hold"). The stock half composes it, and
// so do the readers of empties, partials and bare carts, which ask no stock.
const BinNotOnQualityHoldSQL = `NOT COALESCE(b.quality_hold, false)`

// PayloadBinTypeRuleArm renders the payload_bin_types rule for the payload named
// by payloadExpr: a placeholder ("$1") or a column ("b.payload_code"), so a
// grouped reader can correlate instead of parameterising. The rule is hard where
// it is declared: where the table has rows for a payload, only those types may
// carry it. A payload with no rows constrains nothing, because the table is
// sparse and a missing row is a gap in the data, not a licence; requiring a row
// would starve every payload nobody has described.
func PayloadBinTypeRuleArm(payloadExpr string) string {
	return `
	  AND (
	    b.bin_type_id IN (
	      SELECT pbt.bin_type_id FROM payload_bin_types pbt
	      JOIN payloads p ON p.id = pbt.payload_id WHERE p.code = ` + payloadExpr + `
	    )
	    OR NOT EXISTS (
	      SELECT 1 FROM payload_bin_types pbt
	      JOIN payloads p ON p.id = pbt.payload_id WHERE p.code = ` + payloadExpr + `
	    )
	  )`
}

// The finding: PayloadBinTypeRuleArm admits a bin, and the two below name the
// bins it refuses. The produce door accepts a finalize onto such a carrier and
// records a finding, because the parts are physically in the bin and a refusal
// would leave the count wrong where nobody sees it; the operator's Load Payload,
// typed before anything physical happens, refuses. Sourcing refuses the bin
// either way. PIN: TestProduceTickRebind_FlagsAnUndeclaredCarrier

// UndeclaredCarrierRuleSQL is the strict complement of PayloadBinTypeRuleArm:
// true for a bin whose payload has declared carriers and whose own type is not
// among them. It is the negation written out, so the EXISTS half (a payload with
// no rows flags nothing) stays visible. binTypeExpr names the carrier, a column
// (`b.bin_type_id`) or a placeholder, so a recompute writing a new type judges
// the new value rather than the row's old one.
func UndeclaredCarrierRuleSQL(payloadExpr, binTypeExpr string) string {
	return `(
	    EXISTS (
	      SELECT 1 FROM payload_bin_types pbt
	      JOIN payloads p ON p.id = pbt.payload_id WHERE p.code = ` + payloadExpr + `
	    )
	    AND ` + binTypeExpr + ` NOT IN (
	      SELECT pbt.bin_type_id FROM payload_bin_types pbt
	      JOIN payloads p ON p.id = pbt.payload_id WHERE p.code = ` + payloadExpr + `
	    )
	  )`
}

// BinInUndeclaredCarrierSQL reads the stamp, not the rule. Every surface that
// counts or lists findings composes it, so count history, the /material-flags
// list and the sourcing reason agree on how many there are. The stamp is what
// the write door decided; a surface re-deriving the rule would call a bin fine
// the instant a rule changed. The recompute runs in the rule change's own
// transaction (payloads.SetBinTypes), so the stamp is not stale.
const BinInUndeclaredCarrierSQL = `b.undeclared_carrier_at IS NOT NULL`

// BinSourceableSQL is the whole question, for the payload named by payloadExpr.
// Every sourcing reader composes this and adds only its own scope: a lane, a
// node to avoid, a payload list. The finding's stamp is not in it and should
// not be: the bin-type arm already refuses a flagged bin, and a second spelling
// of one rule disagrees with the first the day the stamp lags a rule change.
func BinSourceableSQL(payloadExpr string) string {
	return binSourceable(payloadExpr, BinUnheldSQL)
}

// BinSourceableSQLFor is BinSourceableSQL asked for one order (ownerExpr): that
// order's own pending reservation does not make a bin unavailable to it. The
// group resolver's lane scan (FindSourceBinInLane) asks it, as a slot child's
// scan passes the asker's own soft hold through (binresolver's
// reservedByStranger): a complex demand whose dig soft-reserved the bin it
// uncovered re-resolves its group pickup next pass and must find that bin.
func BinSourceableSQLFor(payloadExpr, ownerExpr string) string {
	return binSourceable(payloadExpr,
		BinUnclaimedSQL+` AND NOT `+reservations.BinSpokenForByStrangerSQL(ownerExpr))
}

// binSourceable composes the predicate around its held arm, the one part that
// differs between the blind and the owner-aware asking.
//
// THE STAGE-2 HOLD: a cart loaded onto a hold-enabled stage-2 window waits
// for the operator's push (or its dwell) before it is anybody's source - the
// hold's deadline is on the bin, NULL is not held, and the time IS the
// release. One arm here covers every full-sourcing read; the empty finders
// carry the same arm in their own fragment.
func binSourceable(payloadExpr, heldArm string) string {
	return BinCarriesSourceableStockSQL + ` AND ` + BinAtLiveNodeSQL +
		` AND (b.hold_push_at IS NULL OR b.hold_push_at <= NOW())` +
		` AND ` + heldArm + PayloadBinTypeRuleArm(payloadExpr)
}
