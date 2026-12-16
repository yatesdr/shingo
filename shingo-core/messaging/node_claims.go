package messaging

import (
	"fmt"
	"log"
	"strings"

	"shingocore/store/plantclaims"
)

// What Core says of a node two stations name. A report naming a node another
// station holds is refused there (plantclaims.ReplaceProcessFromStation): the
// node is marked on the refused station's node list with its holder
// (protocol.NodeInfo.RefusedHolder) and flagged on its Edges-page row. A node
// two stations held before that rule keeps both, marked on the other
// stations' node lists (protocol.NodeInfo.ClaimedBy) and flagged on the Edges
// page.

// refusedNodes logs each node a station's report was refused at, naming its
// holders, and returns the nodes, for the report's row.
func refusedNodes(process, station string, refused []plantclaims.Refusal) []string {
	out := make([]string, 0, len(refused))
	for _, r := range refused {
		out = append(out, r.Node)
		holders := strings.Join(r.Holders, ", ")
		log.Printf("core_handler: plant.claims %s from %s: node %s refused, held by %s; its claims and position "+
			"there are not mirrored (one node, one station), and the report is asked for again when %s lets go of it",
			process, station, r.Node, holders, holders)
	}
	return out
}

// claimedNodesMoved is the change door of a report that moved who claims which
// node (plantclaims.Replaced): every other station's node list marks those
// nodes (protocol.NodeInfo.ClaimedBy), so those stations' lists, and only
// those, are forgotten and pushed where they differ. The publisher's own list
// carries none of its claims and is left alone, unless it took the process
// from another station, whose claims left its list. The registry read is one
// statement, on such a report only; failed, it is the plant-wide door.
func (s *CoreDataService) claimedNodesMoved(publisher, previous string) {
	edges, err := s.db.ListEdges()
	if err != nil {
		log.Printf("core_feeds: claimed nodes moved by %s: list edges: %v — every list is rebuilt", publisher, err)
		s.FeedsChanged(nil)
		return
	}
	var others []string
	for _, e := range edges {
		if e.StationUID != publisher || (previous != "" && previous != publisher) {
			others = append(others, e.StationUID)
		}
	}
	if len(others) > 0 { // none named is the plant-wide door
		s.FeedsChanged(others)
	}
}

// nodeFlags is a station's Edges-page flag for each physical node it and
// another station both name (a double claim kept from before one node, one
// station, claims or positions): one line a node, naming it and every station
// that names it, the same on each of their rows. Read from the claims mirror,
// so it goes with the next report that no longer names the node and a Core
// restart does not lose it. A failed read is a flag of its own, never the
// absence of one.
func (s *CoreDataService) nodeFlags(station string) []string {
	shared, err := s.db.SharedClaimedNodes(station)
	if err != nil {
		log.Printf("core_feeds: nodes shared by %s: %v", station, err)
		return []string{"plant claims: could not read which nodes another station also claims"}
	}
	out := make([]string, 0, len(shared))
	for _, n := range shared {
		last := len(n.Stations) - 1
		out = append(out, fmt.Sprintf("node %s claimed by %s and %s", n.Node, strings.Join(n.Stations[:last], ", "), n.Stations[last]))
	}
	return out
}

// refusalFlags is a station's Edges-page flag for each node Core refused its
// report at that another station still holds: one line a node, naming the
// holders as a person reads them (display name, else uid; the registry is read
// only when there is a refusal). Read from the report rows, so it goes when
// the holder lets go (the station reports again and is mirrored) and a Core
// restart does not lose it. A failed read is a flag of its own, never the
// absence of one; an unread registry names the holders by uid.
// PIN: TestEdgeFeedFlags_ANodeTwoStationsName
func (s *CoreDataService) refusalFlags(station string) []string {
	refused, err := s.db.RefusedPlantClaimNodes(station)
	if err != nil {
		log.Printf("core_feeds: nodes refused to %s: %v", station, err)
		return []string{"plant claims: could not read which nodes Core refused this station"}
	}
	if len(refused) == 0 {
		return nil
	}
	edges, err := s.db.ListEdges()
	if err != nil {
		log.Printf("core_feeds: name the holders of nodes refused to %s: %v", station, err)
	}
	out := make([]string, 0, len(refused))
	for node, holders := range claimantNames(refused, edges) {
		out = append(out, fmt.Sprintf("node %s refused: held by %s; a node is one station's", node, strings.Join(holders, ", ")))
	}
	return out
}
