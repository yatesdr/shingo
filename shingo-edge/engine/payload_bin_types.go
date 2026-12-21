package engine

import "shingo/protocol"

// SetPayloadBinTypes caches the payload→dunnage mapping delivered by Core on
// each NodeListResponse, from ApplyNodeList beside SetCoreNodes. In memory
// only: Core re-delivers it on every node-list sync.
func (e *Engine) SetPayloadBinTypes(entries []protocol.PayloadBinTypeInfo) {
	e.payloadBinTypesMu.Lock()
	e.payloadBinTypes = entries
	e.payloadBinTypesHeld = true
	e.payloadBinTypesMu.Unlock()
	// The carriers a tile offers are read from this catalog, and nothing else
	// says it moved.
	e.nudgeBoards()
}

// addPayloadBinTypes merges rows into the held mapping, each row once: a new
// part's carrier rows (applyPartCreate), which the next node list carries too.
// COPY-ON-WRITE, so a reader holding the old slice (PayloadBinTypes hands it
// out unlocked) never sees it change. It leaves payloadBinTypesHeld as it was:
// whether Core's catalog has arrived is the node list's to say, not one part's.
func (e *Engine) addPayloadBinTypes(rows []protocol.PayloadBinTypeInfo) {
	e.payloadBinTypesMu.Lock()
	defer e.payloadBinTypesMu.Unlock()
	held := make(map[protocol.PayloadBinTypeInfo]bool, len(e.payloadBinTypes))
	for _, r := range e.payloadBinTypes {
		held[r] = true
	}
	var next []protocol.PayloadBinTypeInfo
	for _, r := range rows {
		if held[r] {
			continue
		}
		if next == nil {
			next = append(make([]protocol.PayloadBinTypeInfo, 0, len(e.payloadBinTypes)+len(rows)), e.payloadBinTypes...)
		}
		held[r] = true
		next = append(next, r)
	}
	if next != nil {
		e.payloadBinTypes = next
	}
}

// setBinTypeFamilies holds Core's carrier family per bin type (NodeListResponse.Family),
// replaced whole with the catalog, which nudges the boards. In memory for the same
// reason; none from an older Core leaves the CLEAR panels unfiltered.
func (e *Engine) setBinTypeFamilies(families map[string]string) {
	e.payloadBinTypesMu.Lock()
	e.binTypeFamilies = families
	e.payloadBinTypesMu.Unlock()
}

// BinTypeFamilies is the carrier family per bin type a board's CLEAR panels compare, read
// only: the map is replaced, never written.
func (e *Engine) BinTypeFamilies() map[string]string {
	e.payloadBinTypesMu.RLock()
	defer e.payloadBinTypesMu.RUnlock()
	return e.binTypeFamilies
}

// payloadBinTypesKnown reports whether Core's catalog has arrived (with the
// node list), an empty one included.
func (e *Engine) payloadBinTypesKnown() bool {
	e.payloadBinTypesMu.RLock()
	defer e.payloadBinTypesMu.RUnlock()
	return e.payloadBinTypesHeld
}

// PayloadBinTypes returns the cached payload→dunnage mapping. Used by the
// operator-station view handler to include the catalog in the JSON response
// so the dunnage picker can derive its button list from the node's allowed
// payloads without a round-trip.
func (e *Engine) PayloadBinTypes() []protocol.PayloadBinTypeInfo {
	e.payloadBinTypesMu.RLock()
	defer e.payloadBinTypesMu.RUnlock()
	return e.payloadBinTypes
}

// partCarriers is the carriers the held catalog lists for part (carriersOf:
// the carrier rule's list) and whether Core's catalog has arrived, read
// together. A station view asks the rule over it; with no catalog it says
// nothing of the part's bins, which "rides anything" would.
func (e *Engine) partCarriers(part string) ([]string, bool) {
	e.payloadBinTypesMu.RLock()
	catalog, held := e.payloadBinTypes, e.payloadBinTypesHeld
	e.payloadBinTypesMu.RUnlock()
	return carriersOf(catalog, part), held
}

// partPermitsCarrier is Core's carrier rule for a part (protocol.MayRide, which
// Core's pickup asks through domain.BinTypeRule.Permits), asked over the part's
// carriers in the catalog Core sends with the node list: a part with carriers
// listed rides only those, and may list several; a part with none listed rides
// anything, as the table is sparsely filled.
//
// No catalog (none heard since start, or Core's own read failed) and a carrier
// the read did not name both answer true, and Core still judges the pickup. An
// empty kept that Core will not lift waits where a person sees it; an empty
// sent back that Core would have taken is a robot trip the Edge invented.
// PIN: TestCarrierVectors_TheEdgesRuleAgrees, TestPartPermitsCarrier
func partPermitsCarrier(catalog []protocol.PayloadBinTypeInfo, part, carrier string) bool {
	if carrier == "" {
		return true
	}
	return protocol.MayRide(carriersOf(catalog, part), carrier)
}

// carriersOf is the carriers the catalog lists for part, in its order: the
// rule's list, nil when it lists none. The catalog cannot list a part as
// carryable by nothing: such a part has no row, so it reads as one with none.
func carriersOf(catalog []protocol.PayloadBinTypeInfo, part string) []string {
	var out []string
	for _, row := range catalog {
		if row.PayloadCode == part {
			out = append(out, row.BinTypeCode)
		}
	}
	return out
}

// ridesStanding is partPermitsCarrier asked of a bin a changeover leaves
// standing for the entering part: may entering ride it. standing is the bin
// type Core's record names there. Blank when it names none: the bin is then one
// Core could have brought for the leaving part, so every carrier leaving may
// ride must be one entering may ride, and a leaving part with no carrier rows
// (it could stand on anything) is ridden only by a part with none.
// PIN: TestChangeoverRules_9_AShiftAsksWhetherTheEnteringPartRidesTheBinStanding
func ridesStanding(catalog []protocol.PayloadBinTypeInfo, leaving, entering, standing string) bool {
	if standing != "" {
		return partPermitsCarrier(catalog, entering, standing)
	}
	leavingRides := carriersOf(catalog, leaving)
	if leavingRides == nil {
		return carriersOf(catalog, entering) == nil
	}
	for _, carrier := range leavingRides {
		if !partPermitsCarrier(catalog, entering, carrier) {
			return false
		}
	}
	return true
}
