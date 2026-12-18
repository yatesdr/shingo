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

// BinTypeForPayload resolves one payload code to its dunnage code from the
// cached catalog, or "" when the catalog has no rule for it.
//
// "" IS "UNKNOWN", NOT "NONE", and every caller has to read it that way. The
// catalog arrives with each node-list sync, so an Edge that has not heard from
// Core yet answers "" for everything — and a consumer that treats that as a
// fact rather than an absence is inventing plant configuration.
func (e *Engine) BinTypeForPayload(payloadCode string) string {
	if payloadCode == "" {
		return ""
	}
	for _, row := range e.PayloadBinTypes() {
		if row.PayloadCode == payloadCode {
			return row.BinTypeCode
		}
	}
	return ""
}

// partPermitsCarrier is Core's carrier rule for a part, asked over the catalog
// Core sends with the node list: may a carrier of this type hold the part. It
// asks it the way Core's pickup does (domain.BinTypeRule.Permits):
//
//   - a part with carriers listed may ride only those, and a part may list
//     several (payload_bin_types is many to many);
//   - a part with none listed may ride anything. That is Core's reading: the
//     table is sparsely filled, and an unlisted part is refused nowhere.
//
// No catalog (none heard since start, or Core's own read failed) and a carrier
// the read did not name both answer true, and Core still judges the pickup. An
// empty kept that Core will not lift waits where a person sees it; an empty
// sent back that Core would have taken is a robot trip the Edge invented.
func partPermitsCarrier(catalog []protocol.PayloadBinTypeInfo, part, carrier string) bool {
	if carrier == "" {
		return true
	}
	listed := false
	for _, row := range catalog {
		if row.PayloadCode != part {
			continue
		}
		if row.BinTypeCode == carrier {
			return true
		}
		listed = true
	}
	return !listed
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
	listed, enteringListed := false, false
	for _, row := range catalog {
		enteringListed = enteringListed || row.PayloadCode == entering
		if row.PayloadCode != leaving {
			continue
		}
		listed = true
		if !partPermitsCarrier(catalog, entering, row.BinTypeCode) {
			return false
		}
	}
	return listed || !enteringListed
}
