package messaging

import (
	"log"

	"shingo/protocol"
	"shingocore/domain"
	"shingocore/store"
)

// HandleDemandOrigin applies one episode state message from an Edge: the whole
// episode row with a rising revision, upserted (UpsertDemandOrigin), so there
// is no "have I seen the open for this close" question to get wrong. Its
// subject's protocol.CoreInboundSubjects entry and its registration go with it:
// an entry without a handler is a Core that does not start.
// PIN: TestSubjectRouter_CoversEveryInboundSubject, TestEdgeOpen_FirstRevisionWinsOverAPromotedForecast
func (s *CoreDataService) HandleDemandOrigin(env *protocol.Envelope, st *protocol.DemandOriginState) {
	if st == nil || st.OriginID == "" || st.EpisodeKey == "" {
		log.Printf("core_handler: demand origin with no origin_id/episode_key from %s — dropped", env.Src.Station)
		return
	}
	station := env.Src.Station

	// An unparseable key is logged loudly and stored anyway: dropping it would
	// destroy the only evidence of what built it by hand, and leave the Edge
	// believing it sent something Core never shows.
	if _, err := protocol.ParseEpisodeKey(st.EpisodeKey); err != nil {
		log.Printf("core_handler: UNPARSEABLE episode key %q from station=%s origin=%s: %v — stored anyway; "+
			"some mint site is not using protocol's episode-key constructors",
			st.EpisodeKey, station, st.OriginID, err)
	}

	// An open at a key an older episode holds proves the older one ended (the
	// Edge keys demand_origins_open on episode_key), so it is superseded first;
	// else the partial unique index refuses the newer one. An older episode's
	// open read again supersedes nothing newer (SupersedeOpenEpisode). A close
	// supersedes nothing. "Not settled" is "open" here: no Edge sends a forecast.
	if domain.DemandTenseOf(st.OpenedAt, st.ClosedAt) != domain.DemandSettled {
		n, err := s.db.SupersedeOpenEpisode(st.EpisodeKey, st.OriginID, st.OpenedAt)
		if err != nil {
			log.Printf("core_handler: supersede open episode key=%s for origin=%s: %v",
				st.EpisodeKey, st.OriginID, err)
			return
		}
		if n > 0 {
			// A close was lost or delayed in flight.
			log.Printf("core_handler: episode %s opened at a place already held open — superseded %d prior episode(s) at key=%s; "+
				"the prior close was lost or is still in flight",
				st.OriginID, n, st.EpisodeKey)
		}
	}

	if err := s.db.UpsertDemandOrigin(store.DemandOrigin{
		OriginID:              st.OriginID,
		Revision:              st.Revision,
		EpisodeKey:            st.EpisodeKey,
		Kind:                  st.Kind,
		Direction:             st.Direction,
		Trigger:               st.Trigger,
		TriggerRef:            st.TriggerRef,
		StationUID:            station,
		ProcessID:             st.ProcessID,
		CoreNodeName:          st.CoreNodeName,
		PayloadCode:           st.PayloadCode,
		OpenedAt:              st.OpenedAt,
		OpenedTotal:           st.OpenedTotal,
		Threshold:             st.Threshold,
		ExpectedOrders:        st.ExpectedOrders,
		ExpectedUnknownReason: st.ExpectedUnknownReason,
		RerequestCount:        st.RerequestCount,
		Discretionary:         st.Discretionary,
		ClosedAt:              st.ClosedAt,
		CloseReason:           st.CloseReason,
		ClosedBy:              st.ClosedBy,
	}); err != nil {
		log.Printf("core_handler: upsert demand origin %s (station=%s key=%s rev=%d): %v",
			st.OriginID, station, st.EpisodeKey, st.Revision, err)
		return
	}
	// A changeover opening or closing moves the cover of the kanbans its process's
	// nodes are supported by. Every other kind would push on every cell episode's
	// transition, for a line none of them moves.
	if st.Kind == protocol.EpisodeKindChangeover {
		s.ringProcessKanbans(st.ProcessID)
	}
}
