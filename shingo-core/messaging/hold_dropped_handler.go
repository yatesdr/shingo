package messaging

import (
	"log"

	"shingo/protocol"
	"shingo/protocol/clock"
)

// HandleHoldDropped records an Edge's dropped produce hold (SubjectHoldDropped)
// as one hold_dropped row on bin_uop_exception per envelope: no bin (a hold has
// no carrier), the held part, the dropper as actor, the reason as op, the
// envelope's station in station_uid, and the seat, quantity, reason and named
// order in detail; /inventory lists it beside the declared-full stamps. An
// incomplete message is still written, as the row is the only record that the
// parts left the count; one with no occurred_at takes Core's clock. A
// redelivery writes nothing: TypeData passes no inbox dedup, so the row is
// keyed on the envelope id (audit.AppendHoldDropped), in one statement.
// PIN: TestHoldDropped_WritesOneRowWithNoBin, TestHoldDropped_IncompleteMessageIsStillWritten
func (s *CoreDataService) HandleHoldDropped(env *protocol.Envelope, d *protocol.HoldDropped) {
	at := d.OccurredAt
	if at.IsZero() {
		at = clock.Now().UTC()
	}
	wrote, err := s.db.RecordHoldDropped(env.ID, env.Src.Station, d.Node, d.PayloadCode, d.Qty,
		d.Reason, d.CalledBy, d.OrderID, at)
	if err != nil {
		log.Printf("core_handler: hold dropped station=%s node=%s part=%s qty=%d reason=%s: %v",
			env.Src.Station, d.Node, d.PayloadCode, d.Qty, d.Reason, err)
		return
	}
	if !wrote {
		s.resp.dbg("hold dropped: envelope %s already recorded (redelivery)", env.ID)
	}
}
