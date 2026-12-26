package protocol

import "time"

// must_arrive.go — the one table of messages that must not be lost.
//
// A message belongs here when a lost copy costs more than a late one and its
// receiver's guard makes a late one safe. That is a property of the receiving
// handler, so a row should be added only after reading what that handler does
// with a copy older than one it applied (its dedup key and ordering guard),
// and the row's Late names the guard. Each row takes one or both mechanisms
// (MustArrive.NeverExpires, NeverDeadLetters). Both sets derive from this table
// alone, the never-dead-letter set by OutboxKey; docs/wire-protocol.md renders it.
// PIN: TestNoExpiry_ExactMembership
// PIN: TestNeverDeadLetter_ExactMembership

// Sender is the side whose outbox writes a message's row; for a data subject
// it decides the row's key.
type Sender int

const (
	// SentByEdge: the Edge writes a data subject's row under the bare subject.
	SentByEdge Sender = iota + 1
	// SentByCore: Core writes a data subject's row as "data."+subject
	// (shingo-core/store/messaging).
	SentByCore
	// SentByCoreReply: Core writes a reply's row as "data.reply."+subject
	// (shingo-core/messaging.CoreHandler).
	SentByCoreReply
)

// MustArrive is one message that must not be lost.
type MustArrive struct {
	// Name is the data subject, or the envelope type when Type is set, or the
	// Edge's outbox key of a press (OutboxPress).
	Name string
	// Type marks an envelope type rather than a data subject. An envelope
	// type's outbox row is keyed by the bare type on either side.
	Type bool
	// Sender is the side that writes its outbox row.
	Sender Sender
	// NeverExpires: the envelope carries no exp (NoExpiry), so no ingestor
	// drops it for arriving late (DataTTLFor, DefaultTTLFor).
	NeverExpires bool
	// NeverDeadLetters: a failed publish spends no retry, so the outbox offers
	// it on every pass until the broker takes it (outbox.Drainer).
	NeverDeadLetters bool
	// Lost is what a lost copy costs.
	Lost string
	// Late is what makes a late copy safe at its receiver.
	Late string
}

// OutboxKey is the msg_type the sending side's outbox row carries: an envelope
// type and an Edge's data subject bare, a Core data subject as "data."+subject
// and a Core reply as "data.reply."+subject.
func (m MustArrive) OutboxKey() string {
	switch {
	case m.Type, m.Sender == SentByEdge:
		return m.Name
	case m.Sender == SentByCoreReply:
		return "data.reply." + m.Name
	default:
		return "data." + m.Name
	}
}

var mustArrive = []MustArrive{
	// The lineside bucket level is a snapshot, but of one row, and its successor
	// comes only when the pile next changes, which for a stranded row is never.
	// PIN: TestNewDataEnvelope_DeltaSubjectsCarryNoExpiry
	{
		Name: SubjectLinesideBucketLevel, Sender: SentByEdge, NeverExpires: true, NeverDeadLetters: true,
		Lost: "Core's mirror of the pile is wrong until the pile next changes, which for a stranded pile is never",
		Late: "Core applies a level only above the row's high-water sequence",
	},
	// Shipped direct from the Edge's log table with no outbox row, so there is
	// no dead letter to exempt. Expiry would gain nothing: a stale page writes
	// nothing anyway, and on a skewed Edge clock every page could expire.
	{
		Name: SubjectLogPage, Sender: SentByEdge, NeverExpires: true,
		Lost: "the rows behind it arrive late: Core refuses every later page until the Edge, told the applied row on the heartbeat ack, sends again from it",
		Late: "Core applies a page only from its applied row plus one, skipping the rows it already holds, and keys each row on (station, era, id), so a late or repeated page writes no row twice",
	},
	// Core's count announcements to the Edge. One dropped after an outage
	// longer than TypeData's 5 minutes leaves the station holding a carrier
	// under a generation that has ended, so Core discards every count it
	// reports. A late copy cannot walk a carrier's epoch backward: the Edge
	// store's epochAssignOnBind moves a bound carrier's stamp forward, and a
	// bind into an empty slot refuses the carrier that last left it at an older
	// stamp (BindEmptySlotUnlessDeparted). A late UOPAdjustment's count is safe
	// when it names its row of the station's log, as this Core's copy to that
	// station does (the Edge rebases it by its seat's rows since:
	// Engine.countAtRow); one naming none is written as stated.
	// PIN: TestLateAnnouncementReachesTheEdge
	{
		Name: SubjectUOPAdjustment, Sender: SentByCore, NeverExpires: true, NeverDeadLetters: true,
		Lost: "a reset's number never reaches the station, and a person's count is never recovered on it",
		Late: "a count Core states names its row of the station's log and is rebased by the seat's rows since; one naming none is written as stated; a Released clears only a seat still bound to its bin by a landing the move ended (PlacedSeq)",
	},
	{
		Name: SubjectBinEpochRefresh, Sender: SentByCore, NeverExpires: true, NeverDeadLetters: true,
		Lost: "the station keeps counting under a generation that has ended, and Core discards every count it reports",
		Late: "a bound carrier's stamp only moves forward (epochAssignOnBind)",
	},
	// The lift of a bin. Dropped, it strands what it alone triggers on the
	// Edge: the slot's flush and clear, a changeover supply deferred to this
	// lift, the drop's line-cleared advance, the departure stamp, the auto-push
	// re-pull and a consolidation's Order B. In HandleBinPickedUp the stamp,
	// flush and line-cleared advance are idempotent; the deferred supply goes
	// if it was never released past a wait and Core still takes it; the re-pull
	// asks Core's occupancy first; Order B's intent is taken once; the clear is
	// gated on the bin bound at the slot at a stamp not newer than the lift's
	// (BinPickedUp.PlacedSeq), so a late copy spares the bin brought back (a
	// carryover), but not from an older Core, which sends no stamp.
	// PIN: TestNewDataEnvelope_BinPickedUpCarriesNoExpiry
	{
		Name: SubjectBinPickedUp, Sender: SentByCore, NeverExpires: true, NeverDeadLetters: true,
		Lost: "strands what only the lift triggers: the slot's flush and clear, a changeover supply deferred to it, the re-pull",
		Late: "each branch is idempotent or gated on the bin still bound at the slot (HandleBinPickedUp)",
	},
	// The drop of a bin: the door that binds a carrier Core placed. The seat
	// keeps the placement stamp of the landing it last bound (placed_seq), and
	// the bind's WHERE refuses one not newer, so a redelivered or overtaken
	// landing binds nothing; a landing of the bin the seat holds takes Core's
	// count only when its placement stamp is above the seat's told stamp and
	// its load is not older than the seat's, else the seat keeps its own
	// (shingo-edge processes.takesCoresCount).
	{
		Name: SubjectBinLanded, Sender: SentByCore, NeverExpires: true, NeverDeadLetters: true,
		Lost: "a seat left empty while a carrier stands on it, and every tick there held",
		Late: "the bind refuses a landing not newer than the seat's placed_seq",
	},
	// The ask pair (ask.go): a question keeps AskTTL; a press and an answer never
	// expire. A press has no subject of its own on the wire: the row is its key
	// on the Edge's outbox, and it goes only to a Core whose ack says its doors
	// check a late one (EdgeHeartbeatAck.KeepPresses).
	// PIN: TestWindowPressDoors_ACopyThatLandsAnHourLate, TestQualityHoldDoor_ACopyThatLandsAnHourLate
	// PIN: TestLoaderRetrieveDoor_ACopyThatLandsAnHourLate, TestClearHomeDoor_ACopyThatLandsAnHourLate
	{
		Name: OutboxPress, Sender: SentByEdge, NeverExpires: true, NeverDeadLetters: true,
		Lost: "a person loaded, emptied, counted or sent a bin, took its hold off or asked for one, and Core never hears of it",
		Late: "Core refuses one that names a load that has ended (its epoch) or a hold put on again since, orders nothing for a request a carrier ordered since answers, and answers a second copy with the first answer",
	},
	{
		Name: SubjectEdgeAnswer, Sender: SentByCoreReply, NeverExpires: true, NeverDeadLetters: true,
		Lost: "the asking Edge's table and seat stay wrong until something else heals them",
		Late: "an answer is a fact already true at Core",
	},
	// Core's corrections of a station's seats (log_correction.go). Core's
	// sender marks one sent in the transaction that writes its outbox row
	// (shingocore stationlog.SendCorrections), and sends it once.
	{
		Name: SubjectLogCorrection, Sender: SentByCore, NeverExpires: true, NeverDeadLetters: true,
		Lost: "the station keeps a count or a cart Core corrected, and nothing sends the correction again",
		Late: "the station keeps each correction it took as a row of its log, so a copy writes nothing; a count applies as of its row, re-applying the station's own rows after it, and one older than a count the seat took since applies nothing",
	},
	// The demand episodes the Edge owns, as whole state (SubjectDemandOrigin).
	// Sent once per change on the outbox; the Edge re-sends one the outbox
	// refused, not one sent and lost, so a dead-lettered or expired copy would
	// stay missing at Core until the episode next changes.
	{
		Name: SubjectDemandOrigin, Sender: SentByEdge, NeverExpires: true, NeverDeadLetters: true,
		Lost: "an episode's open or close is missing at Core until the episode next changes; a zero-order episode may never show",
		Late: "Core upserts on origin_id under a strictly rising revision (UpsertDemandOrigin), so a late copy loses the comparison, and an open closes only an episode opened before it (SupersedeOpenEpisode)",
	},
	// A REQUEST, in the two messages it goes as. Core asks which bin at the
	// moment it sends the robot, so a late one is not stale: a move made for the
	// bin that was there at the press names it (OrderRequest.BinID,
	// ComplexOrderStep.BinID), and one posted by hand takes what stands at its
	// source when it goes. An operator who no longer wants it cancels it, and the
	// cancel takes it back when it is still unsent (shingo-edge orders sendCancel).
	// The exp is stamped at enqueue, so the change ships in the Edge's release:
	// an older Edge's request still expires, and an older Core runs a late one.
	// PIN: TestOrderRequest_LateMixedVersion
	{
		Name: TypeOrderRequest, Type: true, Sender: SentByEdge, NeverExpires: true, NeverDeadLetters: true,
		Lost: "the station shows an order Core never had, and no robot comes for it",
		Late: "Core picks the bin when it sends the robot, lifts a named bin or none, and answers a second copy of an order it holds with nothing (Dispatcher.requestHeld)",
	},
	{
		Name: TypeComplexOrderRequest, Type: true, Sender: SentByEdge, NeverExpires: true, NeverDeadLetters: true,
		Lost: "the station shows a swap Core never had, and no robot comes for it",
		Late: "as order.request's, by the bin each step names (ComplexOrderStep.BinID)",
	},
	// An ingest is a produced bin's count.
	{
		Name: TypeOrderIngest, Type: true, Sender: SentByEdge, NeverExpires: true, NeverDeadLetters: true,
		Lost: "a full produce bin left unconfirmed and invisible to sourcing",
		Late: "Core fences a late ingest by its bin_epoch",
	},
	// A release. One lost leaves Core's leg staged and the Edge's released, so
	// the board offers no RELEASE and the robot stands until the station asks
	// Core about the leg and sends the release again (shingo-edge orders
	// resendLostRelease). A late copy releases the wait it was pressed for,
	// because the robot cannot pass a station wait without it.
	{
		Name: TypeOrderRelease, Type: true, Sender: SentByEdge, NeverExpires: true, NeverDeadLetters: true,
		Lost: "a robot Core holds staged, and the station offers no RELEASE for it until its next ask of Core sends the release again",
		Late: "the release echoes the wait it was pressed for (OrderRelease.StationWait), so a copy for a wait already passed is a no-op",
	},
	// A cancel. Under a TTL, one dropped after a long outage would leave the
	// Edge's row cancelled (the Edge ends it itself, before Core hears) and
	// Core's live: robots parked that nothing on the Edge asks about again (its
	// status sync lists live rows). A cancel that asks (OrderCancel.Intent)
	// keeps the row live until Core's word, so the reconcile sends it again
	// (shingo-edge orders resendAskedCancel); a cancel of an order Core had not
	// told yet ends the row at the tap. The Edge stamps the exp at enqueue and
	// Core just reads it, so the change ships in the Edge's release: an older
	// Core reads no exp as never expiring (IsExpiredHeader).
	{
		Name: TypeOrderCancel, Type: true, Sender: SentByEdge, NeverExpires: true, NeverDeadLetters: true,
		Lost: "a robot keeps working an order its operator ended",
		Late: "one that does not ask cancels what is still live, and one that asks (OrderCancel.Intent) only an order still on its way; either writes nothing at Core on an order that has ended (dispatch.HandleOrderCancel)",
	},
	// A confirm. Under a TTL, one lost in a long outage would leave Core
	// reading delivered until its sweep confirms the order, and for good on an
	// order the sweep skips (skip_auto_confirm). The Edge stamps the exp at
	// enqueue and its own outbox spends the retries, so the change ships in the
	// Edge's release, as the cancel's does.
	{
		Name: TypeOrderReceipt, Type: true, Sender: SentByEdge, NeverExpires: true, NeverDeadLetters: true,
		Lost: "a cart confirmed at the station that Core reads delivered until its sweep confirms it, and for good on an order the sweep skips",
		Late: "Core confirms only a delivered order, and a confirmed one is a no-op (dispatch.HandleOrderReceipt, LifecycleService.ConfirmReceipt)",
	},
	// Core's status tell (Core writes the row as "order.update"). It keeps its
	// 10-minute TTL (defaultTTLs): only the dead letter is lifted.
	{
		Name: TypeOrderUpdate, Type: true, Sender: SentByCore, NeverDeadLetters: true,
		Lost: "the station shows a status Core has left until its next ask of Core about its live orders",
		Late: "it carries the order's version, and a station applies only a newer one",
	},
	// Core's word that a robot stands at a wait, and at which. The status comes
	// again in the station's ask of Core (OrderStatusSnapshot), the wait in no
	// other message. Core stamps the exp and its outbox spends the retries, so
	// the change ships in Core's release; an older Edge reads no exp as never
	// expiring (IsExpiredHeader).
	// PIN: TestLateStagedReachesTheEdge
	{
		Name: TypeOrderStaged, Type: true, Sender: SentByCore, NeverExpires: true, NeverDeadLetters: true,
		Lost: "the station does not know which wait the robot stands at, and offers no RELEASE for a second one until it has asked Core again",
		Late: "it moves no order Core has versioned, and a release for a wait the robot has left releases nothing and is answered with the wait it stands at (OrderRelease.StationWait)",
	},
}

// MustArriveTable is a copy of the table, in its order.
func MustArriveTable() []MustArrive {
	return append([]MustArrive(nil), mustArrive...)
}

// NeverDeadLetterKeys is the outbox key (OutboxKey) of every message that
// never dead-letters: the set outbox.Drainer exempts from MaxRetries.
func NeverDeadLetterKeys() map[string]bool {
	out := map[string]bool{}
	for _, m := range mustArrive {
		if m.NeverDeadLetters {
			out[m.OutboxKey()] = true
		}
	}
	return out
}

// withNeverExpires is ttls with NoExpiry added for every row that never
// expires and is a type (types) or a data subject (!types). A row the map
// also times is a contradiction between the two files, so it panics, which
// every test of the package meets at init.
func withNeverExpires(ttls map[string]time.Duration, types bool) map[string]time.Duration {
	for _, m := range mustArrive {
		if !m.NeverExpires || m.Type != types {
			continue
		}
		if _, timed := ttls[m.Name]; timed {
			panic("protocol: " + m.Name + " never expires in must_arrive.go and is also timed in expiry.go")
		}
		ttls[m.Name] = NoExpiry
	}
	return ttls
}
