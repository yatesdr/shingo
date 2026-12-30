package engine

import (
	"slices"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// A keep-staged claim keeps one spare on its spot. Its swaps name the spot on
// their fetch (refillPickup), and Core lifts the spare when a right one stands
// there. What the spot needs is Core's to decide, on its own rows, each time the
// Edge asks (keepSpot, protocol.AskSpareKeep); nothing about the spot is stored
// here, and what stands there is read only to skip an ask that would do nothing.
// PIN: TestKeepStagedRequest_SendsTheWholeSwapAndNamesTheSpot, TestKeepSpot_ARightSpareAsksNothing

// spotNode is the claim's keep-staged node (its spot), blank when it keeps no
// spare. Nil-safe, for the callers that hold an optional claim.
func spotNode(c *processes.NodeClaim) string {
	if c == nil {
		return ""
	}
	return c.KeepStagedNode
}

// carriesEmpty reports whether the claim's carrier travels empty: a produce
// line is fed empties to fill, a consume line fulls of its part. It is the one
// thing about the role the spot asks, so what the spare carries is taken from
// the claim in one place: an unstamped empty, or the claim's part.
func carriesEmpty(c *processes.NodeClaim) bool {
	return c.Role == protocol.ClaimRoleProduce
}

// spareCarries is what the right spare on a claim's spot carries: blank for an
// empty, the claim's part for a full.
func spareCarries(c *processes.NodeClaim) string {
	if carriesEmpty(c) {
		return ""
	}
	return c.PayloadCode
}

// spareIsRight reports whether the bins copy's row for the claim's spot shows
// its spare: a bin that carries what the spare carries (spareCarries), or a
// partial of the claim's own part at a produce line, on a carrier the part may
// ride by the catalog Core sent (partPermitsCarrier). It is what Core's own
// answer would be if the copy is current: it saves an ask, and chooses no bin.
// PIN: TestSpareIsRight, TestProducePartialsPin_KeeperReadsAPartialOnTheSpot
func spareIsRight(c *processes.NodeClaim, row protocol.NodeBinsRow, catalog []protocol.PayloadBinTypeInfo) bool {
	if !row.Occupied || row.Bare {
		return false
	}
	carries := row.PayloadCode == spareCarries(c)
	if carriesEmpty(c) && row.PayloadCode != "" {
		carries = row.PayloadCode == c.PayloadCode && row.Partial
	}
	return carries && partPermitsCarrier(catalog, c.PayloadCode, row.BinTypeCode)
}

// isSpotRefill reports whether a line's order is a keep-staged refill: a plain
// order bound for the claim's spot whose source is not the line. It does not
// work the cell, so it neither refuses the line's REQUEST nor silences the
// level keeper; everything else bound anywhere near the line still does.
func isSpotRefill(o *domain.Order, c *processes.NodeClaim) bool {
	spot := spotNode(c)
	return spot != "" && o.DeliveryNode == spot && o.SourceNode != c.CoreNodeName &&
		(isRetrieve(o.OrderType) || o.OrderType == protocol.OrderTypeMove)
}

// isRetrieve is either spelling of a retrieve. Edge writes an empty-in (a
// produce refill) as retrieve with retrieve_empty set; Core promotes it to
// retrieve_empty, and its projection overwrites the row's order_type.
func isRetrieve(t protocol.OrderType) bool {
	return t == protocol.OrderTypeRetrieve || t == protocol.OrderTypeRetrieveEmpty
}

// worksTheCell is orderWorksTheCell for the line a claim governs, excusing an
// order for one of its other positions: a bin coming to one
// (comingToAnotherPosition), or taken home off its keep-staged spot
// (isSpotReturn). The line's level sweep (sweepNodeLevel) and its card's button
// (domain.Order.Elsewhere) excuse the same rows, neither of which brings the
// line the bin its REQUEST looks for (binComing).
// PIN: TestWorksTheCell_ATakeHomeOffTheSpotDoesNot
func worksTheCell(o *domain.Order, c *processes.NodeClaim) bool {
	return orderWorksTheCell(o) && isForTheLine(o, c)
}

// isForTheLine is worksTheCell for an order whatever its state, a refused one too.
func isForTheLine(o *domain.Order, c *processes.NodeClaim) bool {
	return !comingToAnotherPosition(o, c) && !isSpotReturn(o, c)
}

// comingToAnotherPosition reports whether o is a carrier coming to one of the
// claim's positions other than its line: a plain order (a retrieve or a move)
// bound for its keep-staged spot (isSpotRefill) or, on an index line, for a
// position behind the front (Robot 3's trip), that does not lift from the line.
// It brings the line no bin, so it neither refuses the line's REQUEST nor
// silences its level sweep.
// PIN: TestWorksTheCell_ABinToAPositionBehindTheFrontDoesNot
func comingToAnotherPosition(o *domain.Order, c *processes.NodeClaim) bool {
	if isSpotRefill(o, c) {
		return true
	}
	return c != nil && o.SourceNode != c.CoreNodeName && o.DeliveryNode != "" &&
		(isRetrieve(o.OrderType) || o.OrderType == protocol.OrderTypeMove) &&
		slices.Contains(c.DependentPositions(), o.DeliveryNode)
}

// isSpotReturn reports whether a line's order takes a bin off the claim's spot
// to anywhere but the line: the take-home of one that is not the spare.
func isSpotReturn(o *domain.Order, c *processes.NodeClaim) bool {
	spot := spotNode(c)
	return spot != "" && o.OrderType == protocol.OrderTypeMove && o.SourceNode == spot &&
		o.DeliveryNode != c.CoreNodeName
}
