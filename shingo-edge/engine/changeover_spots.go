package engine

import (
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// changeover_spots.go — rule 6 of the changeover rules (docs/changeover-rules.md):
// spots belong to the line. At a position both styles use, where the old bin
// is traded for the new one, two questions are answered here and nowhere else
// in a changeover:
//
//   - where the new bin waits for the line (newBinWaitsAt): the entering
//     style's inbound staging; with none, the leaving style's; with none, the
//     node the new bin is fetched from, when that is one spot;
//   - where a one-robot trade parks the old bin (oldBinParksAt): the leaving
//     style's outbound staging; with none, the entering style's.
//
// A borrowed spot (the other style's) is never a line position of either style
// and never a keep-staged spot, where a spare may stand. Whether a borrowed
// spot is free is not asked: the Edge has no read of it before START, and a
// set-down on staging reserves its slot (stagingDropoff), so an occupied spot
// holds the order at Core as any staging does.
//
// The tool change (rule 11, changeover_tooling.go toolChangeStaging) reads the
// same stagings by its own rule and is not built on these.

// changeoverPlaces is what rule 6 reads beyond the two claims at a position:
// every line position and every keep-staged spot of both styles, and Core's
// node list, which says whether a source is one spot. The zero value excludes
// no borrowed spot and takes every source as one spot, as an empty node list
// refuses nothing at save (domain.CoreNodeKinds).
type changeoverPlaces struct {
	line  map[string]bool
	kept  map[string]bool
	kinds domain.CoreNodeKinds
}

// placesFor is the two styles' places, from their claims.
func placesFor(fromClaims, toClaims []processes.NodeClaim, kinds domain.CoreNodeKinds) changeoverPlaces {
	p := changeoverPlaces{line: map[string]bool{}, kept: map[string]bool{}, kinds: kinds}
	for _, claims := range [][]processes.NodeClaim{fromClaims, toClaims} {
		for i := range claims {
			for _, pos := range claims[i].Positions() {
				p.line[pos] = true
			}
			if s := claims[i].KeepStagedNode; s != "" {
				p.kept[s] = true
			}
		}
	}
	return p
}

// changeoverPlaces is placesFor with this Edge's copy of Core's node list.
func (e *Engine) changeoverPlaces(fromClaims, toClaims []processes.NodeClaim) changeoverPlaces {
	return placesFor(fromClaims, toClaims, e.CoreNodeKinds())
}

// borrowable reports whether the other style's spot may hold this trade's bin.
func (p changeoverPlaces) borrowable(node string) bool {
	return node != "" && !p.line[node] && !p.kept[node]
}

// newBinWaitsAt is where the new bin waits for the line at a traded position,
// and whether that is the node it is fetched from (then nothing carries it
// there first: the robot waits under it, or one robot fetches it after the
// release). "" when there is no place: no staging on either style and the bin
// is fetched from a group, a lane, or no node at all.
func (p changeoverPlaces) newBinWaitsAt(from, to *processes.NodeClaim) (node string, atSource bool) {
	if to.InboundStaging != "" {
		return to.InboundStaging, false
	}
	if p.borrowable(from.InboundStaging) {
		return from.InboundStaging, false
	}
	if src := refillPickup(from, to).Node; p.kinds.OneSpot(src) {
		return src, true
	}
	return "", false
}

// oldBinParksAt is where a one-robot trade sets the old bin down while it
// brings the new one in, "" when neither style has an outbound staging it may
// use.
func (p changeoverPlaces) oldBinParksAt(from, to *processes.NodeClaim) string {
	if from.OutboundStaging != "" {
		return from.OutboundStaging
	}
	if p.borrowable(to.OutboundStaging) {
		return to.OutboundStaging
	}
	return ""
}
