package messaging

import (
	"log"

	"shingo/protocol"
)

// HandleSupplyRefusal stores one refusal message (the supplier's word to its
// customers), then rebroadcasts it to every Edge. Core routes and records a
// refusal and nothing more: it gates on nothing and feeds no monitor, since a
// person saying "there are none in my racks" is evidence, not an instruction.
// Store first: the broadcast lights the cell's screen and the store makes the
// fact survive, so a failed store broadcasts nothing. Every Edge, not a
// resolved addressee: each filters on the predicate the supplier's endpoint
// enforced, where resolving the cells short of a payload would join on
// inbound_source, which may name a group. The sender gets its own message back
// and runs the path a second Edge would.
// PIN: TestFeedsPin_HandleSupplyRefusal
func (s *CoreDataService) HandleSupplyRefusal(env *protocol.Envelope, st *protocol.SupplyRefusalState) {
	if st == nil || st.LoaderNode == "" || st.PayloadCode == "" {
		log.Printf("core_handler: supply refusal with no loader_node/payload_code from %s — dropped",
			env.Src.Station)
		return
	}
	if err := s.db.ApplySupplyRefusal(*st); err != nil {
		log.Printf("core_handler: apply supply refusal %s/%s action=%s from %s: %v — NOT broadcast, "+
			"because a refusal every operator saw and no record contains is worse than one nobody saw",
			st.LoaderNode, st.PayloadCode, st.Action, env.Src.Station, err)
		return
	}
	// Stored, so the refusals digest Core quotes has moved: drop the memo so
	// the next heartbeat compares against the new set, not one up to ten
	// seconds old.
	s.feeds.drop(protocol.FeedRefusals)
	// Fire-and-forget: a broadcast that does not land heals from the stored
	// row, as each Edge quotes its refusal table's digest on every heartbeat
	// and one that differs is sent Core's open set (buildRefusalsFeed).
	s.resp.sendData(protocol.SubjectSupplyRefusalState, protocol.StationBroadcast, st)
}
